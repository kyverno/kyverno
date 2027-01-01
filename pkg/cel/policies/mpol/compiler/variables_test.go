package compiler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// newRecordServer answers every POST with a new id, so a repeated call is visible both in the
// request count and in the values the policy writes.
func newRecordServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	// the default blocklist refuses loopback addresses, where the test server listens
	require.NoError(t, toggle.HTTPBlocklist.Parse("169.254.169.254/32"))
	t.Cleanup(toggle.HTTPBlocklist.Reset)
	posts := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id": "id-%d"}`, posts.Add(1))
	}))
	t.Cleanup(server.Close)
	return server.URL, posts
}

func annotationsMutation(entries string) admissionregistrationv1alpha1.Mutation {
	return admissionregistrationv1alpha1.Mutation{
		PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
		JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
			Expression: fmt.Sprintf(`[JSONPatch{op: "add", path: "/metadata/annotations", value: {%s}}]`, entries),
		},
	}
}

func setTeamMutation(team string) admissionregistrationv1alpha1.Mutation {
	return admissionregistrationv1alpha1.Mutation{
		PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
		JSONPatch: &admissionregistrationv1alpha1.JSONPatch{
			Expression: fmt.Sprintf(`[JSONPatch{op: "replace", path: "/metadata/labels/team", value: %q}]`, team),
		},
	}
}

func countVariableEvaluations(res *EvaluationResult) map[string]int {
	counts := map[string]int{}
	for _, v := range res.Trace.Variables {
		counts[v.Name]++
	}
	return counts
}

func TestEvaluate_IndependentVariableIsCachedAcrossMutations(t *testing.T) {
	url, posts := newRecordServer(t)
	policy := buildMutationTracePolicy(
		annotationsMutation(`"first": variables.recordID`),
		annotationsMutation(`"first": string(object.metadata.annotations.first), "second": variables.recordID`),
	)
	policy.Spec.Variables = []admissionregistrationv1.Variable{{
		Name:       "recordID",
		Expression: fmt.Sprintf(`string(http.Post(%q, {"kind": "record"}).id)`, url),
	}}
	policy.Spec.AuditAnnotations = []admissionregistrationv1.AuditAnnotation{{
		Key:             "record",
		ValueExpression: "variables.recordID",
	}}

	res := compileMutAndEvaluate(t, false, policy, podObject("prod", nil))

	require.NotNil(t, res)
	require.NoError(t, res.Error)
	assert.Equal(t, int32(1), posts.Load())
	assert.Equal(t, map[string]string{"first": "id-1", "second": "id-1"}, res.PatchedResource.GetAnnotations())
	assert.Equal(t, map[string]string{"record": "id-1"}, res.AuditAnnotations)
}

func TestEvaluateJSON_OnlyObjectDependentVariablesAreReevaluated(t *testing.T) {
	policy := buildMutationTracePolicy(
		annotationsMutation(`"first": variables.constant + "-" + variables.team`),
		setTeamMutation("new"),
		annotationsMutation(`"first": string(object.metadata.annotations.first), "second": variables.constant + "-" + variables.team`),
	)
	policy.Spec.EvaluationConfiguration = &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: policieskyvernoio.EvaluationModeJSON}
	policy.Spec.MatchConstraints = nil
	policy.Spec.Variables = []admissionregistrationv1.Variable{
		{Name: "constant", Expression: "'fixed'"},
		{Name: "team", Expression: "string(object.metadata.labels.team)"},
	}
	p, errs := NewCompilerWithTrace(true).Compile(policy, nil)
	require.Empty(t, errs)

	res := p.EvaluateJSON(context.Background(), podObject("prod", map[string]any{"team": "old"}))

	require.NotNil(t, res)
	require.NoError(t, res.Error)
	assert.Equal(t, map[string]string{"first": "fixed-old", "second": "fixed-new"}, res.PatchedResource.GetAnnotations())
	assert.Equal(t, map[string]int{"constant": 1, "team": 2}, countVariableEvaluations(res))
}

