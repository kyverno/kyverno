package admissionpolicy

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestBuildValidatingAdmissionPolicyBindingPolicyName checks that the binding points at the policy
// name it is given, so a binding for an autogen variant references the variant's policy.
func TestBuildValidatingAdmissionPolicyBindingPolicyName(t *testing.T) {
	vpol := &policiesv1beta1.ValidatingPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "policies.kyverno.io/v1beta1", Kind: "ValidatingPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: "policy", UID: "policy-uid"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	for _, vapName := range []string{"vpol-policy", "vpol-policy-defaults"} {
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		require.NoError(t, BuildValidatingAdmissionPolicyBinding(binding, engineapi.NewValidatingPolicy(vpol), vapName))
		assert.Equal(t, vapName, binding.Spec.PolicyName)
		assert.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
		require.Len(t, binding.OwnerReferences, 1)
		assert.Equal(t, "policy", binding.OwnerReferences[0].Name)
	}
}
