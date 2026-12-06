package admissionpolicy

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// ValidatingPolicyKind is the Kind written into OwnerReferences of generated VAPs/bindings.
	ValidatingPolicyKind = "ValidatingPolicy"
	// VAPEnforcedMessage is the WebhookConfigured condition message when a generated VAP is active without warnings.
	VAPEnforcedMessage = "Admission is enforced by the generated ValidatingAdmissionPolicy."
	// TypeCheckingWarningsPrefix prefixes ValidatingPolicy status.conditionStatus.message when VAP type-checking warnings are present.
	TypeCheckingWarningsPrefix = "ValidatingAdmissionPolicy type-checking warnings: "
	// AnnotationPolicyGeneration records the owning ValidatingPolicy metadata.generation that a
	// generated ValidatingAdmissionPolicy or ValidatingAdmissionPolicyBinding was built from.
	AnnotationPolicyGeneration = "policies.kyverno.io/policy-generation"
	// maxConditionMessageLength matches metav1.Condition.Message's CRD OpenAPI maxLength (32768 bytes).
	maxConditionMessageLength = 32768
)

// GeneratedValidatingAdmissionPolicyName returns the deterministic name of the
// ValidatingAdmissionPolicy generated for a ValidatingPolicy.
func GeneratedValidatingAdmissionPolicyName(policyName string) string {
	return "vpol-" + policyName
}

// GeneratedValidatingAdmissionPolicyBindingName returns the deterministic name of the
// ValidatingAdmissionPolicyBinding generated for a ValidatingPolicy.
func GeneratedValidatingAdmissionPolicyBindingName(policyName string) string {
	return GeneratedValidatingAdmissionPolicyName(policyName) + "-binding"
}

// OwningValidatingPolicyName extracts the owning ValidatingPolicy name from a
// ValidatingAdmissionPolicy or ValidatingAdmissionPolicyBinding's OwnerReferences.
func OwningValidatingPolicyName(obj metav1.Object) (string, bool) {
	if obj == nil {
		return "", false
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == ValidatingPolicyKind && ref.Name != "" &&
			(ref.APIVersion == "" || strings.HasPrefix(ref.APIVersion, "policies.kyverno.io/")) {
			return ref.Name, true
		}
	}
	return "", false
}

// ListMatchingCELExceptions returns the live CEL PolicyExceptions matching a policy,
// delegating to the same runtime PolicyExceptionLister used by the CEL engines.
func ListMatchingCELExceptions(
	celpolexLister policiesv1beta1listers.PolicyExceptionLister,
	exceptionNamespace string,
	polexEnabled bool,
	policyName, kind, namespace string,
) ([]policiesv1beta1.PolicyException, error) {
	if !polexEnabled || celpolexLister == nil {
		return nil, nil
	}
	if kind == "" {
		kind = ValidatingPolicyKind
	}
	lister := celengine.NewPolicyExceptionLister(celpolexLister, exceptionNamespace)
	polexs, err := lister.ListForPolicy(kind, policyName, namespace)
	if err != nil {
		return nil, err
	}
	exceptions := make([]policiesv1beta1.PolicyException, 0, len(polexs))
	for _, polex := range polexs {
		exceptions = append(exceptions, *polex)
	}
	return exceptions, nil
}

// CanGenerateVAP reports whether a ValidatingPolicy is eligible to have a native
// ValidatingAdmissionPolicy generated for it, returning the skip reason when false.
// listExceptions is invoked only after spec-level opt-in and pod-controller autogen
// checks pass, so callers that schedule expiry timers do not arm them on ineligible policies.
func CanGenerateVAP(
	pol *policiesv1beta1.ValidatingPolicy,
	listExceptions func() ([]policiesv1beta1.PolicyException, error),
) (bool, string, []policiesv1beta1.PolicyException, error) {
	if pol == nil || !pol.GetSpec().GenerateValidatingAdmissionPolicyEnabled() {
		return false, "skip generating ValidatingAdmissionPolicy: not enabled.", nil, nil
	}
	if !pol.GetSpec().AdmissionEnabled() {
		return false, "skip generating ValidatingAdmissionPolicy: admission evaluation is disabled.", nil, nil
	}
	// Read autogen from the spec: status.autogen is written later by the
	// policystatus controller and can still be empty on a new policy.
	autogenConfigs, err := vpolautogen.Autogen(pol)
	if err != nil {
		return false, "", nil, fmt.Errorf("failed to compute autogen configs for %s: %w", pol.GetName(), err)
	}
	if len(autogenConfigs) > 0 {
		return false, "skip generating ValidatingAdmissionPolicy: pod controllers autogen is enabled.", nil, nil
	}
	var exceptions []policiesv1beta1.PolicyException
	if listExceptions != nil {
		exceptions, err = listExceptions()
		if err != nil {
			return false, "", nil, fmt.Errorf("failed to get celexceptions by name %s: %v", pol.GetName(), err)
		}
	}
	if ok, msg := CanGenerateNativePolicy(exceptions); !ok {
		return false, "skip generating ValidatingAdmissionPolicy: " + msg, exceptions, nil
	}
	return true, "", exceptions, nil
}

