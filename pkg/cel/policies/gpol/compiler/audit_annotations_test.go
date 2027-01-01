package compiler

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
)

func TestEvaluateAuditAnnotations_Null(t *testing.T) {
	for _, namespace := range []string{"", "team-a"} {
		t.Run("namespace="+namespace, func(t *testing.T) {
			spec := policiesv1beta1.GeneratingPolicySpec{
				AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
					{Key: "omitted", ValueExpression: "null"},
					{Key: "retained", ValueExpression: "'present'"},
					{Key: "empty", ValueExpression: "''"},
				},
			}
			var policy policiesv1beta1.GeneratingPolicyLike = &policiesv1beta1.GeneratingPolicy{Spec: spec}
			if namespace != "" {
				policy = &policiesv1beta1.NamespacedGeneratingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: spec}
			}
			compiled, errs := NewCompiler().Compile(policy, nil)
			require.Empty(t, errs)
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "example", "namespace": "team-a"},
			}}
			gvk := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
			gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
			request := celengine.Request(libs.NewFakeContextProvider(), gvk, gvr, "", "example", "team-a", admissionv1.Create, authenticationv1.UserInfo{}, object, nil, true, nil)
			attr := admission.NewAttributesRecord(object, nil, gvk, "team-a", "example", gvr, "", admission.Create, nil, true, &user.DefaultInfo{})
			result, err := compiled.Evaluate(context.Background(), attr, &request.Request, nil, libs.NewFakeContextProvider())
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, map[string]string{"retained": "present"}, result.AuditAnnotations)
		})
	}
}
