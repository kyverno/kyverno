package autogen

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	"k8s.io/apimachinery/pkg/util/sets"
)

const podLabelsMutation = `Object{metadata: Object.metadata{labels: {'checked': 'true'}}}`

// TestAutogenBareBuiltInConvertibleApplyConfiguration verifies that a convertible
// ApplyConfiguration on a bare built-in controller (deployments) is correctly
// wrapped for the pod template under AutogenDefaults, rewriting variables and
// match conditions as selectors.
func TestAutogenBareBuiltInConvertibleApplyConfiguration(t *testing.T) {
	policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
		{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{spec: Object.spec{containers: []}}`}},
	})
	policy.Spec.Variables = []admissionregistrationv1.Variable{{Name: "podLabels", Expression: podLabelsMutation}}
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "check", Expression: `object.spec.containers.size() > 0`}}
	inputCopy := policy.DeepCopy()

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
	assert.NotContains(t, result, ExtractionReplacementsRef, "convertible mutation must stay under AutogenDefaults")

	generated := result[autogen.AutogenDefaults]
	assert.Equal(t, []policiesv1beta1.Target{{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment"}}, generated.Targets)

	require.Len(t, generated.Spec.Mutations, 1)
	assert.Contains(t, generated.Spec.Mutations[0].ApplyConfiguration.Expression, "Object.spec.template.spec{")

	require.Len(t, generated.Spec.Variables, 1)
	assert.Contains(t, generated.Spec.Variables[0].Expression, "Object.spec.template.metadata{")

	require.Len(t, generated.Spec.MatchConditions, 1)
	assert.Equal(t, `object.spec.template.spec.containers.size() > 0`, generated.Spec.MatchConditions[0].Expression)

	assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
}

// When a bare built-in controller encounters an unconvertible ApplyConfiguration
// mutation, it must fall back to ExtractionReplacementsRef. Emitting an
// unrewritten Pod-shaped mutation or match condition under AutogenDefaults or
// AutogenCronjobs would evaluate directly against the workload root and fail
// admission. The conversion is atomic: variables, match conditions, and mutations
// are rolled back to the original spec without partial rewriting.
func TestAutogenBareBuiltInFallsBackToExtractionOnUnconvertibleMutation(t *testing.T) {
	for _, tt := range []struct {
		name       string
		controller string
		target     policiesv1beta1.Target
		mutations  []admissionregistrationv1alpha1.Mutation
	}{
		{
			name:       "deployments: unsupported mutation first",
			controller: "deployments",
			target:     policiesv1beta1.Target{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment"},
			mutations: []admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `variables.podPatch`}},
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: podLabelsMutation}},
			},
		},
		{
			name:       "deployments: unsupported mutation last (atomic rollback)",
			controller: "deployments",
			target:     policiesv1beta1.Target{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment"},
			mutations: []admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: podLabelsMutation}},
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `variables.podPatch`}},
			},
		},
		{
			name:       "cronjobs: unsupported mutation first",
			controller: "cronjobs",
			target:     policiesv1beta1.Target{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob"},
			mutations: []admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `variables.podPatch`}},
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: podLabelsMutation}},
			},
		},
		{
			name:       "cronjobs: unsupported mutation last (atomic rollback)",
			controller: "cronjobs",
			target:     policiesv1beta1.Target{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob"},
			mutations: []admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: podLabelsMutation}},
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `variables.podPatch`}},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := newMutatingPolicyForController([]string{tt.controller}, tt.mutations)
			policy.Spec.Variables = []admissionregistrationv1.Variable{{Name: "podPatch", Expression: `Object{spec: Object.spec{containers: []}}`}}
			policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "check", Expression: `object.spec.containers.size() > 0`}}
			inputCopy := policy.DeepCopy()

			result, err := Autogen(policy)
			require.NoError(t, err)
			require.Contains(t, result, autogen.ExtractionReplacementsRef, "got refs %v", sets.List(sets.KeySet(result)))
			assert.NotContains(t, result, autogen.AutogenDefaults, "no raw Pod-shaped mutation or condition under AutogenDefaults")
			assert.NotContains(t, result, autogen.AutogenCronjobs, "no raw Pod-shaped mutation or condition under AutogenCronjobs")

			generated := result[autogen.ExtractionReplacementsRef]
			assert.Equal(t, []policiesv1beta1.Target{tt.target}, generated.Targets)

			// No partially converted spec: every expression is the original,
			// Pod-shaped one, and nothing was rewritten to the template.
			require.Len(t, generated.Spec.Variables, 1)
			assert.Equal(t, `Object{spec: Object.spec{containers: []}}`, generated.Spec.Variables[0].Expression)

			require.Len(t, generated.Spec.MatchConditions, 1)
			assert.Equal(t, `object.spec.containers.size() > 0`, generated.Spec.MatchConditions[0].Expression)

			require.Len(t, generated.Spec.Mutations, len(tt.mutations))
			for i, mutation := range tt.mutations {
				assert.Equal(t, mutation.ApplyConfiguration.Expression, generated.Spec.Mutations[i].ApplyConfiguration.Expression)
				assert.NotContains(t, generated.Spec.Mutations[i].ApplyConfiguration.Expression, "spec.template")
				assert.NotContains(t, generated.Spec.Mutations[i].ApplyConfiguration.Expression, "spec.jobTemplate")
			}
			assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
		})
	}
}

// templateJSONPatch is the JSONPatch expression autogen generates for config.
func templateJSONPatch(expression, config string) string {
	return string(autogen.ApplyMutatingJSONPatchCEL([]byte(expression), config))
}

// A JSONPatch on a bare built-in name keeps the target built-in, and its
// pointers are moved to the pod template instead of patching the workload.
func TestAutogenBareBuiltInJSONPatchMovesToTemplate(t *testing.T) {
	expression := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
	policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
		{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: expression}},
	})

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
	assert.NotContains(t, result, ExtractionReplacementsRef)

	generated := result[autogen.AutogenDefaults]
	require.Len(t, generated.Spec.Mutations, 1)
	require.NotNil(t, generated.Spec.Mutations[0].JSONPatch)
	assert.Equal(t, templateJSONPatch(expression, autogen.AutogenDefaults), generated.Spec.Mutations[0].JSONPatch.Expression)
}

// A JSONPatch that declares object or oldObject as a local cannot have its
// selectors moved safely, so the target falls back to extraction mode with its
// original spec instead of reading the local as the pod template.
func TestAutogenJSONPatchBindingObjectLocallyFallsBack(t *testing.T) {
	expression := `[{'spec': {'image': 'nginx'}}].map(object, JSONPatch{op: "add", path: "/metadata/labels/image", value: object.spec.image})`
	policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
		{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: expression}},
	})

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, result, ExtractionReplacementsRef, "got refs %v", sets.List(sets.KeySet(result)))
	assert.NotContains(t, result, autogen.AutogenDefaults)
	assert.Equal(t, expression, result[ExtractionReplacementsRef].Spec.Mutations[0].JSONPatch.Expression)

	reason, ok := convertPodToTemplate(policy.Spec.DeepCopy(), autogen.AutogenDefaults)
	assert.False(t, ok)
	assert.Contains(t, reason, "binds object or oldObject locally")
}

// A variable a JSONPatch reads, directly or through another variable, is
// rewritten the same way as the patch, so one that declares object locally
// sends the target to extraction mode with its original spec too.
func TestAutogenJSONPatchVariableBindingObjectLocallyFallsBack(t *testing.T) {
	localPatches := `[{'spec': {'image': 'nginx'}}].map(object, JSONPatch{op: "add", path: "/metadata/labels/image", value: object.spec.image})`
	tests := []struct {
		name      string
		variables []admissionregistrationv1.Variable
		patch     string
	}{{
		name:      "read directly",
		variables: []admissionregistrationv1.Variable{{Name: "patches", Expression: localPatches}},
		patch:     `variables.patches`,
	}, {
		name: "read through another variable",
		variables: []admissionregistrationv1.Variable{
			{Name: "patches", Expression: localPatches},
			{Name: "all", Expression: `variables.patches + []`},
		},
		patch: `variables.all`,
	}, {
		name: "bound with cel.bind",
		variables: []admissionregistrationv1.Variable{
			{Name: "image", Expression: `cel.bind(object, {'spec': {'image': 'nginx'}}, object.spec.image)`},
		},
		patch: `[JSONPatch{op: "add", path: "/metadata/labels/image", value: variables.image}]`,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := newMutatingPolicyForController([]string{"deployments.v1.apps"}, []admissionregistrationv1alpha1.Mutation{
				{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: tt.patch}},
			})
			policy.Spec.Variables = tt.variables

			result, err := Autogen(policy)
			require.NoError(t, err)
			require.Contains(t, result, ExtractionReplacementsRef, "got refs %v", sets.List(sets.KeySet(result)))
			assert.NotContains(t, result, autogen.AutogenDefaults)
			assert.Equal(t, tt.variables, result[ExtractionReplacementsRef].Spec.Variables)

			reason, ok := convertPodToTemplate(policy.Spec.DeepCopy(), autogen.AutogenDefaults)
			assert.False(t, ok)
			assert.Contains(t, reason, "binds object or oldObject locally")
		})
	}
}

// A variable no JSONPatch reads does not decide the JSONPatch fallback.
func TestAutogenJSONPatchIgnoresUnreadVariableBindingObjectLocally(t *testing.T) {
	jsonPatch := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
	policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
		{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: jsonPatch}},
	})
	policy.Spec.Variables = []admissionregistrationv1.Variable{{Name: "unused", Expression: `[1].map(object, object + 1)`}}

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
	assert.NotContains(t, result, ExtractionReplacementsRef)
}

// A supported pod-shaped mutation next to a JSONPatch keeps the bare target in
// built-in mode: the ApplyConfiguration is wrapped for the pod template, the
// JSONPatch pointers are moved to it, and the policy never moves to
// extraction mode. Variables and match conditions are rewritten as selectors
// for the template.
func TestAutogenBareBuiltInMixedMutationsStayConverted(t *testing.T) {
	jsonPatch := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
	policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
		{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{spec: Object.spec{containers: []}}`}},
		{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: jsonPatch}},
	})
	policy.Spec.Variables = []admissionregistrationv1.Variable{{Name: "podPatch", Expression: podLabelsMutation}}
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "check", Expression: `object.spec.containers.size() > 0`}}
	inputCopy := policy.DeepCopy()

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
	assert.NotContains(t, result, ExtractionReplacementsRef)

	generated := result[autogen.AutogenDefaults]
	require.Len(t, generated.Spec.Mutations, 2)
	assert.Contains(t, generated.Spec.Mutations[0].ApplyConfiguration.Expression, "Object.spec.template.spec{")
	require.NotNil(t, generated.Spec.Mutations[1].JSONPatch)
	assert.Equal(t, templateJSONPatch(jsonPatch, autogen.AutogenDefaults), generated.Spec.Mutations[1].JSONPatch.Expression)

	require.Len(t, generated.Spec.Variables, 1)
	assert.Contains(t, generated.Spec.Variables[0].Expression, "Object.spec.template.metadata{")
	require.Len(t, generated.Spec.MatchConditions, 1)
	assert.Equal(t, `object.spec.template.spec.containers.size() > 0`, generated.Spec.MatchConditions[0].Expression)

	assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
}

