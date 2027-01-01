package webhook

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
			// the policy must stay fine-grained: it keeps its own webhook, only the
			// namespaceObject match conditions are left to the Kyverno engine
			assert.Len(t, webhooks, 1)
			assert.Equal(t, config.ValidatingPolicyWebhookName+"-fail-finegrained-check-ns-label", webhooks[0].Name)
			assert.Equal(t, tt.expectedMatchConditions, webhooks[0].MatchConditions)
		})
	}
}

func conditionsWithExpressions(n int, expression func(int) string) []admissionregistrationv1.MatchCondition {
	conditions := make([]admissionregistrationv1.MatchCondition, n)
	for i := range conditions {
		conditions[i] = admissionregistrationv1.MatchCondition{Name: fmt.Sprintf("condition-%d", i), Expression: expression(i)}
	}
	return conditions
}

func podConditions() func(int) string {
	return func(i int) string { return fmt.Sprintf("object.metadata.name != 'skip-%d'", i) }
}

func TestFoldMatchConditionsBoundary(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, maxMatchConditionsPerWebhook - 1, maxMatchConditionsPerWebhook} {
		conditions := conditionsWithExpressions(n, podConditions())
		folded, err := foldMatchConditions(conditions)
		require.NoError(t, err)
		assert.Equal(t, conditions, folded)
	}
	conditions := conditionsWithExpressions(maxMatchConditionsPerWebhook+1, podConditions())
	folded, err := foldMatchConditions(conditions)
	require.NoError(t, err)
	require.Len(t, folded, maxMatchConditionsPerWebhook)
	assert.Equal(t, "condition-0", folded[0].Name) // one pair, then singletons
	assert.Equal(t, "condition-2", folded[1].Name)

	// A deeper overflow grows the chunk size beyond a pair.
	conditions = conditionsWithExpressions(190, podConditions())
	folded, err = foldMatchConditions(conditions)
	require.NoError(t, err)
	require.Len(t, folded, maxMatchConditionsPerWebhook)
	assert.Equal(t, "condition-3", folded[1].Name)
}

func TestFoldMatchConditionsKeepsBootstrapExclusion(t *testing.T) {
	t.Parallel()
	atLimit := append(conditionsWithExpressions(63, podConditions()), bootstrapExclusionMatchConditions(true)...)
	folded, err := foldMatchConditions(atLimit)
	require.NoError(t, err)
	assert.Equal(t, atLimit, folded)

	original := conditionsWithExpressions(66, podConditions())
	original = append(original, bootstrapExclusionMatchConditions(true)...)
	folded, err = foldMatchConditions(original)
	require.NoError(t, err)
	require.Len(t, folded, maxMatchConditionsPerWebhook)
	last := folded[len(folded)-1]
	assert.Equal(t, bootstrapExclusionMatchConditionName, last.Name)
	assert.Equal(t, bootstrapExclusionExpression, last.Expression)
	// The reserved slot removes exactly three pairs from the 67 conditions.
	assert.Equal(t, "condition-2", folded[1].Name)
	assert.Equal(t, "condition-4", folded[2].Name)
	assert.Equal(t, "condition-6", folded[3].Name)
	var expressions []string
	for _, condition := range folded {
		expressions = append(expressions, condition.Expression)
	}
	assert.Equal(t, 66, strings.Count(strings.Join(expressions, "\n"), "'skip-"))
}

func TestFoldMatchConditionsRejectsInvalidFold(t *testing.T) {
	t.Parallel()
	long := "object.metadata.name != '" + strings.Repeat("a", 51000) + "'"
	original := conditionsWithExpressions(65, podConditions())
	original[0].Expression, original[1].Expression = long, long
	input := slices.Clone(original)
	folded, err := foldMatchConditions(original)
	require.Error(t, err)
	assert.Nil(t, folded)
	assert.Equal(t, input, original, "a failed fold must not modify the input")
	assert.Contains(t, err.Error(), "expression code point size exceeds limit")
}

func TestFoldMatchConditionsSemantics(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType))
	require.NoError(t, err)
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "keep-pod"}}
	deployment := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "other"}}
	podGuard := "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.name != 'keep-pod') // pod"
	deploymentGuard := "!((object.apiVersion == 'apps/v1' && object.kind =='Deployment')) || (object.metadata.name != 'keep-deployment') // deployment"
	for _, tt := range []struct {
		name    string
		first   string
		second  string
		object  map[string]any
		want    bool
		wantErr bool
	}{
		{name: "guards with trailing comments narrow", first: podGuard, second: deploymentGuard, object: pod},
		{name: "guards with trailing comments match", first: podGuard, second: deploymentGuard, object: deployment, want: true},
		{name: "false then error", first: "false", second: "object.missing == 'a'", object: pod},
		{name: "error then false", first: "object.missing == 'a'", second: "false", object: pod},
		{name: "error propagates", first: "object.missing == 'a'", second: "true", object: pod, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			original := conditionsWithExpressions(maxMatchConditionsPerWebhook+1, podConditions())
			original[0].Expression, original[1].Expression = tt.first, tt.second
			folded, err := foldMatchConditions(original)
			require.NoError(t, err)
			require.Len(t, folded, maxMatchConditionsPerWebhook)
			ast, iss := env.Compile(folded[0].Expression)
			require.NoError(t, iss.Err())
			program, err := env.Program(ast)
			require.NoError(t, err)
			value, _, err := program.Eval(map[string]any{"object": tt.object})
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, value.Value())
		})
	}
}
