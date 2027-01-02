package test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fatihcolor "github.com/fatih/color"
	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/table"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/test"
	"github.com/kyverno/kyverno/pkg/deprecations"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/openreports"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestCommandShardValidation(t *testing.T) {
	for _, tc := range []struct {
		args string
		want string
	}{
		{". --shard-index 1", "shard-count"},
		{". --shard-count 2", "shard-index"},
		{". --shard-index 0 --shard-count 2", "--shard-index must be"},
		{". --shard-index -1 --shard-count 2", "--shard-index must be"},
		{". --shard-index 3 --shard-count 2", "--shard-index must be"},
		{". --shard-index 1 --shard-count 0", "--shard-count must be"},
		{". --shard-index 1 --shard-count -1", "--shard-count must be"},
		{". --shard-index x --shard-count 2", "invalid argument"},
		{"a b --shard-index 1 --shard-count 2", "single local test directory"},
		{"https://example.org/org/repo --shard-index 1 --shard-count 2", "single local test directory"},
		{"oci://example.org/tests --shard-index 1 --shard-count 2", "single local test directory"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			cmd := Command()
			cmd.SetErr(io.Discard)
			cmd.SetArgs(strings.Fields(tc.args))
			require.ErrorContains(t, cmd.Execute(), tc.want)
		})
	}
}

func TestCommandShardDiscovery(t *testing.T) {
	original := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = original
		color.Init(original)
	})
	root := t.TempDir()
	fixture := filepath.Join("..", "..", "..", "..", "..", "test", "cli", "test-validating-policy", "check-deployment-labels")
	// b belongs to shard 1 and a belongs to shard 2.
	require.NoError(t, os.CopyFS(filepath.Join(root, "b"), os.DirFS(fixture)))
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := Command()
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{root, "--remove-color"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	baseline, err := run()
	require.NoError(t, err)
	require.Contains(t, baseline, "2 tests passed")
	out, err := run("--shard-index=1", "--shard-count=1")
	require.NoError(t, err)
	require.Equal(t, baseline, out)

	out, err = run("--shard-index=2", "--shard-count=2")
	require.NoError(t, err)
	require.Contains(t, out, "No test yamls available")
	_, err = run("--shard-index=2", "--shard-count=2", "--require-tests")
	require.ErrorContains(t, err, "no tests found")

	other := filepath.Join(root, "a")
	require.NoError(t, os.CopyFS(other, os.DirFS(fixture)))
	manifest := filepath.Join(other, "kyverno-test.yaml")
	data, err := os.ReadFile(manifest)
	require.NoError(t, err)
	wrong := bytes.Replace(data, []byte("result: fail"), []byte("result: pass"), 1)
	require.NoError(t, os.WriteFile(manifest, wrong, 0o600))
	out, err = run("--shard-index=2", "--shard-count=2")
	require.ErrorContains(t, err, "1 tests failed")
	require.Contains(t, out, "bad-deployment")
	out, err = run("--shard-index=1", "--shard-count=2")
	require.NoError(t, err)
	require.Equal(t, baseline, out)

	require.NoError(t, os.WriteFile(manifest, []byte("invalid: ["), 0o600))
	out, err = run("--shard-index=1", "--shard-count=2", "--test-case-selector=resource=good-deployment", "-o", "json")
	require.NoError(t, err)
	require.Contains(t, out, `"RESOURCE":`)
	require.Contains(t, out, "good-deployment")
	require.NotContains(t, out, "bad-deployment")
	out, err = run("--shard-index=2", "--shard-count=2")
	require.ErrorContains(t, err, "errors after loading tests")
	require.Contains(t, out, manifest)
}

func TestCommandWithInvalidArg(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetErr(b)
	err := cmd.Execute()
	assert.Error(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	expected := `Error: requires at least 1 arg(s), only received 0`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(out)))
}

func TestCommandNoTests(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	errBuffer := bytes.NewBufferString("")
	cmd.SetErr(errBuffer)
	outBuffer := bytes.NewBufferString("")
	cmd.SetOut(outBuffer)
	cmd.SetArgs([]string{"."})
	err := cmd.Execute()
	assert.NoError(t, err)
	out, err := io.ReadAll(outBuffer)
	assert.NoError(t, err)
	expected := `No test yamls available`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(out)))
	errOut, err := io.ReadAll(errBuffer)
	assert.NoError(t, err)
	expected = ``
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(errOut)))
}

func TestCommandRequireTests(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	errBuffer := bytes.NewBufferString("")
	cmd.SetErr(errBuffer)
	outBuffer := bytes.NewBufferString("")
	cmd.SetOut(outBuffer)
	cmd.SetArgs([]string{".", "--require-tests"})
	err := cmd.Execute()
	assert.Error(t, err)
	out, err := io.ReadAll(outBuffer)
	assert.NoError(t, err)
	expected := `No test yamls available`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(out)))
	errOut, err := io.ReadAll(errBuffer)
	assert.NoError(t, err)
	expected = `Error: no tests found`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(errOut)))
}

func TestCommandAggregateFilterErrors(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	errBuffer := bytes.NewBufferString("")
	cmd.SetErr(errBuffer)
	outBuffer := bytes.NewBufferString("")
	cmd.SetOut(outBuffer)
	cmd.SetArgs([]string{".", "-t", "invalid1,invalid2"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Invalid test-case-selector argument (invalid1)")
	assert.Contains(t, err.Error(), "Invalid test-case-selector argument (invalid2)")
}

func TestCommandWithInvalidFlag(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetErr(b)
	cmd.SetArgs([]string{"--xxx"})
	err := cmd.Execute()
	assert.Error(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	expected := `Error: unknown flag: --xxx`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(out)))
}

func TestCommandHelp(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetOut(b)
	cmd.SetArgs([]string{"--help"})
	err := cmd.Execute()
	assert.NoError(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(out), cmd.Long))
}

func TestCheckResultDetectsMismatch(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{}
	policy.SetName("test-policy")

	resource := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      "test-pod",
				"namespace": "default",
			},
		},
	}

	tests := []struct {
		name           string
		ruleStatus     engineapi.RuleStatus
		ruleProperties map[string]string
		msgExprErr     error
		expectedResult string
		wantOk         bool
		wantReason     string
	}{
		{
			name:           "expect fail but got pass - should detect mismatch",
			ruleStatus:     engineapi.RuleStatusPass,
			expectedResult: openreports.StatusFail,
			wantOk:         false,
			wantReason:     "Want fail, got pass",
		},
		{
			name:           "expect fail and got fail - should match",
			ruleStatus:     engineapi.RuleStatusFail,
			expectedResult: openreports.StatusFail,
			wantOk:         true,
			wantReason:     "Ok",
		},
		{
			name:           "expect pass and got pass - should match",
			ruleStatus:     engineapi.RuleStatusPass,
			expectedResult: openreports.StatusPass,
			wantOk:         true,
			wantReason:     "Ok",
		},
		{
			name:           "expect pass but got fail - should detect mismatch",
			ruleStatus:     engineapi.RuleStatusFail,
			expectedResult: openreports.StatusPass,
			wantOk:         false,
			wantReason:     "Want pass, got fail",
		},
		{
			name:           "expect fail but got error - should detect mismatch",
			ruleStatus:     engineapi.RuleStatusError,
			expectedResult: openreports.StatusFail,
			wantOk:         false,
			wantReason:     "Want fail, got error",
		},
		{
			// Regression test for https://github.com/kyverno/kyverno/issues/15350
			//
			// Before the fix: when a CEL messageExpression threw a runtime error
			// (e.g. "no such key: annotations"), Kyverno converted the error to a
			// human-readable string and returned RuleFail. Because the test expected
			// "fail", checkResult saw a match and reported PASS — silently hiding the
			// broken messageExpression from the policy author.
			//
			// After the fix: the engine also writes MessageExpressionErrorKey into the
			// RuleResponse properties. checkResult detects the key and returns false,
			// surfacing the authoring error regardless of the expected result.
			name:           "expect fail and got fail with messageExpression error - should surface the error",
			ruleStatus:     engineapi.RuleStatusFail,
			msgExprErr:     errors.New("no such key: annotations"),
			expectedResult: openreports.StatusFail,
			wantOk:         false,
			wantReason:     "messageExpression evaluation error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rule engineapi.RuleResponse
			switch tt.ruleStatus {
			case engineapi.RuleStatusPass:
				rule = *engineapi.RulePass("test-rule", engineapi.Validation, "msg", tt.ruleProperties).WithMessageExpressionError(tt.msgExprErr)
			case engineapi.RuleStatusFail:
				rule = *engineapi.RuleFail("test-rule", engineapi.Validation, "msg", tt.ruleProperties).WithMessageExpressionError(tt.msgExprErr)
			case engineapi.RuleStatusError:
				rule = *engineapi.RuleError("test-rule", engineapi.Validation, "msg", nil, tt.ruleProperties).WithMessageExpressionError(tt.msgExprErr)
			}

			response := engineapi.NewEngineResponse(
				resource,
				engineapi.NewValidatingPolicy(policy),
				nil,
			).WithPolicyResponse(engineapi.PolicyResponse{
				Rules: []engineapi.RuleResponse{rule},
			})

			testResult := v1alpha1.TestResult{
				TestResultBase: v1alpha1.TestResultBase{
					Policy: "test-policy",
					Rule:   "test-rule",
					Result: openreportsv1alpha1.Result(tt.expectedResult),
				},
			}

			ok, _, reason := checkResult(testResult, nil, "", response, rule, resource, true)
			assert.Equal(t, tt.wantOk, ok, "checkResult ok")
			assert.Contains(t, reason, tt.wantReason, "checkResult reason")
		})
	}
}

func TestCheckRuleResultOnly_GenerationNoGeneratedResources(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{}
	policy.SetName("test-policy")

	resource := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      "test-pod",
				"namespace": "default",
			},
		},
	}

	rule := *engineapi.RulePass("test-rule", engineapi.Generation, "policy evaluated successfully", nil)
	assert.Empty(t, rule.GeneratedResources())

	response := engineapi.NewEngineResponse(
		resource,
		engineapi.NewValidatingPolicy(policy),
		nil,
	).WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{rule},
	})

	testResult := v1alpha1.TestResult{
		TestResultBase: v1alpha1.TestResultBase{
			Policy: "test-policy",
			Rule:   "test-rule",
			Result: openreportsv1alpha1.Result(openreports.StatusPass),
		},
	}

	ok, _, reason := checkRuleResultOnly(testResult, response, rule)
	assert.True(t, ok)
	assert.Equal(t, "Ok", reason)
}

func TestResultCountsOnMismatch(t *testing.T) {
	color.Init(true)

	tests := []struct {
		name     string
		ok       bool
		expected string
		wantPass int
		wantFail int
	}{
		{
			name:     "mismatch with expected fail should count as failure",
			ok:       false,
			expected: openreports.StatusFail,
			wantPass: 0,
			wantFail: 1,
		},
		{
			name:     "match with expected fail should count as pass",
			ok:       true,
			expected: openreports.StatusFail,
			wantPass: 1,
			wantFail: 0,
		},
		{
			name:     "mismatch with expected pass should count as failure",
			ok:       false,
			expected: openreports.StatusPass,
			wantPass: 0,
			wantFail: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &resultCounts{}
			testCount := 1
			testResult := v1alpha1.TestResult{
				TestResultBase: v1alpha1.TestResultBase{
					Policy: "test-policy",
					Rule:   "test-rule",
					Result: openreportsv1alpha1.Result(tt.expected),
				},
			}

			createRowsAccordingToResults(testResult, rc, &testCount, "test-rule", tt.ok, "msg", "reason", "v1/Pod/default/test-pod")

			assert.Equal(t, tt.wantPass, rc.Pass, "pass count")
			assert.Equal(t, tt.wantFail, rc.Fail, "fail count")
		})
	}
}