// Explicitly remapped built-in targets (e.g. deployments.v1.apps, cronjobs.v1.batch)
// use the same pod template conversion as their bare names, and fall back to
// extraction mode only for mutations that cannot be converted.
func TestAutogenExplicitRemappedBuiltInTargets(t *testing.T) {
	t.Run("convertible ApplyConfiguration stays in built-in group", func(t *testing.T) {
		policy := newMutatingPolicyForController(
			[]string{"deployments.v1.apps"},
			[]admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{spec: Object.spec{containers: []}}`}},
			},
		)
		result, err := Autogen(policy)
		require.NoError(t, err)
		require.Contains(t, result, autogen.AutogenDefaults)
		assert.NotContains(t, result, ExtractionReplacementsRef)
		assert.Contains(t, result[autogen.AutogenDefaults].Spec.Mutations[0].ApplyConfiguration.Expression, "Object.spec.template.spec{")
	})

	t.Run("unconvertible ApplyConfiguration falls back to extraction", func(t *testing.T) {
		policy := newMutatingPolicyForController(
			[]string{"deployments.v1.apps"},
			[]admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `variables.podPatch`}},
			},
		)
		result, err := Autogen(policy)
		require.NoError(t, err)
		require.Contains(t, result, ExtractionReplacementsRef)
		assert.NotContains(t, result, autogen.AutogenDefaults)
		assert.Equal(t, `variables.podPatch`, result[ExtractionReplacementsRef].Spec.Mutations[0].ApplyConfiguration.Expression)
	})

	t.Run("JSONPatch converts for remapped built-in", func(t *testing.T) {
		expression := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
		policy := newMutatingPolicyForController(
			[]string{"deployments.v1.apps"},
			[]admissionregistrationv1alpha1.Mutation{
				{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: expression}},
			},
		)
		result, err := Autogen(policy)
		require.NoError(t, err)
		require.Contains(t, result, autogen.AutogenDefaults)
		assert.NotContains(t, result, ExtractionReplacementsRef)
		assert.Equal(t, templateJSONPatch(expression, autogen.AutogenDefaults), result[autogen.AutogenDefaults].Spec.Mutations[0].JSONPatch.Expression)
	})
}

// Controllers that resolve to different replacement groups must each keep their
// own generated spec: the defaults and CronJob pod-template paths differ, and a
// custom workload CRD keeps its extraction rule unwrapped.
func TestAutogenMixedControllerGroupsKeepTheirOwnRules(t *testing.T) {
	policy := newMutatingPolicyForController(
		[]string{"deployments.v1.apps", "cronjobs.v1.batch", "jobsets.v1alpha2.jobset.x-k8s.io"},
		[]admissionregistrationv1alpha1.Mutation{
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{spec: Object.spec{containers: []}}`}},
		},
	)
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "check", Expression: `object.spec.containers.size() > 0`}}

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Len(t, result, 3, "got refs %v", sets.List(sets.KeySet(result)))

	defaults := result[autogen.AutogenDefaults]
	assert.Equal(t, []policiesv1beta1.Target{{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment"}}, defaults.Targets)
	assert.Contains(t, defaults.Spec.Mutations[0].ApplyConfiguration.Expression, "Object.spec.template.spec{")
	assert.Equal(t, `object.spec.template.spec.containers.size() > 0`, defaults.Spec.MatchConditions[0].Expression)

	cronjobs := result[autogen.AutogenCronjobs]
	assert.Equal(t, []policiesv1beta1.Target{{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob"}}, cronjobs.Targets)
	assert.Contains(t, cronjobs.Spec.Mutations[0].ApplyConfiguration.Expression, "Object.spec.jobTemplate.spec.template.spec{")

	extract := result[ExtractionReplacementsRef]
	assert.Equal(t, []policiesv1beta1.Target{{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets", Kind: "Jobset"}}, extract.Targets)
	assert.Equal(t, `Object{spec: Object.spec{containers: []}}`, extract.Spec.Mutations[0].ApplyConfiguration.Expression)
	assert.Equal(t, `object.spec.containers.size() > 0`, extract.Spec.MatchConditions[0].Expression)

	// Each rule matches only its own controller.
	for _, tt := range []struct {
		spec     *policiesv1beta1.MutatingPolicySpec
		group    string
		resource string
	}{
		{defaults.Spec, "apps", "deployments"},
		{cronjobs.Spec, "batch", "cronjobs"},
		{extract.Spec, "jobset.x-k8s.io", "jobsets"},
	} {
		require.Len(t, tt.spec.MatchConstraints.ResourceRules, 1)
		rule := tt.spec.MatchConstraints.ResourceRules[0]
		assert.Equal(t, []string{tt.group}, rule.APIGroups)
		assert.Equal(t, []string{tt.resource}, rule.Resources)
	}
}

// A failed conversion falls back to extraction mode without affecting sibling
// rules that convert successfully, and leaves the input policy intact.
func TestAutogenFailedConversionLeavesSiblingRulesAlone(t *testing.T) {
	t.Run("all unconvertible controllers fall back together to extraction", func(t *testing.T) {
		policy := newMutatingPolicyForController(
			[]string{"deployments.v1.apps", "cronjobs.v1.batch"},
			[]admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `variables.podPatch`}},
			},
		)
		inputCopy := policy.DeepCopy()

		result, err := Autogen(policy)
		require.NoError(t, err)
		require.Len(t, result, 1, "got refs %v", sets.List(sets.KeySet(result)))

		extract := result[ExtractionReplacementsRef]
		assert.Equal(t, []policiesv1beta1.Target{
			{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment"},
			{Group: "batch", Version: "v1", Resource: "cronjobs", Kind: "CronJob"},
		}, extract.Targets)
		assert.Equal(t, `variables.podPatch`, extract.Spec.Mutations[0].ApplyConfiguration.Expression)
		assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
	})

	t.Run("one controller converts while a custom controller stays in extraction", func(t *testing.T) {
		jsonPatchExpr := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
		applyConfigExpr := `Object{spec: Object.spec{containers: []}}`
		policy := newMutatingPolicyForController(
			[]string{"deployments", "jobsets.v1alpha2.jobset.x-k8s.io"},
			[]admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: applyConfigExpr}},
				{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: jsonPatchExpr}},
			},
		)
		policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "check", Expression: `object.spec.containers.size() > 0`}}
		inputCopy := policy.DeepCopy()

		result, err := Autogen(policy)
		require.NoError(t, err)
		require.Len(t, result, 2, "got refs %v", sets.List(sets.KeySet(result)))

		// Deployments converted successfully under AutogenDefaults
		require.Contains(t, result, autogen.AutogenDefaults)
		defaults := result[autogen.AutogenDefaults]
		assert.Equal(t, []policiesv1beta1.Target{{Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment"}}, defaults.Targets)
		require.Len(t, defaults.Spec.Mutations, 2)
		assert.Contains(t, defaults.Spec.Mutations[0].ApplyConfiguration.Expression, "Object.spec.template.spec{")
		require.NotNil(t, defaults.Spec.Mutations[1].JSONPatch)
		assert.Equal(t, templateJSONPatch(jsonPatchExpr, autogen.AutogenDefaults), defaults.Spec.Mutations[1].JSONPatch.Expression)
		require.Len(t, defaults.Spec.MatchConditions, 1)
		assert.Equal(t, `object.spec.template.spec.containers.size() > 0`, defaults.Spec.MatchConditions[0].Expression)

		// The custom controller keeps its extraction rule with a clean unmutated spec
		require.Contains(t, result, ExtractionReplacementsRef)
		extract := result[ExtractionReplacementsRef]
		require.Len(t, extract.Targets, 1)
		assert.Equal(t, "jobsets", extract.Targets[0].Resource)
		require.Len(t, extract.Spec.Mutations, 2)
		assert.Equal(t, applyConfigExpr, extract.Spec.Mutations[0].ApplyConfiguration.Expression)
		assert.NotContains(t, extract.Spec.Mutations[0].ApplyConfiguration.Expression, "spec.template")
		assert.NotContains(t, extract.Spec.Mutations[0].ApplyConfiguration.Expression, "spec.jobTemplate")
		require.NotNil(t, extract.Spec.Mutations[1].JSONPatch)
		assert.Equal(t, jsonPatchExpr, extract.Spec.Mutations[1].JSONPatch.Expression)
		require.Len(t, extract.Spec.MatchConditions, 1)
		assert.Equal(t, `object.spec.containers.size() > 0`, extract.Spec.MatchConditions[0].Expression)

		assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
	})
}

// An ApplyConfiguration that builds an empty object applies nothing, so the
// target's shape cannot change what it means. It must not demote a bare
// built-in controller to extraction mode: mpol/engine skips mutation execution
// for extraction-mode rules, which silently disabled the JSONPatch beside it.
func TestAutogenBareBuiltInNoOpApplyConfigurationKeepsBuiltInTarget(t *testing.T) {
	jsonPatch := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
	for _, tt := range []struct {
		name       string
		expression string
		noOpFirst  bool
	}{
		{name: "empty constructor after the JSONPatch", expression: `Object{}`},
		{name: "parenthesized empty constructor after the JSONPatch", expression: `(Object{})`},
		{name: "spaced empty constructor before the JSONPatch", expression: `Object { }`, noOpFirst: true},
		{name: "empty constructor with a comment after the JSONPatch", expression: "Object{\n  // nothing to patch\n}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			noOp := admissionregistrationv1alpha1.Mutation{
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: tt.expression},
			}
			patch := admissionregistrationv1alpha1.Mutation{
				JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: jsonPatch},
			}
			mutations := []admissionregistrationv1alpha1.Mutation{patch, noOp}
			if tt.noOpFirst {
				mutations = []admissionregistrationv1alpha1.Mutation{noOp, patch}
			}
			policy := newMutatingPolicyForController([]string{"deployments"}, mutations)
			inputCopy := policy.DeepCopy()

			result, err := Autogen(policy)
			require.NoError(t, err)
			require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
			assert.NotContains(t, result, ExtractionReplacementsRef, "a no-op ApplyConfiguration must not disable the built-in target")

			generated := result[autogen.AutogenDefaults]
			require.Len(t, generated.Spec.Mutations, 2)
			patches := 0
			for _, mutation := range generated.Spec.Mutations {
				if mutation.JSONPatch != nil {
					patches++
					assert.Equal(t, templateJSONPatch(jsonPatch, autogen.AutogenDefaults), mutation.JSONPatch.Expression)
					continue
				}
				require.NotNil(t, mutation.ApplyConfiguration)
				assert.Equal(t, tt.expression, mutation.ApplyConfiguration.Expression,
					"a no-op expression cannot be affected by the target shape, so it is left as written")
			}
			assert.Equal(t, 1, patches, "the JSONPatch must survive the conversion")

			assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
		})
	}
}

