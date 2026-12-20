package webhook

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	coordinationv1listers "k8s.io/client-go/listers/coordination/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

func TestBuildWebhookRules_ValidatingPolicy(t *testing.T) {
	tests := []struct {
		name             string
		vpols            []*policiesv1beta1.ValidatingPolicy
		expectedWebhooks []admissionregistrationv1.ValidatingWebhook
	}{
		{
			name: "Single Ignore Policy",
			vpols: []*policiesv1beta1.ValidatingPolicy{
				{
					Spec: policiesv1beta1.ValidatingPolicySpec{
						FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"environment": "staging",
								},
							},
							ObjectSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "test",
								},
							},
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"*"},
											APIVersions: []string{"*"},
											Resources:   []string{"*"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name: config.ValidatingPolicyWebhookName + "-ignore",
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"*"},
								APIVersions: []string{"*"},
								Resources:   []string{"*"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"environment": "staging",
						},
					},
					ObjectSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "test",
						},
					},
					FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
				},
			},
		},
		{
			name: "Single Fail Policy",
			vpols: []*policiesv1beta1.ValidatingPolicy{
				{
					Spec: policiesv1beta1.ValidatingPolicySpec{
						FailurePolicy: ptr.To(admissionregistrationv1.Fail),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"environment": "staging",
								},
							},
							ObjectSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "test",
								},
							},
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"*"},
											APIVersions: []string{"*"},
											Resources:   []string{"*"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name: config.ValidatingPolicyWebhookName + "-fail",
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"*"},
								APIVersions: []string{"*"},
								Resources:   []string{"*"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"environment": "staging",
						},
					},
					ObjectSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "test",
						},
					},
					FailurePolicy: ptr.To(admissionregistrationv1.Fail),
				},
			},
		},
		{
			name: "Fine-Grained Ignore Policy",
			vpols: []*policiesv1beta1.ValidatingPolicy{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-fine-grained-ignore",
					},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						WebhookConfiguration: &policiesv1beta1.WebhookConfiguration{
							TimeoutSeconds: ptr.To(int32(30)),
						},
						FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"environment": "staging",
								},
							},
							ObjectSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "test",
								},
							},
							MatchPolicy: ptr.To(admissionregistrationv1.Exact),
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"*"},
											APIVersions: []string{"*"},
											Resources:   []string{"*"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name:         config.ValidatingPolicyWebhookName + "-ignore-finegrained-test-fine-grained-ignore",
					ClientConfig: newClientConfig("", 0, nil, "/vpol/test-fine-grained-ignore"),
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"*"},
								APIVersions: []string{"*"},
								Resources:   []string{"*"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"environment": "staging",
						},
					},
					ObjectSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "test",
						},
					},
					FailurePolicy:  ptr.To(admissionregistrationv1.Ignore),
					TimeoutSeconds: ptr.To(int32(30)),
					MatchPolicy:    ptr.To(admissionregistrationv1.Exact),
				},
			},
		},
		{
			name: "Fine-Grained Fail Policy",
			vpols: []*policiesv1beta1.ValidatingPolicy{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-fine-grained-fail",
					},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						WebhookConfiguration: &policiesv1beta1.WebhookConfiguration{
							TimeoutSeconds: ptr.To(int32(20)),
						},
						FailurePolicy: ptr.To(admissionregistrationv1.Fail),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"environment": "staging",
								},
							},
							ObjectSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "test",
								},
							},
							MatchPolicy: ptr.To(admissionregistrationv1.Exact),
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{"*"},
											APIVersions: []string{"*"},
											Resources:   []string{"*"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
						MatchConditions: []admissionregistrationv1.MatchCondition{
							{
								Name:       "exclude-leases",
								Expression: "!(request.resource.group == 'coordination.k8s.io' && request.resource.resource == 'leases')",
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name:         config.ValidatingPolicyWebhookName + "-fail-finegrained-test-fine-grained-fail",
					ClientConfig: newClientConfig("", 0, nil, "/vpol/test-fine-grained-fail"),
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"*"},
								APIVersions: []string{"*"},
								Resources:   []string{"*"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"environment": "staging",
						},
					},
					ObjectSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "test",
						},
					},
					FailurePolicy:  ptr.To(admissionregistrationv1.Fail),
					TimeoutSeconds: ptr.To(int32(20)),
					MatchPolicy:    ptr.To(admissionregistrationv1.Exact),
					MatchConditions: []admissionregistrationv1.MatchCondition{
						{
							Name:       "exclude-leases",
							Expression: "!(request.resource.group == 'coordination.k8s.io' && request.resource.resource == 'leases')",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expressionCache := NewExpressionCache()
			var vpols []engineapi.GenericPolicy
			for _, vpol := range tt.vpols {
				vpols = append(vpols, engineapi.NewValidatingPolicy(vpol))
				expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())
			}
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.ValidatingPolicyWebhookName,
				"/vpol",
				0,
				DefaultWebhookTimeout,
				nil,
				vpols,
				expressionCache,
			)
			assert.Equal(t, len(tt.expectedWebhooks), len(webhooks))
			for i, expect := range tt.expectedWebhooks {
				assert.Equal(t, expect.Name, webhooks[i].Name)
				assert.Equal(t, expect.FailurePolicy, webhooks[i].FailurePolicy)
				assert.Equal(t, len(expect.Rules), len(webhooks[i].Rules))

				if expect.MatchConditions != nil {
					assert.Equal(t, expect.MatchConditions, webhooks[i].MatchConditions)
				}
				if expect.MatchPolicy != nil {
					assert.Equal(t, expect.MatchPolicy, webhooks[i].MatchPolicy)
				}
				if expect.TimeoutSeconds != nil {
					assert.Equal(t, expect.TimeoutSeconds, webhooks[i].TimeoutSeconds)
				}
				if expect.ClientConfig.Service != nil {
					assert.Equal(t, *webhooks[i].ClientConfig.Service.Path, *expect.ClientConfig.Service.Path)
				}
				if expect.NamespaceSelector != nil {
					assert.Equal(t, expect.NamespaceSelector, webhooks[i].NamespaceSelector)
				}
				if expect.ObjectSelector != nil {
					assert.Equal(t, expect.ObjectSelector, webhooks[i].ObjectSelector)
				}
			}
		})
	}
}

