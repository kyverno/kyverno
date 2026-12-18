package evaluator

import (
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engine "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/toggle"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

type ImageVerifyEngineResponse struct {
	Resource *unstructured.Unstructured
	Policies []ImageVerifyPolicyResponse
}

type ImageVerifyPolicyResponse struct {
	Policy     policiesv1beta1.ImageValidatingPolicyLike
	Exceptions []*policiesv1beta1.PolicyException
	Actions    sets.Set[admissionregistrationv1.ValidationAction]
	Result     engineapi.RuleResponse
	// Trace explains how the policy reached Result. It is nil unless the policy was compiled
	// with tracing on (NewCompilerWithTrace). A traced policy that did not apply, or that a
	// match condition skipped, is still returned so its trace is not lost, with an empty Result.
	Trace *trace.Decision
}

// TraceOnly reports whether the policy is in the response only for its trace: it did not apply,
// or a match condition skipped it, and without tracing it would not be in the response at all.
func (r ImageVerifyPolicyResponse) TraceOnly() bool {
	return r.Trace != nil && r.Result.Status() == ""
}

func Validate(ivpol policiesv1beta1.ImageValidatingPolicyLike, lister corev1listers.SecretLister) ([]string, error) {
	compiler := NewCompiler(lister)
	_, errList := compiler.Compile(ivpol, nil)

	errs := make(field.ErrorList, 0, len(errList))
	if len(errList) > 0 {
		errs = errList
	}

	spec := ivpol.GetSpec()
	if spec.MatchConstraints == nil || len(spec.MatchConstraints.ResourceRules) == 0 {
		errs = append(errs, field.Required(field.NewPath("spec").Child("matchConstraints"), "a matchConstraints with at least one resource rule is required"))
	}
	errs = append(errs, validateUniqueNames(field.NewPath("spec").Child("attestors"), spec.Attestors, func(a policiesv1beta1.Attestor) string { return a.Name })...)
	errs = append(errs, validateUniqueNames(field.NewPath("spec").Child("attestations"), spec.Attestations, func(a policiesv1beta1.Attestation) string { return a.Name })...)

	if ivpol.GetNamespace() != "" {
		exprs := ivpolExpressions(ivpol)
		if engine.ExpressionsUseGlobalContext(exprs...) {
			errs = append(errs, field.Forbidden(field.NewPath("spec"), "globalContext.* is not allowed in namespaced policies"))
		}
		if !toggle.AllowHTTPInNamespacedPolicies.Enabled() && engine.ExpressionsUseHTTP(exprs...) {
			errs = append(errs, field.Forbidden(field.NewPath("spec"), "http.* is not allowed in namespaced policies; set --allowHTTPInNamespacedPolicies to enable"))
		}
	}

	if len(errs) == 0 {
		return nil, nil
	}

	warnings := make([]string, 0, len(errs.ToAggregate().Errors()))
	for _, e := range errs.ToAggregate().Errors() {
		warnings = append(warnings, e.Error())
	}

	return warnings, errs.ToAggregate()
}

func ivpolExpressions(ivpol policiesv1beta1.ImageValidatingPolicyLike) []string {
	spec := ivpol.GetSpec()
	if spec == nil {
		return nil
	}
	exprs := make([]string, 0, len(spec.Variables)+len(spec.MatchConditions)+len(spec.Validations)*2+len(spec.AuditAnnotations)+len(spec.ImageExtractors)+len(spec.MatchImageReferences))
	for _, v := range spec.Variables {
		exprs = append(exprs, v.Expression)
	}
	for _, mc := range spec.MatchConditions {
		exprs = append(exprs, mc.Expression)
	}
	for _, val := range spec.Validations {
		exprs = append(exprs, val.Expression, val.MessageExpression)
	}
	for _, aa := range spec.AuditAnnotations {
		exprs = append(exprs, aa.ValueExpression)
	}
	for _, ie := range spec.ImageExtractors {
		exprs = append(exprs, ie.Expression)
	}
	for _, mir := range spec.MatchImageReferences {
		if mir.Expression != "" {
			exprs = append(exprs, mir.Expression)
		}
	}
	// attestor CEL inputs are compiled and evaluated at verification time
	// (see pkg/image/verification/variables/attestors.go), so they must be
	// scanned for forbidden libraries too
	for _, att := range spec.Attestors {
		exprs = append(exprs, attestorExpressions(att)...)
	}
	return exprs
}

func attestorExpressions(att policiesv1beta1.Attestor) []string {
	exprs := make([]string, 0, 7)
	if att.Cosign != nil {
		if att.Cosign.Key != nil && att.Cosign.Key.Expression != "" {
			exprs = append(exprs, att.Cosign.Key.Expression)
		}
		if att.Cosign.Keyless != nil {
			for _, id := range att.Cosign.Keyless.Identities {
				if id.SubjectExpression != "" {
					exprs = append(exprs, id.SubjectExpression)
				}
			}
		}
		if att.Cosign.Certificate != nil {
			if att.Cosign.Certificate.Certificate != nil && att.Cosign.Certificate.Certificate.Expression != "" {
				exprs = append(exprs, att.Cosign.Certificate.Certificate.Expression)
			}
			if att.Cosign.Certificate.CertificateChain != nil && att.Cosign.Certificate.CertificateChain.Expression != "" {
				exprs = append(exprs, att.Cosign.Certificate.CertificateChain.Expression)
			}
		}
		if att.Cosign.TrustedRoot != nil && att.Cosign.TrustedRoot.Expression != "" {
			exprs = append(exprs, att.Cosign.TrustedRoot.Expression)
		}
	}
	if att.Notary != nil {
		if att.Notary.Certs != nil && att.Notary.Certs.Expression != "" {
			exprs = append(exprs, att.Notary.Certs.Expression)
		}
		if att.Notary.TSACerts != nil && att.Notary.TSACerts.Expression != "" {
			exprs = append(exprs, att.Notary.TSACerts.Expression)
		}
	}
	return exprs
}

// validateUniqueNames rejects repeated names in a list that CEL exposes as a map keyed by
// name (attestors.<name>, attestations.<name>): with a repeated name the last entry would
// silently shadow the earlier ones. It runs at admission only, so a stored policy that
// already has a repeated name keeps compiling.
func validateUniqueNames[T any](path *field.Path, items []T, name func(T) string) field.ErrorList {
	var errs field.ErrorList
	seen := sets.New[string]()
	for i, item := range items {
		n := name(item)
		if seen.Has(n) {
			errs = append(errs, field.Duplicate(path.Index(i).Child("name"), n))
			continue
		}
		seen.Insert(n)
	}
	return errs
}
