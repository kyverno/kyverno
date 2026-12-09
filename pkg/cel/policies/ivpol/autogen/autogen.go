package autogen

import (
	"cmp"
	"maps"
	"slices"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// ExtractionReplacementsRef re-exports autogen.ExtractionReplacementsRef so
// callers of this package (e.g. the engine provider) don't need to import
// pkg/cel/autogen directly just to check it.
const ExtractionReplacementsRef = autogen.ExtractionReplacementsRef

// RewriteExceptions rewrites PolicyException match conditions and validations using the same
// spec field-path replacements applied to the policy spec for the given autogen
// config, delegating to the unified implementation in pkg/cel/autogen.
func RewriteExceptions(exceptions []*policiesv1beta1.PolicyException, config string) ([]*policiesv1beta1.PolicyException, error) {
	return autogen.RewriteExceptions(exceptions, config)
}

func Autogen(policy policiesv1beta1.ImageValidatingPolicyLike) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
	return autogenPolicy(policy, false)
}

// AutogenDigest returns, for a policy that reads object through an alias, the rewritten rules of
// its built-in controllers. They are only good for digest pinning, which resolves images from the
// workload itself and cannot run in extraction mode. Other policies have none.
//
// Pinning evaluates matchConditions against the workload, where an alias reads the wrong object,
// and without the policy variables. Those conditions are dropped, so a workload the policy
// validates is never left unpinned by a condition that cannot be evaluated here. The cost is that
// images may be pinned for a workload such a condition would have excluded.
func AutogenDigest(policy policiesv1beta1.ImageValidatingPolicyLike) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
	if policy == nil || !Aliased(*policy.GetSpec()) {
		return nil, nil
	}
	rules, err := autogenPolicy(policy, true)
	delete(rules, ExtractionReplacementsRef)
	unevaluable := unevaluableConditions(*policy.GetSpec())
	for _, rule := range rules {
		rule.Spec.MatchConditions = slices.DeleteFunc(rule.Spec.MatchConditions, func(c admissionregistrationv1.MatchCondition) bool {
			return unevaluable.Has(c.Name)
		})
	}
	return rules, err
}

// unevaluableConditions returns the names of the match conditions of spec that cannot be evaluated
// on the workload when pinning: those that read object through an alias, and those that use the
// policy variables, which digest pinning does not set up.
func unevaluableConditions(spec policiesv1beta1.ImageValidatingPolicySpec) sets.Set[string] {
	out := sets.New[string]()
	for _, c := range spec.MatchConditions {
		names, opaque := autogen.AnalyzeVariableSelectors([]byte(c.Expression))
		if autogen.ReadsAliasedObject(c.Expression) || opaque || len(names) > 0 {
			out.Insert(c.Name)
		}
	}
	return out
}

func autogenPolicy(policy policiesv1beta1.ImageValidatingPolicyLike, rewrite bool) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
	if policy == nil {
		return nil, nil
	}
	spec := policy.GetSpec()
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
	if rewrite {
		// an explicit "deployments.v1.apps" names a built-in controller, which pins digests too
		return generate(*spec, actualControllers, false, autogen.ResolveMutatingConfig)
	}
	return generate(*spec, actualControllers, Aliased(*spec), autogen.ResolveConfig)
}

func autogenIvPols(spec policiesv1beta1.ImageValidatingPolicySpec, configs sets.Set[string]) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
	return generate(spec, configs, Aliased(spec), autogen.ResolveConfig)
}