// convertPodToTemplate reports why a target has to fall back, so the demotion is
// logged instead of silently dropping workload coverage, and reports no reason
// when a no-op mutation was the only unusual shape.
func TestConvertPodToTemplateFallbackReason(t *testing.T) {
	for _, tt := range []struct {
		name       string
		expression string
		wantReason bool
	}{
		{name: "convertible mutation", expression: `Object{spec: Object.spec{containers: []}}`},
		{name: "no-op mutation", expression: `Object{}`},
		{name: "parenthesized no-op mutation", expression: `(Object{})`},
		{name: "unsupported mutation", expression: `variables.podPatch`, wantReason: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := &policiesv1beta1.MutatingPolicySpec{
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: tt.expression},
				}},
			}
			reason, ok := convertPodToTemplate(spec, autogen.AutogenDefaults)
			assert.Equal(t, !tt.wantReason, ok)
			if tt.wantReason {
				assert.NotEmpty(t, reason, "a fallback must carry a reason for the author")
			} else {
				assert.Empty(t, reason)
			}
		})
	}
}

// A no-op mutation on its own keeps the built-in rule as well, and the no-op
// expression is left untouched: wrapping it would construct an empty pod
// template and change what the mutation means.
func TestAutogenBareBuiltInNoOpOnlyKeepsBuiltInTarget(t *testing.T) {
	policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{{
		ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `(Object{})`},
	}})

	result, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, result, autogen.AutogenDefaults)
	assert.NotContains(t, result, ExtractionReplacementsRef)
	assert.Equal(t, `(Object{})`, result[autogen.AutogenDefaults].Spec.Mutations[0].ApplyConfiguration.Expression)
}