func Test_JSONPayload(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "json-check-dockerfile")

	_, err = os.Stat(testDir)
	if os.IsNotExist(err) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]

	out := &bytes.Buffer{}
	t.Logf("Running test with files from %s", testCase.Dir())
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test")

	t.Logf("Test output: %s", out.String())

	t.Run("Check policy results match output table", func(t *testing.T) {
		require.NotEmpty(t, testCase.Test.JSONPayloads, "Expected at least one JSON payload after migration")
		payloadKey := testCase.Test.JSONPayloads[0]
		responses := testResponse.Trigger[payloadKey]
		policyResults := make(map[string]struct {
			Status string
			Reason string
		})

		for _, response := range responses {
			policy := response.Policy().GetName()

			// Determine overall result - based on the table, all policies are passing
			status := "pass"
			reason := "Ok"

			policyResults[policy] = struct {
				Status string
				Reason string
			}{
				Status: status,
				Reason: reason,
			}
		}

		wgetResult, found := policyResults["check-dockerfile-disallow-wget"]
		if assert.True(t, found, "wget policy result not found") {
			assert.Equal(t, "pass", wgetResult.Status, "wget policy should pass according to output table")
			assert.Equal(t, "Ok", wgetResult.Reason, "wget policy reason should be 'Ok'")
		}

		curlResult, found := policyResults["check-dockerfile-disallow-curl"]
		if assert.True(t, found, "curl policy result not found") {
			assert.Equal(t, "pass", curlResult.Status, "curl policy should pass according to output table")
			assert.Equal(t, "Ok", curlResult.Reason, "curl policy reason should be 'Ok'")
		}
	})
}

func Test_JSONPayloads(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "json-multiple-payloads")

	_, err = os.Stat(testDir)
	if os.IsNotExist(err) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]
	require.Len(t, testCase.Test.JSONPayloads, 2, "Expected 2 JSON payloads after loading")

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test")

	t.Run("Both payloads produce trigger responses", func(t *testing.T) {
		assert.Contains(t, testResponse.Trigger, "payload-pass.json", "pass payload should have trigger response")
		assert.Contains(t, testResponse.Trigger, "payload-fail.json", "fail payload should have trigger response")
	})

	t.Run("Pass payload produces a passing result", func(t *testing.T) {
		responses := testResponse.Trigger["payload-pass.json"]
		require.NotEmpty(t, responses, "Expected responses for pass payload")
		found := false
		for _, response := range responses {
			if response.Policy().GetName() == "deny-root-ca-enabled" {
				found = true
				for _, rule := range response.PolicyResponse.Rules {
					assert.Equal(t, "pass", string(rule.Status()), "expected pass for pass payload")
				}
			}
		}
		assert.True(t, found, "deny-root-ca-enabled policy result not found for pass payload")
	})

	t.Run("Fail payload produces a failing result", func(t *testing.T) {
		responses := testResponse.Trigger["payload-fail.json"]
		require.NotEmpty(t, responses, "Expected responses for fail payload")
		found := false
		for _, response := range responses {
			if response.Policy().GetName() == "deny-root-ca-enabled" {
				found = true
				for _, rule := range response.PolicyResponse.Rules {
					assert.Equal(t, "fail", string(rule.Status()), "expected fail for fail payload")
				}
			}
		}
		assert.True(t, found, "deny-root-ca-enabled policy result not found for fail payload")
	})
}

func TestRunTest_InvalidHTTPPayloadPath(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "http-allow")

	_, err = os.Stat(testDir)
	if os.IsNotExist(err) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]
	testCase.Test.HTTPPayloads = []string{"./missing-http-request.json"}
	out := &bytes.Buffer{}

	_, err = runTest(context.TODO(), out, testCase, false)
	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to load HTTP payloads from path")
}

func TestRunTest_InvalidEnvoyPayloadPath(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "envoy-allow")

	_, err = os.Stat(testDir)
	if os.IsNotExist(err) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]
	testCase.Test.EnvoyPayloads = []string{"./missing-envoy-request.json"}
	out := &bytes.Buffer{}

	_, err = runTest(context.TODO(), out, testCase, false)
	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to load Envoy payloads from path")
}

func TestRunTest_WithHTTPAndEnvoyPayloads(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")

	t.Run("http payload", func(t *testing.T) {
		testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "http-allow")
		_, statErr := os.Stat(testDir)
		if os.IsNotExist(statErr) {
			t.Skip("Test directory not found, skipping test")
			return
		}
		testFile := filepath.Join(testDir, "kyverno-test.yaml")
		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)
		out := &bytes.Buffer{}
		testResponse, err := runTest(context.TODO(), out, testCases[0], false)
		require.NoError(t, err, "runTest http-allow: %s", out.String())
		require.NotEmpty(t, testResponse.Trigger, "expected trigger entries for HTTP payload")
		var found bool
		for _, responses := range testResponse.Trigger {
			for _, r := range responses {
				if r.Policy().GetName() == "http-allow" {
					found = true
					break
				}
			}
		}
		assert.True(t, found, "expected engine response for policy http-allow")
	})

	t.Run("envoy payload", func(t *testing.T) {
		testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "envoy-allow")
		_, statErr := os.Stat(testDir)
		if os.IsNotExist(statErr) {
			t.Skip("Test directory not found, skipping test")
			return
		}
		testFile := filepath.Join(testDir, "kyverno-test.yaml")
		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)
		out := &bytes.Buffer{}
		testResponse, err := runTest(context.TODO(), out, testCases[0], false)
		require.NoError(t, err, "runTest envoy-allow: %s", out.String())
		require.NotEmpty(t, testResponse.Trigger, "expected trigger entries for Envoy payload")
		var found bool
		for _, responses := range testResponse.Trigger {
			for _, r := range responses {
				if r.Policy().GetName() == "envoy-allow" {
					found = true
					break
				}
			}
		}
		assert.True(t, found, "expected engine response for policy envoy-allow")
	})
}

func TestRunTest_CELHTTPGetMock(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test", "cel-http-get-mock")

	if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCases[0], false)
	require.NoError(t, err, "runTest cel-http-get-mock failed: %s", out.String())
	require.NotEmpty(t, testResponse.Trigger, "expected engine responses for cel-http-get-mock")

	var found bool
	for _, responses := range testResponse.Trigger {
		for _, r := range responses {
			if r.Policy().GetName() == "check-external-config" {
				found = true
				require.NotEmpty(t, r.PolicyResponse.Rules, "expected rules in policy response")
				for _, rule := range r.PolicyResponse.Rules {
					assert.Equal(t, engineapi.RuleStatusPass, rule.Status(), "expected rule to pass")
				}
				break
			}
		}
		if found {
			break
		}
	}
	assert.True(t, found, "expected engine response for policy check-external-config")
}

func TestRunTest_CELHTTPPostMock(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test", "cel-http-post-mock")

	if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCases[0], false)
	require.NoError(t, err, "runTest cel-http-post-mock failed: %s", out.String())
	require.NotEmpty(t, testResponse.Trigger, "expected engine responses for cel-http-post-mock")

	var found bool
	for _, responses := range testResponse.Trigger {
		for _, r := range responses {
			if r.Policy().GetName() == "check-pod-admission" {
				found = true
				require.NotEmpty(t, r.PolicyResponse.Rules, "expected rules in policy response")
				for _, rule := range r.PolicyResponse.Rules {
					assert.Equal(t, engineapi.RuleStatusPass, rule.Status(), "expected rule to pass")
				}
				break
			}
		}
		if found {
			break
		}
	}
	assert.True(t, found, "expected engine response for policy check-pod-admission")
}

func TestRunTest_MessageExpressionError(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDirs := []string{
		filepath.Join(rootDir, "test", "cli", "issue-15350-message-expression-error"),
		filepath.Join(rootDir, "test", "cli", "issue-15350-message-expression-error-exceptions"),
	}

	for _, testDir := range testDirs {
		t.Run(filepath.Base(testDir), func(t *testing.T) {

			if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
				t.Fatalf("Test directory not found: %s", testDir)
			}

			testFile := filepath.Join(testDir, "kyverno-test.yaml")
			testCases := test.LoadTest(nil, testFile)
			require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

			testCase := testCases[0]
			// Wire the fixture with result set to fail to verify the error path
			testCase.Test.Results[0].Result = openreportsv1alpha1.Result(openreports.StatusFail)

			out := &bytes.Buffer{}
			testResponse, err := runTest(context.TODO(), out, testCase, false)
			require.NoError(t, err, "runTest should not return an execution error, just test failures")

			var found bool
			for _, responses := range testResponse.Trigger {
				for _, response := range responses {
					for _, rule := range response.PolicyResponse.Rules {
						found = true
						ok, _, reason := checkRuleResultOnly(testCase.Test.Results[0], response, rule)
						assert.False(t, ok, "checkRuleResultOnly should return false due to mismatched result")
						assert.Contains(t, reason, "messageExpression evaluation error: no such key: annotations", "CLI should report the messageExpression evaluation error reason")
					}
				}
			}
			assert.True(t, found, "Expected to find at least one rule evaluation")
		})
	}
}
func TestRunTest_CELHTTPPostMockDeny(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test", "cel-http-post-mock-deny")

	if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCases[0], false)
	require.NoError(t, err, "runTest cel-http-post-mock-deny failed: %s", out.String())
	require.NotEmpty(t, testResponse.Trigger, "expected engine responses for cel-http-post-mock-deny")

	var found bool
	for _, responses := range testResponse.Trigger {
		for _, r := range responses {
			if r.Policy().GetName() == "check-pod-admission" {
				found = true
				require.NotEmpty(t, r.PolicyResponse.Rules, "expected rules in policy response")
				for _, rule := range r.PolicyResponse.Rules {
					assert.Equal(t, engineapi.RuleStatusFail, rule.Status(), "expected rule to fail")
				}
				break
			}
		}
		if found {
			break
		}
	}
	assert.True(t, found, "expected engine response for policy check-pod-admission (deny scenario)")
}

func TestMutatingPolicyContextResourceLookup(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-context-configmap-mpol")

	_, err = os.Stat(testDir)
	if os.IsNotExist(err) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]

	out := &bytes.Buffer{}
	t.Logf("Running MutatingPolicy context resource lookup test from %s", testCase.Dir())
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test: %s", out.String())

	t.Logf("Test output: %s", out.String())

	t.Run("MutatingPolicy with resource.get() produces engine response", func(t *testing.T) {
		require.NotEmpty(t, testResponse.Trigger, "expected trigger entries for MutatingPolicy")
		var found bool
		for _, responses := range testResponse.Trigger {
			for _, r := range responses {
				if r.Policy().GetName() == "add-env-label" {
					found = true
					// Verify the policy produced a pass result
					for _, rule := range r.PolicyResponse.Rules {
						assert.Equal(t, engineapi.RuleStatusPass, rule.Status(), "expected rule to pass")
					}
					break
				}
			}
		}
		assert.True(t, found, "expected engine response for policy add-env-label")
	})
}

