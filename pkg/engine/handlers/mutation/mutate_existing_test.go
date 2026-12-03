package mutation

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	enginecontext "github.com/kyverno/kyverno/pkg/engine/context"
	"github.com/kyverno/kyverno/pkg/engine/jmespath"
	"github.com/kyverno/kyverno/pkg/engine/policycontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

const (
	testPolicyNamespace = "ns-a"
	testOtherNamespace  = "ns-b"
	testTargetName      = "target"
	testTargetUID       = types.UID("11111111-1111-1111-1111-111111111111")
	testTargetRV        = "100"
)

// newMutateExistingTarget builds a ConfigMap target that carries a uid, a resourceVersion
// and a single data key, on top of the shared newConfigMapTarget helper.
func newMutateExistingTarget(namespace, name string) engineapi.Resource {
	res := newConfigMapTarget(namespace, name)
	res.Unstructured.SetUID(testTargetUID)
	res.Unstructured.SetResourceVersion(testTargetRV)
	res.Unstructured.Object["data"] = map[string]interface{}{"key": "value"}
	return res
}

// noopContextLoader is an engineapi.EngineContextLoader that loads nothing.
func noopContextLoader(context.Context, []kyvernov1.ContextEntry, enginecontext.Interface) error {
	return nil
}

// processMutateExisting runs the mutate-existing handler against the given targets and returns the rule responses.
func processMutateExisting(t *testing.T, policy kyvernov1.PolicyInterface, isCluster bool, mutation kyvernov1.Mutation, targets ...engineapi.Resource) []engineapi.RuleResponse {
	t.Helper()
	trigger := unstructured.Unstructured{}
	trigger.SetAPIVersion("v1")
	trigger.SetKind("ConfigMap")
	trigger.SetNamespace(testPolicyNamespace)
	trigger.SetName("trigger")
	mutation.Targets = []kyvernov1.TargetResourceSpec{{
		TargetSelector: kyvernov1.TargetSelector{
			ResourceSpec: kyvernov1.ResourceSpec{APIVersion: "v1", Kind: "ConfigMap"},
		},
	}}
	rule := kyvernov1.Rule{Name: "mutate-existing-rule", Mutation: &mutation}
	cfg := config.NewDefaultConfiguration(false)
	policyContext, err := policycontext.NewPolicyContext(jmespath.New(cfg), trigger, kyvernov1.Create, nil, cfg)
	require.NoError(t, err)
	policyContext = policyContext.WithPolicy(policy)
	handler, err := NewMutateExistingHandler(fakeTargetClient{resources: targets}, isCluster, cfg)
	require.NoError(t, err)
	_, responses := handler.Process(context.Background(), logr.Discard(), policyContext, trigger, rule, noopContextLoader, nil)
	return responses
}

// newTestPolicy returns a namespaced Policy in the policy namespace.
func newTestPolicy() kyvernov1.PolicyInterface {
	return &kyvernov1.Policy{ObjectMeta: metav1.ObjectMeta{Namespace: testPolicyNamespace, Name: "mutate-existing"}}
}

// assertIdentityRejected asserts a single error response without a patched target.
func assertIdentityRejected(t *testing.T, responses []engineapi.RuleResponse) {
	t.Helper()
	require.Len(t, responses, 1)
	assert.Equal(t, engineapi.RuleStatusError, responses[0].Status())
	assert.Contains(t, responses[0].Message(), "mutate existing target identity changed")
	patched, _, _ := responses[0].PatchedTarget()
	assert.Nil(t, patched)
}

// Test_checkTargetIdentityUnchanged covers the identity comparison helper for each identity field.
func Test_checkTargetIdentityUnchanged(t *testing.T) {
	t.Parallel()
	loaded := newMutateExistingTarget(testPolicyNamespace, testTargetName).Unstructured
	tests := []struct {
		name        string
		mutate      func(u *unstructured.Unstructured)
		expectedErr string
	}{{
		name:   "contents-only change",
		mutate: func(u *unstructured.Unstructured) { u.Object["data"] = map[string]interface{}{"key": "changed"} },
	}, {
		name:        "namespace changed",
		mutate:      func(u *unstructured.Unstructured) { u.SetNamespace(testOtherNamespace) },
		expectedErr: "from v1/ConfigMap ns-a/target to v1/ConfigMap ns-b/target",
	}, {
		name:        "name changed",
		mutate:      func(u *unstructured.Unstructured) { u.SetName("renamed") },
		expectedErr: "from v1/ConfigMap ns-a/target to v1/ConfigMap ns-a/renamed",
	}, {
		name:        "kind changed",
		mutate:      func(u *unstructured.Unstructured) { u.SetKind("Secret") },
		expectedErr: "from v1/ConfigMap ns-a/target to v1/Secret ns-a/target",
	}, {
		name:        "apiVersion changed",
		mutate:      func(u *unstructured.Unstructured) { u.SetAPIVersion("apps/v1") },
		expectedErr: "from v1/ConfigMap ns-a/target to apps/v1/ConfigMap ns-a/target",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			patched := *loaded.DeepCopy()
			tt.mutate(&patched)
			err := checkTargetIdentityUnchanged(loaded, patched)
			if tt.expectedErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.expectedErr)
		})
	}
}