func TestBuildWebhookRules_NamespacedValidatingPolicy(t *testing.T) {
	tests := []struct {
		name             string
		nvpols           []*policiesv1beta1.NamespacedValidatingPolicy
		expectedWebhooks []admissionregistrationv1.ValidatingWebhook
	}{
		{
			name: "Autogen Single Ignore Policy",
			nvpols: []*policiesv1beta1.NamespacedValidatingPolicy{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-nvpol",
						Namespace: "test-ns",
					},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{""},
											APIVersions: []string{"v1"},
											Resources:   []string{"pods"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name: config.NamespacedValidatingPolicyWebhookName + "-ignore",
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"apps"},
								APIVersions: []string{"v1"},
								Resources:   []string{"daemonsets", "deployments", "replicasets", "statefulsets"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"batch"},
								APIVersions: []string{"v1"},
								Resources:   []string{"jobs"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"batch"},
								APIVersions: []string{"v1"},
								Resources:   []string{"cronjobs"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expressionCache := NewExpressionCache()
			var nvpols []engineapi.GenericPolicy
			for _, nvpol := range tt.nvpols {
				nvpols = append(nvpols, engineapi.NewNamespacedValidatingPolicy(nvpol))
				expressionCache.AddPolicyExpressions(nvpol.GetMatchConditions())
			}
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.NamespacedValidatingPolicyWebhookName,
				"/nvpol",
				0,
				DefaultWebhookTimeout,
				nil,
				nvpols,
				expressionCache,
			)
			assert.Equal(t, len(tt.expectedWebhooks), len(webhooks), tt.name)
			for i, expect := range tt.expectedWebhooks {
				assert.Equal(t, expect.Name, webhooks[i].Name)
				assert.Equal(t, expect.FailurePolicy, webhooks[i].FailurePolicy)
				assert.Equal(t, len(expect.Rules), len(webhooks[i].Rules), fmt.Sprintf("expected: %v,\n got: %v", expect.Rules, webhooks[i].Rules))

				if expect.MatchConditions != nil {
					assert.Equal(t, expect.MatchConditions, webhooks[i].MatchConditions)
				}
				if expect.MatchPolicy != nil {
					assert.Equal(t, expect.MatchPolicy, webhooks[i].MatchPolicy)
				}
				if expect.TimeoutSeconds != nil {
					assert.Equal(t, expect.TimeoutSeconds, webhooks[i].TimeoutSeconds)
				}
				if expect.ClientConfig.Service != nil {
					assert.Equal(t, *webhooks[i].ClientConfig.Service.Path, *expect.ClientConfig.Service.Path)
				}
				if expect.NamespaceSelector != nil {
					assert.Equal(t, expect.NamespaceSelector, webhooks[i].NamespaceSelector)
				}
				if expect.ObjectSelector != nil {
					assert.Equal(t, expect.ObjectSelector, webhooks[i].ObjectSelector)
				}
			}
		})
	}
}

func TestBuildWebhookRules_FineGrained_DeterministicOrdering(t *testing.T) {
	fineGrainedSpec := func(resource string) policiesv1beta1.ValidatingPolicySpec {
		return policiesv1beta1.ValidatingPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{resource},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "always-true", Expression: "true"},
			},
		}
	}
	buildWith := func(webhookName, queryPath string, generic []engineapi.GenericPolicy) []admissionregistrationv1.ValidatingWebhook {
		cache := NewExpressionCache()
		for _, p := range generic {
			cache.AddPolicyExpressions(extractGenericPolicy(p).GetMatchConditions())
		}
		return buildWebhookRules(
			config.NewDefaultConfiguration(false),
			"", webhookName, queryPath,
			0, DefaultWebhookTimeout, nil, generic, cache,
		)
	}
	vpolA := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-aardvark"},
		Spec:       fineGrainedSpec("pods"),
	})
	vpolB := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-mango"},
		Spec:       fineGrainedSpec("services"),
	})
	vpolC := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-zebra"},
		Spec:       fineGrainedSpec("configmaps"),
	})
	nvpolAlphaA := engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-alpha", Name: "policy-a"},
		Spec:       fineGrainedSpec("pods"),
	})
	nvpolAlphaB := engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-alpha", Name: "policy-b"},
		Spec:       fineGrainedSpec("services"),
	})
	nvpolBetaA := engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-beta", Name: "policy-a"},
		Spec:       fineGrainedSpec("configmaps"),
	})
	tests := []struct {
		name        string
		webhookName string
		queryPath   string
		canonical   []engineapi.GenericPolicy
		shuffled    []engineapi.GenericPolicy
	}{
		{
			name:        "cluster-scoped CBA order",
			webhookName: config.ValidatingPolicyWebhookName,
			queryPath:   "/vpol",
			canonical:   []engineapi.GenericPolicy{vpolA, vpolB, vpolC},
			shuffled:    []engineapi.GenericPolicy{vpolC, vpolB, vpolA},
		},
		{
			name:        "cluster-scoped BCA order",
			webhookName: config.ValidatingPolicyWebhookName,
			queryPath:   "/vpol",
			canonical:   []engineapi.GenericPolicy{vpolA, vpolB, vpolC},
			shuffled:    []engineapi.GenericPolicy{vpolB, vpolC, vpolA},
		},
		{
			name:        "namespaced beta-alphaB-alphaA order",
			webhookName: config.NamespacedValidatingPolicyWebhookName,
			queryPath:   "/nvpol",
			canonical:   []engineapi.GenericPolicy{nvpolAlphaA, nvpolAlphaB, nvpolBetaA},
			shuffled:    []engineapi.GenericPolicy{nvpolBetaA, nvpolAlphaB, nvpolAlphaA},
		},
		{
			name:        "namespaced alphaB-beta-alphaA order",
			webhookName: config.NamespacedValidatingPolicyWebhookName,
			queryPath:   "/nvpol",
			canonical:   []engineapi.GenericPolicy{nvpolAlphaA, nvpolAlphaB, nvpolBetaA},
			shuffled:    []engineapi.GenericPolicy{nvpolAlphaB, nvpolBetaA, nvpolAlphaA},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expected := buildWith(tt.webhookName, tt.queryPath, tt.canonical)
			result := buildWith(tt.webhookName, tt.queryPath, tt.shuffled)
			assert.Equal(t, expected, result)
		})
	}
}

