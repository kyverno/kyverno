package webhook

import (
	"slices"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

func makePodVpolWithAutogenVAP(name string, generated bool, resource string) *policiesv1beta1.ValidatingPolicy {
	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Controllers: []string{"deployments", "cronjobs"},
				},
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{
					Enabled: ptr.To(true),
				},
			},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{resource},
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: "object.spec.containers.all(c, true)",
				},
			},
		},
		Status: policiesv1beta1.ValidatingPolicyStatus{
			Generated: generated,
		},
	}
	return vpol
}

func webhookContainsResource(webhooks []admissionregistrationv1.ValidatingWebhook, resource string) bool {
	for _, wh := range webhooks {
		for _, rule := range wh.Rules {
			if slices.Contains(rule.Resources, resource) {
				return true
			}
		}
	}
	return false
}

func TestWebhookScopeMinimizedWhenAutogenVAPGenerated(t *testing.T) {
	tests := []struct {
		name             string
		policies         []*policiesv1beta1.ValidatingPolicy
		wantWebhookCount int
		wantResources    []string
		wantAbsent       []string
	}{
		{
			name:             "pending VAP generation keeps pods and autogen controller webhook rules",
			policies:         []*policiesv1beta1.ValidatingPolicy{makePodVpolWithAutogenVAP("disallow-priv", false, "pods")},
			wantWebhookCount: 1,
			wantResources:    []string{"pods", "deployments", "cronjobs"},
		},
		{
			name:             "active VAP generation removes pods and autogen controller webhook rules",
			policies:         []*policiesv1beta1.ValidatingPolicy{makePodVpolWithAutogenVAP("disallow-priv", true, "pods")},
			wantWebhookCount: 0,
			wantAbsent:       []string{"pods", "deployments", "cronjobs"},
		},
		{
			name: "selective webhook scope keeps only non-convertible policy kinds",
			policies: []*policiesv1beta1.ValidatingPolicy{
				makePodVpolWithAutogenVAP("converted-pod-policy", true, "pods"),
				makePodVpolWithAutogenVAP("unconverted-cm-policy", false, "configmaps"),
			},
			wantWebhookCount: 1,
			wantResources:    []string{"configmaps"},
			wantAbsent:       []string{"pods", "deployments", "cronjobs"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			for _, p := range tt.policies {
				require.NoError(t, indexer.Add(p))
			}
			ctrl := &controller{
				vpolLister: policiesv1beta1listers.NewValidatingPolicyLister(indexer),
			}
			activePols, err := ctrl.getValidatingPolicies()
			require.NoError(t, err)

			webhooks, err := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				"kyverno-resource-validating-webhook-cfg",
				"/validate",
				443,
				DefaultWebhookTimeout,
				[]byte("ca"),
				activePols,
				NewExpressionCache(),
				false,
			)
			require.NoError(t, err)
			assert.Len(t, webhooks, tt.wantWebhookCount)
			for _, r := range tt.wantResources {
				assert.True(t, webhookContainsResource(webhooks, r), "expected resource %q in webhook rules", r)
			}
			for _, r := range tt.wantAbsent {
				assert.False(t, webhookContainsResource(webhooks, r), "did not expect resource %q in webhook rules", r)
			}
		})
	}
}
