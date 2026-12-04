package autogen

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestAutogenFallsBackToExtractionForAliasedObject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		expression string
		aliased    bool
	}{
		{expression: "variables.pod.spec.hostNetwork"},
		{expression: "object.spec.hostNetwork"},
		{expression: "object['spec'].hostNetwork"},
		{expression: "object[?'spec'].hasValue()"},
		{expression: "object.?spec.?hostNetwork.orValue(false)"},
		{expression: "has(object.spec) && .object.kind != ''"},
		{expression: "oldObject == null || object.spec == oldObject.spec"},
		{expression: "null != object"},
		{expression: "request.object.spec.hostNetwork"},
		{expression: "request.oldObject == null"},
		{expression: "'object' != '' // object"},
		{expression: "cel.bind(p, object, p.spec.hostNetwork)", aliased: true},
		{expression: "cel.bind(p, oldObject, p.spec.hostNetwork)", aliased: true},
		{expression: "cel.bind(p, request.object, p.spec.hostNetwork)", aliased: true},
		{expression: "dyn(object).spec.hostNetwork", aliased: true},
		{expression: "[object].all(o, o.spec.hostNetwork)", aliased: true},
		{expression: "(true ? object : object).spec.hostNetwork", aliased: true},
		{expression: "(object).spec.hostNetwork", aliased: true},
		{expression: "object[variables.key].hostNetwork", aliased: true},
		{expression: ".object", aliased: true},
	}
	for _, tt := range tests {
		t.Run(tt.expression, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.aliased, autogen.ReadsAliasedObject(tt.expression))
		})
	}
}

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