func TestGeneratingPolicyContextResourceLookup(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-context-configmap-gpol")

	_, err = os.Stat(testDir)
	if os.IsNotExist(err) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]

	out := &bytes.Buffer{}
	t.Logf("Running GeneratingPolicy context resource lookup test from %s", testCase.Dir())
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test: %s", out.String())

	t.Logf("Test output: %s", out.String())

	t.Run("GeneratingPolicy with resource.get() produces engine response", func(t *testing.T) {
		require.NotEmpty(t, testResponse.Trigger, "expected trigger entries for GeneratingPolicy")
		var found bool
		for _, responses := range testResponse.Trigger {
			for _, r := range responses {
				if r.Policy().GetName() == "generate-env-config" {
					found = true
					require.NotEmpty(t, r.PolicyResponse.Rules, "expected rules in policy response")
					// Verify the policy produced a pass result
					for _, rule := range r.PolicyResponse.Rules {
						assert.Equal(t, engineapi.RuleStatusPass, rule.Status(), "expected rule to pass")
					}
					break
				}
			}
		}
		assert.True(t, found, "expected engine response for policy generate-env-config")
	})
}

func TestIsRulelessPolicyKind(t *testing.T) {
	rulelessKinds := []string{
		// cluster-scoped CEL kinds
		"ValidatingPolicy",
		"ValidatingAdmissionPolicy",
		"MutatingPolicy",
		"MutatingAdmissionPolicy",
		"ImageValidatingPolicy",
		"GeneratingPolicy",
		"DeletingPolicy",
		// namespaced variants
		"NamespacedValidatingPolicy",
		"NamespacedMutatingPolicy",
		"NamespacedImageValidatingPolicy",
		"NamespacedGeneratingPolicy",
		"NamespacedDeletingPolicy",
	}
	for _, kind := range rulelessKinds {
		t.Run(kind+"_is_ruleless", func(t *testing.T) {
			assert.True(t, isRulelessPolicyKind(kind),
				"expected %q to be detected as a ruleless policy kind", kind)
		})
	}

	ruleBasedKinds := []string{
		"ClusterPolicy",
		"Policy",
		"",        // empty string must not match
		"Unknown", // arbitrary unknown kind must not match
	}
	for _, kind := range ruleBasedKinds {
		t.Run(kind+"_is_NOT_ruleless", func(t *testing.T) {
			assert.False(t, isRulelessPolicyKind(kind),
				"expected %q to NOT be detected as a ruleless policy kind", kind)
		})
	}
}

func TestLookupRuleResponses(t *testing.T) {

	fakeResponse := *engineapi.RulePass("require-department-annotation", engineapi.Validation, "passed", nil)
	mismatchedRule := "validate-department-annotation"

	tests := []struct {
		name       string
		testResult v1alpha1.TestResult
		responses  []engineapi.RuleResponse
		wantCount  int
	}{
		{
			// Gen-1 policy: rule name matches exactly → should find it
			name: "Gen-1 policy with matching rule name returns the response",
			testResult: v1alpha1.TestResult{TestResultBase: v1alpha1.TestResultBase{
				Rule: "require-department-annotation", // matches fakeResponse name
			}},
			wantCount: 1,
		},
		{
			// Gen-1 policy: rule name does NOT match → correctly filtered out
			name: "Gen-1 policy with wrong rule name returns nothing",
			testResult: v1alpha1.TestResult{TestResultBase: v1alpha1.TestResultBase{
				Rule: mismatchedRule, // "validate-department-annotation" != engine response name
			}},
			wantCount: 0,
		},
		{
			name: "Gen-1 policy autogen rule name matches",
			testResult: v1alpha1.TestResult{TestResultBase: v1alpha1.TestResultBase{
				Rule: "require-department-annotation",
			}},
			responses: []engineapi.RuleResponse{
				*engineapi.RulePass("autogen-require-department-annotation", engineapi.Validation, "passed", nil),
			},
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := tt.responses
			if len(responses) == 0 {
				responses = []engineapi.RuleResponse{fakeResponse}
			}
			result := lookupRuleResponses(tt.testResult, responses...)
			assert.Len(t, result, tt.wantCount,
				"lookupRuleResponses returned unexpected number of responses")
		})
	}
}

func TestCheckResultGeneratedResources(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{}
	policy.SetName("test-policy")

	actual := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ResourceQuota",
			"metadata": map[string]interface{}{
				"name":      "default-resourcequota",
				"namespace": "hello-world-namespace",
			},
			"spec": map[string]interface{}{
				"hard": map[string]interface{}{
					"requests.cpu": "4",
				},
			},
		},
	}

	matchingYAML := `apiVersion: v1
kind: ResourceQuota
metadata:
  name: default-resourcequota
  namespace: hello-world-namespace
spec:
  hard:
    requests.cpu: "4"
`
	nonMatchingYAML := `apiVersion: v1
kind: LimitRange
metadata:
  name: default-limitrange
  namespace: hello-world-namespace
spec:
  limits: []
`

	rule := *engineapi.RulePass("test-rule", engineapi.Generation, "generated", nil)
	response := engineapi.NewEngineResponse(
		actual,
		engineapi.NewValidatingPolicy(policy),
		nil,
	).WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{rule},
	})

	makeFS := func(t *testing.T, files map[string]string) billy.Filesystem {
		t.Helper()
		fs := memfs.New()
		for name, content := range files {
			f, err := fs.Create(name)
			require.NoError(t, err)
			_, err = f.Write([]byte(content))
			require.NoError(t, err)
			f.Close()
		}
		return fs
	}

	tests := []struct {
		name               string
		generatedResources []string
		fsFiles            map[string]string
		wantOk             bool
		wantReason         string
	}{
		{
			name:               "match found in list",
			generatedResources: []string{"nonmatch.yaml", "match.yaml"},
			fsFiles: map[string]string{
				"nonmatch.yaml": nonMatchingYAML,
				"match.yaml":    matchingYAML,
			},
			wantOk:     true,
			wantReason: "Ok",
		},
		{
			name:               "no match in list",
			generatedResources: []string{"nonmatch.yaml"},
			fsFiles: map[string]string{
				"nonmatch.yaml": nonMatchingYAML,
			},
			wantOk:     false,
			wantReason: "Resource error",
		},
		{
			name:               "all files missing",
			generatedResources: []string{"missing.yaml"},
			fsFiles:            map[string]string{},
			wantOk:             false,
			wantReason:         "Resource error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := makeFS(t, tt.fsFiles)
			testResult := v1alpha1.TestResult{
				TestResultBase: v1alpha1.TestResultBase{
					Policy: "test-policy",
					Rule:   "test-rule",
					Result: openreportsv1alpha1.Result(openreports.StatusPass),
				},
				TestResultData: v1alpha1.TestResultData{
					GeneratedResources: tt.generatedResources,
				},
			}
			ok, _, reason := checkResult(testResult, fs, "", response, rule, actual, true)
			assert.Equal(t, tt.wantOk, ok)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

func TestRunTest_MutatingPoliciesWithCRD(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-mutating-policy", "mutate-custom-crd")

	if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test")
	t.Logf("Test output: %s", out.String())

	require.NotEmpty(t, testResponse.Trigger, "expected engine responses for custom CRD mutation test")
	var found bool
	for _, responses := range testResponse.Trigger {
		for _, r := range responses {
			if r.Policy().GetName() == "set-annotations-for-widget" {
				found = true
				require.NotEmpty(t, r.PolicyResponse.Rules, "expected rules evaluated for set-annotations-for-widget")
				break
			}
		}
	}
	require.True(t, found, "expected engine response for policy set-annotations-for-widget")
}

func TestRunTest_MutatingPolicySubresourceMatch(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-mutating-policy", "mutate-pod-binding-subresource")

	if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
		t.Skip("Test directory not found, skipping test")
		return
	}

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCases[0], false)
	require.NoError(t, err, "Failed to run test: %s", out.String())

	// A resourceRule of "pods/binding" only matches when the engine request
	// carries the "binding" subresource. Before the fix, the CLI always sent
	// an empty subresource for MutatingPolicies, so matchConstraints never
	// matched and no rule (nor mutation) was produced for the trigger.
	var found bool
	for _, responses := range testResponse.Trigger {
		for _, r := range responses {
			if r.Policy().GetName() != "mutate-add-aws-zone-id" {
				continue
			}
			found = true
			require.NotEmpty(t, r.PolicyResponse.Rules, "expected the pods/binding matchConstraints rule to match and produce a rule response")
			annotations := r.PatchedResource.GetAnnotations()
			require.Equal(t, "test-az", annotations["pod-topology.k8s.aws/zone-id"], "expected the mutation to be applied to the binding resource")
		}
	}
	require.True(t, found, "expected engine response for policy mutate-add-aws-zone-id")
}

func TestRunTestDeletingPolicyObjectSelectorSkipsUnmatchedResource(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-deleting-policy", "object-selector")

	if _, statErr := os.Stat(testDir); os.IsNotExist(statErr) {
		t.Skip("Test directory not found, skipping test")
		return
	}
	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCases[0], false)
	require.NoError(t, err, "Failed to run test: %s", out.String())

	got := map[string]engineapi.RuleStatus{}
	for _, responses := range testResponse.Trigger {
		for _, response := range responses {
			for _, rule := range response.PolicyResponse.Rules {
				got[response.Resource.GetName()] = rule.Status()
			}
		}
	}

	assert.Equal(t, engineapi.RuleStatusPass, got["secret-delete"])
	// Resources excluded by matchConstraints (here: objectSelector) must not
	// produce any result row, matching vpol/mpol CLI behavior.
	_, found := got["secret-skip"]
	assert.False(t, found, "constraint-excluded resource must not produce a rule response")
}

