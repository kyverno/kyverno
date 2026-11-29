package webhook

import (
	"fmt"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

func TestReferencesNamespaceObject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		expression string
		want       bool
		unparsable bool
	}{
		{
			name:       "field access",
			expression: "'some-label' in namespaceObject.metadata.labels",
			want:       true,
		},
		{
			name:       "has macro",
			expression: "has(namespaceObject.metadata.annotations)",
			want:       true,
		},
		{
			name:       "nested in logical expression",
			expression: "request.operation == 'CREATE' && namespaceObject.metadata.name != 'default'",
			want:       true,
		},
		{
			name:       "no reference",
			expression: "!(request.resource.group == 'coordination.k8s.io' && request.resource.resource == 'leases')",
			want:       false,
		},
		{
			name:       "similar identifier is not a match",
			expression: "object.metadata.name != 'namespaceObject'",
			want:       false,
		},
		{
			name:       "optional field selection syntax without reference",
			expression: `object.metadata.?labels["opt-in"].orValue("") == "true"`,
			want:       false,
		},
		{
			name:       "optional field selection syntax with reference",
			expression: `namespaceObject.metadata.?labels["opt-in"].orValue("") == "true"`,
			want:       true,
		},
		{
			name:       "root-qualified reference",
			expression: ".namespaceObject.metadata.name != 'default'",
			want:       true,
		},
		{
			name:       "unparsable expression is conservatively kept on the Kyverno side",
			expression: "namespaceObject.metadata.",
			want:       true,
			unparsable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// an unparsable expression is reported as a reference, so it would hide a missed detection
			env, err := getMatchConditionParseEnv()
			assert.NoError(t, err)
			_, iss := env.Parse(tt.expression)
			assert.Equal(t, tt.unparsable, iss != nil && iss.Err() != nil)
			assert.Equal(t, tt.want, referencesNamespaceObject(tt.expression))
		})
	}
}

func TestWebhookMatchConditions(t *testing.T) {
	t.Parallel()
	conditions := []admissionregistrationv1.MatchCondition{
		{Name: "safe", Expression: "request.operation == 'CREATE'"},
		{Name: "ns-label", Expression: "'some-label' in namespaceObject.metadata.labels"},
		{Name: "also-safe", Expression: "object.metadata.name != 'skip-me'"},
	}
	filtered := webhookMatchConditions(conditions)
	assert.Equal(t, []admissionregistrationv1.MatchCondition{
		{Name: "safe", Expression: "request.operation == 'CREATE'"},
		{Name: "also-safe", Expression: "object.metadata.name != 'skip-me'"},
	}, filtered)

	assert.Nil(t, webhookMatchConditions(nil))
	assert.Nil(t, webhookMatchConditions([]admissionregistrationv1.MatchCondition{
		{Name: "ns-label", Expression: "namespaceObject.metadata.name == 'prod'"},
	}))
}

func TestBuildWebhookRules_NamespaceObjectMatchConditionsNotOffloaded(t *testing.T) {
	matchConstraints := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
		},
	}
	tests := []struct {
		name                    string
		matchConditions         []admissionregistrationv1.MatchCondition
		expectedMatchConditions []admissionregistrationv1.MatchCondition
	}{
		{
			name: "namespaceObject condition is kept out of the webhook configuration",
			matchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "ns-has-label", Expression: "'some-label' in namespaceObject.metadata.labels"},
			},
			expectedMatchConditions: nil,
		},
		{
			name: "only webhook-safe conditions are offloaded",
			matchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "ns-has-label", Expression: "'some-label' in namespaceObject.metadata.labels"},
				{Name: "exclude-leases", Expression: "!(request.resource.group == 'coordination.k8s.io' && request.resource.resource == 'leases')"},
			},
			expectedMatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "exclude-leases", Expression: "!(request.resource.group == 'coordination.k8s.io' && request.resource.resource == 'leases')"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "check-ns-label",
				},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
					MatchConstraints: matchConstraints,
					MatchConditions:  tt.matchConditions,
				},
			}
			expressionCache := NewExpressionCache()
			expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())
			webhooks, err := buildWebhookRules(
				config.NewDefaultConfiguration(false),
				"",
				config.ValidatingPolicyWebhookName,
				"/vpol",
				0,
				DefaultWebhookTimeout,
				nil,
				[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
				expressionCache,
				false,
			)
			require.NoError(t, err)
			// the policy must stay fine-grained: it keeps its own webhook, only the
			// namespaceObject match conditions are left to the Kyverno engine
			assert.Len(t, webhooks, 1)
			assert.Equal(t, config.ValidatingPolicyWebhookName+"-fail-finegrained-check-ns-label", webhooks[0].Name)
			assert.Equal(t, tt.expectedMatchConditions, webhooks[0].MatchConditions)
		})
	}
}

