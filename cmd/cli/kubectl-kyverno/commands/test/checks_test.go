package test

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/table"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestPrintCheckResult(t *testing.T) {
	color.Init(true)
	newResponse := func(resource string, rule engineapi.RuleResponse) engineapi.EngineResponse {
		response := engineapi.NewEngineResponse(
			unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata":   map[string]any{"name": resource, "namespace": "default"},
			}},
			engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "require-team-label"}}),
			nil,
		)
		response.PolicyResponse.Rules = []engineapi.RuleResponse{rule}
		return response
	}
	responses := TestResponse{Trigger: map[string][]engineapi.EngineResponse{
		"v1,Pod,default,bad":  {newResponse("bad", *engineapi.RuleFail("check-team", engineapi.Validation, "The label `team` is required.", nil))},
		"v1,Pod,default,good": {newResponse("good", *engineapi.RuleSkip("check-team", engineapi.Validation, "skipped", nil))},
	}}
	tests := []struct {
		name     string
		check    string
		wantPass int
		wantSkip int
		wantFail int
		wantErr  string
	}{{
		name: "assert",
		check: `
match: {resource: {metadata: {name: bad}}, policy: {metadata: {name: require-team-label}}, rule: {name: check-team}}
assert: {status: fail, message: "The label ` + "`team`" + ` is required."}`,
		wantPass: 1,
	}, {
		name:     "assert fails",
		check:    `{match: {resource: {metadata: {name: bad}}}, assert: {message: wrong}}`,
		wantFail: 1,
	}, {
		name:     "assert expression",
		check:    `{assert: {(object.ruleType == 'Validation'): true}}`,
		wantPass: 1,
		wantSkip: 1,
	}, {
		name:     "error",
		check:    `{match: {resource: {metadata: {name: bad}}}, error: {status: pass}}`,
		wantPass: 1,
	}, {
		name:     "error fails",
		check:    `{match: {resource: {metadata: {name: bad}}}, error: {status: fail}}`,
		wantFail: 1,
	}, {
		name:     "check matching nothing fails",
		check:    `{match: {policy: {metadata: {name: other}}}, assert: {status: fail}}`,
		wantFail: 1,
	}, {
		name:    "invalid expression",
		check:   `{assert: {(length(message)): 29}}`,
		wantErr: "JMESPath is no longer supported",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var check v1alpha1.CheckResult
			require.NoError(t, yaml.UnmarshalStrict([]byte(tt.check), &check))
			rc := &resultCounts{}
			var resultsTable table.Table
			err := printCheckResult([]v1alpha1.CheckResult{check}, responses, rc, &resultsTable)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPass, rc.Pass, "pass")
			assert.Equal(t, tt.wantSkip, rc.Skip, "skip")
			assert.Equal(t, tt.wantFail, rc.Fail, "fail")
		})
	}
}

func TestPrintCheckResultNoMatchIsFailure(t *testing.T) {
	color.Init(true)
	response := engineapi.NewEngineResponse(
		unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": "bad", "namespace": "default"},
		}},
		engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "require-team-label"}}),
		nil,
	)
	response.PolicyResponse.Rules = []engineapi.RuleResponse{
		*engineapi.RuleFail("check-team", engineapi.Validation, "The label `team` is required.", nil),
	}
	responses := TestResponse{Trigger: map[string][]engineapi.EngineResponse{
		"v1,Pod,default,bad": {response},
	}}

	// The policy name is misspelled, so the selector matches no engine
	// response and the assertion never runs. That must be a failure, not a
	// silent skip: a check that asserted nothing cannot read as a passing one.
	var check v1alpha1.CheckResult
	require.NoError(t, yaml.UnmarshalStrict([]byte(`
match: {policy: {metadata: {name: require-team-lable}}}
assert: {status: fail}`), &check))

	rc := &resultCounts{}
	var resultsTable table.Table
	require.NoError(t, printCheckResult([]v1alpha1.CheckResult{check}, responses, rc, &resultsTable))

	assert.Equal(t, 0, rc.Pass, "pass")
	assert.Equal(t, 1, rc.Fail, "fail")
	require.Len(t, resultsTable.RawRows, 1)
	assert.True(t, resultsTable.RawRows[0].IsFailure)
	assert.Equal(t, "check matched no engine responses", resultsTable.RawRows[0].Reason)
}
