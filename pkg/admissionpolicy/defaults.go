package admissionpolicy

import (
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// DefaultValidatingAdmissionPolicy applies API-server defaults and JSON round-trip
// canonicalization to a desired ValidatingAdmissionPolicy so it compares equal to an
// unchanged object read from the informer cache.
func DefaultValidatingAdmissionPolicy(vap *admissionregistrationv1.ValidatingAdmissionPolicy) {
	if vap == nil {
		return
	}
	if vap.Spec.FailurePolicy == nil {
		vap.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Fail)
	}
	defaultMatchResources(vap.Spec.MatchConstraints)
	if len(vap.Spec.Validations) == 0 {
		vap.Spec.Validations = nil
	}
	if len(vap.Spec.AuditAnnotations) == 0 {
		vap.Spec.AuditAnnotations = nil
	}
	if len(vap.Spec.MatchConditions) == 0 {
		vap.Spec.MatchConditions = nil
	}
	if len(vap.Spec.Variables) == 0 {
		vap.Spec.Variables = nil
	}
}

// DefaultValidatingAdmissionPolicyBinding applies API-server defaults and JSON round-trip
// canonicalization to a desired ValidatingAdmissionPolicyBinding so it compares equal to an
// unchanged object read from the informer cache.
func DefaultValidatingAdmissionPolicyBinding(binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	if binding == nil {
		return
	}
	defaultMatchResources(binding.Spec.MatchResources)
	if binding.Spec.ParamRef != nil && binding.Spec.ParamRef.ParameterNotFoundAction == nil {
		binding.Spec.ParamRef.ParameterNotFoundAction = ptr.To(admissionregistrationv1.DenyAction)
	}
	if len(binding.Spec.ValidationActions) == 0 {
		binding.Spec.ValidationActions = nil
	}
}

func defaultMatchResources(mc *admissionregistrationv1.MatchResources) {
	if mc == nil {
		return
	}
	if mc.MatchPolicy == nil {
		mc.MatchPolicy = ptr.To(admissionregistrationv1.Equivalent)
	}
	mc.NamespaceSelector = defaultLabelSelector(mc.NamespaceSelector)
	mc.ObjectSelector = defaultLabelSelector(mc.ObjectSelector)
	if len(mc.ResourceRules) == 0 {
		mc.ResourceRules = nil
	} else {
		mc.ResourceRules = defaultNamedRules(mc.ResourceRules)
	}
	if len(mc.ExcludeResourceRules) == 0 {
		mc.ExcludeResourceRules = nil
	} else {
		mc.ExcludeResourceRules = defaultNamedRules(mc.ExcludeResourceRules)
	}
}

func defaultNamedRules(rules []admissionregistrationv1.NamedRuleWithOperations) []admissionregistrationv1.NamedRuleWithOperations {
	out := make([]admissionregistrationv1.NamedRuleWithOperations, len(rules))
	for i := range rules {
		r := *rules[i].DeepCopy()
		if len(r.ResourceNames) == 0 {
			r.ResourceNames = nil
		}
		if r.Scope == nil {
			r.Scope = ptr.To(admissionregistrationv1.AllScopes)
		}
		out[i] = r
	}
	return out
}

func defaultLabelSelector(selector *metav1.LabelSelector) *metav1.LabelSelector {
	if selector == nil {
		return &metav1.LabelSelector{}
	}
	if !hasEmptyLabelSelectorFields(selector) {
		return selector
	}
	selector = selector.DeepCopy()
	if len(selector.MatchLabels) == 0 {
		selector.MatchLabels = nil
	}
	if len(selector.MatchExpressions) == 0 {
		selector.MatchExpressions = nil
	}
	for i := range selector.MatchExpressions {
		if len(selector.MatchExpressions[i].Values) == 0 {
			selector.MatchExpressions[i].Values = nil
		}
	}
	return selector
}

func hasEmptyLabelSelectorFields(selector *metav1.LabelSelector) bool {
	if selector.MatchLabels != nil && len(selector.MatchLabels) == 0 ||
		selector.MatchExpressions != nil && len(selector.MatchExpressions) == 0 {
		return true
	}
	for _, requirement := range selector.MatchExpressions {
		if requirement.Values != nil && len(requirement.Values) == 0 {
			return true
		}
	}
	return false
}