// generate builds the rule of each controller. The rewrite cannot follow an aliased object to the
// pod template, so an aliased spec is evaluated in extraction mode against the workload's pod
// template instead.
func generate(spec policiesv1beta1.ImageValidatingPolicySpec, configs sets.Set[string], aliased bool, resolve func(string) *autogen.Config) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
	mapping := map[string][]policiesv1beta1.Target{}
	for config := range configs {
		if config := resolve(config); config != nil {
			ref := config.ReplacementsRef
			if aliased {
				ref = ExtractionReplacementsRef
			}
			mapping[ref] = append(mapping[ref], config.Target)
		}
	}
	rules := map[string]policiesv1beta1.ImageValidatingPolicyAutogen{}
	for _, config := range slices.Sorted(maps.Keys(mapping)) {
		targets := mapping[config]
		spec := spec.DeepCopy()
		operations := spec.MatchConstraints.ResourceRules[0].Operations
		spec.MatchConstraints = autogen.CreateMatchConstraints(targets, operations, spec.MatchConstraints.NamespaceSelector)
		replacements := autogen.ReplacementsMap[config]
		if len(replacements) > 0 {
			applyCEL := func(expr string) string {
				if expr == "" {
					return ""
				}
				return string(autogen.ApplyCEL([]byte(expr), replacements...))
			}
			for i := range spec.MatchConditions {
				spec.MatchConditions[i].Expression = applyCEL(spec.MatchConditions[i].Expression)
			}
			for i := range spec.Variables {
				spec.Variables[i].Expression = applyCEL(spec.Variables[i].Expression)
			}
			for i := range spec.Validations {
				spec.Validations[i].Expression = applyCEL(spec.Validations[i].Expression)
				spec.Validations[i].MessageExpression = applyCEL(spec.Validations[i].MessageExpression)
			}
			for i := range spec.AuditAnnotations {
				spec.AuditAnnotations[i].ValueExpression = applyCEL(spec.AuditAnnotations[i].ValueExpression)
			}
			for i := range spec.MatchImageReferences {
				spec.MatchImageReferences[i].Expression = applyCEL(spec.MatchImageReferences[i].Expression)
			}
			for i := range spec.ImageExtractors {
				spec.ImageExtractors[i].Expression = applyCEL(spec.ImageExtractors[i].Expression)
			}
			for i := range spec.Attestors {
				if cosign := spec.Attestors[i].Cosign; cosign != nil {
					if cosign.Key != nil {
						cosign.Key.Expression = applyCEL(cosign.Key.Expression)
					}
					if cosign.Keyless != nil {
						for j := range cosign.Keyless.Identities {
							cosign.Keyless.Identities[j].SubjectExpression = applyCEL(cosign.Keyless.Identities[j].SubjectExpression)
						}
					}
					if cosign.Certificate != nil {
						if cosign.Certificate.Certificate != nil {
							cosign.Certificate.Certificate.Expression = applyCEL(cosign.Certificate.Certificate.Expression)
						}
						if cosign.Certificate.CertificateChain != nil {
							cosign.Certificate.CertificateChain.Expression = applyCEL(cosign.Certificate.CertificateChain.Expression)
						}
					}
					if cosign.TrustedRoot != nil {
						cosign.TrustedRoot.Expression = applyCEL(cosign.TrustedRoot.Expression)
					}
				}
				if notary := spec.Attestors[i].Notary; notary != nil {
					if notary.Certs != nil {
						notary.Certs.Expression = applyCEL(notary.Certs.Expression)
					}
					if notary.TSACerts != nil {
						notary.TSACerts.Expression = applyCEL(notary.TSACerts.Expression)
					}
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
		rules[config] = policiesv1beta1.ImageValidatingPolicyAutogen{
			Targets: targets,
			Spec:    spec,
		}
	}
	return rules, nil
}

// Aliased reports whether spec reads object in a way that makes autogen use extraction mode for
// every controller, including the built-in ones it would otherwise rewrite. A JSON payload has no
// admission request to extract from, so JSON mode policies keep the rewrite.
func Aliased(spec policiesv1beta1.ImageValidatingPolicySpec) bool {
	if spec.EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
		return false
	}
	return slices.ContainsFunc(expressions(spec), autogen.ReadsAliasedObject)
}

// expressions returns the CEL expressions of spec that autogen rewrites.
func expressions(spec policiesv1beta1.ImageValidatingPolicySpec) []string {
	var out []string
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
	for _, m := range spec.MatchImageReferences {
		out = append(out, m.Expression)
	}
	for _, e := range spec.ImageExtractors {
		out = append(out, e.Expression)
	}
	for _, a := range spec.Attestors {
		if cosign := a.Cosign; cosign != nil {
			if cosign.Key != nil {
				out = append(out, cosign.Key.Expression)
			}
			if cosign.Keyless != nil {
				for _, id := range cosign.Keyless.Identities {
					out = append(out, id.SubjectExpression)
				}
			}
			if cosign.Certificate != nil {
				if cosign.Certificate.Certificate != nil {
					out = append(out, cosign.Certificate.Certificate.Expression)
				}
				if cosign.Certificate.CertificateChain != nil {
					out = append(out, cosign.Certificate.CertificateChain.Expression)
				}
			}
			if cosign.TrustedRoot != nil {
				out = append(out, cosign.TrustedRoot.Expression)
			}
		}
		if notary := a.Notary; notary != nil {
			if notary.Certs != nil {
				out = append(out, notary.Certs.Expression)
			}
			if notary.TSACerts != nil {
				out = append(out, notary.TSACerts.Expression)
			}
		}
	}
	return out
}