func TestBuildWebhookRules_ImageValidatingPolicy(t *testing.T) {
	tests := []struct {
		name             string
		ivpols           []*policiesv1beta1.ImageValidatingPolicy
		expectedWebhooks []admissionregistrationv1.ValidatingWebhook
	}{
		{
			name: "Autogen Single Ignore Policy",
			ivpols: []*policiesv1beta1.ImageValidatingPolicy{
				{
					Spec: policiesv1beta1.ImageValidatingPolicySpec{
						FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{""},
											APIVersions: []string{"v1"},
											Resources:   []string{"pods"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name: config.ImageValidatingPolicyValidateWebhookName + "-ignore",
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"apps"},
								APIVersions: []string{"v1"},
								Resources:   []string{"daemonsets", "deployments", "replicasets", "statefulsets"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"batch"},
								APIVersions: []string{"v1"},
								Resources:   []string{"jobs"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"batch"},
								APIVersions: []string{"v1"},
								Resources:   []string{"cronjobs"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
				},
			},
		},
		{
			name: "Autogen Fine-grained Ignore Policy",
			ivpols: []*policiesv1beta1.ImageValidatingPolicy{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ivpol-sample",
						Annotations: map[string]string{
							kyverno.AnnotationAutogenControllers: "deployments,jobs,cronjobs",
						},
					},
					Spec: policiesv1beta1.ImageValidatingPolicySpec{
						FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
						MatchConstraints: &admissionregistrationv1.MatchResources{
							ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
								{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
										Rule: admissionregistrationv1.Rule{
											APIGroups:   []string{""},
											APIVersions: []string{"v1"},
											Resources:   []string{"pods"},
											Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
										},
									},
								},
							},
						},
						MatchConditions: []admissionregistrationv1.MatchCondition{
							{
								Name:       "check-prod-label",
								Expression: "has(object.metadata.labels) && has(object.metadata.labels.prod) && object.metadata.labels.prod == 'true'",
							},
						},
					},
				},
			},
			expectedWebhooks: []admissionregistrationv1.ValidatingWebhook{
				{
					Name:         config.ImageValidatingPolicyValidateWebhookName + "-ignore-finegrained-ivpol-sample",
					ClientConfig: newClientConfig("", 0, nil, "/ivpol/validate/ivpol-sample"),
					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"apps"},
								APIVersions: []string{"v1"},
								Resources:   []string{"deployments"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"batch"},
								APIVersions: []string{"v1"},
								Resources:   []string{"jobs"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
						{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"batch"},
								APIVersions: []string{"v1"},
								Resources:   []string{"cronjobs"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
					FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
					MatchConditions: []admissionregistrationv1.MatchCondition{
						{
							Name:       "autogen-check-prod-label",
							Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (has(object.metadata.labels) && has(object.metadata.labels.prod) && object.metadata.labels.prod == 'true')",
						},
						{
							Name:       "autogen-cronjobs-check-prod-label",
							Expression: "!((object.apiVersion == 'batch/v1' && object.kind =='CronJob')) || (has(object.spec.jobTemplate.spec.template.metadata.labels) && has(object.spec.jobTemplate.spec.template.metadata.labels.prod) && object.spec.jobTemplate.spec.template.metadata.labels.prod == 'true')",
						},
						{
							Name:       "autogen-defaults-check-prod-label",
							Expression: "!((object.apiVersion == 'apps/v1' && object.kind =='DaemonSet') || (object.apiVersion == 'apps/v1' && object.kind =='Deployment') || (object.apiVersion == 'apps/v1' && object.kind =='ReplicaSet') || (object.apiVersion == 'apps/v1' && object.kind =='StatefulSet') || (object.apiVersion == 'batch/v1' && object.kind =='Job')) || (has(object.spec.template.metadata.labels) && has(object.spec.template.metadata.labels.prod) && object.spec.template.metadata.labels.prod == 'true')",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expressionCache := NewExpressionCache()
			var ivpols []engineapi.GenericPolicy
			for _, ivpol := range tt.ivpols {
				ivpols = append(ivpols, engineapi.NewImageValidatingPolicy(ivpol))
				expressionCache.AddPolicyExpressions(ivpol.GetMatchConditions())
			}
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.ImageValidatingPolicyValidateWebhookName,
				"/ivpol/validate",
				0,
				DefaultWebhookTimeout,
				nil,
				ivpols,
				expressionCache,
			)
			assert.Equal(t, len(tt.expectedWebhooks), len(webhooks), tt.name)
			for i, expect := range tt.expectedWebhooks {
				assert.Equal(t, expect.Name, webhooks[i].Name)
				assert.Equal(t, expect.FailurePolicy, webhooks[i].FailurePolicy)
				assert.Equal(t, len(expect.Rules), len(webhooks[i].Rules), fmt.Sprintf("expected: %v,\n got: %v", expect.Rules, webhooks[i].Rules))

				if expect.MatchConditions != nil {
					assert.Equal(t, expect.MatchConditions, webhooks[i].MatchConditions)
				}
				if expect.MatchPolicy != nil {
					assert.Equal(t, expect.MatchPolicy, webhooks[i].MatchPolicy)
				}
				if expect.TimeoutSeconds != nil {
					assert.Equal(t, expect.TimeoutSeconds, webhooks[i].TimeoutSeconds)
				}
				if expect.ClientConfig.Service != nil {
					assert.Equal(t, *webhooks[i].ClientConfig.Service.Path, *expect.ClientConfig.Service.Path)
				}
			}
		})
	}
}

// TestBuildWebhookRules_ImageValidatingPolicy_EphemeralContainers guards the webhook-routing
// half of https://github.com/kyverno/kyverno/issues/16275 ("unsigned ephemeral containers can
// execute despite ImageValidatingPolicy").
//
// Unlike the legacy JSON policy engine (see computeRules in utils_webhook.go, which always adds
// "pods/ephemeralcontainers" whenever a rule matches "pods"), CEL-based ImageValidatingPolicy
// webhook rules are built verbatim from the policy's own matchConstraints.ResourceRules
// (see buildWebhookRules). There is currently no implicit expansion for the ephemeral containers
// subresource, so a policy that only lists "pods" will never be invoked for
// `pods/ephemeralcontainers` requests, and a policy must explicitly opt in (as recommended by the
// Kyverno docs and as the issue reporter did) to be evaluated at all for debug/ephemeral
// containers.
//
// These tests document both:
//  1. the supported, working path (explicit "pods/ephemeralcontainers" in matchConstraints), and
//  2. the current gap (matching only "pods" does not implicitly cover ephemeral containers),
//
// so that any future change to this default (e.g. auto-adding the subresource for IVPol/NIVPol,
// mirroring the legacy engine) has an explicit regression test to update.
func TestBuildWebhookRules_ImageValidatingPolicy_EphemeralContainers(t *testing.T) {
	newIVPol := func(resources []string) *policiesv1beta1.ImageValidatingPolicy {
		return &policiesv1beta1.ImageValidatingPolicy{
			Spec: policiesv1beta1.ImageValidatingPolicySpec{
				FailurePolicy: ptr.To(admissionregistrationv1.Fail),
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{
									admissionregistrationv1.Create,
									admissionregistrationv1.Update,
								},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   resources,
									Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
								},
							},
						},
					},
				},
			},
		}
	}

	buildRules := func(t *testing.T, ivpol *policiesv1beta1.ImageValidatingPolicy) []admissionregistrationv1.RuleWithOperations {
		t.Helper()
		expressionCache := NewExpressionCache()
		ivpols := []engineapi.GenericPolicy{engineapi.NewImageValidatingPolicy(ivpol)}
		expressionCache.AddPolicyExpressions(ivpol.GetMatchConditions())
		webhooks := buildWebhookRules(
			config.NewDefaultConfiguration(false),
			"",
			config.ImageValidatingPolicyValidateWebhookName,
			"/ivpol/validate",
			0,
			DefaultWebhookTimeout,
			nil,
			ivpols,
			expressionCache,
		)
		if len(webhooks) != 1 {
			t.Fatalf("expected exactly one webhook, got %d", len(webhooks))
		}
		return webhooks[0].Rules
	}

	resourcesOf := func(rules []admissionregistrationv1.RuleWithOperations) []string {
		var out []string
		for _, r := range rules {
			out = append(out, r.Resources...)
		}
		return out
	}

	t.Run("explicit opt-in covers ephemeral containers", func(t *testing.T) {
		ivpol := newIVPol([]string{"pods", "pods/ephemeralcontainers"})
		rules := buildRules(t, ivpol)
		assert.Contains(t, resourcesOf(rules), "pods/ephemeralcontainers")

		assert.Len(t, rules, 4, "expected autogen to remain enabled with pods/ephemeralcontainers")
	})

	t.Run("matching pods alone does not implicitly cover ephemeral containers", func(t *testing.T) {
		ivpol := newIVPol([]string{"pods"})
		rules := buildRules(t, ivpol)
		assert.NotContains(t, resourcesOf(rules), "pods/ephemeralcontainers")
		assert.Len(t, rules, 4)
	})
}