// The cache belongs to one evaluation: the next request must call out again.
func TestEvaluate_IndependentVariableCacheIsPerEvaluation(t *testing.T) {
	url, posts := newRecordServer(t)
	policy := buildMutationTracePolicy(annotationsMutation(`"record": variables.recordID`))
	policy.Spec.Variables = []admissionregistrationv1.Variable{{
		Name:       "recordID",
		Expression: fmt.Sprintf(`string(http.Post(%q, {}).id)`, url),
	}}

	// both requests go through the same compiled policy, as they do in the admission webhook
	p, errs := NewCompiler().Compile(policy, nil)
	require.Empty(t, errs)

	for i := 1; i <= 2; i++ {
		res := p.Evaluate(context.Background(), &mutTraceAttrs{obj: podObject("prod", nil)}, &corev1.Namespace{}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
		require.NotNil(t, res)
		require.NoError(t, res.Error)
		assert.Equal(t, map[string]string{"record": fmt.Sprintf("id-%d", i)}, res.PatchedResource.GetAnnotations())
	}
	assert.Equal(t, int32(2), posts.Load())
}

func TestEvaluate_ObjectDependentVariablesAreReevaluated(t *testing.T) {
	policy := buildMutationTracePolicy(
		annotationsMutation(`"before": variables.derived`),
		setTeamMutation("new"),
		annotationsMutation(`"before": string(object.metadata.annotations.before), "direct": variables.team, "derived": variables.derived`),
	)
	policy.Spec.Variables = []admissionregistrationv1.Variable{
		{Name: "team", Expression: "string(object.metadata.labels.team)"},
		{Name: "derived", Expression: "variables.team + '-derived'"},
	}
	policy.Spec.AuditAnnotations = []admissionregistrationv1.AuditAnnotation{{
		Key:             "derived",
		ValueExpression: "variables.derived",
	}}

	res := compileMutAndEvaluate(t, true, policy, podObject("prod", map[string]any{"team": "old"}))

	require.NotNil(t, res)
	require.NoError(t, res.Error)
	assert.Equal(t, map[string]string{"before": "old-derived", "direct": "new", "derived": "new-derived"}, res.PatchedResource.GetAnnotations())
	assert.Equal(t, map[string]string{"derived": "new-derived"}, res.AuditAnnotations)
}

func TestEvaluate_IndependentDependencyChainIsNotReevaluated(t *testing.T) {
	url, posts := newRecordServer(t)
	policy := buildMutationTracePolicy(
		annotationsMutation(`"first": variables.derived`),
		annotationsMutation(`"first": string(object.metadata.annotations.first), "second": variables.derived`),
	)
	policy.Spec.Variables = []admissionregistrationv1.Variable{
		{Name: "record", Expression: fmt.Sprintf(`http.Post(%q, {})`, url)},
		{Name: "derived", Expression: "string(variables.record.id) + '-derived'"},
	}
	policy.Spec.AuditAnnotations = []admissionregistrationv1.AuditAnnotation{{
		Key:             "record",
		ValueExpression: "variables.derived + '/' + string(variables.record.id)",
	}}

	res := compileMutAndEvaluate(t, true, policy, podObject("prod", nil))

	require.NotNil(t, res)
	require.NoError(t, res.Error)
	assert.Equal(t, int32(1), posts.Load())
	assert.Equal(t, map[string]int{"record": 1, "derived": 1}, countVariableEvaluations(res))
	assert.Equal(t, map[string]string{"first": "id-1-derived", "second": "id-1-derived"}, res.PatchedResource.GetAnnotations())
	assert.Equal(t, map[string]string{"record": "id-1-derived/id-1"}, res.AuditAnnotations)
}

func TestEvaluate_MixedDependenciesReuseTheIndependentPart(t *testing.T) {
	url, posts := newRecordServer(t)
	policy := buildMutationTracePolicy(
		annotationsMutation(`"first": variables.combined`),
		setTeamMutation("new"),
		annotationsMutation(`"first": string(object.metadata.annotations.first), "second": variables.combined`),
	)
	policy.Spec.Variables = []admissionregistrationv1.Variable{
		{Name: "recordID", Expression: fmt.Sprintf(`string(http.Post(%q, {}).id)`, url)},
		{Name: "team", Expression: "string(object.metadata.labels.team)"},
		{Name: "combined", Expression: "variables.recordID + '-' + variables.team"},
	}

	res := compileMutAndEvaluate(t, true, policy, podObject("prod", map[string]any{"team": "old"}))

	require.NotNil(t, res)
	require.NoError(t, res.Error)
	assert.Equal(t, int32(1), posts.Load())
	assert.Equal(t, map[string]string{"first": "id-1-old", "second": "id-1-new"}, res.PatchedResource.GetAnnotations())
	counts := countVariableEvaluations(res)
	assert.Equal(t, 1, counts["recordID"])
	assert.Equal(t, 2, counts["team"])
	assert.Equal(t, 2, counts["combined"])
}

// A patch whose test operation fails leaves the object unchanged, so nothing read from it is stale.
func TestEvaluate_UnappliedPatchKeepsVariables(t *testing.T) {
	unapplied := admissionregistrationv1alpha1.Mutation{
		PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
		JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[
			JSONPatch{op: "test", path: "/metadata/name", value: "other"},
			JSONPatch{op: "add", path: "/metadata/labels", value: {"record": variables.recordID}}
		]`},
	}
	tests := []struct {
		name            string
		mutations       []admissionregistrationv1alpha1.Mutation
		auditAnnotation bool
		wantAnnotations map[string]string
	}{{
		name:            "read again by an audit annotation",
		mutations:       []admissionregistrationv1alpha1.Mutation{unapplied},
		auditAnnotation: true,
	}, {
		name:            "read again by a later mutation",
		mutations:       []admissionregistrationv1alpha1.Mutation{unapplied, annotationsMutation(`"record": variables.recordID`)},
		wantAnnotations: map[string]string{"record": "id-1"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, posts := newRecordServer(t)
			policy := buildMutationTracePolicy(tt.mutations...)
			policy.Spec.Variables = []admissionregistrationv1.Variable{{
				Name:       "recordID",
				Expression: fmt.Sprintf(`string(http.Post(%q, {"name": object.metadata.name}).id)`, url),
			}}
			if tt.auditAnnotation {
				policy.Spec.AuditAnnotations = []admissionregistrationv1.AuditAnnotation{{
					Key:             "record",
					ValueExpression: "variables.recordID",
				}}
			}

			res := compileMutAndEvaluate(t, true, policy, podObject("prod", nil))

			require.NotNil(t, res)
			require.NoError(t, res.Error)
			require.NotEmpty(t, res.Trace.Mutations)
			assert.NotEmpty(t, res.Trace.Mutations[0].NotApplied)
			assert.Equal(t, int32(1), posts.Load())
			assert.Empty(t, res.PatchedResource.GetLabels())
			assert.Equal(t, tt.wantAnnotations, res.PatchedResource.GetAnnotations())
			if tt.auditAnnotation {
				assert.Equal(t, podObject("prod", nil).Object, res.PatchedResource.Object)
				assert.Equal(t, map[string]string{"record": "id-1"}, res.AuditAnnotations)
			}
		})
	}
}

func TestObjectIndependentVariables(t *testing.T) {
	env, _, err := (&compilerImpl{}).newExtendedEnv(libs.GetLibsCtx(), "")
	require.NoError(t, err)
	// declared consumers first: the result must not depend on declaration order
	variables := []admissionregistrationv1.Variable{
		{Name: "transitive", Expression: "variables.direct"},
		{Name: "direct", Expression: "object.metadata.name"},
		{Name: "presence", Expression: "has(object.metadata.labels)"},
		{Name: "optional", Expression: "object.?metadata.labels"},
		{Name: "inMacro", Expression: "[1].map(i, object.metadata.name)"},
		{Name: "leadingDot", Expression: ".object.metadata.name"},
		{Name: "literal", Expression: "'object.metadata variables.direct' // object"},
		{Name: "field", Expression: "request.object.metadata.name"},
		{Name: "old", Expression: "oldObject == null"},
		{Name: "chain", Expression: "variables.literal + variables.field"},
		{Name: "indexed", Expression: "variables['direct']"},
		{Name: "optionalSelect", Expression: "variables.?direct"},
		{Name: "dynamic", Expression: "variables[request.name]"},
		{Name: "whole", Expression: "size(variables)"},
		{Name: "dynVariables", Expression: "dyn(variables).literal"},
		{Name: "undeclared", Expression: "variables.missing"},
		{Name: "cycleA", Expression: "variables.cycleB"},
		{Name: "cycleB", Expression: "variables.cycleA"},
		{Name: "taintedA", Expression: "variables.taintedB"},
		{Name: "taintedB", Expression: "variables.taintedA + object.metadata.name"},
		{Name: "unparseable", Expression: "("},
	}

	got := objectIndependentVariables(env, variables)

	assert.ElementsMatch(t, []string{"literal", "field", "old", "chain", "cycleA", "cycleB"}, sets.List(got))
}