func TestMatchConditionBudget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                      string
		excludeBootstrapResources bool
		failurePolicy             admissionregistrationv1.FailurePolicyType
		want                      int
	}{
		{
			name:          "no exclusion leaves every slot",
			failurePolicy: admissionregistrationv1.Fail,
			want:          64,
		},
		{
			name:                      "fail webhook reserves the bootstrap exclusion slot",
			excludeBootstrapResources: true,
			failurePolicy:             admissionregistrationv1.Fail,
			want:                      63,
		},
		{
			name:                      "ignore webhook gets no bootstrap exclusion",
			excludeBootstrapResources: true,
			failurePolicy:             admissionregistrationv1.Ignore,
			want:                      64,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, matchConditionBudget(tt.excludeBootstrapResources, tt.failurePolicy))
		})
	}
}

// podPolicyWithConditions builds a Pod-matching ValidatingPolicy with one match
// condition per expression, which is auto-generated for Pod controllers too.
func podPolicyWithConditions(name string, expressions []string) *policiesv1beta1.ValidatingPolicy {
	conditions := make([]admissionregistrationv1.MatchCondition, len(expressions))
	for i, expression := range expressions {
		conditions[i] = admissionregistrationv1.MatchCondition{
			Name:       fmt.Sprintf("condition-%d", i),
			Expression: expression,
		}
	}
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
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
			MatchConditions: conditions,
		},
	}
}

// podControllerExpressions returns 22 distinct Pod expressions, the size that
// overflows the 64 match condition slots once they are copied for the Pod,
// Deployment and CronJob targets.
func podControllerExpressions(n int) []string {
	expressions := make([]string, n)
	for i := range expressions {
		expressions[i] = fmt.Sprintf("object.metadata.name != 'skip-%d'", i)
	}
	return expressions
}

func TestBuildWebhookRules_ManyMatchConditionsAreCombined(t *testing.T) {
	t.Parallel()
	expressions := podControllerExpressions(22)
	vpol := podPolicyWithConditions("many-conditions", expressions)
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())

	webhooks, err := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
		expressionCache,
		false,
	)
	require.NoError(t, err)
	require.Len(t, webhooks, 1)
	webhook := webhooks[0]

	// 3 target sets x 22 conditions overflow the 64 slots, so each set is folded
	// into a single conjunction instead of losing any filtering.
	require.Len(t, webhook.MatchConditions, 3)
	assert.Equal(t, []string{
		"autogen-combined",
		"autogen-cronjobs-combined",
		"autogen-defaults-combined",
	}, []string{
		webhook.MatchConditions[0].Name,
		webhook.MatchConditions[1].Name,
		webhook.MatchConditions[2].Name,
	})
	for _, condition := range webhook.MatchConditions {
		assert.Equal(t, 22, strings.Count(condition.Expression, "metadata.name != "), condition.Name)
		assert.LessOrEqual(t, len(condition.Name), 63)
	}
	// The Pod condition keeps every original expression unrewritten.
	for _, expression := range expressions {
		assert.Contains(t, webhook.MatchConditions[0].Expression, "("+expression+")")
	}
	// The combined conditions are valid for the API server environment.
	_, errs := NewExpressionCache().ValidateMatchConditions(webhook.MatchConditions)
	assert.Empty(t, errs)

	// With the bootstrap exclusion enabled, the reserved slot keeps the published
	// webhook inside the API server limit.
	excludeBootstrapResourcesFromValidatingWebhooks(webhooks, true)
	assert.LessOrEqual(t, len(webhooks[0].MatchConditions), maxMatchConditionsPerWebhook)
}

func TestBuildWebhookRules_MatchConditionsUnderBudgetAreUnchanged(t *testing.T) {
	t.Parallel()
	expressions := podControllerExpressions(2)
	vpol := podPolicyWithConditions("few-conditions", expressions)
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())

	webhooks, err := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
		expressionCache,
		false,
	)
	require.NoError(t, err)
	require.Len(t, webhooks, 1)
	assert.Equal(t, []admissionregistrationv1.MatchCondition{
		{
			Name:       "autogen-condition-0",
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.name != 'skip-0')",
		},
		{
			Name:       "autogen-condition-1",
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.name != 'skip-1')",
		},
	}, webhooks[0].MatchConditions[:2])
	assert.Len(t, webhooks[0].MatchConditions, 6)
}