// Test_mutateExisting_rejectsIdentityChange checks that every patch style is rejected when it changes the target identity.
func Test_mutateExisting_rejectsIdentityChange(t *testing.T) {
	t.Parallel()
	nsPatch := "- op: replace\n  path: /metadata/namespace\n  value: " + testOtherNamespace
	strategicMerge := kyvernov1.Mutation{}
	strategicMerge.SetPatchStrategicMerge(map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": testOtherNamespace},
	})
	tests := []struct {
		name     string
		mutation kyvernov1.Mutation
	}{{
		name:     "json6902",
		mutation: kyvernov1.Mutation{PatchesJSON6902: nsPatch},
	}, {
		name:     "strategic merge",
		mutation: strategicMerge,
	}, {
		name: "foreach",
		mutation: kyvernov1.Mutation{ForEachMutation: []kyvernov1.ForEachMutation{{
			List:            "target.data.*",
			PatchesJSON6902: nsPatch,
		}}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			responses := processMutateExisting(t, newTestPolicy(), false, tt.mutation, newMutateExistingTarget(testPolicyNamespace, testTargetName))
			assertIdentityRejected(t, responses)
		})
	}
}

// Test_mutateExisting_rejectsOnlyTheTargetThatChangesIdentity checks that one rejected target does not affect another target of the same rule.
func Test_mutateExisting_rejectsOnlyTheTargetThatChangesIdentity(t *testing.T) {
	t.Parallel()
	mutation := kyvernov1.Mutation{PatchesJSON6902: "- op: replace\n  path: /metadata/namespace\n  value: " + testPolicyNamespace +
		"\n- op: add\n  path: /data/added\n  value: new"}
	policy := &kyvernov1.ClusterPolicy{ObjectMeta: metav1.ObjectMeta{Name: "mutate-existing"}}

	responses := processMutateExisting(t, policy, true, mutation,
		newMutateExistingTarget(testPolicyNamespace, testTargetName),
		newMutateExistingTarget(testOtherNamespace, testTargetName),
	)

	require.Len(t, responses, 2)
	var passed, rejected []engineapi.RuleResponse
	for _, response := range responses {
		switch response.Status() {
		case engineapi.RuleStatusPass:
			passed = append(passed, response)
		case engineapi.RuleStatusError:
			rejected = append(rejected, response)
		}
	}
	require.Len(t, passed, 1)
	patched, _, _ := passed[0].PatchedTarget()
	require.NotNil(t, patched)
	assert.Equal(t, testPolicyNamespace, patched.GetNamespace())
	assert.Equal(t, testTargetName, patched.GetName())
	data, _, err := unstructured.NestedStringMap(patched.Object, "data")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"key": "value", "added": "new"}, data)

	assertIdentityRejected(t, rejected)
}

// Test_mutateExisting_pinsUIDAndResourceVersion checks that the patched target keeps the loaded uid and resourceVersion.
func Test_mutateExisting_pinsUIDAndResourceVersion(t *testing.T) {
	t.Parallel()
	mutation := kyvernov1.Mutation{PatchesJSON6902: "- op: remove\n  path: /metadata/uid\n" +
		"- op: remove\n  path: /metadata/resourceVersion\n" +
		"- op: add\n  path: /data/added\n  value: new"}

	responses := processMutateExisting(t, newTestPolicy(), false, mutation, newMutateExistingTarget(testPolicyNamespace, testTargetName))

	require.Len(t, responses, 1)
	assert.Equal(t, engineapi.RuleStatusPass, responses[0].Status())
	patched, _, _ := responses[0].PatchedTarget()
	require.NotNil(t, patched)
	assert.Equal(t, testTargetUID, patched.GetUID())
	assert.Equal(t, testTargetRV, patched.GetResourceVersion())
}