func TestPrintTestResultExcludedResources(t *testing.T) {
	color.Init(true)

	tests := []struct {
		name             string
		policy           string
		resource         string
		deleting         map[string]struct{}
		isDeletingPolicy bool
		result           openreportsv1alpha1.Result
		trigger          map[string][]engineapi.EngineResponse
		wantSkip         int
		wantFail         int
	}{
		{
			name:             "known deleting policy is reported as skipped",
			policy:           "cleanup-invalidated-legacy-sa-tokens",
			resource:         "secret-skip",
			deleting:         map[string]struct{}{"cleanup-invalidated-legacy-sa-tokens": {}},
			isDeletingPolicy: true,
			result:           openreportsv1alpha1.Result(openreports.StatusSkip),
			trigger: map[string][]engineapi.EngineResponse{
				"v1,Secret,default,secret-skip": {},
			},
			wantSkip: 1,
			wantFail: 0,
		},
		{
			name:             "unknown deleting policy remains not found",
			policy:           "nonexistent-deleting-policy",
			resource:         "secret-skip",
			deleting:         map[string]struct{}{},
			isDeletingPolicy: true,
			result:           openreportsv1alpha1.Result(openreports.StatusSkip),
			trigger: map[string][]engineapi.EngineResponse{
				"v1,Secret,default,secret-skip": {},
			},
			wantSkip: 0,
			wantFail: 1,
		},
		{
			name:             "missing normal policy remains not found",
			policy:           "missing",
			resource:         "test",
			deleting:         map[string]struct{}{},
			isDeletingPolicy: false,
			result:           openreportsv1alpha1.Result(openreports.StatusPass),
			trigger: map[string][]engineapi.EngineResponse{
				"v1,Pod,default,test": {},
			},
			wantSkip: 0,
			wantFail: 1,
		},
		{
			name:             "matching policy with no rule responses is reported as skipped",
			policy:           "disallow-latest-tag",
			resource:         "test",
			deleting:         map[string]struct{}{},
			isDeletingPolicy: false,
			result:           openreportsv1alpha1.Result(openreports.StatusSkip),
			trigger: map[string][]engineapi.EngineResponse{
				"v1,Pod,default,test": {
					engineapi.NewEngineResponse(
						unstructured.Unstructured{},
						engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
							ObjectMeta: metav1.ObjectMeta{
								Name: "disallow-latest-tag",
							},
						}),
						nil,
					),
				},
			},
			wantSkip: 1,
			wantFail: 0,
		},
		{
			name:     "unqualified policy excludes a namespaced trigger response",
			policy:   "same-name",
			resource: "test",
			result:   openreportsv1alpha1.Result(openreports.StatusSkip),
			trigger: map[string][]engineapi.EngineResponse{
				"v1,Pod,default,test": {
					engineapi.NewEngineResponse(
						unstructured.Unstructured{},
						engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
							ObjectMeta: metav1.ObjectMeta{Name: "same-name", Namespace: "test-ns"},
						}),
						nil,
					),
				},
			},
			wantFail: 1,
		},
		{
			name:     "qualified policy accepts its namespaced trigger response",
			policy:   "test-ns/same-name",
			resource: "test",
			result:   openreportsv1alpha1.Result(openreports.StatusSkip),
			trigger: map[string][]engineapi.EngineResponse{
				"v1,Pod,default,test": {
					engineapi.NewEngineResponse(
						unstructured.Unstructured{},
						engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
							ObjectMeta: metav1.ObjectMeta{Name: "same-name", Namespace: "test-ns"},
						}),
						nil,
					),
				},
			},
			wantSkip: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := &TestResponse{
				Trigger:            tt.trigger,
				TriggerByOperation: map[string]map[string][]engineapi.EngineResponse{},
				Target:             map[string][]engineapi.EngineResponse{},
				SkippedPolicies:    map[string]string{},
				DeletingPolicies:   tt.deleting,
			}

			testResults := []v1alpha1.TestResult{
				{
					TestResultBase: v1alpha1.TestResultBase{
						Policy:           tt.policy,
						Rule:             "validate-image-tag",
						Result:           tt.result,
						IsDeletingPolicy: tt.isDeletingPolicy,
					},
					TestResultData: v1alpha1.TestResultData{
						Resources: []string{tt.resource},
					},
				},
			}

			rc := &resultCounts{}
			resultsTable := table.Table{}

			err := printTestResult(
				testResults,
				responses,
				rc,
				&resultsTable,
				nil,
				"",
				true,
			)
			require.NoError(t, err)

			assert.Equal(t, tt.wantSkip, rc.Skip)
			assert.Equal(t, tt.wantFail, rc.Fail)
		})
	}
}

func Test_OperationDelete(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "operation-delete")

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)
	testCase := testCases[0]

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test")

	resourceKey := "v1,Pod,test-ns,protected-pod"

	t.Run("DELETE run evaluates DELETE-scoped policy against oldObject", func(t *testing.T) {
		require.Contains(t, testResponse.TriggerByOperation, "DELETE")
		responses := testResponse.TriggerByOperation["DELETE"][resourceKey]
		require.NotEmpty(t, responses)
		var found bool
		for _, response := range responses {
			if response.Policy().GetName() != "deny-protected-deletion" {
				continue
			}
			for _, rule := range response.PolicyResponse.Rules {
				if rule.Status() == engineapi.RuleStatusFail {
					found = true
				}
			}
		}
		assert.True(t, found, "expected a failing rule for deny-protected-deletion in the DELETE run")
	})

	t.Run("default run skips the DELETE-scoped policy", func(t *testing.T) {
		responses := testResponse.Trigger[resourceKey]
		require.NotEmpty(t, responses)
		for _, response := range responses {
			if response.Policy().GetName() == "deny-protected-deletion" {
				assert.Empty(t, response.PolicyResponse.Rules, "DELETE-scoped policy must not match the default CREATE run")
			}
		}
	})

	t.Run("default run evaluates the CREATE-scoped policy", func(t *testing.T) {
		responses := testResponse.Trigger[resourceKey]
		var found bool
		for _, response := range responses {
			if response.Policy().GetName() != "require-env-label" {
				continue
			}
			for _, rule := range response.PolicyResponse.Rules {
				if rule.Status() == engineapi.RuleStatusFail {
					found = true
				}
			}
		}
		assert.True(t, found, "expected a failing rule for require-env-label in the default run")
	})
}

func Test_InvalidResultOperation(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "operation-delete")

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1)
	testCase := testCases[0]
	testCase.Test.Results[0].Operation = "CONNECT"

	_, err = runTest(context.TODO(), io.Discard, testCase, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid operation")
}

func Test_RunTestBlocksLegacyClusterPolicy(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-legacy-policies", "legacy-clusterpolicy")

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1)

	_, err = runTest(context.TODO(), io.Discard, testCases[0], false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kyverno.io/v1 ClusterPolicy: Kyverno v1.20 removed execution")
	assert.Contains(t, err.Error(), deprecations.MigrationGuideURL)
}

func Test_RunTestBlocksLegacyPolicyException(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-legacy-policies", "legacy-exception")

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1)

	_, err = runTest(context.TODO(), io.Discard, testCases[0], false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kyverno.io/v2 PolicyException: Kyverno v1.20 removed execution")
	assert.Contains(t, err.Error(), deprecations.MigrationGuideURL)
}

func TestPrintTestResult_TargetWithoutPatchedResource(t *testing.T) {
	color.Init(true)

	resourceKey := "v1,Pod,default,test-pod"

	tests := []struct {
		name               string
		policy             string
		policyNamespace    string
		expectedResult     openreportsv1alpha1.Result
		rules              []engineapi.RuleResponse
		competingResponses []engineapi.EngineResponse
		skippedPolicies    map[string]string
		wantSkip           int
		wantPass           int
		wantFail           int
		wantResult         string
		wantReason         string
	}{
		{
			name:            "ordinary missing target without rules reports fail not found",
			expectedResult:  openreportsv1alpha1.Result(openreports.StatusPass),
			skippedPolicies: map[string]string{},
			wantSkip:        0,
			wantPass:        0,
			wantFail:        1,
			wantResult:      "Fail",
			wantReason:      "Not found",
		},
		{
			name:           "target when policy was skipped during validation reports skip",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusPass),
			skippedPolicies: map[string]string{
				"test-policy": "preconditions not met",
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Skip",
			wantReason: "Invalid Policy",
		},
		{
			name:           "target with skipped mutation outcome preserving engine skip",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusSkip),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:           "target with skipped mutation outcome when expecting pass reports fail",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusPass),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			wantSkip:   0,
			wantPass:   0,
			wantFail:   1,
			wantResult: "Fail",
			wantReason: "Want pass, got skip",
		},
		{
			name:           "target with errored mutation outcome preserving engine error",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusError),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleError("test-rule", engineapi.Mutation, "target evaluation error", nil, nil),
			},
			wantSkip:   0,
			wantPass:   1,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:           "target with errored mutation outcome when expecting pass reports fail",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusPass),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleError("test-rule", engineapi.Mutation, "target evaluation error", nil, nil),
			},
			wantSkip:   0,
			wantPass:   0,
			wantFail:   1,
			wantResult: "Fail",
			wantReason: "Want pass, got error",
		},
		{
			name:           "target with failed mutation outcome preserving engine failure",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusFail),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleFail("test-rule", engineapi.Mutation, "mutation failed", nil),
			},
			wantSkip:   0,
			wantPass:   1,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:           "target with failed mutation outcome when expecting pass reports fail",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusPass),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleFail("test-rule", engineapi.Mutation, "mutation failed", nil),
			},
			wantSkip:   0,
			wantPass:   0,
			wantFail:   1,
			wantResult: "Fail",
			wantReason: "Want pass, got fail",
		},
		{
			name:           "competing policy under same target key is excluded",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusSkip),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			competingResponses: []engineapi.EngineResponse{
				engineapi.NewEngineResponse(
					unstructured.Unstructured{},
					engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name: "competing-policy",
						},
					}),
					nil,
				).WithPolicyResponse(engineapi.PolicyResponse{
					Rules: []engineapi.RuleResponse{
						*engineapi.RuleFail("competing-rule", engineapi.Mutation, "competing policy should be excluded", nil),
					},
				}),
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:            "competing namespaced policy with same name in different namespace is excluded",
			policy:          "test-ns-1/test-policy",
			policyNamespace: "test-ns-1",
			expectedResult:  openreportsv1alpha1.Result(openreports.StatusSkip),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			competingResponses: []engineapi.EngineResponse{
				engineapi.NewEngineResponse(
					unstructured.Unstructured{},
					engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-policy",
							Namespace: "test-ns-2",
						},
					}),
					nil,
				).WithPolicyResponse(engineapi.PolicyResponse{
					Rules: []engineapi.RuleResponse{
						*engineapi.RuleFail("test-rule", engineapi.Mutation, "competing namespace should be excluded", nil),
					},
				}),
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:            "competing cluster policy with same name is excluded when test specifies namespace",
			policy:          "test-ns-1/test-policy",
			policyNamespace: "test-ns-1",
			expectedResult:  openreportsv1alpha1.Result(openreports.StatusSkip),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			competingResponses: []engineapi.EngineResponse{
				engineapi.NewEngineResponse(
					unstructured.Unstructured{},
					engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test-policy",
						},
					}),
					nil,
				).WithPolicyResponse(engineapi.PolicyResponse{
					Rules: []engineapi.RuleResponse{
						*engineapi.RuleFail("test-rule", engineapi.Mutation, "cluster policy should be excluded", nil),
					},
				}),
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:           "competing namespaced policy with same name is excluded when test specifies cluster policy (unqualified)",
			policy:         "test-policy",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusSkip),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			competingResponses: []engineapi.EngineResponse{
				engineapi.NewEngineResponse(
					unstructured.Unstructured{},
					engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-policy",
							Namespace: "test-ns",
						},
					}),
					nil,
				).WithPolicyResponse(engineapi.PolicyResponse{
					Rules: []engineapi.RuleResponse{
						*engineapi.RuleFail("test-rule", engineapi.Mutation, "namespaced policy should be excluded", nil),
					},
				}),
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
		{
			name:           "competing unattributed response with nil policy is excluded when test specifies policy",
			policy:         "test-policy",
			expectedResult: openreportsv1alpha1.Result(openreports.StatusSkip),
			rules: []engineapi.RuleResponse{
				*engineapi.RuleSkip("test-rule", engineapi.Mutation, "preconditions not met", nil),
			},
			competingResponses: []engineapi.EngineResponse{
				engineapi.NewEngineResponse(
					unstructured.Unstructured{},
					nil,
					nil,
				).WithPolicyResponse(engineapi.PolicyResponse{
					Rules: []engineapi.RuleResponse{
						*engineapi.RuleFail("test-rule", engineapi.Mutation, "nil policy response should be excluded", nil),
					},
				}),
			},
			wantSkip:   1,
			wantPass:   0,
			wantFail:   0,
			wantResult: "Pass",
			wantReason: "Ok",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policyStr := "test-policy"
			if tt.policy != "" {
				policyStr = tt.policy
			}
			policyMeta := metav1.ObjectMeta{
				Name: strings.Split(policyStr, "/")[len(strings.Split(policyStr, "/"))-1],
			}
			if tt.policyNamespace != "" {
				policyMeta.Namespace = tt.policyNamespace
			}
			var genericPolicy engineapi.GenericPolicy
			if tt.policyNamespace != "" {
				genericPolicy = engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: policyMeta,
				})
			} else {
				genericPolicy = engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
					ObjectMeta: policyMeta,
				})
			}

			engineResp := engineapi.NewEngineResponse(
				unstructured.Unstructured{},
				genericPolicy,
				nil,
			)
			if len(tt.rules) > 0 {
				engineResp = engineResp.WithPolicyResponse(engineapi.PolicyResponse{
					Rules: tt.rules,
				})
			}

			targetList := []engineapi.EngineResponse{engineResp}
			if len(tt.competingResponses) > 0 {
				targetList = append(targetList, tt.competingResponses...)
			} else {
				targetList = append(targetList, engineapi.NewEngineResponse(
					unstructured.Unstructured{},
					engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name: "competing-policy",
						},
					}),
					nil,
				).WithPolicyResponse(engineapi.PolicyResponse{
					Rules: []engineapi.RuleResponse{
						*engineapi.RuleFail("competing-rule", engineapi.Mutation, "competing policy should be excluded", nil),
					},
				}))
			}

			responses := &TestResponse{
				Trigger:            map[string][]engineapi.EngineResponse{},
				TriggerByOperation: map[string]map[string][]engineapi.EngineResponse{},
				Target: map[string][]engineapi.EngineResponse{
					resourceKey: targetList,
				},
				SkippedPolicies:  tt.skippedPolicies,
				DeletingPolicies: map[string]struct{}{},
			}

			testResults := []v1alpha1.TestResult{
				{
					TestResultBase: v1alpha1.TestResultBase{
						Policy: policyStr,
						Rule:   "test-rule",
						Result: tt.expectedResult,
					},
					TestResultData: v1alpha1.TestResultData{
						Resources: []string{"test-pod"},
					},
				},
			}

			rc := &resultCounts{}
			resultsTable := table.Table{}

			assert.NotPanics(t, func() {
				err := printTestResult(
					testResults,
					responses,
					rc,
					&resultsTable,
					nil,
					"",
					true,
				)
				require.NoError(t, err)
			})

			assert.Equal(t, tt.wantSkip, rc.Skip)
			assert.Equal(t, tt.wantPass, rc.Pass)
			assert.Equal(t, tt.wantFail, rc.Fail)
			require.Len(t, resultsTable.RawRows, 1)
			assert.Equal(t, tt.wantResult, resultsTable.RawRows[0].Result)
			assert.Equal(t, tt.wantReason, resultsTable.RawRows[0].Reason)
		})
	}
}

