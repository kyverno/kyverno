package utils

import (
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A CEL rule skipped by a CEL exception must still produce a PolicySkipped event
// from the background report scanner path, not just the admission path.
func TestGenerateExceptionEvents_CELRuleSkippedByCELException(t *testing.T) {
	policy := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
	})
	resource := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"namespace": "default",
				"name":      "mypod",
			},
		},
	}
	exception := engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "skip-labels", Namespace: "default"},
	})
	er := engineapi.NewEngineResponse(resource, policy, nil).
		WithPolicyResponse(engineapi.PolicyResponse{
			Rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("require-labels", engineapi.Validation, "rule skipped", nil).
					WithExceptions([]engineapi.GenericException{exception}),
			},
		})

	events := generateExceptionEvents(er)

	assert.Len(t, events, 2)
	assert.Equal(t, event.PolicySkipped, events[0].Reason)
	assert.Equal(t, "CELPolicyException", events[0].Regarding.Kind)
	assert.Equal(t, "skip-labels", events[0].Regarding.Name)
	assert.Equal(t, event.PolicySkipped, events[1].Reason)
	assert.Equal(t, "test-policy", events[1].Regarding.Name)
}

// Only a response whose rules all ran and passed may produce a PolicyApplied event,
// consistent with the admission path.
func TestGenerateSuccessEvents(t *testing.T) {
	policy := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
	})
	pass := *engineapi.RulePass("pass", engineapi.Validation, "", nil)
	fail := *engineapi.RuleFail("fail", engineapi.Validation, "", nil)
	ruleError := *engineapi.RuleError("error", engineapi.Validation, "", nil, nil)
	skip := *engineapi.RuleSkip("skip", engineapi.Validation, "", nil)
	warn := *engineapi.RuleWarn("warn", engineapi.Validation, "", nil)

	tests := []struct {
		name        string
		rules       []engineapi.RuleResponse
		wantApplied bool
	}{
		{name: "pass", rules: []engineapi.RuleResponse{pass}, wantApplied: true},
		{name: "fail", rules: []engineapi.RuleResponse{fail}},
		{name: "error", rules: []engineapi.RuleResponse{ruleError}},
		{name: "skip", rules: []engineapi.RuleResponse{skip}},
		{name: "no rules"},
		{name: "pass and error", rules: []engineapi.RuleResponse{pass, ruleError}},
		{name: "pass and skip", rules: []engineapi.RuleResponse{pass, skip}},
		{name: "warn", rules: []engineapi.RuleResponse{warn}},
		{name: "pass and warn", rules: []engineapi.RuleResponse{pass, warn}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource, _ := newPodResource()
			er := engineapi.NewEngineResponse(resource, policy, nil).
				WithPolicyResponse(engineapi.PolicyResponse{Rules: tt.rules})

			events := generateSuccessEvents(logr.Discard(), er)

			if !tt.wantApplied {
				assert.Empty(t, events)
				return
			}
			assert.Len(t, events, 1)
			assert.Equal(t, event.PolicyApplied, events[0].Reason)
		})
	}
}

// A policy that does not match the scanned resource must not report it as passed.
func TestGenerateSuccessEvents_NonMatchingPolicy(t *testing.T) {
	policy := engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pods-only", ResourceVersion: "1"},
		Spec:       podMatchSpec,
	})
	resource, gvr := newDeploymentResource()

	results := newTestScanner(t).ScanResource(t.Context(), resource, gvr, "", nil, nil, nil, nil, policy)

	assert.Len(t, results, 1)
	for _, result := range results {
		assert.NoError(t, result.Error)
		assert.Empty(t, generateSuccessEvents(logr.Discard(), *result.EngineResponse))
	}
}
