package kyvernopolicies_test

// Render tests for the kyverno-policies chart.
//
// These tests run `helm template` against this chart and assert the
// ValidatingPolicies it renders. They are skipped when the helm binary is
// not on PATH, for local runs without helm. The unit-test CI job installs
// helm (see .github/workflows/check-unit-tests.yaml), so they run in PR CI;
// the chart-testing (ct lint) job renders the chart but asserts nothing
// about the rendered values.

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
		if name == "disallow-privileged-containers" {
			assert.Equal(t, []string{"pods", "pods/ephemeralcontainers"}, matchResources(t, spec), "%s: matchConstraints must cover the pods/ephemeralcontainers subresource", name)
		} else {
			assert.Equal(t, []string{"pods"}, matchResources(t, spec), "%s: matchConstraints must stay pods-only", name)
		}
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

func matchResources(t *testing.T, spec map[string]any) []string {
	t.Helper()
	matchConstraints, ok := spec["matchConstraints"].(map[string]any)
	require.True(t, ok, "expected spec.matchConstraints to be set")
	rules, ok := matchConstraints["resourceRules"].([]any)
	require.True(t, ok, "expected spec.matchConstraints.resourceRules to be a list")
	require.Len(t, rules, 1, "expected exactly one resource rule")
	rule, ok := rules[0].(map[string]any)
	require.True(t, ok, "expected resource rule to be an object")
	raw, ok := rule["resources"].([]any)
	require.True(t, ok, "expected resource rule resources to be a list")
	resources := make([]string, 0, len(raw))
	for _, r := range raw {
		s, ok := r.(string)
		require.True(t, ok, "expected resource entries to be strings")
		resources = append(resources, s)
	}
	return resources
}