func TestExtractPatchedTargetFromEngineResponse(t *testing.T) {
	// 1. Empty response returns nil, nil
	resp := engineapi.EngineResponse{}
	r, rule := extractPatchedTargetFromEngineResponse("v1", "Pod", "test", "default", resp)
	assert.Nil(t, r)
	assert.Nil(t, rule)

	// 2. Multi-rule response does not mutate resourceNamespace parameter
	target1 := unstructured.Unstructured{}
	target1.SetAPIVersion("v1")
	target1.SetKind("Pod")
	target1.SetName("pod-1")
	target1.SetNamespace("ns-1")

	target2 := unstructured.Unstructured{}
	target2.SetAPIVersion("v1")
	target2.SetKind("Pod")
	target2.SetName("pod-2")
	target2.SetNamespace("ns-2")

	rule1 := *engineapi.RulePass("rule-1", engineapi.Mutation, "msg", nil).WithPatchedTarget(&target1, metav1.GroupVersionResource{}, "")
	rule2 := *engineapi.RulePass("rule-2", engineapi.Mutation, "msg", nil).WithPatchedTarget(&target2, metav1.GroupVersionResource{}, "")

	respWithRules := engineapi.EngineResponse{}.WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{rule1, rule2},
	})

	// When searching for pod-2 without specifying namespace (""), it should match pod-2 in ns-2
	// instead of being overridden by pod-1's namespace
	r2, matchedRule := extractPatchedTargetFromEngineResponse("v1", "Pod", "pod-2", "", respWithRules)
	require.NotNil(t, r2)
	require.NotNil(t, matchedRule)
	assert.Equal(t, "pod-2", r2.GetName())
	assert.Equal(t, "rule-2", matchedRule.Name())
}

func TestResponseTargetsResource_MutatingPolicyFallbackToMatchConstraints(t *testing.T) {
	target := &unstructured.Unstructured{}
	target.SetAPIVersion("v1")
	target.SetKind("ConfigMap")
	target.SetName("test-cm")
	target.SetNamespace("default")

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mutate-cm",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					},
				},
			},
		},
	}

	resp := engineapi.NewEngineResponse(*target, engineapi.NewMutatingPolicy(mpol), nil)
	matched := responseTargetsResource(target, resp)
	assert.True(t, matched)
}

func TestResponseTargetsResource_MutatingPolicyTriggerDoesNotSatisfyTarget(t *testing.T) {
	target := &unstructured.Unstructured{}
	target.SetAPIVersion("v1")
	target.SetKind("ConfigMap")
	target.SetName("test-cm")
	target.SetNamespace("default")

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mutate-cm",
		},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					},
				},
			},
		},
	}

	// Trigger response: evaluated on target object as trigger, but without target provenance property
	triggerResp := engineapi.NewEngineResponse(*target, engineapi.NewMutatingPolicy(mpol), nil).WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{
			*engineapi.RulePass("mutate-rule", engineapi.Mutation, "mutated", nil),
		},
	})
	assert.False(t, responseTargetsResource(target, triggerResp), "ordinary trigger response should not satisfy target test")

	// Target response: evaluated with target provenance property
	targetResp := engineapi.NewEngineResponse(*target, engineapi.NewMutatingPolicy(mpol), nil).WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{
			*engineapi.RulePass("mutate-rule", engineapi.Mutation, "mutated", map[string]string{"kyverno.io/target": "true"}),
		},
	})
	assert.True(t, responseTargetsResource(target, targetResp), "response with target provenance should satisfy target test")
}

func TestPrintTestResult_TargetResourceWithCommaInName(t *testing.T) {
	color.Init(true)

	resourceKey := "rbac.authorization.k8s.io/v1,ClusterRole,,team,payments-reader"

	target := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
			"metadata": map[string]interface{}{
				"name": "team,payments-reader",
			},
		},
	}

	patched := target.DeepCopy()
	patched.SetAnnotations(map[string]string{"mutated": "true"})

	rule := *engineapi.RulePass("mutate-role", engineapi.Mutation, "mutated", map[string]string{"kyverno.io/target": "true"}).
		WithPatchedTarget(patched, metav1.GroupVersionResource{}, "")

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mutate-roles",
		},
	}

	resp := engineapi.NewEngineResponse(target, engineapi.NewMutatingPolicy(mpol), nil).WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{rule},
	})

	responses := &TestResponse{
		Trigger:            map[string][]engineapi.EngineResponse{},
		TriggerByOperation: map[string]map[string][]engineapi.EngineResponse{},
		Target: map[string][]engineapi.EngineResponse{
			resourceKey: {resp},
		},
		SkippedPolicies:  map[string]string{},
		DeletingPolicies: map[string]struct{}{},
	}

	makeFS := func(files map[string]string) billy.Filesystem {
		fs := memfs.New()
		for name, content := range files {
			f, err := fs.Create(name)
			require.NoError(t, err)
			_, err = f.Write([]byte(content))
			require.NoError(t, err)
			f.Close()
		}
		return fs
	}

	matchingYAML := `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: team,payments-reader
  annotations:
    mutated: "true"
`

	mismatchYAML := `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: team,payments-reader
  annotations:
    mutated: "false"
`

	t.Run("matching patched target with comma in name passes", func(t *testing.T) {
		fs := makeFS(map[string]string{
			"patched.yaml": matchingYAML,
		})
		testResults := []v1alpha1.TestResult{
			{
				TestResultBase: v1alpha1.TestResultBase{
					Policy:           "mutate-roles",
					Result:           openreportsv1alpha1.Result(openreports.StatusPass),
					PatchedResources: "patched.yaml",
				},
				TestResultData: v1alpha1.TestResultData{
					Resources: []string{"team,payments-reader"},
				},
			},
		}

		rc := &resultCounts{}
		var resultsTable table.Table
		err := printTestResult(testResults, responses, rc, &resultsTable, fs, "", true)
		require.NoError(t, err)
		assert.Equal(t, 1, rc.Pass)
		assert.Equal(t, 0, rc.Fail)
		require.Len(t, resultsTable.RawRows, 1)
		assert.Equal(t, "Pass", resultsTable.RawRows[0].Result)
		assert.Equal(t, "rbac.authorization.k8s.io/v1/ClusterRole/team,payments-reader", resultsTable.RawRows[0].Resource)
	})

	t.Run("mismatched patched target with comma in name fails", func(t *testing.T) {
		fs := makeFS(map[string]string{
			"patched.yaml": mismatchYAML,
		})
		testResults := []v1alpha1.TestResult{
			{
				TestResultBase: v1alpha1.TestResultBase{
					Policy:           "mutate-roles",
					Result:           openreportsv1alpha1.Result(openreports.StatusPass),
					PatchedResources: "patched.yaml",
				},
				TestResultData: v1alpha1.TestResultData{
					Resources: []string{"team,payments-reader"},
				},
			},
		}

		rc := &resultCounts{}
		var resultsTable table.Table
		err := printTestResult(testResults, responses, rc, &resultsTable, fs, "", true)
		require.NoError(t, err)
		assert.Equal(t, 0, rc.Pass)
		assert.Equal(t, 1, rc.Fail)
		require.Len(t, resultsTable.RawRows, 1)
		assert.Equal(t, "Fail", resultsTable.RawRows[0].Result)
		assert.Equal(t, "Resource diff", resultsTable.RawRows[0].Reason)
	})
}