func TestMergeLabelSelectors(t *testing.T) {
	tests := []struct {
		name     string
		a        *metav1.LabelSelector
		b        *metav1.LabelSelector
		expected *metav1.LabelSelector
	}{
		{
			name:     "both nil",
			a:        nil,
			b:        nil,
			expected: nil,
		},
		{
			name: "a nil returns b",
			a:    nil,
			b: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
			expected: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
		},
		{
			name: "b nil returns a",
			a: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
			b: nil,
			expected: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
		},
		{
			// Core regression: both non-nil but no matchLabels -- API server strips
			// empty matchLabels:{} on storage, so merged result must have nil
			// MatchLabels and nil MatchExpressions to satisfy DeepEqual on re-read.
			name:     "both non-nil with no labels or expressions produce nil fields",
			a:        &metav1.LabelSelector{},
			b:        &metav1.LabelSelector{},
			expected: &metav1.LabelSelector{},
		},
		{
			name: "labels from both inputs are merged",
			a: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
			b: &metav1.LabelSelector{
				MatchLabels: map[string]string{"team": "infra"},
			},
			expected: &metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod", "team": "infra"},
			},
		},
		{
			name: "expressions from both inputs are merged",
			a: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod"}},
				},
			},
			b: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "team", Operator: metav1.LabelSelectorOpExists},
				},
			},
			expected: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod"}},
					{Key: "team", Operator: metav1.LabelSelectorOpExists},
				},
			},
		},
		{
			// Regression: global config has only MatchExpressions (GKE Autopilot injects
			// these); policy has no namespaceSelector. Result must not carry matchLabels:{}.
			name: "expression-only selector produces nil MatchLabels",
			a:    &metav1.LabelSelector{},
			b: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"kube-system"}},
				},
			},
			expected: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"kube-system"}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeLabelSelectors(tt.a, tt.b)
			assert.Equal(t, tt.expected, got)
			// Verify nil fields explicitly -- the core invariant this fix protects.
			if got != nil {
				if len(got.MatchLabels) == 0 {
					assert.Nil(t, got.MatchLabels, "MatchLabels must be nil when empty, not an empty map")
				}
				if len(got.MatchExpressions) == 0 {
					assert.Nil(t, got.MatchExpressions, "MatchExpressions must be nil when empty, not an empty slice")
				}
			}
		})
	}
}
func TestBuildWebhookRules_GeneratingPolicyWebhookNamesDoNotCollide(t *testing.T) {
	makeRule := func() []admissionregistrationv1.NamedRuleWithOperations {
		return []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
				},
			},
		}}
	}

	gpol := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "gpol-sample"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: makeRule(),
			},
		},
	}
	ngpol := &policiesv1beta1.NamespacedGeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ngpol-sample", Namespace: "default"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: makeRule(),
			},
		},
	}

	expressionCache := NewExpressionCache()
	gpolWebhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.GeneratingPolicyWebhookName,
		"/gpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
		expressionCache,
	)
	ngpolWebhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.NamespacedGeneratingPolicyWebhookName,
		"/ngpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewNamespacedGeneratingPolicy(ngpol)},
		expressionCache,
	)

	assert.Len(t, gpolWebhooks, 1)
	assert.Len(t, ngpolWebhooks, 1)
	assert.True(t, strings.HasPrefix(gpolWebhooks[0].Name, config.GeneratingPolicyWebhookName+"-"))
	assert.True(t, strings.HasPrefix(ngpolWebhooks[0].Name, config.NamespacedGeneratingPolicyWebhookName+"-"))
	assert.NotEqual(t, gpolWebhooks[0].Name, ngpolWebhooks[0].Name)
}

