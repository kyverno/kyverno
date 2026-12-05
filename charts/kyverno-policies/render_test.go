package kyvernopolicies_test

// Render tests for the kyverno-policies chart.
//
// These tests run `helm template` against this chart and assert the
// ValidatingPolicies it renders. They are skipped when the helm binary is
// not on PATH: the unit-test CI job (make test-unit) does not install helm,
// helm is only installed for the chart-testing (ct lint) job, which renders
// the chart but asserts nothing about the rendered values. To run them in
// CI the unit-tests workflow would need helm installed; until then they run
// wherever helm is available (for example a developer machine).

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// pssBaselineVAPPolicies are the PSS Baseline policies for which this chart
// enables native ValidatingAdmissionPolicy generation (see #18509).
var pssBaselineVAPPolicies = []string{
	"disallow-privileged-containers",
	"disallow-host-path",
	"disallow-host-namespaces",
}

func helmTemplate(t *testing.T, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not on PATH, skipping chart render test")
	}
	cmdArgs := append([]string{"template", "kyverno-policies", ".", "--kube-version", "1.34.0"}, args...)
	out, err := exec.Command("helm", cmdArgs...).CombinedOutput()
	require.NoError(t, err, "helm template failed: %s", string(out))
	return string(out)
}

func renderedPolicies(t *testing.T, args ...string) map[string]map[string]any {
	t.Helper()
	policies := map[string]map[string]any{}
	for _, doc := range strings.Split(helmTemplate(t, args...), "\n---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var obj map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(doc), &obj))
		if obj["kind"] != "ValidatingPolicy" {
			continue
		}
		meta, ok := obj["metadata"].(map[string]any)
		require.True(t, ok, "rendered ValidatingPolicy has no metadata")
		name, _ := meta["name"].(string)
		require.NotEmpty(t, name, "rendered ValidatingPolicy has no name")
		policies[name] = obj
	}
	return policies
}

func specOf(t *testing.T, policies map[string]map[string]any, name string) map[string]any {
	t.Helper()
	policy, ok := policies[name]
	require.True(t, ok, "expected rendered policy %s", name)
	spec, ok := policy["spec"].(map[string]any)
	require.True(t, ok, "policy %s has no spec", name)
	return spec
}

func autogenFlags(t *testing.T, spec map[string]any) (podControllersEnabled, vapEnabled any) {
	t.Helper()
	autogen, ok := spec["autogen"].(map[string]any)
	require.True(t, ok, "expected spec.autogen to be set")
	podControllers, ok := autogen["podControllers"].(map[string]any)
	require.True(t, ok, "expected spec.autogen.podControllers to be set")
	vap, ok := autogen["validatingAdmissionPolicy"].(map[string]any)
	require.True(t, ok, "expected spec.autogen.validatingAdmissionPolicy to be set")
	return podControllers["enabled"], vap["enabled"]
}

func validationActions(t *testing.T, spec map[string]any) []string {
	t.Helper()
	raw, ok := spec["validationActions"].([]any)
	require.True(t, ok, "expected spec.validationActions to be a list")
	actions := make([]string, 0, len(raw))
	for _, action := range raw {
		s, ok := action.(string)
		require.True(t, ok, "expected spec.validationActions entries to be strings")
		actions = append(actions, s)
	}
	return actions
}

func TestRenderPSSBaselineVAPPolicies(t *testing.T) {
	policies := renderedPolicies(t)
	for _, name := range pssBaselineVAPPolicies {
		spec := specOf(t, policies, name)
		podControllersEnabled, vapEnabled := autogenFlags(t, spec)
		assert.Equal(t, false, podControllersEnabled, "%s: autogen.podControllers.enabled", name)
		assert.Equal(t, true, vapEnabled, "%s: autogen.validatingAdmissionPolicy.enabled", name)
		assert.Equal(t, []string{"Audit"}, validationActions(t, spec), "%s: validationActions with default validationFailureAction=Audit", name)
	}
	// The remaining Baseline policies must be untouched: no VAP generation.
	for name := range policies {
		if slices.Contains(pssBaselineVAPPolicies, name) {
			continue
		}
		spec := specOf(t, policies, name)
		if autogen, ok := spec["autogen"].(map[string]any); ok {
			if vap, ok := autogen["validatingAdmissionPolicy"].(map[string]any); ok {
				assert.NotEqual(t, true, vap["enabled"], "%s: VAP generation must stay disabled", name)
			}
		}
	}
}

func TestRenderPSSBaselineVAPPoliciesEnforce(t *testing.T) {
	policies := renderedPolicies(t, "--set", "validationFailureAction=Enforce")
	for _, name := range pssBaselineVAPPolicies {
		spec := specOf(t, policies, name)
		podControllersEnabled, vapEnabled := autogenFlags(t, spec)
		assert.Equal(t, false, podControllersEnabled, "%s: autogen.podControllers.enabled", name)
		assert.Equal(t, true, vapEnabled, "%s: autogen.validatingAdmissionPolicy.enabled", name)
		assert.Equal(t, []string{"Deny"}, validationActions(t, spec), "%s: validationActions with validationFailureAction=Enforce", name)
	}
}

func TestRenderPSSBaselineVAPPoliciesPerPolicyEnforce(t *testing.T) {
	policies := renderedPolicies(t, "--set", "validationFailureActionByPolicy.disallow-host-path=Enforce")
	assert.Equal(t, []string{"Deny"}, validationActions(t, specOf(t, policies, "disallow-host-path")), "disallow-host-path: validationActions with per-policy Enforce override")
	assert.Equal(t, []string{"Audit"}, validationActions(t, specOf(t, policies, "disallow-privileged-containers")), "disallow-privileged-containers: validationActions stays Audit")
	assert.Equal(t, []string{"Audit"}, validationActions(t, specOf(t, policies, "disallow-host-namespaces")), "disallow-host-namespaces: validationActions stays Audit")
}
