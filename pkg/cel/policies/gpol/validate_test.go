package gpol

import (
	"testing"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestValidateRejectsDuplicateKeysInGenerationTemplate(t *testing.T) {
	policy := &v1beta1.GeneratingPolicy{
		Spec: v1beta1.GeneratingPolicySpec{
			MatchConstraints: &v1.MatchResources{
				ResourceRules: []v1.NamedRuleWithOperations{{RuleWithOperations: v1.RuleWithOperations{Rule: v1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}}}}},
			},
			Generation: []v1beta1.Generation{{Template: &v1beta1.GenerationTemplate{
				Interpolate: v1beta1.InterpolationModeCEL,
				Value:       "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n  name: (( 'second' ))\n",
			}}},
		},
	}
	_, err := Validate(policy)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.generate[0].template.value")
	assert.Contains(t, err.Error(), `mapping key "name" already defined`)
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		pol     *v1beta1.GeneratingPolicy
		wantErr bool
	}{
		{
			name: "valid policy",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "valid-gpol",
				},
				Spec: v1beta1.GeneratingPolicySpec{
					MatchConstraints: &v1.MatchResources{
						ResourceRules: []v1.NamedRuleWithOperations{
							{
								RuleWithOperations: v1.RuleWithOperations{
									Rule: v1.Rule{
										APIGroups: []string{"apps"},
										Resources: []string{"deployments"},
									},
								},
							},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "missing matchConstraints",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "no-constraints",
				},
				Spec: v1beta1.GeneratingPolicySpec{},
			},
			wantErr: true,
		},
		{
			name: "empty resourceRules",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "empty-rules",
				},
				Spec: v1beta1.GeneratingPolicySpec{
					MatchConstraints: &v1.MatchResources{
						ResourceRules: []v1.NamedRuleWithOperations{ /* empty config */ },
					},
				},
			},
			wantErr: true,
		},
		{
			name: "only ExcludeResourceRules present (should fail)",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "exclude-only",
				},
				Spec: v1beta1.GeneratingPolicySpec{
					MatchConstraints: &v1.MatchResources{
						ExcludeResourceRules: []v1.NamedRuleWithOperations{
							{
								RuleWithOperations: v1.RuleWithOperations{
									Rule: v1.Rule{
										APIGroups: []string{"batch"},
										Resources: []string{"jobs"},
									},
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid policy",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "invalid-policy",
				},
				Spec: v1beta1.GeneratingPolicySpec{
					MatchConstraints: &v1.MatchResources{
						ResourceRules: []v1.NamedRuleWithOperations{
							{
								RuleWithOperations: v1.RuleWithOperations{
									Rule: v1.Rule{
										APIGroups: []string{"apps"},
										Resources: []string{"deployments"},
									},
								},
							},
						},
					},
					MatchConditions: []v1.MatchCondition{
						{
							Name:       "invalid-cel",
							Expression: "this is not a CEL expression",
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "valid policy with match conditions",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "valid-gpol-with-cel",
				},
				Spec: v1beta1.GeneratingPolicySpec{
					MatchConstraints: &v1.MatchResources{
						ResourceRules: []v1.NamedRuleWithOperations{
							{
								RuleWithOperations: v1.RuleWithOperations{
									Rule: v1.Rule{
										APIGroups: []string{""},
										Resources: []string{"pods"},
									},
								},
							},
						},
					},
					MatchConditions: []v1.MatchCondition{
						{
							Name:       "isProd",
							Expression: `object.metadata.labels["env"] == "prod"`,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "namespaced policy using globalContext is rejected",
			pol: &v1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ns-globalcontext-gpol",
					Namespace: "tenant-ns",
				},
				Spec: v1beta1.GeneratingPolicySpec{
					MatchConstraints: &v1.MatchResources{
						ResourceRules: []v1.NamedRuleWithOperations{
							{
								RuleWithOperations: v1.RuleWithOperations{
									Rule: v1.Rule{
										APIGroups: []string{""},
										Resources: []string{"pods"},
									},
								},
							},
						},
					},
					Variables: []v1.Variable{{
						Name:       "gctx",
						Expression: `globalContext.get("cluster-entry", "")`,
					}},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings, err := Validate(tt.pol)

			if tt.wantErr {
				assert.Error(t, err, "expected error but got nil for test: %s", tt.name)
				assert.NotEmpty(t, warnings, "expected warnings but got none")
			} else {
				assert.NoError(t, err, "expected no error but got %v", err)
				assert.Empty(t, warnings, "expected no warnings but got %#v", warnings)
			}
		})
	}
}