func TestBuildWebhookRules_GeneratingPolicyMatchConditionsOnlyFilterCreate(t *testing.T) {
	makeGpol := func(name string, syncEnabled bool, expr string, ops []admissionregistrationv1.OperationType) *policiesv1beta1.GeneratingPolicy {
		if expr == "" {
			expr = `object.metadata.?labels["opt-in"].orValue("") == "true"`
		}
		if len(ops) == 0 {
			ops = []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}
		}
		spec := policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: ops,
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"namespaces"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "opt-in",
				Expression: expr,
			}},
		}
		if syncEnabled {
			spec.EvaluationConfiguration = &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
					Enabled: ptr.To(true),
				},
			}
		}
		return &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       spec,
		}
	}

	tests := []struct {
		name               string
		syncEnabled        bool
		expression         string
		ops                []admissionregistrationv1.OperationType
		expectedExpression string
	}{
		{
			// with synchronization enabled, UPDATE and DELETE requests must always
			// reach Kyverno so a trigger that stops matching can have its
			// downstream resources deleted (kyverno/kyverno#16832).
			name:               "synchronize enabled wraps match conditions",
			syncEnabled:        true,
			expectedExpression: `request.operation != 'CREATE' || (object.metadata.?labels["opt-in"].orValue("") == "true")`,
		},
		{
			name:               "synchronize disabled keeps match conditions",
			syncEnabled:        false,
			expectedExpression: `object.metadata.?labels["opt-in"].orValue("") == "true"`,
		},
		{
			name:               "listed DELETE wraps match conditions",
			syncEnabled:        false,
			ops:                []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
			expectedExpression: `request.operation != 'CREATE' || (object.metadata.?labels["opt-in"].orValue("") == "true")`,
		},
		{
			name:               "wildcard wraps match conditions",
			syncEnabled:        false,
			ops:                []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
			expectedExpression: `request.operation != 'CREATE' || (object.metadata.?labels["opt-in"].orValue("") == "true")`,
		},
		{
			name:               "synchronize enabled with trailing comment inserts newline before closing parenthesis",
			syncEnabled:        true,
			expression:         `object.metadata.?labels["opt-in"].orValue("") == "true" // check opt-in`,
			expectedExpression: "request.operation != 'CREATE' || (object.metadata.?labels[\"opt-in\"].orValue(\"\") == \"true\" // check opt-in\n)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gpol := makeGpol("gpol-optin", tt.syncEnabled, tt.expression, tt.ops)
			expressionCache := NewExpressionCache()
			expressionCache.AddPolicyExpressions(gpol.GetMatchConditions())
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.GeneratingPolicyWebhookName,
				"/gpol",
				0,
				DefaultWebhookTimeout,
				nil,
				[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
				expressionCache,
			)
			assert.Len(t, webhooks, 1)
			assert.Len(t, webhooks[0].MatchConditions, 1)
			assert.Equal(t, "opt-in", webhooks[0].MatchConditions[0].Name)
			assert.Equal(t, tt.expectedExpression, webhooks[0].MatchConditions[0].Expression)

			// Verify wrapped expression compiles cleanly in CEL
			env, err := cel.NewEnv(
				cel.OptionalTypes(),
				cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)),
				cel.Variable("request", cel.MapType(cel.StringType, cel.DynType)),
			)
			assert.NoError(t, err)
			ast, issues := env.Compile(webhooks[0].MatchConditions[0].Expression)
			assert.NoError(t, issues.Err(), fmt.Sprintf("expression failed to compile: %s", webhooks[0].MatchConditions[0].Expression))
			assert.NotNil(t, ast)
		})
	}
}

func TestBuildWebhookRules_GeneratingPolicyKeepsKubernetesMatchConditions(t *testing.T) {
	t.Parallel()
	gpol := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "clone-example"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
					Enabled: ptr.To(true),
				},
			},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					ResourceNames: []string{"source-secret"},
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"secrets"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "source-namespace",
					Expression: `object.metadata.namespace == "src"`,
				},
				{
					Name:       "load-source",
					Expression: `resource.Get("v1", "secrets", "src", "source-secret") != null`,
				},
			},
		},
	}

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.GeneratingPolicyWebhookName,
		"/gpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
		NewExpressionCache(),
	)

	require.Len(t, webhooks, 1)
	assert.Contains(t, webhooks[0].Name, "finegrained")
	require.Len(t, webhooks[0].MatchConditions, 1)
	assert.Equal(t, "source-namespace", webhooks[0].MatchConditions[0].Name)
	assert.Equal(t, `request.operation != 'CREATE' || (object.metadata.namespace == "src")`, webhooks[0].MatchConditions[0].Expression)
	assert.NotContains(t, webhooks[0].MatchConditions[0].Expression, "resource.Get")
	require.Len(t, webhooks[0].Rules, 1)
	assert.ElementsMatch(t, []admissionregistrationv1.OperationType{
		admissionregistrationv1.Create,
		admissionregistrationv1.Update,
		admissionregistrationv1.Delete,
	}, webhooks[0].Rules[0].Operations)
	assert.NotContains(t, webhooks[0].Rules[0].Operations, admissionregistrationv1.Connect)
}

func TestBuildWebhookRules_GeneratingPolicyDropsStructurallyInvalidMatchConditions(t *testing.T) {
	t.Parallel()
	conditions := make([]admissionregistrationv1.MatchCondition, 0, 65)
	for i := 0; i < 65; i++ {
		conditions = append(conditions, admissionregistrationv1.MatchCondition{
			Name:       fmt.Sprintf("cond-%d", i),
			Expression: "true",
		})
	}
	gpol := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "clone-example"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"secrets"},
						},
					},
				}},
			},
			MatchConditions: conditions,
		},
	}

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.GeneratingPolicyWebhookName,
		"/gpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
		NewExpressionCache(),
	)
	require.Len(t, webhooks, 1)
	assert.Empty(t, webhooks[0].MatchConditions, "65 compilable conditions must not be registered")

	gpol.Spec.MatchConditions = conditions[:64]
	webhooks = buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.GeneratingPolicyWebhookName,
		"/gpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
		NewExpressionCache(),
	)
	require.Len(t, webhooks, 1)
	assert.Len(t, webhooks[0].MatchConditions, 64, "64 compilable conditions must still be registered")
}

func TestBuildWebhookRules_ValidatingPolicyDropsMixedMatchConditions(t *testing.T) {
	t.Parallel()
	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "check-example"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"secrets"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "source-namespace",
					Expression: `object.metadata.namespace == "src"`,
				},
				{
					Name:       "load-source",
					Expression: `resource.Get("v1", "secrets", "src", "source-secret") != null`,
				},
			},
		},
	}

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
		NewExpressionCache(),
	)

	require.Len(t, webhooks, 1)
	assert.NotContains(t, webhooks[0].Name, "finegrained")
	assert.Empty(t, webhooks[0].MatchConditions)
}

func TestBuildWebhookRules_GeneratingPolicyRegistersListedOperations(t *testing.T) {
	t.Parallel()
	makeGpol := func(sync bool, ops []admissionregistrationv1.OperationType, conditions []admissionregistrationv1.MatchCondition) *policiesv1beta1.GeneratingPolicy {
		spec := policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: ops,
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"secrets"},
						},
					},
				}},
			},
			MatchConditions: conditions,
		}
		if sync {
			spec.EvaluationConfiguration = &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
					Enabled: ptr.To(true),
				},
			}
		}
		return &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "clone-example"},
			Spec:       spec,
		}
	}

	tests := []struct {
		name       string
		sync       bool
		ops        []admissionregistrationv1.OperationType
		conditions []admissionregistrationv1.MatchCondition
		want       []admissionregistrationv1.OperationType
	}{
		{
			name: "listed create and update without synchronize",
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		},
		{
			name: "synchronize adds delete",
			sync: true,
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},
		},
		{
			name: "synchronize create-only without conditions",
			sync: true,
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},
		},
		{
			name: "synchronize create-only with match condition",
			sync: true,
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			conditions: []admissionregistrationv1.MatchCondition{{
				Name:       "source-namespace",
				Expression: `object.metadata.namespace == "src"`,
			}},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},
		},
		{
			name: "listed connect is kept",
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Connect},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Connect},
		},
		{
			name: "basic webhook without match conditions",
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		},
		{
			name: "star stays star",
			ops:  []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
			want: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gpol := makeGpol(tt.sync, tt.ops, tt.conditions)
			expressionCache := NewExpressionCache()
			expressionCache.AddPolicyExpressions(gpol.GetMatchConditions())
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.GeneratingPolicyWebhookName,
				"/gpol",
				0,
				DefaultWebhookTimeout,
				nil,
				[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
				expressionCache,
			)
			require.Len(t, webhooks, 1)
			require.Len(t, webhooks[0].Rules, 1)
			assert.ElementsMatch(t, tt.want, webhooks[0].Rules[0].Operations)
		})
	}
}