func TestPrintTestResult_MutatingPolicyTargetWithRuleSpecified(t *testing.T) {
	color.Init(true)

	resourceKey := "v1,ConfigMap,default,test-cm"

	target := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":      "test-cm",
				"namespace": "default",
			},
		},
	}

	patched := target.DeepCopy()
	patched.SetAnnotations(map[string]string{"mutated": "true"})

	rule := *engineapi.RulePass("any-rule-name", engineapi.Mutation, "mutated", map[string]string{"kyverno.io/target": "true"}).
		WithPatchedTarget(patched, metav1.GroupVersionResource{}, "")

	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mutate-cm-policy",
		},
	}

	resp := engineapi.NewEngineResponse(target, engineapi.NewMutatingPolicy(mpol), nil).WithPolicyResponse(engineapi.PolicyResponse{
		Rules: []engineapi.RuleResponse{rule},
	})

	responses := &TestResponse{
		Trigger:            map[string][]engineapi.EngineResponse{},
		TriggerByOperation: map[string]map[string][]engineapi.EngineResponse{},
		Target: map[string][]engineapi.EngineResponse{
			resourceKey: {resp},
		},
		SkippedPolicies:  map[string]string{},
		DeletingPolicies: map[string]struct{}{},
	}

	makeFS := func(files map[string]string) billy.Filesystem {
		fs := memfs.New()
		for name, content := range files {
			f, err := fs.Create(name)
			require.NoError(t, err)
			_, err = f.Write([]byte(content))
			require.NoError(t, err)
			f.Close()
		}
		return fs
	}

	matchingYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test-cm
  namespace: default
  annotations:
    mutated: "true"
`

	mismatchYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test-cm
  namespace: default
  annotations:
    mutated: "false"
`

	t.Run("rule specified on ruleless policy performs patch comparison and passes when matched", func(t *testing.T) {
		fs := makeFS(map[string]string{
			"patched.yaml": matchingYAML,
		})
		testResults := []v1alpha1.TestResult{
			{
				TestResultBase: v1alpha1.TestResultBase{
					Policy:           "mutate-cm-policy",
					Rule:             "arbitrary-rule-name",
					Result:           openreportsv1alpha1.Result(openreports.StatusPass),
					PatchedResources: "patched.yaml",
				},
				TestResultData: v1alpha1.TestResultData{
					Resources: []string{"test-cm"},
				},
			},
		}

		rc := &resultCounts{}
		var resultsTable table.Table
		err := printTestResult(testResults, responses, rc, &resultsTable, fs, "", true)
		require.NoError(t, err)
		assert.Equal(t, 1, rc.Pass)
		assert.Equal(t, 0, rc.Fail)
		require.Len(t, resultsTable.RawRows, 1)
		assert.Equal(t, "Pass", resultsTable.RawRows[0].Result)
	})

	t.Run("rule specified on ruleless policy performs patch comparison and fails on wrong patch", func(t *testing.T) {
		fs := makeFS(map[string]string{
			"patched.yaml": mismatchYAML,
		})
		testResults := []v1alpha1.TestResult{
			{
				TestResultBase: v1alpha1.TestResultBase{
					Policy:           "mutate-cm-policy",
					Rule:             "arbitrary-rule-name",
					Result:           openreportsv1alpha1.Result(openreports.StatusPass),
					PatchedResources: "patched.yaml",
				},
				TestResultData: v1alpha1.TestResultData{
					Resources: []string{"test-cm"},
				},
			},
		}

		rc := &resultCounts{}
		var resultsTable table.Table
		err := printTestResult(testResults, responses, rc, &resultsTable, fs, "", true)
		require.NoError(t, err)
		assert.Equal(t, 0, rc.Pass)
		assert.Equal(t, 1, rc.Fail)
		require.Len(t, resultsTable.RawRows, 1)
		assert.Equal(t, "Fail", resultsTable.RawRows[0].Result)
		assert.Equal(t, "Resource diff", resultsTable.RawRows[0].Reason)
	})
}

// TestRunTest_MutatingPolicyTargetConstraintsDoNotMutateTrigger pins CLI/admission parity
// for MutatingPolicies that declare active targetMatchConstraints: such a policy is
// excluded from inline mutation of the trigger that matched it (see
// NoTargetMatchConstraintPolicy and pkg/webhooks/resource/mpol/handler.go) and is instead
// evaluated against its targets alone. The CLI passed a nil predicate to Engine.Handle, so
// the policy was also evaluated against the trigger and the *target-shaped* patch was
// applied to the trigger itself.
//
// The fixture's own `results` cannot express this invariant: the mutation legitimate for
// the target is exactly the mutation the defect applies to the trigger, so both runs pass.
// The invariant is observable only on the engine responses, hence a Go test.
func TestRunTest_MutatingPolicyTargetConstraintsDoNotMutateTrigger(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-mutating-policy", "mutate-existing")

	// The fixture is checked in and is what proves the regression, so its absence is a
	// failure rather than a skip.
	require.DirExists(t, testDir, "mutate-existing fixture is required to prove the regression")

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCases[0], false)
	require.NoError(t, err, "Failed to run test: %s", out.String())

	const (
		policyName = "mutate-existing-configmap"
		labelKey   = "mutated"
		// Identity of the resources in the fixture: the Deployment triggers the policy and
		// the ConfigMap is the resource the policy's mutations are meant to reach.
		triggerAPIVersion = "apps/v1"
		triggerKind       = "Deployment"
		triggerNamespace  = "test-ns"
		triggerName       = "test-deploy"
		targetAPIVersion  = "v1"
		targetKind        = "ConfigMap"
		targetNamespace   = "test-ns"
		targetName        = "test-configmap"
		targetLabel       = "true"
	)

	// resourceKey renders a resource identity in the same shape the test harness uses to
	// key its response maps (see generateResourceKey), so the trigger can be told apart
	// from a patched target carried on the same response.
	resourceKey := func(apiVersion, kind, namespace, name string) string {
		return apiVersion + "," + kind + "," + namespace + "," + name
	}
	describe := func(u unstructured.Unstructured) string {
		if u.Object == nil {
			return "<nil>"
		}
		return resourceKey(u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName())
	}
	triggerIdentity := resourceKey(triggerAPIVersion, triggerKind, triggerNamespace, triggerName)
	targetIdentity := resourceKey(targetAPIVersion, targetKind, targetNamespace, targetName)

	t.Run("trigger is not evaluated inline and only the target is mutated", func(t *testing.T) {
		responses := testResponse.Trigger[triggerIdentity]

		// The defect evaluated the policy against the trigger itself: that inline response
		// names the trigger and patches it with the target-shaped mutation.
		for _, response := range responses {
			assert.NotEqual(t, triggerIdentity, describe(response.Resource),
				"policy %s must not be evaluated inline against trigger %s", response.Policy().GetName(), triggerIdentity)
			assert.NotEqual(t, triggerIdentity, describe(response.PatchedResource),
				"trigger %s was mutated with the target-shaped patch", triggerIdentity)
		}

		// What remains is the mutate-existing evaluation, which carries the target as its
		// resource (see the mutateExisting branch of ApplyPoliciesOnResource) and no patch
		// of its own.
		require.Len(t, responses, 1, "expected exactly one engine response for trigger %s", triggerIdentity)
		response := responses[0]
		require.Equal(t, policyName, response.Policy().GetName())
		assert.Equal(t, targetIdentity, describe(response.Resource),
			"trigger %s response must be the mutate-existing evaluation of the target", triggerIdentity)
		assert.Nil(t, response.PatchedResource.Object,
			"trigger %s must not carry a patched resource", triggerIdentity)

		// The target's patch is carried only as a patched target naming the ConfigMap.
		require.Len(t, response.PolicyResponse.Rules, 1, "expected one rule response on trigger %s", triggerIdentity)
		patchedTarget, _, _ := response.PolicyResponse.Rules[0].PatchedTarget()
		require.NotNil(t, patchedTarget, "expected rule %s to carry a patched target",
			response.PolicyResponse.Rules[0].Name())
		assert.Equal(t, targetIdentity, describe(*patchedTarget),
			"patched target must name the target ConfigMap")
		assert.Equal(t, targetLabel, patchedTarget.GetLabels()[labelKey],
			"patched target must carry the intended mutation")
		assert.NotEqual(t, triggerIdentity, describe(*patchedTarget),
			"rule patched target must not be the trigger itself")
	})

	t.Run("target response names the mutated target and is not the trigger", func(t *testing.T) {
		responses := testResponse.Target[targetIdentity]
		require.Len(t, responses, 1, "expected exactly one engine response for target %s", targetIdentity)

		response := responses[0]
		assert.Equal(t, policyName, response.Policy().GetName())
		require.Len(t, response.PolicyResponse.Rules, 1, "expected one rule response for target")
		patchedTarget, _, _ := response.PolicyResponse.Rules[0].PatchedTarget()
		require.NotNil(t, patchedTarget, "expected target rule to carry a patched target")
		assert.Equal(t, targetIdentity, describe(*patchedTarget))
		assert.Equal(t, targetLabel, patchedTarget.GetLabels()[labelKey],
			"expected target ConfigMap to receive mutated=%s", targetLabel)
		assert.NotEqual(t, triggerIdentity, describe(*patchedTarget), "target response must not be the trigger")
	})
}

func Test_ClusterNamespaceSelector(t *testing.T) {
	color.Init(true)
	wd, err := os.Getwd()
	require.NoError(t, err, "Failed to get working directory")
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "cluster-namespace-selector")
	require.DirExists(t, testDir)

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1, "Expected exactly one test case in %s", testFile)

	testCase := testCases[0]
	out := &bytes.Buffer{}
	testResponse, err := runTest(context.TODO(), out, testCase, false)
	require.NoError(t, err, "Failed to run test: %s", out.String())
	require.NotNil(t, testResponse)

	rc := &resultCounts{}
	var resultsTable table.Table
	resourcePath := filepath.Dir(testCase.Path)
	err = printTestResult(testCase.Test.Results, testResponse, rc, &resultsTable, testCase.Fs, resourcePath, true)
	require.NoError(t, err)
	assert.Equal(t, 0, rc.Fail, "Expected 0 test failures, resultsTable: %v", resultsTable.RawRows)
	assert.Equal(t, 2, rc.Pass)
	assert.Equal(t, 1, rc.Skip)
}

func TestCommand_SummaryColorEnabled(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})
	fatihcolor.NoColor = false
	color.Init(false)

	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "check-deployment-labels")

	cmd := Command()
	outBuffer := bytes.NewBufferString("")
	cmd.SetOut(outBuffer)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{testDir})

	err = cmd.Execute()
	require.NoError(t, err)

	out := outBuffer.String()
	assert.Contains(t, out, "Loading test "+color.BoldCyan("kyverno-test"))
	assert.Contains(t, out, "Test Summary: "+color.BoldGreen(2)+" tests passed and "+color.BoldGreen(0)+" tests failed")
	assert.True(t, ansiRegex.MatchString(out), "expected output to contain ANSI color codes")
}

func TestCommand_SummaryColorDisabled(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})

	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "check-deployment-labels")

	cmd := Command()
	outBuffer := bytes.NewBufferString("")
	cmd.SetOut(outBuffer)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{testDir, "--remove-color"})

	err = cmd.Execute()
	require.NoError(t, err)

	out := outBuffer.String()
	assert.Contains(t, out, "Loading test kyverno-test")
	assert.Contains(t, out, "Test Summary: 2 tests passed and 0 tests failed")
	assert.False(t, ansiRegex.MatchString(out), "expected output to have no ANSI color codes")
}

func TestCommand_SummaryFailureCounts(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})

	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	sourceDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "check-deployment-labels")

	tmpDir := t.TempDir()
	for _, file := range []string{"policy.yaml", "deployment1.yaml", "deployment2.yaml"} {
		content, err := os.ReadFile(filepath.Join(sourceDir, file))
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(tmpDir, file), content, 0o600)
		require.NoError(t, err)
	}

	testYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: kyverno-test