// EvaluateValidatingAdmissionPolicyStatus evaluates whether the generated ValidatingAdmissionPolicy
// and ValidatingAdmissionPolicyBinding for a ValidatingPolicy exist, belong to the current policy
// instance and generation, and have been observed by the Kubernetes API server at their current
// generation.
//
// It also formats any expression warnings from vap.Status.TypeChecking so callers can surface
// them in the Kyverno ValidatingPolicy status.
func EvaluateValidatingAdmissionPolicyStatus(
	policyUID types.UID,
	policyName string,
	policyGeneration int64,
	vap *admissionregistrationv1.ValidatingAdmissionPolicy,
	binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding,
) (ready bool, conditionMessage string, typeCheckMessage string) {
	vapName := GeneratedValidatingAdmissionPolicyName(policyName)
	bindingName := GeneratedValidatingAdmissionPolicyBindingName(policyName)

	if vap == nil || vap.DeletionTimestamp != nil {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicy %q is not yet available.", vapName), ""
	}
	if !hasMatchingOwnerReference(vap.OwnerReferences, policyName, policyUID) {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicy %q does not belong to current policy instance.", vapName), ""
	}
	if policyGeneration > 0 {
		vapGen, ok := parseGenerationAnnotation(vap.Annotations)
		if !ok {
			return false, fmt.Sprintf("Generated ValidatingAdmissionPolicy %q does not yet record policy generation %d.", vapName, policyGeneration), ""
		}
		if vapGen != policyGeneration {
			return false, fmt.Sprintf("Generated ValidatingAdmissionPolicy %q is outdated for policy generation %d (built from generation %d).", vapName, policyGeneration, vapGen), ""
		}
	}
	if binding == nil || binding.DeletionTimestamp != nil {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q is not yet available.", bindingName), ""
	}
	if !hasMatchingOwnerReference(binding.OwnerReferences, policyName, policyUID) {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q does not belong to current policy instance.", bindingName), ""
	}
	if binding.Spec.PolicyName != vapName {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q targets policy %q instead of %q.", bindingName, binding.Spec.PolicyName, vapName), ""
	}
	if policyGeneration > 0 {
		bindGen, ok := parseGenerationAnnotation(binding.Annotations)
		if !ok {
			return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q does not yet record policy generation %d.", bindingName, policyGeneration), ""
		}
		if bindGen != policyGeneration {
			return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q is outdated for policy generation %d (built from generation %d).", bindingName, policyGeneration, bindGen), ""
		}
	}
	if vap.Status.ObservedGeneration <= 0 || vap.Status.ObservedGeneration < vap.Generation {
		return false, fmt.Sprintf(
			"Generated ValidatingAdmissionPolicy %q has not yet been observed by the API server (observedGeneration=%d, generation=%d).",
			vapName,
			vap.Status.ObservedGeneration,
			vap.Generation,
		), ""
	}

	warningsSummary := formatExpressionWarnings(vap.Status.TypeChecking)
	if warningsSummary == "" {
		return true, VAPEnforcedMessage, ""
	}
	condMsg := truncateUTF8(VAPEnforcedMessage+" Type-checking warnings: "+warningsSummary, maxConditionMessageLength)
	statusMsg := truncateUTF8(TypeCheckingWarningsPrefix+warningsSummary, maxConditionMessageLength)
	return true, condMsg, statusMsg
}

// FormatTypeCheckingWarnings returns a human-readable message summarizing
// ValidatingAdmissionPolicy.status.typeChecking warnings, or "" when none exist.
func FormatTypeCheckingWarnings(tc *admissionregistrationv1.TypeChecking) string {
	summary := formatExpressionWarnings(tc)
	if summary == "" {
		return ""
	}
	return truncateUTF8(TypeCheckingWarningsPrefix+summary, maxConditionMessageLength)
}

func formatExpressionWarnings(tc *admissionregistrationv1.TypeChecking) string {
	if tc == nil || len(tc.ExpressionWarnings) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tc.ExpressionWarnings))
	for _, ew := range tc.ExpressionWarnings {
		fieldRef := strings.TrimSpace(ew.FieldRef)
		warning := strings.TrimSpace(ew.Warning)
		switch {
		case fieldRef != "" && warning != "":
			parts = append(parts, fmt.Sprintf("%s: %s", fieldRef, warning))
		case warning != "":
			parts = append(parts, warning)
		case fieldRef != "":
			parts = append(parts, fieldRef)
		}
	}
	return strings.Join(parts, "; ")
}

func hasMatchingOwnerReference(refs []metav1.OwnerReference, policyName string, policyUID types.UID) bool {
	if policyUID == "" {
		return true
	}
	for _, ref := range refs {
		if ref.Kind == ValidatingPolicyKind &&
			ref.Name == policyName &&
			ref.UID == policyUID &&
			(ref.APIVersion == "" || strings.HasPrefix(ref.APIVersion, "policies.kyverno.io/")) {
			return true
		}
	}
	return false
}

func parseGenerationAnnotation(annotations map[string]string) (int64, bool) {
	if len(annotations) == 0 {
		return 0, false
	}
	raw, ok := annotations[AnnotationPolicyGeneration]
	if !ok || raw == "" {
		return 0, false
	}
	gen, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return gen, true
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + ellipsis
}
