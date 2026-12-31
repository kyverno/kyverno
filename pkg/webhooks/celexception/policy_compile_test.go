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
	admissionv1 "k8s.io/api/admission/v1"
)

// An exception is compiled together with the policy it references, so anything the webhook
// admits must compile there too, or the whole policy stops working.
func TestAdmittedExceptionCompilesWithPolicy(t *testing.T) {
	t.Parallel()
	expressions := []string{
		`object.metadata.labels.all(k, v, k != v)`,
		`object.metadata.labels.exists(k, v, k == "env" && v == "dev")`,
		`object.metadata.labels.existsOne(k, v, k == "env")`,
		`object.metadata.labels.transformList(k, v, k).size() > 0`,
		`object.metadata.labels.transformMap(k, v, v).size() > 0`,
		`object.metadata.labels.transformMapEntry(k, v, {v: k}).size() > 0`,
	}

	h := NewHandlers(validation.ValidationOptions{Enabled: true, Namespace: "*"})
	for _, expression := range expressions {
		t.Run(expression, func(t *testing.T) {
			t.Parallel()
			polex := policyException(expression)
			response := h.Validate(context.Background(), logr.Discard(), newAdmissionRequest(t, admissionv1.Create, polex, nil), "", time.Now())
			assert.True(t, response.Allowed, "webhook: %v", response.Result)

			exceptions := []*policiesv1beta1.PolicyException{polex}
			_, errs := gpolcompiler.NewCompiler().Compile(&policiesv1beta1.GeneratingPolicy{}, exceptions)
			assert.Empty(t, errs, "GeneratingPolicy")
			_, errs = dpolcompiler.NewCompiler().Compile(&policiesv1beta1.DeletingPolicy{}, exceptions)
			assert.Empty(t, errs, "DeletingPolicy")
		})
	}
}