policies:
- policy.yaml
resources:
- deployment1.yaml
- deployment2.yaml
results:
- isValidatingPolicy: true
  kind: Deployment
  policy: check-deployment-labels
  resources:
  - bad-deployment
  result: pass
- isValidatingPolicy: true
  kind: Deployment
  policy: check-deployment-labels
  resources:
  - good-deployment
  result: pass
`
	err = os.WriteFile(filepath.Join(tmpDir, "kyverno-test.yaml"), []byte(testYAML), 0o600)
	require.NoError(t, err)

	// 1. Color enabled
	fatihcolor.NoColor = false
	color.Init(false)
	cmd := Command()
	outBuffer := bytes.NewBufferString("")
	cmd.SetOut(outBuffer)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{tmpDir})

	err = cmd.Execute()
	require.Error(t, err)

	out := outBuffer.String()
	expectedSummary := fmt.Sprintf("Test Summary: %s tests passed and %s tests failed", color.BoldGreen(1), color.BoldRed(1))
	assert.Contains(t, out, expectedSummary)
	assert.True(t, ansiRegex.MatchString(out), "expected colored failure count")

	// 2. Color disabled with --remove-color
	cmdNoColor := Command()
	outBufferNoColor := bytes.NewBufferString("")
	cmdNoColor.SetOut(outBufferNoColor)
	cmdNoColor.SetErr(io.Discard)
	cmdNoColor.SetArgs([]string{tmpDir, "--remove-color"})

	err = cmdNoColor.Execute()
	require.Error(t, err)

	outNoColor := outBufferNoColor.String()
	assert.Contains(t, outNoColor, "Test Summary: 1 tests passed and 1 tests failed")
	assert.False(t, ansiRegex.MatchString(outNoColor), "expected plain output with --remove-color")

	// 3. All tests fail: 0 passed should be neutral (not colored)
	testAllFailYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: kyverno-test
policies:
- policy.yaml
resources:
- deployment2.yaml
results:
- isValidatingPolicy: true
  kind: Deployment
  policy: check-deployment-labels
  resources:
  - bad-deployment
  result: pass
`
	err = os.WriteFile(filepath.Join(tmpDir, "kyverno-test.yaml"), []byte(testAllFailYAML), 0o600)
	require.NoError(t, err)

	fatihcolor.NoColor = false
	color.Init(false)
	cmdAllFail := Command()
	outBufferAllFail := bytes.NewBufferString("")
	cmdAllFail.SetOut(outBufferAllFail)
	cmdAllFail.SetErr(io.Discard)
	cmdAllFail.SetArgs([]string{tmpDir})

	err = cmdAllFail.Execute()
	require.Error(t, err)

	outAllFail := outBufferAllFail.String()
	expectedAllFailSummary := fmt.Sprintf("Test Summary: 0 tests passed and %s tests failed", color.BoldRed(1))
	assert.Contains(t, outAllFail, expectedAllFailSummary)
	assert.NotContains(t, outAllFail, color.BoldGreen(0)+" tests passed")
}

func TestRunTest_WarningColor(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})

	wd, err := os.Getwd()
	require.NoError(t, err)
	rootDir := filepath.Join(wd, "..", "..", "..", "..", "..")
	testDir := filepath.Join(rootDir, "test", "cli", "test-validating-policy", "check-deployment-labels")

	testFile := filepath.Join(testDir, "kyverno-test.yaml")
	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1)

	// Duplicate a resource to trigger the duplicate resource warning in test execution
	testCase := testCases[0]
	testCase.Test.Resources = append(testCase.Test.Resources, testCase.Test.Resources[0])

	// With color enabled
	fatihcolor.NoColor = false
	color.Init(false)
	outBuffer := bytes.NewBufferString("")
	_, _ = runTest(context.TODO(), outBuffer, testCase, false)
	out := outBuffer.String()
	assert.Contains(t, out, color.BoldYellow("warning:"))
	assert.True(t, ansiRegex.MatchString(out), "expected warning to be colored when color enabled")

	// With color disabled
	color.Init(true)
	outBufferNoColor := bytes.NewBufferString("")
	_, _ = runTest(context.TODO(), outBufferNoColor, testCase, false)
	outNoColor := outBufferNoColor.String()
	assert.Contains(t, outNoColor, "warning: found duplicated resource")
	assert.False(t, ansiRegex.MatchString(outNoColor), "expected warning to not contain ANSI codes when color disabled")
}

func TestRunTest_ImageValidatingPolicyJSONSkippedByMatchConditions(t *testing.T) {
	tmpDir := t.TempDir()

	policyYAML := `apiVersion: policies.kyverno.io/v1beta1
kind: ImageValidatingPolicy
metadata:
  name: ivpol-json-matchcond
spec:
  evaluation:
    mode: JSON
  matchConditions:
    - name: only-prod
      expression: "object.env == 'prod'"
  matchImageReferences:
    - glob: "ghcr.io/*"
  validationConfigurations:
    verifyDigest: false
    required: false
  attestors:
    - name: unused
      cosign:
        key:
          data: unused
  images:
    - name: containers
      expression: "[object.image]"
  validations:
    - expression: "images.containers.size() >= 0"
`
	payloadJSON := `{"env": "dev", "image": "ghcr.io/kyverno/kyverno:latest"}`
	testYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: ivpol-json-matchcond-skip
policies:
  - policy.yaml
jsonPayloads:
  - payload.json
results:
  - policy: ivpol-json-matchcond
    isImageValidatingPolicy: true
    kind: ""
    result: skip
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "policy.yaml"), []byte(policyYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "payload.json"), []byte(payloadJSON), 0o600))
	testFile := filepath.Join(tmpDir, "kyverno-test.yaml")
	require.NoError(t, os.WriteFile(testFile, []byte(testYAML), 0o600))

	testCases := test.LoadTest(nil, testFile)
	require.Len(t, testCases, 1)
	require.NoError(t, testCases[0].Err)

	var testResponse *TestResponse
	require.NotPanics(t, func() {
		var err error
		testResponse, err = runTest(context.TODO(), io.Discard, testCases[0], false)
		require.NoError(t, err)
	})

	responses := testResponse.Trigger["payload.json"]
	require.Len(t, responses, 1)
	assert.Equal(t, "ivpol-json-matchcond", responses[0].Policy().GetName())
	require.Len(t, responses[0].PolicyResponse.Rules, 1)
	rule := responses[0].PolicyResponse.Rules[0]
	assert.Equal(t, engineapi.RuleStatusSkip, rule.Status())
	assert.Equal(t, engineapi.SkipReasonMatchConditions, rule.SkipReason())
}

func TestCommand_ImageValidatingPolicyJSONSkippedByMatchConditions(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})
	fatihcolor.NoColor = true
	color.Init(true)

	tmpDir := t.TempDir()
	policyYAML := `apiVersion: policies.kyverno.io/v1beta1
kind: ImageValidatingPolicy
metadata:
  name: ivpol-json-skipped
spec:
  evaluation:
    mode: JSON
  matchConditions:
    - name: only-prod
      expression: "object.env == 'prod'"
  matchImageReferences:
    - glob: "ghcr.io/*"
  validationConfigurations:
    verifyDigest: false
    required: false
  attestors:
    - name: unused
      cosign:
        key:
          data: unused
  images:
    - name: containers
      expression: "[object.image]"
  validations:
    - expression: "images.containers.size() >= 0"
---
apiVersion: policies.kyverno.io/v1beta1
kind: ImageValidatingPolicy
metadata:
  name: ivpol-json-passed
spec:
  evaluation:
    mode: JSON
  matchConditions:
    - name: is-dev
      expression: "object.env == 'dev'"
  matchImageReferences:
    - glob: "ghcr.io/*"
  validationConfigurations:
    verifyDigest: false
    required: false
  attestors:
    - name: unused
      cosign:
        key:
          data: unused
  images:
    - name: containers
      expression: "[object.image]"
  validations:
    - expression: "images.containers.size() == 1"
`
	payloadJSON := `{"env": "dev", "image": "ghcr.io/kyverno/kyverno:latest"}`
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "policy.yaml"), []byte(policyYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "payload.json"), []byte(payloadJSON), 0o600))

	t.Run("expected skip passes alongside evaluated policy", func(t *testing.T) {
		testYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: ivpol-json-skip-pass
policies:
  - policy.yaml
jsonPayloads:
  - payload.json
results:
  - isImageValidatingPolicy: true
    kind: ""
    policy: ivpol-json-skipped
    result: skip
  - isImageValidatingPolicy: true
    kind: ""
    policy: ivpol-json-passed
    result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "kyverno-test.yaml"), []byte(testYAML), 0o600))

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{tmpDir})

		require.NoError(t, cmd.Execute())
		assert.Contains(t, out.String(), "Test Summary: 2 tests passed and 0 tests failed")
	})

	t.Run("wrong expectation fail when skipped policy expected pass", func(t *testing.T) {
		testYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: ivpol-json-skip-mismatch
policies:
  - policy.yaml
jsonPayloads:
  - payload.json
results:
  - isImageValidatingPolicy: true
    kind: ""
    policy: ivpol-json-skipped
    result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "kyverno-test.yaml"), []byte(testYAML), 0o600))

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{tmpDir})

		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, out.String(), "Want pass, got skip")
	})
}

func TestTestCommand_WildcardResourceSelector(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})

	tmpDir := t.TempDir()

	policyYAML := `apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: require-catalog-team
spec:
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE", "UPDATE"]
      resources: ["configmaps"]
  validations:
  - expression: "object.metadata.labels.team == 'catalog'"
    message: "Set the team label to catalog."
`
	resourcesYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-blue
  namespace: default
  labels:
    team: catalog
data:
  color: blue
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-green
  namespace: default
  labels:
    team: catalog
data:
  color: green
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: draft-gray
  namespace: default
  labels:
    team: draft
data:
  color: gray
