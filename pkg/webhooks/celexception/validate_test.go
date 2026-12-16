package celexception

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	validation "github.com/kyverno/kyverno/pkg/validation/exception"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func newAdmissionRequest(t *testing.T, operation admissionv1.Operation, object, oldObject *policiesv1beta1.PolicyException) handlers.AdmissionRequest {
	t.Helper()
	raw, err := json.Marshal(object)
	require.NoError(t, err)
	request := handlers.AdmissionRequest{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       types.UID("test-uid"),
		Operation: operation,
		Object:    runtime.RawExtension{Raw: raw},
	}}
	if oldObject != nil {
		oldRaw, err := json.Marshal(oldObject)
		require.NoError(t, err)
		request.OldObject = runtime.RawExtension{Raw: oldRaw}
	}
	return request
}

func policyException(expression string) *policiesv1beta1.PolicyException {
	return &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "test-exception", Namespace: "default"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1alpha1.PolicyRef{{
				Name: "test-policy",
				Kind: "ValidatingPolicy",
			}},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "test-condition",
				Expression: expression,
			}},
		},
	}
}

func TestValidateMatchConditions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		expression string
		allowed    bool
	}{
		{
			name:       "object",
			expression: "object.spec.containers.all(container, container.image.endsWith('@sha256:abc'))",
			allowed:    true,
		},
		{
			name:       "old object",
			expression: "oldObject.metadata.name == 'old-pod'",
			allowed:    true,
		},
		{
			name:       "request object",
			expression: "request.object.metadata.name == 'pod'",
			allowed:    true,
		},
		{
			name:       "namespace object",
			expression: "namespaceObject.metadata.name == 'default'",
			allowed:    true,
		},
		{
			name:       "undeclared receiver function",
			expression: "object.spec.containers.all(container, container.image.endsWithTYPO('@sha256:abc'))",
			allowed:    false,
		},
		{
			name:       "undeclared root variable",
			expression: "totally.unbound.variable == 'x'",
			allowed:    false,
		},
		{
			name:       "non boolean result",
			expression: "'not-a-condition'",
			allowed:    false,
		},
		{
			name:       "syntax error",
			expression: "object.metadata.name ==",
			allowed:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler := NewHandlers(validation.ValidationOptions{Enabled: true})
			response := handler.Validate(
				context.Background(),
				logr.Discard(),
				newAdmissionRequest(t, admissionv1.Create, policyException(tt.expression), nil),
				"",
				time.Now(),
			)

			assert.Equal(t, tt.allowed, response.Allowed)
			if !tt.allowed {
				require.NotNil(t, response.Result)
				assert.Contains(t, response.Result.Message, "spec.matchConditions[0].expression")
			}
		})
	}
}

// TestValidateSkipsExceptionsOwnedByOtherControllers proves Kyverno doesn't validate, or block, an
// exception whose evaluation mode belongs to another controller, such as Kyverno Authz.
func TestValidateSkipsExceptionsOwnedByOtherControllers(t *testing.T) {
	t.Parallel()
	handler := NewHandlers(validation.ValidationOptions{Enabled: true})
	for mode, allowed := range map[string]bool{"": false, "Kubernetes": false, "Envoy": true, "HTTP": true} {
		polex := policyException("totally.unbound.variable == 'x'")
		polex.Spec.EvaluationMode = mode
		response := handler.Validate(
			context.Background(),
			logr.Discard(),
			newAdmissionRequest(t, admissionv1.Create, polex, nil),
			"",
			time.Now(),
		)
		assert.Equal(t, allowed, response.Allowed, "mode %q", mode)
	}
}

func TestValidateUpdateRejectsNewInvalidExpression(t *testing.T) {
	t.Parallel()
	handler := NewHandlers(validation.ValidationOptions{Enabled: true})
	oldException := policyException("object.metadata.name == 'allowed-pod'")
	newException := oldException.DeepCopy()
	newException.Spec.MatchConditions[0].Expression = "object.metadata.name.endsWithTYPO('pod')"

	response := handler.Validate(
		context.Background(),
		logr.Discard(),
		newAdmissionRequest(t, admissionv1.Update, newException, oldException),
		"",
		time.Now(),
	)

	assert.False(t, response.Allowed)
	require.NotNil(t, response.Result)
	assert.Contains(t, response.Result.Message, "spec.matchConditions[0].expression")
}

func TestValidateUpdateAllowsValidExpression(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		oldExpression string
		newExpression string
	}{
		{
			name:          "valid expression remains valid",
			oldExpression: "object.metadata.name == 'allowed-pod'",
			newExpression: "object.metadata.name == 'allowed-pod'",
		},
		{
			name:          "invalid expression is corrected",
			oldExpression: "object.metadata.name.endsWithTYPO('pod')",
			newExpression: "object.metadata.name.endsWith('pod')",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler := NewHandlers(validation.ValidationOptions{Enabled: true})
			oldException := policyException(tt.oldExpression)
			newException := oldException.DeepCopy()
			newException.Spec.MatchConditions[0].Expression = tt.newExpression

			response := handler.Validate(
				context.Background(),
				logr.Discard(),
				newAdmissionRequest(t, admissionv1.Update, newException, oldException),
				"",
				time.Now(),
			)

			assert.True(t, response.Allowed)
		})
	}
}