// deploymentPolicyWithConditions builds a policy whose rules are not Pod rules, so
// no auto-generated target groups are added and the generated condition count is
// exactly the policy's own.
func deploymentPolicyWithConditions(name string, expressions []string) *policiesv1beta1.ValidatingPolicy {
	vpol := podPolicyWithConditions(name, expressions)
	vpol.Spec.MatchConstraints.ResourceRules[0].APIGroups = []string{"apps"}
	vpol.Spec.MatchConstraints.ResourceRules[0].Resources = []string{"deployments"}
	return vpol
}

func toMutatingWebhook(webhook admissionregistrationv1.ValidatingWebhook) admissionregistrationv1.MutatingWebhook {
	return admissionregistrationv1.MutatingWebhook{
		Name:            webhook.Name,
		FailurePolicy:   webhook.FailurePolicy,
		Rules:           webhook.Rules,
		MatchConditions: webhook.MatchConditions,
	}
}

func TestBuildWebhookRules_MatchConditionBoundaryWithBootstrapExclusion(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T, vpol *policiesv1beta1.ValidatingPolicy, excludeBootstrapResources bool) []admissionregistrationv1.ValidatingWebhook {
		t.Helper()
		expressionCache := NewExpressionCache()
		expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())
		webhooks, err := buildWebhookRules(
			config.NewDefaultConfiguration(false),
			"",
			config.ValidatingPolicyWebhookName,
			"/vpol",
			0,
			DefaultWebhookTimeout,
			nil,
			[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
			expressionCache,
			excludeBootstrapResources,
		)
		require.NoError(t, err)
		require.Len(t, webhooks, 1)
		return webhooks
	}

	t.Run("63 conditions leave the reserved bootstrap slot", func(t *testing.T) {
		t.Parallel()
		webhooks := build(t, deploymentPolicyWithConditions("sixty-three", podControllerExpressions(63)), true)
		assert.Len(t, webhooks[0].MatchConditions, 63)
		// Nothing is folded below the budget: names and expressions stay as the
		// policy defines them.
		assert.Equal(t, "condition-0", webhooks[0].MatchConditions[0].Name)
		assert.Equal(t, "object.metadata.name != 'skip-0'", webhooks[0].MatchConditions[0].Expression)

		excludeBootstrapResourcesFromValidatingWebhooks(webhooks, true)
		require.Len(t, webhooks[0].MatchConditions, 64)
		assert.Equal(t, bootstrapExclusionMatchConditionName, webhooks[0].MatchConditions[63].Name)
		assert.Equal(t, bootstrapExclusionExpression, webhooks[0].MatchConditions[63].Expression)
	})

	t.Run("64 conditions are folded to make room for the exclusion", func(t *testing.T) {
		t.Parallel()
		webhooks := build(t, deploymentPolicyWithConditions("sixty-four", podControllerExpressions(64)), true)
		require.Len(t, webhooks[0].MatchConditions, 1)
		assert.Equal(t, "combined", webhooks[0].MatchConditions[0].Name)
		assert.Equal(t, 64, strings.Count(webhooks[0].MatchConditions[0].Expression, "metadata.name != "))

		excludeBootstrapResourcesFromValidatingWebhooks(webhooks, true)
		require.Len(t, webhooks[0].MatchConditions, 2)
		assert.Equal(t, bootstrapExclusionMatchConditionName, webhooks[0].MatchConditions[1].Name)
	})

	t.Run("64 conditions are unchanged without the exclusion", func(t *testing.T) {
		t.Parallel()
		webhooks := build(t, deploymentPolicyWithConditions("sixty-four", podControllerExpressions(64)), false)
		assert.Len(t, webhooks[0].MatchConditions, 64)
	})

	t.Run("ignore webhook keeps all 64 slots", func(t *testing.T) {
		t.Parallel()
		vpol := deploymentPolicyWithConditions("ignored", podControllerExpressions(64))
		vpol.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
		webhooks := build(t, vpol, true)
		assert.Len(t, webhooks[0].MatchConditions, 64)
		assert.Equal(t, maxMatchConditionsPerWebhook, matchConditionBudget(true, admissionregistrationv1.Ignore))

		excludeBootstrapResourcesFromValidatingWebhooks(webhooks, true)
		assert.Len(t, webhooks[0].MatchConditions, 64, "ignore webhooks get no bootstrap exclusion")
	})
}