// TestAutogenNoOpApplyConfigurationWithCommentTriviaKeepsBuiltInTarget covers
// no-op mutations that are only recognisable once CEL comments and redundant
// parentheses are treated as trivia. A no-op applies nothing, so it must not
// cost a bare built-in Deployment its rule - and with it the sibling JSONPatch
// that labels the workload, which extraction mode would skip.
func TestAutogenNoOpApplyConfigurationWithCommentTriviaKeepsBuiltInTarget(t *testing.T) {
	jsonPatch := `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`
	for _, tt := range []struct {
		name       string
		expression string
	}{
		{name: "empty constructor", expression: `Object{}`},
		{name: "whitespace only body", expression: `Object { }`},
		{name: "parenthesised empty constructor", expression: `(Object{})`},
		{name: "several redundant parentheses", expression: `((Object{}))`},
		{name: "leading line comment", expression: "// nothing to patch\nObject{}"},
		{name: "leading block comment", expression: `/* nothing to patch */ Object{}`},
		{name: "leading comment before redundant parentheses", expression: "// nothing to patch\n(Object{})"},
		{name: "trailing line comment after redundant parentheses", expression: "(Object{}) // nothing to patch"},
		{name: "trailing block comment after redundant parentheses", expression: `(Object{}) /* nothing to patch */`},
		{name: "comment inside the body", expression: `Object{ /* nothing to patch */ }`},
		{name: "comment between the type name and the body", expression: `Object /* nothing to patch */ {}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
				{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: jsonPatch}},
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: tt.expression}},
			})
			inputCopy := policy.DeepCopy()

			result, err := Autogen(policy)
			require.NoError(t, err)
			require.Contains(t, result, autogen.AutogenDefaults, "comments do not make a no-op unconvertible: got refs %v", sets.List(sets.KeySet(result)))
			assert.NotContains(t, result, ExtractionReplacementsRef)

			generated := result[autogen.AutogenDefaults]
			require.Len(t, generated.Spec.Mutations, 2)
			require.NotNil(t, generated.Spec.Mutations[0].JSONPatch)
			assert.Equal(t, templateJSONPatch(jsonPatch, autogen.AutogenDefaults), generated.Spec.Mutations[0].JSONPatch.Expression)
			require.NotNil(t, generated.Spec.Mutations[1].ApplyConfiguration)
			assert.Equal(t, tt.expression, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "a no-op is left as written")
			assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
		})
	}
}

// TestAutogenCommentTriviaDoesNotHideAMeaningfulMutation makes sure comment
// awareness does not turn a constructor that applies something into a no-op: the
// constructor is still wrapped for the pod template, and comments written before
// and inside it are kept.
func TestAutogenCommentTriviaDoesNotHideAMeaningfulMutation(t *testing.T) {
	for _, tt := range []struct {
		name       string
		expression string
		comment    string
	}{
		{
			name:       "leading comment",
			expression: "// keep the containers\nObject{spec: Object.spec{containers: []}}",
			comment:    "// keep the containers",
		},
		{
			name:       "comment inside the body",
			expression: `Object{ /* keep the containers */ spec: Object.spec{containers: []}}`,
			comment:    "/* keep the containers */",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.False(t, isNoOpPodObject(tt.expression), "a constructor with a field is not a no-op")

			policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: tt.expression}},
			})
			result, err := Autogen(policy)
			require.NoError(t, err)
			require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
			assert.NotContains(t, result, ExtractionReplacementsRef)

			expression := result[autogen.AutogenDefaults].Spec.Mutations[0].ApplyConfiguration.Expression
			assert.Contains(t, expression, "template: Object.spec.template{")
			assert.Contains(t, expression, "Object.spec.template.spec{containers: []}")
			assert.Contains(t, expression, tt.comment)
		})
	}
}

// TestAutogenConstructorCommentBeforeSelectorQualifiesType covers a metadata
// constructor whose dot carries a comment. The type name still has to be
// qualified for the pod template, and the comment has to survive the rewrite.
func TestAutogenConstructorCommentBeforeSelectorQualifiesType(t *testing.T) {
	for _, tt := range []struct {
		name       string
		expression string
		qualifies  bool
	}{
		{
			name: "line comment before the dot",
			expression: "Object{metadata: Object // the pod template metadata type\n" +
				".metadata{labels: {'team': 'dev'}}}",
			qualifies: true,
		},
		{
			name:       "block comment before the dot",
			expression: `Object{metadata: Object /* the pod template metadata type */ .metadata{labels: {'team': 'dev'}}}`,
			qualifies:  true,
		},
		{
			name:       "comment between the type name and the body",
			expression: `Object{metadata: Object.metadata /* the pod template metadata type */ {labels: {'team': 'dev'}}}`,
			qualifies:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
				{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: tt.expression}},
			})
			result, err := Autogen(policy)
			require.NoError(t, err)
			require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
			assert.NotContains(t, result, ExtractionReplacementsRef)

			expression := result[autogen.AutogenDefaults].Spec.Mutations[0].ApplyConfiguration.Expression
			assert.Contains(t, expression, ".spec.template.metadata", "the commented constructor is still qualified")
			assert.Contains(t, expression, "the pod template metadata type")
		})
	}
}

// TestAutogenVariablesKeepConstructorTypesPerConsumer covers how the generated
// spec exposes a variable to both kinds of mutation. A JSONPatch value is applied
// to the workload as written and keeps the pod-shaped constructor types the
// author wrote, so a variable only it reads is never qualified. A converted
// ApplyConfiguration value is nested under the pod template and needs the
// template-qualified type names. A variable read by both gets a qualified copy,
// and each consumer keeps reading the form it needs.
func TestAutogenVariablesKeepConstructorTypesPerConsumer(t *testing.T) {
	t.Run("a JSONPatch only variable keeps its pod-shaped types", func(t *testing.T) {
		expression := `Object{metadata: Object.metadata{labels: {'team': 'dev'}}}`
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: variables.patch}]`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{Name: "patch", Expression: expression}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		require.Contains(t, result, autogen.AutogenDefaults, "got refs %v", sets.List(sets.KeySet(result)))
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 1)
		assert.Equal(t, expression, generated.Spec.Variables[0].Expression)
	})

	t.Run("an ApplyConfiguration only variable is qualified", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 1, "one consumer needs no second expression")
		assert.Equal(t, "podMetadata", generated.Spec.Variables[0].Name)
		assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[0].Expression)
		assert.Contains(t, generated.Spec.Mutations[0].ApplyConfiguration.Expression, "metadata: variables.podMetadata")
	})

	t.Run("a variable read by both consumers is split", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: variables.podMetadata}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}
		inputCopy := policy.DeepCopy()

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]

		require.Len(t, generated.Spec.Variables, 2, "the two consumers need different constructor types")
		assert.Equal(t, "podMetadata", generated.Spec.Variables[0].Name)
		assert.Equal(t, `Object.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[0].Expression)
		assert.Equal(t, "podMetadata__template", generated.Spec.Variables[1].Name)
		assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[1].Expression)

		require.Len(t, generated.Spec.Mutations, 2)
		assert.Equal(t, templateJSONPatch(`[JSONPatch{op: "add", path: "/metadata/labels", value: variables.podMetadata}]`, autogen.AutogenDefaults), generated.Spec.Mutations[0].JSONPatch.Expression)
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "metadata: variables.podMetadata__template")
		assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
	})

	t.Run("a shared variable without constructor types is not split", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: variables.existing}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: Object.metadata{labels: variables.existing}}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "existing",
			Expression: `object.metadata.labels`,
		}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 1, "one expression serves both consumers")
		assert.Equal(t, `object.spec.template.metadata.labels`, generated.Spec.Variables[0].Expression)
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "labels: variables.existing")
	})

	t.Run("shared dependency chain duplicates aliases and preserves declaration order", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.alias2}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.alias2}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "independent", Expression: `object.metadata.labels`},
			{Name: "alias1", Expression: `variables.meta`},
			{Name: "alias2", Expression: `variables.alias1`},
		}
		inputCopy := policy.DeepCopy()

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]

		require.Len(t, generated.Spec.Variables, 7)
		assert.Equal(t, []admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "meta__template", Expression: `Object.spec.template.metadata{labels: {'team': 'dev'}}`},
			{Name: "independent", Expression: `object.spec.template.metadata.labels`},
			{Name: "alias1", Expression: `variables.meta`},
			{Name: "alias1__template", Expression: `variables.meta__template`},
			{Name: "alias2", Expression: `variables.alias1`},
			{Name: "alias2__template", Expression: `variables.alias1__template`},
		}, generated.Spec.Variables)

		assert.Equal(t, templateJSONPatch(`[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.alias2}}]`, autogen.AutogenDefaults), generated.Spec.Mutations[0].JSONPatch.Expression)
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "metadata: variables.alias2__template")
		assert.Equal(t, inputCopy, policy, "input policy must be unchanged")
	})

	t.Run("multiple dependent aliases and optional selector dependencies are split", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.?aliasA.value()}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.?aliasB.value()}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "aliasA", Expression: `variables.?meta.value()`},
			{Name: "aliasB", Expression: `variables.?meta.value()`},
		}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]

		assert.Equal(t, []admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "meta__template", Expression: `Object.spec.template.metadata{labels: {'team': 'dev'}}`},
			{Name: "aliasA", Expression: `variables.?meta.value()`},
			{Name: "aliasB", Expression: `variables.?meta__template.value()`},
		}, generated.Spec.Variables)
		assert.Contains(t, generated.Spec.Mutations[0].JSONPatch.Expression, "variables.?aliasA.value()")
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "variables.?aliasB.value()")
	})

	t.Run("qualified copy is declared before rewritten dependant", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.meta}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.alias}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "alias", Expression: `variables.meta`},
		}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]

		assert.Equal(t, []admissionregistrationv1.Variable{
			{Name: "meta", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "meta__template", Expression: `Object.spec.template.metadata{labels: {'team': 'dev'}}`},
			{Name: "alias", Expression: `variables.meta__template`},
		}, generated.Spec.Variables)
	})

	t.Run("indirect dyn(variables) access preserves JSONPatch constructor types", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: dyn(variables).podMetadata}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 2)
		assert.Equal(t, `Object.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[0].Expression)
		assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[1].Expression)
		assert.Contains(t, generated.Spec.Mutations[0].JSONPatch.Expression, "dyn(variables).podMetadata")
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "variables.podMetadata__template")
	})

	t.Run("opaque variables access in JSONPatch conservatively preserves variable types", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `cel.bind(v, variables, [JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: v.podMetadata}}])`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 2)
		assert.Equal(t, `Object.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[0].Expression)
		assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[1].Expression)
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, "variables.podMetadata__template")
	})

	t.Run("shadowed comprehension iterator named variables does not split or rename", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels/fromLocal", value: [{'podMetadata': 'local'}].map(variables, variables.podMetadata)[0]}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.podMetadata}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 1)
		assert.Equal(t, `Object.spec.template.metadata{labels: {'team': 'dev'}}`, generated.Spec.Variables[0].Expression)
		assert.Contains(t, generated.Spec.Mutations[0].JSONPatch.Expression, `.map(variables, variables.podMetadata)[0]`)
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, `variables.podMetadata`)
		assert.NotContains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, `__template`)
	})

	t.Run("opaque variables access in ApplyConfiguration with split variable falls back atomically", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.podMetadata}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: cel.bind(v, variables, v.podMetadata)}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}
		inputCopy := policy.DeepCopy()

		result, err := Autogen(policy)
		require.NoError(t, err)
		assert.Equal(t, inputCopy, policy)
		assert.NotContains(t, result, autogen.AutogenDefaults)
		extracted, ok := result[ExtractionReplacementsRef]
		require.True(t, ok)
		require.Len(t, extracted.Spec.Variables, 1)
		assert.Equal(t, `Object.metadata{labels: {'team': 'dev'}}`, extracted.Spec.Variables[0].Expression)
		assert.Equal(t, `Object{metadata: cel.bind(v, variables, v.podMetadata)}`, extracted.Spec.Mutations[1].ApplyConfiguration.Expression)
	})

	t.Run("opaque variables access in template-side variable with split variable falls back atomically", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: variables.podMetadata}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: variables.alias}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{
			{Name: "podMetadata", Expression: `Object.metadata{labels: {'team': 'dev'}}`},
			{Name: "alias", Expression: `cel.bind(v, variables, v.podMetadata)`},
		}

		result, err := Autogen(policy)
		require.NoError(t, err)
		assert.NotContains(t, result, autogen.AutogenDefaults)
		extracted, ok := result[ExtractionReplacementsRef]
		require.True(t, ok)
		assert.Equal(t, `cel.bind(v, variables, v.podMetadata)`, extracted.Spec.Variables[1].Expression)
	})

	t.Run("quoted and escaped dyn(variables) index access is rewritten for ApplyConfiguration", func(t *testing.T) {
		policy := newMutatingPolicyForController([]string{"deployments"}, []admissionregistrationv1alpha1.Mutation{
			{JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[JSONPatch{op: "add", path: "/metadata/labels", value: Object{metadata: dyn(variables)[r'podMetadata']}}]`}},
			{ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: `Object{metadata: dyn(variables)['pod\u004detadata']}`}},
		})
		policy.Spec.Variables = []admissionregistrationv1.Variable{{
			Name:       "podMetadata",
			Expression: `Object.metadata{labels: {'team': 'dev'}}`,
		}}

		result, err := Autogen(policy)
		require.NoError(t, err)
		generated := result[autogen.AutogenDefaults]
		require.Len(t, generated.Spec.Variables, 2)
		assert.Contains(t, generated.Spec.Mutations[0].JSONPatch.Expression, `dyn(variables)[r'podMetadata']`)
		assert.Contains(t, generated.Spec.Mutations[1].ApplyConfiguration.Expression, `dyn(variables)['podMetadata__template']`)
	})
}
