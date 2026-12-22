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
	replacements, specPath := exceptionReplacements(config)
	if len(replacements) == 0 {
		return slices.Clone(exceptions), nil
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

// exceptionReplacements returns the replacements RewriteExceptions applies for config, and the path
// that spec moves to, if it does.
func exceptionReplacements(config string) ([]Replacement, string) {
	replacements := slices.DeleteFunc(slices.Clone(ReplacementsMap[config]), func(r Replacement) bool {
		return r.From == "metadata"
	})
	var specPath string
	for _, r := range replacements {
		if r.From == "spec" {
			specPath = r.To
		}
	}
	return replacements, specPath
}

// AliasedExceptions returns the names of the exceptions that RewriteExceptions runs against a
// Pod-shaped view for config, because an expression reads object, oldObject or request through an
// alias. That view needs cel.bind and request.object, which a native ValidatingAdmissionPolicy does not
// have, so a caller that generates native policies from the rewritten exceptions must not do so.
func AliasedExceptions(exceptions []*policiesv1beta1.PolicyException, config string) []string {
	if _, specPath := exceptionReplacements(config); specPath == "" {
		return nil
	}
	var names []string
	for _, polex := range exceptions {
		aliased := false
		for _, mc := range polex.Spec.MatchConditions {
			aliased = aliased || ReadsAliasedObject(mc.Expression)
		}
		for _, v := range polex.Spec.Validations {
			aliased = aliased || ReadsAliasedObject(v.Expression) || ReadsAliasedObject(v.MessageExpression)
		}
		if !aliased {
			continue
		}
		name := polex.GetName()
		if polex.GetNamespace() != "" {
			name = polex.GetNamespace() + "/" + name
		}
		names = append(names, name)
	}
	return names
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
// reference such as .object or .request reads the root, past the local bindings, so it is replaced by
// a name that only podView binds: dropping the dot would let a local binding of the same name shadow it.
// The view carries over apiVersion, kind, metadata, spec and status: the top-level fields of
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
	aliases := map[string]string{}
	for _, b := range bindings {
		aliases[b.name] = rootAlias(b.name, expr)
	}
	// the line break ends a trailing // comment in expr
	out := replaceRootRefs(expr, dotted, aliases) + "\n"
	for _, b := range slices.Backward(bindings) {
		switch {
		case len(dotted[b.name]) > 0:
			out = fmt.Sprintf("cel.bind(%[1]s, %[2]s, cel.bind(%[3]s, %[1]s, %[4]s))", aliases[b.name], b.value, b.name, out)
		case identifiers.Has(b.name):
			out = fmt.Sprintf("cel.bind(%s, %s, %s)", b.name, b.value, out)
		}
	}
	return out
}

// rootAlias is the name a root-qualified reference to name is rewritten to. A user's own binding
// of the bare name can shadow the bare name, but not this one: the name is extended by one more
// underscore than the longest run that follows it in expr, so that expr does not contain it.
func rootAlias(name, expr string) string {
	alias := "__kyverno_root_" + name
	longest := -1
	for rest := expr; ; {
		i := strings.Index(rest, alias)
		if i < 0 {
			break
		}
		rest = rest[i+len(alias):]
		longest = max(longest, len(rest)-len(strings.TrimLeft(rest, "_")))
	}
	return alias + strings.Repeat("_", longest+1)
}

// rootIdentifiers returns the identifiers expr uses, so that a name inside a comment or a string
// literal does not count, and the source offsets (in characters) of the names of the root-qualified
// ones such as .object, by name. The offset is that of the name, not of the dot, which may be separated
// from it by whitespace or a comment. A name that does not parse is reported as unused.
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

// replaceRootRefs replaces each root-qualified reference to a name in aliases, dot and name together,
// with its alias. starts holds the offsets of the names, as rootIdentifiers reports them. The dot
// is the last one outside a string or comment before its name.
func replaceRootRefs(expr string, starts map[string][]int32, aliases map[string]string) string {
	type ref struct {
		start int
		name  string
	}
	var refs []ref
	for name := range aliases {
		for _, start := range starts[name] {
			refs = append(refs, ref{int(start), name})
		}
	}
	if len(refs) == 0 {
		return expr
	}
	runes := []rune(expr)
	dots := codeDots(runes)
	slices.SortFunc(refs, func(a, b ref) int { return a.start - b.start })
	for _, r := range slices.Backward(refs) {
		end := r.start + len([]rune(r.name))
		idx, _ := slices.BinarySearch(dots, r.start)
		if idx == 0 || end > len(runes) || string(runes[r.start:end]) != r.name {
			continue
		}
		runes = slices.Replace(runes, dots[idx-1], end, []rune(aliases[r.name])...)
	}
	return string(runes)
}

// codeDots returns the positions of the dots in runes that are not inside a string literal or a
// comment. CEL has only // comments, but a /* */ comment is skipped as well, as the other scanners of
// this package do.
func codeDots(runes []rune) []int {
	var dots []int
	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; {
		case c == '/' && i+1 < len(runes) && runes[i+1] == '/':
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(runes) && runes[i+1] == '*':
			i += 2
			for i+1 < len(runes) && !(runes[i] == '*' && runes[i+1] == '/') {
				i++
			}
			i++
		case c == '\'' || c == '"':
			// a raw string has an r or R prefix, possibly after b or B, and no escapes
			raw := i > 0 && (runes[i-1] == 'r' || runes[i-1] == 'R') ||
				i > 1 && (runes[i-1] == 'b' || runes[i-1] == 'B') && (runes[i-2] == 'r' || runes[i-2] == 'R')
			quote, triple := string(c), i+2 < len(runes) && runes[i+1] == c && runes[i+2] == c
			if triple {
				quote = strings.Repeat(quote, 3)
				i += 2
			}
			for i++; i < len(runes); i++ {
				if runes[i] == '\\' && !raw {
					i++
					continue
				}
				if strings.HasPrefix(string(runes[i:min(i+len(quote), len(runes))]), quote) {
					i += len(quote) - 1
					break
				}
			}
		case c == '.':
			dots = append(dots, i)
		}
	}
	return dots
}
