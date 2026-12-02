package webhook

import (
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

// TestBuildWebhookRules_FineGrainedNamespacedNamesDoNotCollide: namespace "a" with policy "b-c" and
// namespace "a-b" with policy "c" must not share a webhook name, because the API server rejects a
// webhook configuration with duplicate names and every policy kind shares that configuration.
func TestBuildWebhookRules_FineGrainedNamespacedNamesDoNotCollide(t *testing.T) {
	nvpol := func(namespace, name string) engineapi.GenericPolicy {
		return engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					// forces a per-policy (fine-grained) webhook
					MatchPolicy: ptr.To(admissionregistrationv1.Exact),
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
							},
						},
					}},
				},
			},
		})
	}
	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"", config.NamespacedValidatingPolicyWebhookName, "/nvpol", 0, nil,
		[]engineapi.GenericPolicy{nvpol("a", "b-c"), nvpol("a-b", "c")},
		NewExpressionCache(),
	)
	require.Len(t, webhooks, 2)
	assert.NotEqual(t, webhooks[0].Name, webhooks[1].Name)
	for i, w := range webhooks {
		assert.Empty(t, validation.IsFullyQualifiedName(field.NewPath("webhooks").Index(i).Child("name"), w.Name))
	}
}

// TestGenerateName_Bounds covers the longest valid inputs: a 63 character namespace and a policy
// name sized so the joined name is exactly at, and one past, the 253 character API server limit.
func TestGenerateName_Bounds(t *testing.T) {
	base := config.NamespacedValidatingPolicyWebhookName + "-fail-finegrained"
	namespace := strings.Repeat("n", 63)
	policy := func(name string) engineapi.GenericPolicy {
		return engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		})
	}
	// base + "-" + namespace + "." + name
	atLimit := strings.Repeat("p", maxWebhookNameLength-len(base)-len(namespace)-2)
	for _, name := range []string{atLimit, atLimit + "p", atLimit + "q", strings.Repeat("p", 253)} {
		got := generateName(base, extractGenericPolicy(policy(name)))
		assert.LessOrEqual(t, len(got), maxWebhookNameLength)
		assert.Empty(t, validation.IsFullyQualifiedName(field.NewPath("name"), got), got)
		assert.Equal(t, got, generateName(base, extractGenericPolicy(policy(name))), "must be deterministic")
	}
	assert.Len(t, generateName(base, extractGenericPolicy(policy(atLimit))), maxWebhookNameLength)
	assert.NotEqual(t,
		generateName(base, extractGenericPolicy(policy(atLimit+"p"))),
		generateName(base, extractGenericPolicy(policy(atLimit+"q"))),
		"two over-long names sharing a prefix must stay unique")
}
