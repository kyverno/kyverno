package vpol

import (
	"testing"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_Validate_NamespacedPolicyRejectsRootQualifiedLibraryCalls(t *testing.T) {
	for expression, want := range map[string]string{
		`.globalContext.Get("e", "") == null`:         "globalContext.* is not allowed in namespaced policies",
		`.http.Get("http://example.invalid") == null`: "http.* is not allowed in namespaced policies",
	} {
		t.Run(expression, func(t *testing.T) {
			_, err := Validate(&v1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "tenant-ns"},
				Spec: v1beta1.ValidatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, Resources: []string{"pods"}},
							},
						}},
					},
					Validations: []admissionregistrationv1.Validation{{Expression: expression}},
				},
			})
			assert.ErrorContains(t, err, want)
		})
	}
}