func TestBuildWebhookRules_GeneratingPolicy_Autogen_TrailingComment(t *testing.T) {
	for _, syncEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("syncEnabled=%v", syncEnabled), func(t *testing.T) {
			spec := policiesv1beta1.GeneratingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
							},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "opt-in",
					Expression: `object.metadata.?labels["opt-in"].orValue("") == "true" // check opt-in`,
				}},
			}
			if syncEnabled {
				spec.EvaluationConfiguration = &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
						Enabled: ptr.To(true),
					},
				}
			}
			gpol := &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "gpol-optin"},
				Spec:       spec,
			}
			expressionCache := NewExpressionCache()
			expressionCache.AddPolicyExpressions(gpol.GetMatchConditions())
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.GeneratingPolicyWebhookName,
				"/gpol",
				0,
				30,
				nil,
				[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
				expressionCache,
			)
			assert.Len(t, webhooks, 1)
			assert.NotEmpty(t, webhooks[0].MatchConditions)
			for _, mc := range webhooks[0].MatchConditions {
				if !syncEnabled {
					assert.Contains(t, mc.Expression, "// check opt-in\n)")
				}
				env, err := cel.NewEnv(
					cel.OptionalTypes(),
					cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)),
					cel.Variable("request", cel.MapType(cel.StringType, cel.DynType)),
				)
				assert.NoError(t, err)
				ast, issues := env.Compile(mc.Expression)
				assert.NoError(t, issues.Err(), fmt.Sprintf("autogen expression failed to compile: %s", mc.Expression))
				assert.NotNil(t, ast)
			}
		})
	}
}

func TestBuildWebhookRules_MutatingPolicyWebhookNamesDoNotCollide(t *testing.T) {
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "proxy-registry",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
				},
			},
		},
	}

	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "longhorn-instance-manager-termination-protection",
			Namespace: "longhorn-system",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
								Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
							},
						},
					},
				},
			},
		},
	}

	expressionCache := NewExpressionCache()
	cfg := config.NewDefaultConfiguration(false)

	mpolWebhooks := buildWebhookRules(cfg, "", config.MutatingPolicyWebhookName, "/mpol", 0, DefaultWebhookTimeout, nil,
		[]engineapi.GenericPolicy{engineapi.NewMutatingPolicy(mpol)}, expressionCache)
	nmpolWebhooks := buildWebhookRules(cfg, "", config.NamespacedMutatingPolicyWebhookName, "/nmpol", 0, DefaultWebhookTimeout, nil,
		[]engineapi.GenericPolicy{engineapi.NewNamespacedMutatingPolicy(nmpol)}, expressionCache)

	assert.Len(t, mpolWebhooks, 1)
	assert.Len(t, nmpolWebhooks, 1)
	assert.Equal(t, config.MutatingPolicyWebhookName+"-fail", mpolWebhooks[0].Name)
	assert.Equal(t, config.NamespacedMutatingPolicyWebhookName+"-fail", nmpolWebhooks[0].Name)
	// the point of this test: the cluster scoped and namespaced webhooks must not share a name
	assert.NotEqual(t, mpolWebhooks[0].Name, nmpolWebhooks[0].Name)
	// the namespaced one is still pinned to its own namespace
	assert.Equal(t, []string{"longhorn-system"}, nmpolWebhooks[0].NamespaceSelector.MatchExpressions[0].Values)
}

// TestBuildWebhookRules_MutatingPolicyBuiltInVersionPrecondition covers the
// complete path from ResolveMutatingConfig to CreateMatchConditions. A wildcard
// API version must not become an exact comparison such as "apps/*", which no
// admitted object ever carries; a concrete version must keep its exact
// comparison.
func TestBuildWebhookRules_MutatingPolicyBuiltInVersionPrecondition(t *testing.T) {
	tests := []struct {
		name       string
		controller string
		version    string
		wantExpr   string
		wantKind   string
		wantGroup  string
		wantRes    string
	}{
		{
			name:       "wildcard version matches every version in the group",
			controller: "deployments.*.apps",
			version:    "*",
			wantExpr:   "(object.apiVersion.startsWith('apps/') && object.kind =='Deployment')",
			wantKind:   "Deployment",
			wantGroup:  "apps",
			wantRes:    "deployments",
		},
		{
			name:       "concrete version keeps exact matching",
			controller: "deployments.v1.apps",
			version:    "v1",
			wantExpr:   "(object.apiVersion == 'apps/v1' && object.kind =='Deployment')",
			wantKind:   "Deployment",
			wantGroup:  "apps",
			wantRes:    "deployments",
		},
		{
			name:       "historical version generates exact matching condition and rule",
			controller: "cronjobs.v1beta1.batch",
			version:    "v1beta1",
			wantExpr:   "(object.apiVersion == 'batch/v1beta1' && object.kind =='CronJob')",
			wantKind:   "CronJob",
			wantGroup:  "batch",
			wantRes:    "cronjobs",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "built-in-version"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{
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
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "check",
						Expression: "object.metadata.name != ''",
					}},
					Mutations: []admissionregistrationv1alpha1.Mutation{{
						ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
							Expression: `Object{spec: Object.spec{containers: []}}`,
						},
					}},
					AutogenConfiguration: &policiesv1beta1.MutatingPolicyAutogenConfiguration{
						PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
							Controllers: []string{tt.controller},
						},
					},
				},
			}

			expressionCache := NewExpressionCache()
			expressionCache.AddPolicyExpressions(mpol.Spec.MatchConditions)
			webhooks := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"", config.MutatingPolicyWebhookName, "/mpol",
				0, DefaultWebhookTimeout, nil,
				[]engineapi.GenericPolicy{engineapi.NewMutatingPolicy(mpol)},
				expressionCache,
			)
			require.Len(t, webhooks, 1)

			var targetCondition string
			for _, mc := range webhooks[0].MatchConditions {
				if strings.Contains(mc.Expression, tt.wantKind) {
					targetCondition = mc.Expression
				}
				env, err := cel.NewEnv(
					cel.OptionalTypes(),
					cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)),
					cel.Variable("request", cel.MapType(cel.StringType, cel.DynType)),
				)
				require.NoError(t, err)
				_, issues := env.Compile(mc.Expression)
				assert.NoError(t, issues.Err(), "expression failed to compile: %s", mc.Expression)
			}
			require.NotEmpty(t, targetCondition, "expected an autogenerated match condition for %s", tt.wantKind)
			assert.Contains(t, targetCondition, tt.wantExpr)
			assert.NotContains(t, targetCondition, "apps/*")
			assert.NotContains(t, targetCondition, "batch/*")

			var foundRule bool
			for _, rule := range webhooks[0].Rules {
				if slices.Contains(rule.APIGroups, tt.wantGroup) && slices.Contains(rule.Resources, tt.wantRes) {
					assert.Contains(t, rule.APIVersions, tt.version)
					foundRule = true
				}
			}
			assert.True(t, foundRule, "expected an autogenerated %s/%s resource rule with version %s", tt.wantGroup, tt.wantRes, tt.version)
		})
	}
}

