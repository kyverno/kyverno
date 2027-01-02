package celexception

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	dpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/dpol/compiler"
	gpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	validation "github.com/kyverno/kyverno/pkg/validation/exception"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// An exception is compiled together with the policy it references, so anything the webhook
// admits must compile there too, or the whole policy stops working.
func TestAdmittedExceptionCompilesWithPolicy(t *testing.T) {
	expressions := []string{
		`object.metadata.labels.all(k, v, k != v)`,
		`object.metadata.labels.exists(k, v, k == "env" && v == "dev")`,
		`object.metadata.labels.existsOne(k, v, k == "env")`,
		`object.metadata.labels.transformList(k, v, k).size() > 0`,
		`object.metadata.labels.transformMap(k, v, v).size() > 0`,
		`object.metadata.labels.transformMapEntry(k, v, {v: k}).size() > 0`,
	}

	h := NewHandlers(validation.ValidationOptions{Enabled: true, Namespace: "*"})
	nsMeta := metav1.ObjectMeta{Name: "test", Namespace: "default"}
	for _, expression := range expressions {
		t.Run(expression, func(t *testing.T) {
			polex := policyException(expression)
			response := h.Validate(context.Background(), logr.Discard(), newAdmissionRequest(t, admissionv1.Create, polex, nil), "", time.Now())
			assert.True(t, response.Allowed, "webhook: %v", response.Result)

			exceptions := []*policiesv1beta1.PolicyException{polex}
			_, errs := gpolcompiler.NewCompiler().Compile(&policiesv1beta1.GeneratingPolicy{}, exceptions)
			assert.Empty(t, errs, "GeneratingPolicy")
			_, errs = gpolcompiler.NewCompiler().Compile(&policiesv1beta1.NamespacedGeneratingPolicy{ObjectMeta: nsMeta}, exceptions)
			assert.Empty(t, errs, "NamespacedGeneratingPolicy")

			dpolCompiled, errs := dpolcompiler.NewCompiler().Compile(&policiesv1beta1.DeletingPolicy{}, exceptions)
			assert.Empty(t, errs, "DeletingPolicy")
			_, errs = dpolcompiler.NewCompiler().Compile(&policiesv1beta1.NamespacedDeletingPolicy{ObjectMeta: nsMeta}, exceptions)
			assert.Empty(t, errs, "NamespacedDeletingPolicy")

			if expression == `object.metadata.labels.exists(k, v, k == "env" && v == "dev")` {
				require.NotNil(t, dpolCompiled)

				matching := unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata":   map[string]any{"name": "cm-match", "labels": map[string]any{"env": "dev"}},
				}}
				res, err := dpolCompiled.Evaluate(context.Background(), matching, nil, nil)
				require.NoError(t, err)
				assert.Len(t, res.Exceptions, 1)

				nonMatching := unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata":   map[string]any{"name": "cm-nomatch", "labels": map[string]any{"env": "prod"}},
				}}
				res, err = dpolCompiled.Evaluate(context.Background(), nonMatching, nil, nil)
				require.NoError(t, err)
				assert.Empty(t, res.Exceptions)

				noLabels := unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata":   map[string]any{"name": "cm-nolabels"},
				}}
				_, err = dpolCompiled.Evaluate(context.Background(), noLabels, nil, nil)
				assert.Error(t, err)
			}
		})
	}
}