func TestBuildWebhookRules_MutatingMatchConditionBoundaryWithBootstrapExclusion(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T, mpol *policiesv1beta1.MutatingPolicy, excludeBootstrapResources bool) []admissionregistrationv1.MutatingWebhook {
		t.Helper()
		expressionCache := NewExpressionCache()
		expressionCache.AddPolicyExpressions(mpol.GetMatchConditions())
		webhooks, err := buildWebhookRules(
			config.NewDefaultConfiguration(false),
			"",
			config.MutatingPolicyWebhookName,
			"/mpol",
			0,
			DefaultWebhookTimeout,
			nil,
			[]engineapi.GenericPolicy{engineapi.NewMutatingPolicy(mpol)},
			expressionCache,
			excludeBootstrapResources,
		)
		require.NoError(t, err)
		require.Len(t, webhooks, 1)
		return []admissionregistrationv1.MutatingWebhook{toMutatingWebhook(webhooks[0])}
	}
	mutatingPolicy := func(policy *policiesv1beta1.ValidatingPolicy) *policiesv1beta1.MutatingPolicy {
		return &policiesv1beta1.MutatingPolicy{
			ObjectMeta: policy.ObjectMeta,
			Spec: policiesv1beta1.MutatingPolicySpec{
				FailurePolicy:    policy.Spec.FailurePolicy,
				MatchConstraints: policy.Spec.MatchConstraints,
				MatchConditions:  policy.Spec.MatchConditions,
			},
		}
	}

	t.Run("63 conditions leave the reserved bootstrap slot", func(t *testing.T) {
		t.Parallel()
		webhooks := build(t, mutatingPolicy(deploymentPolicyWithConditions("sixty-three", podControllerExpressions(63))), true)
		assert.Len(t, webhooks[0].MatchConditions, 63)

		excludeBootstrapResourcesFromMutatingWebhooks(webhooks, true)
		require.Len(t, webhooks[0].MatchConditions, 64)
		assert.Equal(t, bootstrapExclusionMatchConditionName, webhooks[0].MatchConditions[63].Name)
	})

	t.Run("64 conditions are folded to make room for the exclusion", func(t *testing.T) {
		t.Parallel()
		webhooks := build(t, mutatingPolicy(deploymentPolicyWithConditions("sixty-four", podControllerExpressions(64))), true)
		require.Len(t, webhooks[0].MatchConditions, 1)

		excludeBootstrapResourcesFromMutatingWebhooks(webhooks, true)
		require.Len(t, webhooks[0].MatchConditions, 2)
		assert.Equal(t, bootstrapExclusionMatchConditionName, webhooks[0].MatchConditions[1].Name)
	})
}

func TestBuildWebhookRules_ImageValidatingPolicyManyMatchConditionsAreCombined(t *testing.T) {
	t.Parallel()
	expressions := podControllerExpressions(22)
	ivpol := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "many-conditions"},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: deploymentPolicyWithConditions("template", expressions).Spec.MatchConstraints,
			MatchConditions:  podPolicyWithConditions("template", expressions).Spec.MatchConditions,
		},
	}
	ivpol.Spec.MatchConstraints.ResourceRules[0].APIGroups = []string{""}
	ivpol.Spec.MatchConstraints.ResourceRules[0].Resources = []string{"pods"}
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(ivpol.GetMatchConditions())

	webhooks, err := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ImageValidatingPolicyValidateWebhookName,
		"/ivpol/validate",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewImageValidatingPolicy(ivpol)},
		expressionCache,
		false,
	)
	require.NoError(t, err)
	require.Len(t, webhooks, 1)
	require.Len(t, webhooks[0].MatchConditions, 3)
	for _, condition := range webhooks[0].MatchConditions {
		assert.Equal(t, 22, strings.Count(condition.Expression, "metadata.name != "), condition.Name)
	}
	assert.Equal(t, "autogen-combined", webhooks[0].MatchConditions[0].Name)
}