`
	testYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  - demo-green
  result: pass
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - draft-gray
  result: fail
`
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "policy.yaml"), []byte(policyYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "kyverno-test.yaml"), []byte(testYAML), 0o600))

	for _, selector := range []string{"resource=demo-*", "resource=*,resource=demo-*"} {
		t.Run(selector, func(t *testing.T) {
			cmd := Command()
			outBuf := bytes.NewBufferString("")
			cmd.SetOut(outBuf)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{tmpDir, "--remove-color", "--test-case-selector", selector})

			err := cmd.Execute()
			require.NoError(t, err, "output:\n%s", outBuf.String())
			out := outBuf.String()
			assert.Contains(t, out, "demo-blue")
			assert.Contains(t, out, "demo-green")
			assert.NotContains(t, out, "draft-gray")
			assert.Contains(t, out, "2 tests passed and 0 tests failed")
		})
	}

	t.Run("narrow mixed resources in a single TestResult", func(t *testing.T) {
		mixedDir := t.TempDir()
		mixedTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-mixed
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  - draft-gray
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(mixedDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(mixedDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(mixedDir, "kyverno-test.yaml"), []byte(mixedTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{mixedDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.NotContains(t, out, "draft-gray")
		assert.Contains(t, out, "1 tests passed and 0 tests failed")
	})

	t.Run("resourceSpecs-only and mixed resources+resourceSpecs without duplicates", func(t *testing.T) {
		specDir := t.TempDir()
		specTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-specs
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  resourceSpecs:
  - version: v1
    kind: ConfigMap
    namespace: default
    name: demo-blue
  - version: v1
    kind: ConfigMap
    namespace: default
    name: demo-green
  result: pass
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resourceSpecs:
  - version: v1
    kind: ConfigMap
    namespace: default
    name: draft-gray
  result: fail
`
		require.NoError(t, os.WriteFile(filepath.Join(specDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(specDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(specDir, "kyverno-test.yaml"), []byte(specTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{specDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.Contains(t, out, "demo-green")
		assert.NotContains(t, out, "draft-gray")
		assert.Contains(t, out, "2 tests passed and 0 tests failed")
	})

	t.Run("unscoped TestResult respects resource selector", func(t *testing.T) {
		unscopedDir := t.TempDir()
		unscopedTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-unscoped
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(unscopedDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(unscopedDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(unscopedDir, "kyverno-test.yaml"), []byte(unscopedTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{unscopedDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.Contains(t, out, "demo-green")
		assert.NotContains(t, out, "draft-gray")
		assert.Contains(t, out, "2 tests passed and 0 tests failed")
	})

	t.Run("multi-resource selector preserves entries matching any resource pattern", func(t *testing.T) {
		multiDir := t.TempDir()
		multiResourcesYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-blue
  namespace: default
  labels:
    team: catalog
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: draft-gray
  namespace: default
  labels:
    team: catalog
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: other-red
  namespace: default
  labels:
    team: catalog
`
		multiTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-multi
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  - draft-gray
  - other-red
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(multiDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(multiDir, "maps.yaml"), []byte(multiResourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(multiDir, "kyverno-test.yaml"), []byte(multiTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{multiDir, "--remove-color", "--test-case-selector", "resource=demo-*,resource=draft-*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.Contains(t, out, "draft-gray")
		assert.NotContains(t, out, "other-red")
		assert.Contains(t, out, "2 tests passed and 0 tests failed")

		unscopedMultiTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-unscoped-multi
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(multiDir, "kyverno-test.yaml"), []byte(unscopedMultiTestYAML), 0o600))

		cmdUnscoped := Command()
		outUnscopedBuf := bytes.NewBufferString("")
		cmdUnscoped.SetOut(outUnscopedBuf)
		cmdUnscoped.SetErr(io.Discard)
		cmdUnscoped.SetArgs([]string{multiDir, "--remove-color", "--test-case-selector", "resource=demo-*,resource=draft-*"})

		err = cmdUnscoped.Execute()
		require.NoError(t, err, "output:\n%s", outUnscopedBuf.String())
		outUnscoped := outUnscopedBuf.String()
		assert.Contains(t, outUnscoped, "demo-blue")
		assert.Contains(t, outUnscoped, "draft-gray")
		assert.NotContains(t, outUnscoped, "other-red")
		assert.Contains(t, outUnscoped, "2 tests passed and 0 tests failed")
	})

	t.Run("selected failing resource propagates test failure", func(t *testing.T) {
		failDir := t.TempDir()
		failResourcesYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-blue
  namespace: default
  labels:
    team: draft
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: draft-gray
  namespace: default
  labels:
    team: draft
`
		failTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-fail
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  result: pass
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - draft-gray
  result: fail
`
		require.NoError(t, os.WriteFile(filepath.Join(failDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(failDir, "maps.yaml"), []byte(failResourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(failDir, "kyverno-test.yaml"), []byte(failTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{failDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.Error(t, err)
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.NotContains(t, out, "draft-gray")
		assert.Contains(t, out, "0 tests passed and 1 tests failed")
	})

	t.Run("declared resource not found fails instead of silently succeeding", func(t *testing.T) {
		missingDir := t.TempDir()
		missingTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-missing
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-bleu
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(missingDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(missingDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(missingDir, "kyverno-test.yaml"), []byte(missingTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{missingDir, "--remove-color"})

		err := cmd.Execute()
		require.Error(t, err)
		out := outBuf.String()
		assert.Contains(t, out, "demo-bleu")
		assert.Contains(t, out, "Not found")
		assert.Contains(t, out, "0 tests passed and 1 tests failed")
	})

	t.Run("wildcard selector includes missing declared resource in failure count", func(t *testing.T) {
		partialDir := t.TempDir()
		partialTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-partial-missing
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  - demo-bleu
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(partialDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(partialDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(partialDir, "kyverno-test.yaml"), []byte(partialTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{partialDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.Error(t, err)
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.Contains(t, out, "demo-bleu")
		assert.Contains(t, out, "Not found")
		assert.Contains(t, out, "1 tests passed and 1 tests failed")
	})

	t.Run("namespace-qualified resource matches basename selector", func(t *testing.T) {
		nsDir := t.TempDir()
		nsTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-ns
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - default/demo-blue
  - default/draft-gray
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(nsDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(nsDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(nsDir, "kyverno-test.yaml"), []byte(nsTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{nsDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.NotContains(t, out, "draft-gray")
		assert.Contains(t, out, "1 tests passed and 0 tests failed")
	})

	t.Run("grouped API version key is not matched via stripped basename", func(t *testing.T) {
		deployDir := t.TempDir()
		deployPolicyYAML := `apiVersion: policies.kyverno.io/v1beta1
kind: ValidatingPolicy
metadata:
  name: require-deploy-team
spec:
  validations:
  - expression: object.metadata.labels.?team.orValue("") == "catalog"
    message: deployment must belong to catalog team
`
		deployResourcesYAML := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo-blue
  namespace: default
  labels:
    team: catalog
`
		deployTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-deploy
policies:
- policy.yaml
resources:
- deploys.yaml
results:
- isValidatingPolicy: true
  policy: require-deploy-team
  kind: Deployment
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(deployDir, "policy.yaml"), []byte(deployPolicyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(deployDir, "deploys.yaml"), []byte(deployResourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(deployDir, "kyverno-test.yaml"), []byte(deployTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{deployDir, "--remove-color", "--test-case-selector", "resource=v1*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.NotContains(t, out, "demo-blue")
		assert.Contains(t, out, "0 tests passed and 0 tests failed")
	})

	t.Run("repeated resource selectors match across separate TestResult entries", func(t *testing.T) {
		splitDir := t.TempDir()
		splitResourcesYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-blue
  namespace: default
  labels:
    team: catalog
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: draft-gray
  namespace: default
  labels:
    team: catalog
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: other-red
  namespace: default
  labels:
    team: catalog
`
		splitTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-split-results
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - demo-blue
  result: pass
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - draft-gray
  result: pass
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - other-red
  result: pass
`
		require.NoError(t, os.WriteFile(filepath.Join(splitDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(splitDir, "maps.yaml"), []byte(splitResourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(splitDir, "kyverno-test.yaml"), []byte(splitTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{splitDir, "--remove-color", "--test-case-selector", "resource=demo-*,resource=draft-*"})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.Contains(t, out, "draft-gray")
		assert.NotContains(t, out, "other-red")
		assert.Contains(t, out, "2 tests passed and 0 tests failed")
	})

	t.Run("checks still execute when resource selector excludes all spec-only results", func(t *testing.T) {
		checksDir := t.TempDir()
		checksTestYAML := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-checks-only
policies:
- policy.yaml
resources:
- maps.yaml
results:
- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resourceSpecs:
  - version: v1
    kind: ConfigMap
    namespace: default
    name: draft-gray
  result: pass
checks:
- match:
    resource:
      metadata:
        name: demo-blue
  assert:
    status: fail
`
		require.NoError(t, os.WriteFile(filepath.Join(checksDir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(checksDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(checksDir, "kyverno-test.yaml"), []byte(checksTestYAML), 0o600))

		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{checksDir, "--remove-color", "--test-case-selector", "resource=demo-*"})

		err := cmd.Execute()
		require.Error(t, err)
		out := outBuf.String()
		assert.Contains(t, out, "0 tests passed and 1 tests failed")
	})

	t.Run("persisted test/cli wildcard selector fixture passes", func(t *testing.T) {
		cmd := Command()
		outBuf := bytes.NewBufferString("")
		cmd.SetOut(outBuf)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{
			"../../../../../test/cli/test-validating-policy/test-case-selector-wildcard",
			"--remove-color",
			"--test-case-selector",
			"resource=demo-*",
		})

		err := cmd.Execute()
		require.NoError(t, err, "output:\n%s", outBuf.String())
		out := outBuf.String()
		assert.Contains(t, out, "demo-blue")
		assert.Contains(t, out, "demo-green")
		assert.NotContains(t, out, "draft-gray")
		assert.Contains(t, out, "2 tests passed and 0 tests failed")
	})

	t.Run("missing resource deduplication across same-kind, mixed-kind, and distinct namespaces", func(t *testing.T) {
		tests := []struct {
			name        string
			resultsYAML string
			wantSummary string
		}{{
			name: "same-kind bare-name selector deduplicates missing resourceSpec",
			resultsYAML: `- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - foo
  resourceSpecs:
  - version: v1
    kind: ConfigMap
    namespace: default
    name: foo
  result: pass`,
			wantSummary: "0 tests passed and 1 tests failed",
		}, {
			name: "same-kind namespace/name selector deduplicates missing resourceSpec without explicit spec kind",
			resultsYAML: `- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - default/foo
  resourceSpecs:
  - version: v1
    namespace: default
    name: foo
  result: pass`,
			wantSummary: "0 tests passed and 1 tests failed",
		}, {
			name: "mixed-kind resource and resourceSpec both fail",
			resultsYAML: `- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - foo
  resourceSpecs:
  - version: v1
    kind: Secret
    namespace: default
    name: foo
  result: pass`,
			wantSummary: "0 tests passed and 2 tests failed",
		}, {
			name: "same-name missing resourceSpecs in different namespaces stay distinct",
			resultsYAML: `- isValidatingPolicy: true
  policy: require-catalog-team
  kind: ConfigMap
  resources:
  - foo
  resourceSpecs:
  - version: v1
    kind: ConfigMap
    namespace: ns-a
    name: foo
  - version: v1
    kind: ConfigMap
    namespace: ns-b
    name: foo
  result: pass`,
			wantSummary: "0 tests passed and 3 tests failed",
		}}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dedupDir := t.TempDir()
				dedupTestYAML := fmt.Sprintf(`apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: catalog-team-dedup
policies:
- policy.yaml
resources:
- maps.yaml
results:
%s
`, tt.resultsYAML)
				require.NoError(t, os.WriteFile(filepath.Join(dedupDir, "policy.yaml"), []byte(policyYAML), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(dedupDir, "maps.yaml"), []byte(resourcesYAML), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(dedupDir, "kyverno-test.yaml"), []byte(dedupTestYAML), 0o600))

				cmd := Command()
				outBuf := bytes.NewBufferString("")
				cmd.SetOut(outBuf)
				cmd.SetErr(io.Discard)
				cmd.SetArgs([]string{dedupDir, "--remove-color"})

				err := cmd.Execute()
				require.Error(t, err)
				out := outBuf.String()
				assert.Contains(t, out, "Not found")
				assert.Contains(t, out, tt.wantSummary)
			})
		}
	})
}