// namespacedPolicyException is policyException's counterpart referencing a namespaced policy
// kind, used to exercise ValidateScopeReach's warning through the webhook.
func namespacedPolicyException(expression string) *policiesv1beta1.PolicyException {
	polex := policyException(expression)
	polex.Spec.PolicyRefs[0].Kind = "NamespacedValidatingPolicy"
	polex.Spec.Namespaces = []string{polex.Namespace}
	return polex
}

func TestValidateNamespace(t *testing.T) {
	t.Parallel()
	validException := policyException("object.metadata.name == 'allowed-pod'")
	namespacedRefException := namespacedPolicyException("object.metadata.name == 'allowed-pod'")
	noNamespacesException := namespacedPolicyException("object.metadata.name == 'allowed-pod'")
	noNamespacesException.Spec.Namespaces = nil
	foreignListedException := namespacedPolicyException("object.metadata.name == 'allowed-pod'")
	foreignListedException.Spec.Namespaces = []string{"default", "other"}

	tests := []struct {
		name        string
		options     validation.ValidationOptions
		request     handlers.AdmissionRequest
		allowed     bool
		hasWarnings bool
		warningMsg  string
		message     string
	}{
		{
			name: "namespaced policy ref without spec.namespaces is rejected",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "default",
			},
			request: newAdmissionRequest(t, admissionv1.Create, noNamespacesException, nil),
			allowed: false,
		},
		{
			name: "wildcard namespace rejects a spec.namespaces entry other than the exception namespace",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "*",
			},
			request:     newAdmissionRequest(t, admissionv1.Create, foreignListedException, nil),
			allowed:     false,
			hasWarnings: true,
			message:     `spec.namespaces[1]: Invalid value: "other"`,
		},
		{
			name: "wildcard namespace rejects a foreign entry on update",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "*",
			},
			request:     newAdmissionRequest(t, admissionv1.Update, foreignListedException, namespacedRefException),
			allowed:     false,
			hasWarnings: true,
			message:     `must equal the exception namespace "default"`,
		},
		{
			name: "concrete namespace still admits a foreign entry",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "default",
			},
			request: newAdmissionRequest(t, admissionv1.Create, foreignListedException, nil),
			allowed: true,
		},
		{
			name: "valid exception with matching namespace",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "default",
			},
			request:     newAdmissionRequest(t, admissionv1.Create, validException, nil),
			allowed:     true,
			hasWarnings: false,
		},
		{
			name: "exception disabled produces warning",
			options: validation.ValidationOptions{
				Enabled: false,
			},
			request:     newAdmissionRequest(t, admissionv1.Create, validException, nil),
			allowed:     true,
			hasWarnings: true,
			warningMsg:  validation.DisabledPolex,
		},
		{
			name: "namespace mismatch produces warning",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "other-ns",
			},
			request:     newAdmissionRequest(t, admissionv1.Create, validException, nil),
			allowed:     true,
			hasWarnings: true,
			warningMsg:  "PolicyException resource namespace must match the defined namespace; this exception is ignored.",
		},
		{
			name: "wildcard namespace allows all namespaces without warning",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "*",
			},
			request:     newAdmissionRequest(t, admissionv1.Create, validException, nil),
			allowed:     true,
			hasWarnings: false,
		},
		{
			name: "wildcard namespace warns about scope reach for a namespaced policy ref",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "*",
			},
			request:     newAdmissionRequest(t, admissionv1.Create, namespacedRefException, nil),
			allowed:     true,
			hasWarnings: true,
			warningMsg:  "exceptionNamespace is \"*\": this exception only applies to NamespacedValidatingPolicy test-policy in namespace default, not to a policy of that name in another namespace.",
		},
		{
			name: "unmarshal error denies request",
			options: validation.ValidationOptions{
				Enabled:   true,
				Namespace: "default",
			},
			request: handlers.AdmissionRequest{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID: types.UID("bad-uid"),
					Object: runtime.RawExtension{
						Raw: []byte("{invalid-json"),
					},
					Operation: admissionv1.Create,
				},
			},
			allowed:     false,
			hasWarnings: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handler := NewHandlers(tt.options)
			response := handler.Validate(
				context.Background(),
				logr.Discard(),
				tt.request,
				"",
				time.Now(),
			)

			assert.Equal(t, tt.allowed, response.Allowed)
			if tt.message != "" {
				require.NotNil(t, response.Result)
				assert.Contains(t, response.Result.Message, tt.message)
			}
			if tt.hasWarnings {
				assert.NotEmpty(t, response.Warnings)
				if tt.warningMsg != "" {
					assert.Contains(t, response.Warnings, tt.warningMsg)
				}
			} else {
				assert.Empty(t, response.Warnings)
			}
		})
	}
}
