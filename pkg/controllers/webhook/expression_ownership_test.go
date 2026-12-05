package webhook

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

func TestKyvernoMatchConditions(t *testing.T) {
	t.Parallel()
	conditions := []admissionregistrationv1.MatchCondition{{Name: "authz", Expression: "object.attributes.request.http.method == 'GET'"}}
	evaluation := func(mode policiesv1beta1.EvaluationMode) *policiesv1beta1.EvaluationConfiguration {
		return &policiesv1beta1.EvaluationConfiguration{Mode: mode}
	}
	tests := []struct {
		name   string
		policy interface{}
		want   []admissionregistrationv1.MatchCondition
	}{
		{
			name:   "validating policy without a mode",
			policy: &policiesv1beta1.ValidatingPolicy{Spec: policiesv1beta1.ValidatingPolicySpec{MatchConditions: conditions}},
			want:   conditions,
		},
		{
			name:   "Envoy validating policy",
			policy: &policiesv1beta1.ValidatingPolicy{Spec: policiesv1beta1.ValidatingPolicySpec{MatchConditions: conditions, EvaluationConfiguration: evaluation("Envoy")}},
		},
		{
			name:   "JSON validating policy",
			policy: &policiesv1beta1.ValidatingPolicy{Spec: policiesv1beta1.ValidatingPolicySpec{MatchConditions: conditions, EvaluationConfiguration: evaluation("JSON")}},
		},
		{
			name:   "JSON mutating policy",
			policy: &policiesv1beta1.MutatingPolicy{Spec: policiesv1beta1.MutatingPolicySpec{MatchConditions: conditions, EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "JSON"}}},
		},
		{
			name:   "HTTP namespaced validating policy",
			policy: &policiesv1beta1.NamespacedValidatingPolicy{Spec: policiesv1beta1.ValidatingPolicySpec{MatchConditions: conditions, EvaluationConfiguration: evaluation("HTTP")}},
		},
		{
			name:   "Envoy image validating policy",
			policy: &policiesv1beta1.ImageValidatingPolicy{Spec: policiesv1beta1.ImageValidatingPolicySpec{MatchConditions: conditions, EvaluationConfiguration: evaluation("Envoy")}},
		},
		{
			name:   "Envoy mutating policy",
			policy: &policiesv1beta1.MutatingPolicy{Spec: policiesv1beta1.MutatingPolicySpec{MatchConditions: conditions, EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "Envoy"}}},
		},
		{
			name:   "generating policy",
			policy: &policiesv1beta1.GeneratingPolicy{Spec: policiesv1beta1.GeneratingPolicySpec{MatchConditions: conditions}},
			want:   conditions,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, kyvernoMatchConditions(tt.policy))
		})
	}
}

func TestForeignPolicyExpressionsAreNotPreexisting(t *testing.T) {
	t.Parallel()
	c := &controller{celExpressionCache: NewExpressionCache()}
	policy := &policiesv1beta1.ValidatingPolicy{Spec: policiesv1beta1.ValidatingPolicySpec{
		MatchConditions:         []admissionregistrationv1.MatchCondition{{Name: "authz", Expression: "true"}},
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: "Envoy"},
	}}
	c.celExpressionCache.AddPolicyExpressions(kyvernoMatchConditions(policy))
	assert.Empty(t, c.celExpressionCache.preexistingExpressions)
	assert.Empty(t, c.celExpressionCache.cache)
}
