package admissionpolicy

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// ValidatingPolicyKind is the Kind written into OwnerReferences of generated VAPs/bindings.
	ValidatingPolicyKind = "ValidatingPolicy"
	// VAPEnforcedMessage is the WebhookConfigured condition message when a generated VAP is active without warnings.
	VAPEnforcedMessage = "Admission is enforced by the generated ValidatingAdmissionPolicy."
	// VAPReconcilingReason is recorded on the WebhookConfigured condition while the generator is
	// updating or deleting generated VAP/binding resources (or retrying a failed mutation), so
	// policystatus does not restore ready=true from an unchanged informer entry mid-handoff.
	VAPReconcilingReason = "Reconciling"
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

// SetWebhookConfiguredReconciling sets the WebhookConfigured condition to False with
// Reason=VAPReconcilingReason and clears Ready=false, recording a durable handoff marker
// while admissionpolicy-generator is updating or deleting generated resources.
func SetWebhookConfiguredReconciling(status *policiesv1beta1.ConditionStatus, message string) {
	if status == nil {
		return
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
		Status:             metav1.ConditionFalse,
		Reason:             VAPReconcilingReason,
		Message:            truncateUTF8(message, maxConditionMessageLength),
		LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second)),
	})
	ready := false
	status.Ready = &ready
}

// IsWebhookConfiguredReconciling reports whether the WebhookConfigured condition currently
// carries the durable VAPReconcilingReason marker.
func IsWebhookConfiguredReconciling(status *policiesv1beta1.ConditionStatus) bool {
	if status == nil {
		return false
	}
	cond := meta.FindStatusCondition(status.Conditions, string(policiesv1beta1.PolicyConditionTypeWebhookConfigured))
	return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == VAPReconcilingReason
}

// EvaluateValidatingAdmissionPolicyStatus evaluates whether the generated ValidatingAdmissionPolicy
// and ValidatingAdmissionPolicyBinding for a ValidatingPolicy exist, belong to the current policy
// instance, and have been observed by the Kubernetes API server at their current generation.
//
// It also formats any expression warnings from vap.Status.TypeChecking so callers can surface
// them in the Kyverno ValidatingPolicy status.
func EvaluateValidatingAdmissionPolicyStatus(
	policyUID types.UID,
	policyName string,
	vap *admissionregistrationv1.ValidatingAdmissionPolicy,
	binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding,
) (ready bool, conditionMessage string, typeCheckMessage string) {
	return EvaluateValidatingAdmissionPolicyStatusForGeneration(policyUID, policyName, 0, vap, binding)
}

// EvaluateValidatingAdmissionPolicyStatusForGeneration evaluates generated VAP/binding readiness
// and, when policyGeneration > 0, additionally verifies any recorded policy-generation annotation
// on the VAP and binding is at least policyGeneration.
func EvaluateValidatingAdmissionPolicyStatusForGeneration(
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
	if hasMismatchedOwnerUID(vap.OwnerReferences, policyName, policyUID) {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicy %q belongs to an older policy instance.", vapName), ""
	}
	if policyGeneration > 0 {
		if vapGen, ok := parseGenerationAnnotation(vap.Annotations); ok && vapGen < policyGeneration {
			return false, fmt.Sprintf("Generated ValidatingAdmissionPolicy %q is outdated for policy generation %d (built from generation %d).", vapName, policyGeneration, vapGen), ""
		}
	}
	if binding == nil || binding.DeletionTimestamp != nil {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q is not yet available.", bindingName), ""
	}
	if hasMismatchedOwnerUID(binding.OwnerReferences, policyName, policyUID) {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q belongs to an older policy instance.", bindingName), ""
	}
	if binding.Spec.PolicyName != vapName {
		return false, fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q targets policy %q instead of %q.", bindingName, binding.Spec.PolicyName, vapName), ""
	}
	if policyGeneration > 0 {
		if bindGen, ok := parseGenerationAnnotation(binding.Annotations); ok && bindGen < policyGeneration {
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
	statusMsg := truncateUTF8("ValidatingAdmissionPolicy type-checking warnings: "+warningsSummary, maxConditionMessageLength)
	return true, condMsg, statusMsg
}

// FormatTypeCheckingWarnings returns a human-readable message summarizing
// ValidatingAdmissionPolicy.status.typeChecking warnings, or "" when none exist.
func FormatTypeCheckingWarnings(tc *admissionregistrationv1.TypeChecking) string {
	summary := formatExpressionWarnings(tc)
	if summary == "" {
		return ""
	}
	return truncateUTF8("ValidatingAdmissionPolicy type-checking warnings: "+summary, maxConditionMessageLength)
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

func hasMismatchedOwnerUID(refs []metav1.OwnerReference, policyName string, policyUID types.UID) bool {
	if policyUID == "" {
		return false
	}
	for _, ref := range refs {
		if ref.Kind == ValidatingPolicyKind && ref.Name == policyName && ref.UID != "" && ref.UID != policyUID {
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