func TestResolveNamespaceSelector(t *testing.T) {
	cfg := config.NewDefaultConfiguration(false)

	// A namespaced policy is pinned to its own namespace, regardless of the namespaceSelector set in
	// its matchConstraints, so it only applies to resources in that namespace.
	nsPol := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "p"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			},
		},
	}
	sel := resolveNamespaceSelector(nsPol, cfg)
	pinned := false
	for _, e := range sel.MatchExpressions {
		if e.Key == "kubernetes.io/metadata.name" && e.Operator == metav1.LabelSelectorOpIn {
			assert.Equal(t, []string{"team-a"}, e.Values)
			pinned = true
		}
	}
	assert.True(t, pinned, "namespaced policy must be pinned to its namespace via kubernetes.io/metadata.name")
	_, leaked := sel.MatchLabels["env"]
	assert.False(t, leaked, "namespaced policy must not honor its matchConstraints namespaceSelector")

	// A cluster-scoped policy keeps its configured namespaceSelector.
	clusterPol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			},
		},
	}
	clusterSel := resolveNamespaceSelector(clusterPol, cfg)
	assert.Equal(t, "prod", clusterSel.MatchLabels["env"], "cluster-scoped policy keeps its namespaceSelector")
}

// Two namespaced policies in different namespaces must each get their own webhook pinned to their
// own namespace. Aggregating them under a single webhook would leave one namespace selector, so
// only the last policy's namespace would be admitted to Kyverno and the other policy would never run.
func TestBuildWebhookRules_NamespacedPoliciesInDifferentNamespaces(t *testing.T) {
	spec := policiesv1beta1.ValidatingPolicySpec{
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
						Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
					},
				},
			}},
		},
	}
	teamA := engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "require-labels"},
		Spec:       spec,
	})
	teamB := engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "require-labels"},
		Spec:       spec,
	})

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"", config.NamespacedValidatingPolicyWebhookName, "/nvpol", 0, DefaultWebhookTimeout, nil,
		[]engineapi.GenericPolicy{teamA, teamB},
		NewExpressionCache(),
	)

	assert.Len(t, webhooks, 2, "each namespaced policy needs its own webhook")
	pinned := map[string]bool{}
	for _, wh := range webhooks {
		for _, e := range wh.NamespaceSelector.MatchExpressions {
			if e.Key == "kubernetes.io/metadata.name" && e.Operator == metav1.LabelSelectorOpIn {
				assert.Len(t, e.Values, 1)
				pinned[e.Values[0]] = true
			}
		}
	}
	assert.True(t, pinned["team-a"], "the team-a policy must be pinned to team-a")
	assert.True(t, pinned["team-b"], "the team-b policy must be pinned to team-b")
}

func TestBuildWebhookRules_PoliciesWithDifferentSelectorsGetSeparateWebhooks(t *testing.T) {
	// A webhook carries a single namespaceSelector/objectSelector pair. Two policies that resolve
	// to different selectors cannot share one: the last one processed would overwrite the selector
	// and the other policy would silently stop being called for its own namespaces.
	newPolicy := func(name, environment string) *policiesv1beta1.ValidatingPolicy {
		return &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				FailurePolicy: ptr.To(admissionregistrationv1.Fail),
				MatchConstraints: &admissionregistrationv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"environment": environment},
					},
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"pods"},
								},
							},
						},
					},
				},
			},
		}
	}

	policies := []engineapi.GenericPolicy{
		engineapi.NewValidatingPolicy(newPolicy("policy-staging", "staging")),
		engineapi.NewValidatingPolicy(newPolicy("policy-production", "production")),
	}

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		policies,
		NewExpressionCache(),
	)

	assert.Len(t, webhooks, 2, "policies with different selectors need their own webhook")
	environments := make([]string, 0, len(webhooks))
	for _, webhook := range webhooks {
		environments = append(environments, webhook.NamespaceSelector.MatchLabels["environment"])
	}
	assert.ElementsMatch(t, []string{"staging", "production"}, environments,
		"each policy's namespaceSelector must survive")
}

func TestBuildWebhookRules_PoliciesSharingSelectorsShareAWebhook(t *testing.T) {
	// Policies are grouped by the selectors they resolve to, so a realistic mix (most policies set
	// no selector at all, the rest reuse a handful of the same selectors) stays on a small number
	// of webhooks instead of one per policy.
	newPolicy := func(name string, namespaceSelector *metav1.LabelSelector) *policiesv1beta1.ValidatingPolicy {
		return &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				FailurePolicy: ptr.To(admissionregistrationv1.Fail),
				MatchConstraints: &admissionregistrationv1.MatchResources{
					NamespaceSelector: namespaceSelector,
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"pods"},
								},
							},
						},
					},
				},
			},
		}
	}
	prod := &metav1.LabelSelector{MatchLabels: map[string]string{"environment": "production"}}
	team := &metav1.LabelSelector{MatchLabels: map[string]string{"team": "payments"}}

	policies := []engineapi.GenericPolicy{
		engineapi.NewValidatingPolicy(newPolicy("no-selector-a", nil)),
		engineapi.NewValidatingPolicy(newPolicy("no-selector-b", nil)),
		engineapi.NewValidatingPolicy(newPolicy("no-selector-c", nil)),
		engineapi.NewValidatingPolicy(newPolicy("prod-a", prod)),
		engineapi.NewValidatingPolicy(newPolicy("prod-b", prod)),
		engineapi.NewValidatingPolicy(newPolicy("team-a", team)),
	}

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		policies,
		NewExpressionCache(),
	)

	// three distinct selectors (none, production, payments) means three webhooks, not six.
	assert.Len(t, webhooks, 3, "policies sharing a selector should share a webhook")
	for _, webhook := range webhooks {
		assert.NotEmpty(t, webhook.Rules, "every webhook should carry the rules of its group")
	}
}

