package autogen

import (
	"cmp"
	"maps"
	"slices"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"k8s.io/apimachinery/pkg/util/sets"
)

// ExtractionReplacementsRef re-exports autogen.ExtractionReplacementsRef so
// callers of this package (e.g. the engine provider) don't need to import
// pkg/cel/autogen directly just to check it.
const ExtractionReplacementsRef = autogen.ExtractionReplacementsRef

func Autogen(policy policiesv1beta1.ValidatingPolicyLike) (map[string]policiesv1beta1.ValidatingPolicyAutogen, error) {
	if policy == nil {
		return nil, nil
	}
	spec := policy.GetValidatingPolicySpec()
	if !autogen.CanAutoGen(spec.MatchConstraints) {
		return nil, nil
	}
	actualControllers := autogen.AllConfigs
	if spec.AutogenConfiguration != nil && spec.AutogenConfiguration.PodControllers != nil {
		pc := spec.AutogenConfiguration.PodControllers
		if pc.Enabled != nil && !*pc.Enabled {
			return nil, nil
		}
		if pc.Controllers != nil {
			actualControllers = sets.New(pc.Controllers...)
		}
	}
	return generateRuleForControllers(*spec, actualControllers)
}

// RewriteExceptions rewrites PolicyException match conditions and validations using the same
// spec field-path replacements applied to the policy spec for the given autogen
// config, delegating to the unified implementation in pkg/cel/autogen.
func RewriteExceptions(exceptions []*policiesv1beta1.PolicyException, config string) ([]*policiesv1beta1.PolicyException, error) {
	return autogen.RewriteExceptions(exceptions, config)
}

func generateRuleForControllers(spec policiesv1beta1.ValidatingPolicySpec, configs sets.Set[string]) (map[string]policiesv1beta1.ValidatingPolicyAutogen, error) {
	// The rewrite cannot follow an aliased object to the pod template, and the
	// generated rule would silently pass. Extraction mode evaluates the policy as
	// written against the workload's pod template instead.
	aliased := Aliased(spec)
	mapping := map[string][]policiesv1beta1.Target{}
	for config := range configs {
		if config := autogen.ResolveConfig(config); config != nil {
			ref := config.ReplacementsRef
			if aliased {
				ref = ExtractionReplacementsRef
			}
			mapping[ref] = append(mapping[ref], config.Target)
		}
	}
	rules := map[string]policiesv1beta1.ValidatingPolicyAutogen{}
	for _, config := range slices.Sorted(maps.Keys(mapping)) {
		targets := mapping[config]
		spec := spec.DeepCopy()
		operations := spec.MatchConstraints.ResourceRules[0].Operations
		match := autogen.CreateMatchConstraints(targets, operations, spec.MatchConstraints.NamespaceSelector)
		if match == nil {
			// No operations means no generated rule can match, so skip this config.
			continue
		}
		spec.MatchConstraints = match
		replacements := autogen.ReplacementsMap[config]
		if len(replacements) > 0 {
			for i := range spec.MatchConditions {
				if spec.MatchConditions[i].Expression != "" {
					spec.MatchConditions[i].Expression = string(autogen.ApplyCEL([]byte(spec.MatchConditions[i].Expression), replacements...))
				}
			}
			for i := range spec.Variables {
				if spec.Variables[i].Expression != "" {
					spec.Variables[i].Expression = string(autogen.ApplyCEL([]byte(spec.Variables[i].Expression), replacements...))
				}
			}
			for i := range spec.Validations {
				if spec.Validations[i].Expression != "" {
					spec.Validations[i].Expression = string(autogen.ApplyCEL([]byte(spec.Validations[i].Expression), replacements...))
				}
				if spec.Validations[i].MessageExpression != "" {
					spec.Validations[i].MessageExpression = string(autogen.ApplyCEL([]byte(spec.Validations[i].MessageExpression), replacements...))
				}
			}
			for i := range spec.AuditAnnotations {
				if spec.AuditAnnotations[i].ValueExpression != "" {
					spec.AuditAnnotations[i].ValueExpression = string(autogen.ApplyCEL([]byte(spec.AuditAnnotations[i].ValueExpression), replacements...))
				}
			}
		}
		slices.SortFunc(targets, func(a, b policiesv1beta1.Target) int {
			if x := cmp.Compare(a.Group, b.Group); x != 0 {
				return x
			}
			if x := cmp.Compare(a.Version, b.Version); x != 0 {
				return x
			}
			if x := cmp.Compare(a.Resource, b.Resource); x != 0 {
				return x
			}
			if x := cmp.Compare(a.Kind, b.Kind); x != 0 {
				return x
			}
			return 0
		})
		rules[config] = policiesv1beta1.ValidatingPolicyAutogen{
			Targets: targets,
			Spec:    spec,
		}
	}
	return rules, nil
}

// Aliased reports whether spec reads object in a way that makes autogen use extraction mode for
// every controller, including the built-in ones it would otherwise rewrite. A JSON payload has no
// admission request to extract from, so JSON mode policies keep the rewrite.
func Aliased(spec policiesv1beta1.ValidatingPolicySpec) bool {
	if spec.EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
		return false
	}
	return slices.ContainsFunc(expressions(spec), autogen.ReadsAliasedObject)
}

// expressions returns the CEL expressions of spec that autogen rewrites.
func expressions(spec policiesv1beta1.ValidatingPolicySpec) []string {
	out := make([]string, 0, len(spec.MatchConditions)+len(spec.Variables)+2*len(spec.Validations)+len(spec.AuditAnnotations))
	for _, c := range spec.MatchConditions {
		out = append(out, c.Expression)
	}
	for _, v := range spec.Variables {
		out = append(out, v.Expression)
	}
	for _, v := range spec.Validations {
		out = append(out, v.Expression, v.MessageExpression)
	}
	for _, a := range spec.AuditAnnotations {
		out = append(out, a.ValueExpression)
	}
	return out
}
