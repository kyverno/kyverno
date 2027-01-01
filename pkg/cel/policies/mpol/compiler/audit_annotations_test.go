package compiler

import (
	"context"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEvaluateAuditAnnotations_Null(t *testing.T) {
	for _, mode := range []policiesv1beta1.EvaluationMode{policieskyvernoio.EvaluationModeKubernetes, policieskyvernoio.EvaluationModeJSON} {
		for _, namespace := range []string{"", "team-a"} {
			t.Run(string(mode)+"/namespace="+namespace, func(t *testing.T) {
				base := buildMutationTracePolicy(annotationsMutation(`"team": variables.teamLabel`))
				base.Spec.EvaluationConfiguration = &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: mode}
				base.Spec.AuditAnnotations = []admissionregistrationv1.AuditAnnotation{
					{Key: "omitted", ValueExpression: "null"},
					{Key: "retained", ValueExpression: "'present'"},
					{Key: "empty", ValueExpression: "''"},
				}
				var policy policiesv1beta1.MutatingPolicyLike = base
				if namespace != "" {
					policy = &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: base.Spec}
				}
				compiled, errs := NewCompiler().Compile(policy, nil)
				require.Empty(t, errs)
				result := compiled.Evaluate(context.Background(), &mutTraceAttrs{obj: podObject("team-a", nil)}, &corev1.Namespace{}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, libs.NewFakeContextProvider())
				require.NotNil(t, result)
				require.NoError(t, result.Error)
				require.NotNil(t, result.PatchedResource)
				assert.Equal(t, "platform", result.PatchedResource.GetAnnotations()["team"])
				assert.Equal(t, map[string]string{"retained": "present"}, result.AuditAnnotations)
			})
		}
	}
}