func TestBuildWebhookRules_NamespacedPoliciesInSameNamespaceShareAWebhook(t *testing.T) {
	// Namespaced policies in the same namespace resolve to the same pinned selector, so they belong
	// on one webhook. A webhook per policy would mean one admission round trip per policy, and
	// mutating webhooks are called sequentially, so that is latency on every request.
	newPolicy := func(name, namespace string) *policiesv1beta1.NamespacedValidatingPolicy {
		return &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				FailurePolicy: ptr.To(admissionregistrationv1.Fail),
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
						{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{""},
									APIVersions: []string{"v1"},
									Resources:   []string{"pods"},
								},
							},
						},
					},
				},
			},
		}
	}

	policies := []engineapi.GenericPolicy{
		engineapi.NewNamespacedValidatingPolicy(newPolicy("policy-a", "team-a")),
		engineapi.NewNamespacedValidatingPolicy(newPolicy("policy-b", "team-a")),
		engineapi.NewNamespacedValidatingPolicy(newPolicy("policy-c", "team-b")),
	}

	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.NamespacedValidatingPolicyWebhookName,
		"/nvpol",
		0,
		DefaultWebhookTimeout,
		nil,
		policies,
		NewExpressionCache(),
	)

	// two namespaces means two webhooks, not three
	assert.Len(t, webhooks, 2, "policies in the same namespace should share a webhook")
	for _, webhook := range webhooks {
		namespaces := webhook.NamespaceSelector.MatchExpressions[0].Values
		if assert.Len(t, namespaces, 1) && namespaces[0] == "team-a" {
			// both team-a policies must be reachable through the shared webhook path
			assert.Contains(t, *webhook.ClientConfig.Service.Path, "policy-a")
			assert.Contains(t, *webhook.ClientConfig.Service.Path, "policy-b")
		}
	}
}

// newImageValidatingPolicyTestController returns a controller that can run the
// JSON policy webhook builders: every policy lister they read is set, only the
// image validating listers hold policies, and the health lease is fresh so
// watchdogCheck passes.
func newImageValidatingPolicyTestController(t *testing.T, ivpol *policiesv1beta1.ImageValidatingPolicy, nivpol *policiesv1beta1.NamespacedImageValidatingPolicy) *controller {
	t.Helper()
	newIndexer := func(objs ...any) cache.Indexer {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, obj := range objs {
			assert.NoError(t, indexer.Add(obj))
		}
		return indexer
	}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "kyverno-health",
			Namespace:   config.KyvernoNamespace(),
			Annotations: map[string]string{AnnotationLastRequestTime: time.Now().Format(time.RFC3339)},
		},
	}
	return &controller{
		vpolLister:         policiesv1beta1listers.NewValidatingPolicyLister(newIndexer()),
		nvpolLister:        policiesv1beta1listers.NewNamespacedValidatingPolicyLister(newIndexer()),
		gpolLister:         policiesv1beta1listers.NewGeneratingPolicyLister(newIndexer()),
		ngpolLister:        policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(newIndexer()),
		mpolLister:         policiesv1beta1listers.NewMutatingPolicyLister(newIndexer()),
		nmpolLister:        policiesv1beta1listers.NewNamespacedMutatingPolicyLister(newIndexer()),
		ivpolLister:        policiesv1beta1listers.NewImageValidatingPolicyLister(newIndexer(ivpol)),
		nivpolLister:       policiesv1beta1listers.NewNamespacedImageValidatingPolicyLister(newIndexer(nivpol)),
		leaseLister:        coordinationv1listers.NewLeaseLister(newIndexer(lease)),
		stateRecorder:      NewStateRecorder(nil),
		celExpressionCache: NewExpressionCache(),
	}
}

func TestBuildForJSONPolicies_ImageValidatingPolicyWebhookNamesDoNotCollide(t *testing.T) {
	matchConstraints := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
						Scope:       ptr.To(admissionregistrationv1.ScopeType("*")),
					},
				},
			},
		},
	}

	ivpol := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "check-images",
		},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			MatchConstraints: matchConstraints,
		},
	}

	nivpol := &policiesv1beta1.NamespacedImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "check-images",
			Namespace: "default",
		},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			MatchConstraints: matchConstraints,
		},
	}

	c := newImageValidatingPolicyTestController(t, ivpol, nivpol)
	cfg := config.NewDefaultConfiguration(false)

	validating := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	_, err := c.buildForJSONPoliciesValidation(cfg, nil, validating)
	assert.NoError(t, err)
	var validatingNames []string
	for _, w := range validating.Webhooks {
		validatingNames = append(validatingNames, w.Name)
	}
	assert.ElementsMatch(t, []string{
		config.ImageValidatingPolicyValidateWebhookName + "-fail",
		config.NamespacedImageValidatingPolicyValidateWebhookName + "-fail",
	}, validatingNames)

	mutating := &admissionregistrationv1.MutatingWebhookConfiguration{}
	_, err = c.buildForJSONPoliciesMutation(cfg, nil, mutating)
	assert.NoError(t, err)
	var mutatingNames []string
	for _, w := range mutating.Webhooks {
		mutatingNames = append(mutatingNames, w.Name)
	}
	assert.ElementsMatch(t, []string{
		config.ImageValidatingPolicyMutateWebhookName + "-fail",
		config.NamespacedImageValidatingPolicyMutateWebhookName + "-fail",
	}, mutatingNames)
}

func TestBuildWebhookRules_FineGrained_SharedCollisionTracking(t *testing.T) {
	// Create a ValidatingPolicy with two conditions:
	// 1. "defaults-" + 50 'a's (triggers autogen for Pod with prefix "autogen")
	// 2. 50 'a's (triggers autogen for controllers with prefix "autogen-defaults")
	// Without shared tracking across calls on the webhook, both produce the identical name.
	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-shared-collision",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
							},
						},
					},
				},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "defaults-" + strings.Repeat("a", 50),
					Expression: "true",
				},
				{
					Name:       strings.Repeat("a", 50),
					Expression: "true",
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: "true",
				},
			},
		},
	}

	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())
	webhooks := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
		expressionCache,
	)

	require.Len(t, webhooks, 1)
	assert.NotEmpty(t, webhooks[0].MatchConditions)

	seen := sets.New[string]()
	for _, mc := range webhooks[0].MatchConditions {
		assert.False(t, seen.Has(mc.Name), "duplicate matchCondition name found on webhook: %s", mc.Name)
		seen.Insert(mc.Name)
		assert.LessOrEqual(t, len(mc.Name), 63)
		assert.Empty(t, validation.IsQualifiedName(mc.Name))
	}
}
