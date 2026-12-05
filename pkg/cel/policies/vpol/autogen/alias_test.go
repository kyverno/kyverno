package autogen

import (
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestAutogenAliasedObjectUsesExtractionForEveryExpressionField(t *testing.T) {
	t.Parallel()
	const alias = "cel.bind(p, object, p.spec.hostNetwork)"
	specs := map[string]policiesv1beta1.ValidatingPolicySpec{
		"matchConditions":   {MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "a", Expression: alias}}},
		"variables":         {Variables: []admissionregistrationv1.Variable{{Name: "pod", Expression: "object"}}},
		"validations":       {Validations: []admissionregistrationv1.Validation{{Expression: alias}}},
		"messageExpression": {Validations: []admissionregistrationv1.Validation{{Expression: "true", MessageExpression: alias}}},
		"auditAnnotations":  {AuditAnnotations: []admissionregistrationv1.AuditAnnotation{{Key: "a", ValueExpression: alias}}},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spec.MatchConstraints = &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}}}
			rules, err := generateRuleForControllers(spec, sets.New("deployments", "cronjobs"))
			require.NoError(t, err)
			require.Len(t, rules, 1)
			rule := rules[ExtractionReplacementsRef]
			require.Len(t, rule.Targets, 2)
			// the expressions are evaluated against the extracted pod, so they stay as written
			assert.Equal(t, spec.MatchConditions, rule.Spec.MatchConditions)
			assert.Equal(t, spec.Variables, rule.Spec.Variables)
			assert.Equal(t, spec.Validations, rule.Spec.Validations)
			assert.Equal(t, spec.AuditAnnotations, rule.Spec.AuditAnnotations)
		})
	}
}

// A JSON payload is evaluated by the generated rule as is, so a JSON mode policy keeps the rewrite
// for the reads it can follow.
func TestAutogenAliasedObjectKeepsRewriteInJSONMode(t *testing.T) {
	t.Parallel()
	spec := policiesv1beta1.ValidatingPolicySpec{
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: policieskyvernoio.EvaluationModeJSON},
		MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			},
		}}},
		Validations: []admissionregistrationv1.Validation{{
			Expression:        "!object.spec.hostNetwork",
			MessageExpression: "cel.bind(p, object, string(p.spec.hostNetwork))",
		}},
	}
	rules, err := generateRuleForControllers(spec, sets.New("deployments"))
	require.NoError(t, err)
	require.Contains(t, rules, "defaults")
	assert.Equal(t, "!object.spec.template.spec.hostNetwork", rules["defaults"].Spec.Validations[0].Expression)
}
