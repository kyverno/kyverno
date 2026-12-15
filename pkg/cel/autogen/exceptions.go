package autogen

import (
	"fmt"
	"slices"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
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

// podView evaluates expr with object and oldObject bound to the controller as a Pod policy sees
// it: spec is the pod template's spec at specPath and metadata stays the controller's, as in the
// rewrite of direct reads. Only apiVersion, kind, metadata and spec are carried over.
func podView(expr, specPath string) string {
	view := func(root string) string {
		return fmt.Sprintf("%[1]s == null ? dyn(null) : dyn({'apiVersion': %[1]s.apiVersion, 'kind': %[1]s.kind, 'metadata': %[1]s.metadata, 'spec': %[1]s.%[2]s})", root, specPath)
	}
	// the line break ends a trailing // comment in expr
	return fmt.Sprintf("cel.bind(oldObject, %s, cel.bind(object, %s, %s\n))", view("oldObject"), view("object"), expr)
}
