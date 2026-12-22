package autogen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/cel-go/common/ast"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// RewriteExceptions rewrites PolicyException match conditions and validations using the same
// spec field-path replacements applied to the policy spec for the given autogen
// config, so exceptions match against the autogen'd controller's shape
// instead of the original Pod-shaped policy. Controller metadata paths are preserved:
// metadata replacements are not applied, so expressions such as `object.metadata.name`
// keep referring to the controller itself rather than its pod template.
//
// A text rewrite cannot follow an alias such as cel.bind(p, object, ...), so an expression that
// reads object through one is not rewritten. It runs against a Pod-shaped view of the controller
// instead (see podView), as the rewritten reads of the same exception would see it.
func RewriteExceptions(exceptions []*policiesv1beta1.PolicyException, config string) ([]*policiesv1beta1.PolicyException, error) {
	if len(exceptions) == 0 {
		return nil, nil
	}
	replacements := slices.DeleteFunc(slices.Clone(ReplacementsMap[config]), func(r Replacement) bool {
		return r.From == "metadata"
	})
	if len(replacements) == 0 {
		return slices.Clone(exceptions), nil
	}

	var specPath string
	for _, r := range replacements {
		if r.From == "spec" {
			specPath = r.To
		}
	}
	rewrite := func(expr string) string {
		if expr == "" {
			return expr
		}
		if specPath != "" && ReadsAliasedObject(expr) {
			return podView(expr, specPath)
		}
		return string(ApplyCEL([]byte(expr), replacements...))
	}

	out := make([]*policiesv1beta1.PolicyException, 0, len(exceptions))
	for _, polex := range exceptions {
		polex := polex.DeepCopy()

		for i := range polex.Spec.MatchConditions {
			polex.Spec.MatchConditions[i].Expression = rewrite(polex.Spec.MatchConditions[i].Expression)
		}

		for i := range polex.Spec.Validations {
			polex.Spec.Validations[i].Expression = rewrite(polex.Spec.Validations[i].Expression)
			polex.Spec.Validations[i].MessageExpression = rewrite(polex.Spec.Validations[i].MessageExpression)
		}

		out = append(out, polex)
	}
	return out, nil
}

// admissionRequestFields are the fields of the admission request an exception can read, other
// than object and oldObject. Each is kept only when the request has it.
var admissionRequestFields = []string{
	"kind", "resource", "subResource", "requestKind", "requestResource", "requestSubResource",
	"name", "namespace", "operation", "userInfo", "dryRun", "options",
}

// podView evaluates expr with object, oldObject and request bound to the controller as a Pod
// policy sees it: spec is the pod template's spec at specPath and metadata stays the controller's,
// as in the rewrite of direct reads. request.object and request.oldObject get the same views, built
// from the raw request.object and request.oldObject rather than the normalized top-level ones, so a
// direct request.object.spec read in the same expression needs no text rewrite. A root-qualified
// reference such as .object or .request reads the root, past the local bindings, so its leading dot is
// dropped. The view carries over apiVersion, kind, metadata, spec and status: the top-level fields of
// the workload controllers that autogen covers, and the ones a direct read of the same exception keeps
// at the controller level.
//
// Only the variables expr mentions are bound: an environment such as a JSON mode policy's declares
// object but not oldObject or request, and a binding of an undeclared variable does not compile.
func podView(expr, specPath string) string {
	// An empty side stays as it is, null or the empty map a MutatingPolicy request holds for a missing
	// object, and the fields are read optionally, so that a view never fails where a direct read of
	// the same object would not.
	view := func(source string) string {
		return fmt.Sprintf("cel.bind(o, %[1]s, o == null ? dyn(null) : (size(o) == 0 ? dyn(o) : dyn({?'apiVersion': o.?apiVersion.optMap(v, dyn(v)), ?'kind': o.?kind.optMap(v, dyn(v)), ?'metadata': o.?metadata.optMap(v, dyn(v)), ?'status': o.?status.optMap(v, dyn(v)), ?'spec': o.?%[2]s.optMap(v, dyn(v))})))", source, specPath)
	}
	var fields strings.Builder
	for _, f := range admissionRequestFields {
		fmt.Fprintf(&fields, "?'%[1]s': request.?%[1]s.optMap(v, dyn(v)), ", f)
	}
	// a request without an object or oldObject, as on DELETE or CREATE, reads as null
	bindings := []struct{ name, value string }{
		{"request", fmt.Sprintf("request == null ? dyn(null) : dyn({%s'object': %s, 'oldObject': %s})",
			fields.String(), view("request.?object.orValue(null)"), view("request.?oldObject.orValue(null)"))},
		{"oldObject", view("oldObject")},
		{"object", view("object")},
	}
	identifiers, dotted := rootIdentifiers(expr)
	// the line break ends a trailing // comment in expr
	out := dropRootDots(expr, dotted, bindings[0].name, bindings[1].name, bindings[2].name) + "\n"
	for _, b := range slices.Backward(bindings) {
		if identifiers.Has(b.name) {
			out = fmt.Sprintf("cel.bind(%s, %s, %s)", b.name, b.value, out)
		}
	}
	return out
}

// rootIdentifiers returns the identifiers expr uses, so that a name inside a comment or a string
// literal does not count, and the source offsets (in characters) of the root-qualified ones such as
// .object, by name. A name that does not parse is reported as unused.
func rootIdentifiers(expr string) (sets.Set[string], map[string][]int32) {
	names := sets.New[string]()
	dotted := map[string][]int32{}
	env, err := variableParserEnv()
	if err != nil {
		return names, dotted
	}
	parsed, issues := env.Parse(expr)
	if issues != nil && issues.Err() != nil {
		return names, dotted
	}
	native := parsed.NativeRep()
	ast.PreOrderVisit(native.Expr(), ast.NewExprVisitor(func(e ast.Expr) {
		if e.Kind() != ast.IdentKind {
			return
		}
		name := e.AsIdent()
		bare := strings.TrimPrefix(name, ".")
		names.Insert(bare)
		if bare != name {
			offsets, _ := native.SourceInfo().GetOffsetRange(e.ID())
			dotted[bare] = append(dotted[bare], offsets.Start)
		}
	}))
	return names, dotted
}

// dropRootDots removes the leading dot of the root-qualified references to the given names, so that
// the local bindings of podView apply to them as they do to the bare names.
func dropRootDots(expr string, dotted map[string][]int32, names ...string) string {
	var offsets []int32
	for _, name := range names {
		offsets = append(offsets, dotted[name]...)
	}
	if len(offsets) == 0 {
		return expr
	}
	runes := []rune(expr)
	slices.Sort(offsets)
	for _, off := range slices.Backward(offsets) {
		i := int(off)
		if i >= len(runes) || runes[i] != '.' {
			i-- // the offset may point at the name, after the dot
		}
		if i >= 0 && i < len(runes) && runes[i] == '.' {
			runes = slices.Delete(runes, i, i+1)
		}
	}
	return string(runes)
}