func TestBuildWebhookRules_MutatingPolicyManyMatchConditionsAreCombined(t *testing.T) {
	t.Parallel()
	expressions := podControllerExpressions(22)
	vpol := podPolicyWithConditions("many-conditions", expressions)
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: vpol.ObjectMeta,
		Spec: policiesv1beta1.MutatingPolicySpec{
			FailurePolicy:    vpol.Spec.FailurePolicy,
			MatchConstraints: vpol.Spec.MatchConstraints,
			MatchConditions:  vpol.Spec.MatchConditions,
		},
	}
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(mpol.GetMatchConditions())

	webhooks, err := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.MutatingPolicyWebhookName,
		"/mpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewMutatingPolicy(mpol)},
		expressionCache,
		false,
	)
	require.NoError(t, err)
	require.Len(t, webhooks, 1)
	require.Len(t, webhooks[0].MatchConditions, 3)
	assert.Equal(t, []string{
		"autogen-combined",
		"autogen-cronjobs-combined",
		"autogen-defaults-combined",
	}, []string{
		webhooks[0].MatchConditions[0].Name,
		webhooks[0].MatchConditions[1].Name,
		webhooks[0].MatchConditions[2].Name,
	})
	for _, condition := range webhooks[0].MatchConditions {
		assert.Equal(t, 22, strings.Count(condition.Expression, "metadata.name != "), condition.Name)
	}
}

// TestBuildWebhookRules_UnfittableMatchConditionsFail covers the reachable failure:
// each condition is valid on its own but the conjunction of a group's 22
// conditions exceeds the CEL code point limit, so every group keeps its separate
// conditions and 3 x 22 no longer fits the webhook limit.
func TestBuildWebhookRules_UnfittableMatchConditionsFail(t *testing.T) {
	t.Parallel()
	expressions := make([]string, 22)
	for i := range expressions {
		expressions[i] = "object.metadata.name != '" + strings.Repeat("a", 5000) + "'"
	}
	vpol := podPolicyWithConditions("many-long-conditions", expressions)
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(vpol.GetMatchConditions())

	webhooks, err := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.ValidatingPolicyWebhookName,
		"/vpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)},
		expressionCache,
		false,
	)
	require.Error(t, err)
	assert.Empty(t, webhooks, "no webhook may be published with part of its filtering dropped")
	assert.Contains(t, err.Error(), "cannot build match conditions for policy many-long-conditions")
	assert.Contains(t, err.Error(), "generated 66 match conditions but the webhook budget is 64")
	assert.Contains(t, err.Error(), "code points")
}

func TestBuildWebhookRules_SynchronizeGeneratingPolicyKeepsCreateRestrictionWhenFolded(t *testing.T) {
	t.Parallel()
	expressions := podControllerExpressions(70)
	gpol := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "sync-generating"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: podPolicyWithConditions("sync-generating", expressions).Spec.MatchConstraints,
			MatchConditions:  podPolicyWithConditions("sync-generating", expressions).Spec.MatchConditions,
			EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
					Enabled: ptr.To(true),
				},
			},
		},
	}
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(gpol.GetMatchConditions())

	webhooks, err := buildWebhookRules(
		config.NewDefaultConfiguration(false),
		"",
		config.GeneratingPolicyWebhookName,
		"/gpol",
		0,
		DefaultWebhookTimeout,
		nil,
		[]engineapi.GenericPolicy{engineapi.NewGeneratingPolicy(gpol)},
		expressionCache,
		false,
	)
	require.NoError(t, err)
	require.Len(t, webhooks, 1)
	require.Len(t, webhooks[0].MatchConditions, 1)
	// Folding must not widen the CREATE-only restriction: every folded condition
	// still has to pass it for every original condition.
	for _, condition := range webhooks[0].MatchConditions {
		assert.Equal(t, 70, strings.Count(condition.Expression, "request.operation != 'CREATE'"), condition.Name)
	}
}

func TestPolicyMatchConditionsReportsPolicyAndReason(t *testing.T) {
	t.Parallel()
	longCondition := func(name string) admissionregistrationv1.MatchCondition {
		return admissionregistrationv1.MatchCondition{
			Name:       name,
			Expression: "object.metadata.name != '" + strings.Repeat("a", 60000) + "'",
		}
	}
	vpol := deploymentPolicyWithConditions("unfittable", nil)
	vpol.Namespace = "team-a"
	conditions, err := policyMatchConditions(
		vpol,
		[]autogen.MatchConditionGroup{{Unguarded: true, Conditions: []admissionregistrationv1.MatchCondition{
			longCondition("first"),
			longCondition("second"),
		}}},
		1,
		sets.New[string](),
	)
	require.Error(t, err)
	assert.Nil(t, conditions, "no conditions must be returned when filtering would be dropped")
	assert.Contains(t, err.Error(), "cannot build match conditions for policy team-a/unfittable")
	assert.Contains(t, err.Error(), "code points")
}
