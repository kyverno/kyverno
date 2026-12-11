package evaluator

import (
	"context"
	"testing"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestEvaluateAuditAnnotations_Null(t *testing.T) {
	for _, namespace := range []string{"", "default"} {
		for _, validation := range []string{"true", "false"} {
			t.Run("namespace="+namespace+"/validation="+validation, func(t *testing.T) {
				spec := policiesv1beta1.ImageValidatingPolicySpec{
					ValidationConfigurations: policiesv1alpha1.ValidationConfiguration{VerifyDigest: ptr.To(false), Required: ptr.To(false)},
					Validations:              []admissionregistrationv1.Validation{{Expression: validation, Message: "contract validation"}},
					AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
						{Key: "omitted", ValueExpression: "null"},
						{Key: "retained", ValueExpression: "'present'"},
						{Key: "empty", ValueExpression: "''"},
					},
				}
				var policy policiesv1beta1.ImageValidatingPolicyLike = &policiesv1beta1.ImageValidatingPolicy{Spec: spec}
				if namespace != "" {
					policy = &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: spec}
				}
				compiled, errs := NewCompiler(nil).Compile(policy, nil)
				require.Empty(t, errs)
				request, attr, _ := buildRequestMapHoistRequestAndAttr(t, admissionv1.Create)
				result, err := compiled.Evaluate(context.Background(), mutationImages{}, nil, nil, attr, request, nil, true, nil, nil)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NoError(t, result.Error)
				assert.Equal(t, validation == "true", result.Result)
				assert.Equal(t, map[string]string{"retained": "present"}, result.AuditAnnotations)
			})
		}
	}
}
