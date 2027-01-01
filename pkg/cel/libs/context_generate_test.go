package libs

import (
	"context"
	"fmt"
	"testing"

	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	clientgodiscoveryfake "k8s.io/client-go/discovery/fake"
	clientrestmapper "k8s.io/client-go/restmapper"
	clienttesting "k8s.io/client-go/testing"

	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
)

type cachedScopeDiscovery struct {
	dclient.IDiscovery
	cached    discovery.CachedDiscoveryInterface
	findCalls *int
}

func (c cachedScopeDiscovery) CachedDiscoveryInterface() discovery.CachedDiscoveryInterface {
	return c.cached
}

func (c cachedScopeDiscovery) FindResources(group, version, kind, subresource string) (map[dclient.TopLevelApiDescription]metav1.APIResource, error) {
	if c.findCalls != nil {
		*c.findCalls = *c.findCalls + 1
	}
	return nil, fmt.Errorf("unexpected FindResources call for %s/%s/%s", group, version, kind)
}

func generateTestRESTMapper() meta.RESTMapper {
	gvs := []schema.GroupVersion{
		{Group: "", Version: "v1"},
		{Group: "rbac.authorization.k8s.io", Version: "v1"},
		{Group: "networking.k8s.io", Version: "v1"},
	}
	m := meta.NewDefaultRESTMapper(gvs)
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"}, meta.RESTScopeRoot)
	m.Add(schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "IngressClass"}, meta.RESTScopeRoot)
	return m
}

func TestGenerateResourcesRequiresContext(t *testing.T) {
	cp := &contextProvider{cliEvaluation: true, restMapper: generateTestRESTMapper()}
	data := []map[string]any{{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "example"},
	}}
	require.ErrorContains(t, cp.GenerateResources("default", data), "generate context is not initialized")
	require.Empty(t, cp.GetGeneratedResources())

	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "ConfigMap", "uid", false, false)
	require.NoError(t, cp.GenerateResources("default", data))
	require.Len(t, cp.GetGeneratedResources(), 1)
}

func clusterRoleBinding() map[string]any {
	return map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "ClusterRoleBinding",
		"metadata":   map[string]any{"name": "escalate"},
	}
}

// A namespaced policy passes its own namespace as the apply() argument, which
// satisfies the namespace-boundary check, but a cluster-scoped resource still
// escapes that namespace. It must be rejected.
func TestGenerateResources_NamespacedPolicyRejectsClusterScoped(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{clusterRoleBinding()})
	assert.Error(t, err, "namespaced policy must not generate a cluster-scoped resource")
	assert.Contains(t, err.Error(), "cross-scope generation denied")
	assert.Empty(t, cp.GetGeneratedResources())
}

// A namespaced resource generated into the policy namespace is still allowed.
func TestGenerateResources_NamespacedPolicyAllowsNamespaced(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{cm})
	assert.NoError(t, err)
	assert.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "tenant-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

// A cluster-scoped policy uses an empty namespace argument and may still
// generate cluster-scoped resources.
func TestGenerateResources_ClusterScopedPolicyAllowsClusterScoped(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "", "v1", "", "Namespace", "trigger-uid", false, false)

	err := cp.GenerateResources("", []map[string]any{clusterRoleBinding()})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Empty(t, cp.GetGeneratedResources()[0].GetNamespace())
}

// Regression test for kyverno/kyverno#15722: when the target resource was
// already generated by an earlier UR (e.g. a resync, a retry, or a
// cacheRestore pass), GenerateResources must still report it via
// GetGeneratedResources(). Callers such as WatchManager.SyncWatchers use an
// empty generated-resources list to mean "this policy no longer generates
// anything" and tear down the corresponding watcher/downstream resource. If
// an already-existing resource were silently dropped here, a concurrent UR
// for the same policy (created for a different trigger) would race in and
// delete a resource another UR had just legitimately created.
func TestGenerateResources_ExistingResourceReportedAsGenerated(t *testing.T) {
	existing := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "data",
				"namespace": "tenant-ns",
				"labels": map[string]any{
					kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:      "test-gpol",
					common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeNamespaced,
					common.GenerateTriggerNSLabel:   "tenant-ns",
					common.GenerateTriggerUIDLabel:  "trigger-uid",
				},
			},
		},
	}
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil, existing)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "data", cp.GetGeneratedResources()[0].GetName())
	assert.Equal(t, "tenant-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

// Two different triggers of the same policy must not "adopt" each other's
// downstream resource just because they happen to render the same target
// name/namespace: the existing resource's trigger-UID label has to match the
// trigger currently being processed, not merely the policy name.
func TestGenerateResources_DifferentTriggerExistingResourceNotAdopted(t *testing.T) {
	existing := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "data",
				"namespace": "tenant-ns",
				"labels": map[string]any{
					kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:     "test-gpol",
					common.GenerateTriggerUIDLabel: "other-trigger-uid",
				},
			},
		},
	}
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil, existing)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	assert.Empty(t, cp.GetGeneratedResources(), "a resource generated for a different trigger of the same policy must not be adopted")
}

// An existing resource that merely shares the same GVK/namespace/name but is
// NOT labeled as managed by this policy (e.g. an unrelated, user-created
// resource) must never be reported as generated -- otherwise it would be
// silently adopted by the policy and become subject to synchronize/delete
// behavior it was never meant to have.
func TestGenerateResources_UnmanagedExistingResourceNotAdopted(t *testing.T) {
	unrelated := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "data",
				"namespace": "tenant-ns",
				// no Kyverno management labels: this is a pre-existing,
				// user-owned resource that just happens to match.
			},
		},
	}
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil, unrelated)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	assert.Empty(t, cp.GetGeneratedResources(), "an unmanaged pre-existing resource must not be adopted")
}

// Companion case: restoreCache mode must not create the resource, but if it
// already exists it still needs to be reported so the watch manager's cache
// gets restored (the original purpose of cacheRestore, see
// kyverno/kyverno#13571).
// Regression test for kyverno/kyverno#16742: when the downstream resource
// already exists and is managed by this policy/trigger, a re-evaluation (e.g.
// on a trigger UPDATE with synchronize enabled) must update it in place with
// the newly rendered content instead of deleting and recreating it (or leaving
// it untouched).
func TestGenerateResources_ExistingResourceUpdatedInPlace(t *testing.T) {
	existing := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "data",
				"namespace": "tenant-ns",
				"labels": map[string]any{
					kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:      "test-gpol",
					common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeNamespaced,
					common.GenerateTriggerNSLabel:   "tenant-ns",
					common.GenerateTriggerUIDLabel:  "trigger-uid",
				},
			},
			"data": map[string]any{"quota": "10"},
		},
	}
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil, existing)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
		"data":       map[string]any{"quota": "50"},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)

	updated, err := fakeClient.GetResource(t.Context(), "v1", "ConfigMap", "tenant-ns", "data")
	require.NoError(t, err)
	quota, _, err := unstructured.NestedString(updated.Object, "data", "quota")
	require.NoError(t, err)
	assert.Equal(t, "50", quota, "existing downstream must be updated in place with the newly rendered content")
}

func TestGenerateResources_RestoreCacheReportsExistingButDoesNotCreate(t *testing.T) {
	existing := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "data",
				"namespace": "tenant-ns",
				"labels": map[string]any{
					kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:      "test-gpol",
					common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeNamespaced,
					common.GenerateTriggerNSLabel:   "tenant-ns",
					common.GenerateTriggerUIDLabel:  "trigger-uid",
				},
			},
		},
	}
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil, existing)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", true, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "data", cp.GetGeneratedResources()[0].GetName())

	notYetCreated := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "not-yet-created", "namespace": "tenant-ns"},
	}
	cp.ClearGeneratedResources()
	err = cp.GenerateResources("tenant-ns", []map[string]any{notYetCreated})
	require.NoError(t, err)
	assert.Empty(t, cp.GetGeneratedResources(), "restoreCache must not create resources that don't exist yet")
	_, err = fakeClient.GetResource(t.Context(), "v1", "ConfigMap", "tenant-ns", "not-yet-created")
	assert.Error(t, err, "restoreCache must not create resources that don't exist yet")
}

// Regression test for kyverno/kyverno#15444: a resource cloned from another
// namespace (e.g. a Secret synced by External Secrets that carries an
// ownerReference to an ExternalSecret CR) must have its ownerReferences
// stripped, otherwise the owner does not exist in the target namespace and
// the garbage collector deletes the generated resource almost immediately.
func TestGenerateResources_CrossNamespaceStripsOwnerReferences(t *testing.T) {
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":              "example",
			"namespace":         "kyverno",
			"uid":               "5b7dc768-9a06-4b25-b3e1-02b0e7b8d02a",
			"resourceVersion":   "12345",
			"creationTimestamp": "2026-01-01T00:00:00Z",
			"managedFields": []any{
				map[string]any{
					"apiVersion": "v1",
					"manager":    "external-secrets",
					"operation":  "Update",
				},
			},
			"ownerReferences": []any{
				map[string]any{
					"apiVersion":         "external-secrets.io/v1",
					"blockOwnerDeletion": true,
					"controller":         true,
					"kind":               "ExternalSecret",
					"name":               "example",
					"uid":                "16401acc-ab37-4b5d-b4e2-fbd6f952f602",
				},
			},
		},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)

	generated := cp.GetGeneratedResources()[0]
	assert.Equal(t, "tenant-ns", generated.GetNamespace())
	assert.Empty(t, generated.GetOwnerReferences(), "cross-namespace generation must strip ownerReferences")
	assert.Nil(t, generated.GetManagedFields(), "server-populated managedFields must not be copied")
	creationTimestamp := generated.GetCreationTimestamp()
	assert.True(t, creationTimestamp.IsZero(), "server-populated creationTimestamp must not be copied")
	assert.Equal(t, "5b7dc768-9a06-4b25-b3e1-02b0e7b8d02a", generated.GetLabels()[common.GenerateSourceUIDLabel],
		"metadata cleanup must not run before addGenerateLabels reads the source UID/resourceVersion")
}

// Companion case: generating into the same namespace as the source must keep
// the ownerReferences intact, as they remain valid there.
func TestGenerateResources_SameNamespaceKeepsOwnerReferences(t *testing.T) {
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	cp := &contextProvider{
		client:     fakeClient,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "example",
			"namespace": "tenant-ns",
			"ownerReferences": []any{
				map[string]any{
					"apiVersion": "external-secrets.io/v1",
					"kind":       "ExternalSecret",
					"name":       "example",
					"uid":        "16401acc-ab37-4b5d-b4e2-fbd6f952f602",
				},
			},
		},
	}
	err = cp.GenerateResources("tenant-ns", []map[string]any{cm})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)

	generated := cp.GetGeneratedResources()[0]
	assert.Equal(t, "tenant-ns", generated.GetNamespace())
	require.Len(t, generated.GetOwnerReferences(), 1, "same-namespace generation must keep ownerReferences")
	assert.Equal(t, "ExternalSecret", generated.GetOwnerReferences()[0].Kind)
}

func TestContextProvider_CloneIsolatesPerEvaluationState(t *testing.T) {
	original := &contextProvider{
		generatedResources: []*unstructured.Unstructured{
			{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "orig"}}},
		},
	}
	original.SetGenerateContext("policy-a", "default", "trigger-a", "default", "v1", "", "Pod", "uid-a", true, false)

	cloned := original.Clone()
	clone, ok := cloned.(*contextProvider)
	require.True(t, ok)

	// Clone is for per-worker execution; it must start with isolated mutable state.
	assert.Empty(t, clone.generatedResources)
	assert.Equal(t, original.genCtx, clone.genCtx)

	clone.SetGenerateContext("policy-b", "kube-system", "trigger-b", "kube-system", "v1", "", "Service", "uid-b", false, false)
	clone.generatedResources = append(clone.generatedResources, &unstructured.Unstructured{
		Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "clone"}},
	})

	assert.Equal(t, "policy-a", original.genCtx.policyName)
	assert.True(t, original.genCtx.restoreCache)
	require.Len(t, original.generatedResources, 1)
	assert.Equal(t, "orig", original.generatedResources[0].GetName())
}

// ssaTrackingClient wraps dclient.Interface and records whether ApplyResource
// was called, returning the submitted object directly (no strategic merge needed).
type ssaTrackingClient struct {
	dclient.Interface
	applyCalled bool
	applyResult *unstructured.Unstructured
}

func (c *ssaTrackingClient) ApplyResource(_ context.Context, _ string, _ string, _ string, _ string, obj interface{}, _ bool, _ string, _ ...string) (*unstructured.Unstructured, error) {
	c.applyCalled = true
	if u, ok := obj.(*unstructured.Unstructured); ok {
		result := u.DeepCopy()
		c.applyResult = result
		return result, nil
	}
	return nil, fmt.Errorf("unexpected type %T", obj)
}

// TestGenerateResources_ServerSideApply_Create verifies that when
// useServerSideApply is enabled and the resource does not yet exist,
// ApplyResource is called instead of CreateResource.
func TestGenerateResources_ServerSideApply_Create(t *testing.T) {
	base, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	base.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	mock := &ssaTrackingClient{Interface: base}
	cp := &contextProvider{
		client:     mock,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "Namespace", "trigger-uid", false, true)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "ssa-cm", "namespace": "default"},
		"data":       map[string]any{"key": "value"},
	}
	err = cp.GenerateResources("default", []map[string]any{cm})
	require.NoError(t, err)
	assert.True(t, mock.applyCalled, "ApplyResource must be called when useServerSideApply=true")
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "ssa-cm", cp.GetGeneratedResources()[0].GetName())
}

// TestGenerateResources_ServerSideApply_Update verifies that when
// useServerSideApply is enabled and the resource already exists,
// ApplyResource is called (not GetResource + skip), so the resource is updated.
func TestGenerateResources_ServerSideApply_Update(t *testing.T) {
	existing := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "ssa-cm",
				"namespace": "default",
				"labels": map[string]any{
					kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:     "test-gpol",
					common.GenerateTriggerUIDLabel: "trigger-uid",
				},
			},
			"data": map[string]any{"old-key": "old-value"},
		},
	}
	base, err := dclient.NewFakeClient(runtime.NewScheme(), nil, existing)
	require.NoError(t, err)
	base.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	mock := &ssaTrackingClient{Interface: base}
	cp := &contextProvider{
		client:     mock,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "Namespace", "trigger-uid", false, true)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "ssa-cm", "namespace": "default"},
		"data":       map[string]any{"new-key": "new-value"},
	}
	err = cp.GenerateResources("default", []map[string]any{cm})
	require.NoError(t, err)
	assert.True(t, mock.applyCalled, "ApplyResource must be called when useServerSideApply=true")
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "ssa-cm", cp.GetGeneratedResources()[0].GetName())
}

func TestGenerateResources_ServerSideApply_UnmanagedExistingResourceNotAdopted(t *testing.T) {
	unrelated := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "ssa-cm",
				"namespace": "default",
			},
		},
	}
	base, err := dclient.NewFakeClient(runtime.NewScheme(), nil, unrelated)
	require.NoError(t, err)
	base.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	mock := &ssaTrackingClient{Interface: base}
	cp := &contextProvider{
		client:     mock,
		restMapper: generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "Namespace", "trigger-uid", false, true)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "ssa-cm", "namespace": "default"},
	}
	err = cp.GenerateResources("default", []map[string]any{cm})
	require.NoError(t, err)
	assert.False(t, mock.applyCalled, "ApplyResource must not be called for unmanaged pre-existing resources")
	assert.Empty(t, cp.GetGeneratedResources(), "unmanaged pre-existing resources must not be adopted")
}

func TestGenerateResources_NamespacedPolicyRejectsTypedClusterScopedList(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind":       "List",
		"items": []any{
			map[string]any{
				"apiVersion": "rbac.authorization.k8s.io/v1",
				"kind":       "ClusterRoleBinding",
				"metadata":   map[string]any{"name": "escalate"},
			},
		},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err, "namespaced policy must not generate a cluster-scoped list item")
	assert.Contains(t, err.Error(), "cross-scope generation denied")
	assert.Empty(t, cp.GetGeneratedResources())
}

func TestGenerateResources_NamespacedPolicyAllowsTypedNamespacedList(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMapList",
		"items": []any{
			map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "data"},
			},
		},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{list}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "ConfigMap", cp.GetGeneratedResources()[0].GetKind())
	assert.Equal(t, "tenant-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

func TestGenerateResources_ExplicitKindWithItemsFieldIsPreserved(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "with-items"},
		"items":      []any{},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{cm}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "ConfigMap", cp.GetGeneratedResources()[0].GetKind())
}

func TestGenerateResources_RejectsUndiscoveredKindWithItemsField(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": "widget"},
		"items":      []any{},
	}})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine scope")
	assert.Empty(t, cp.GetGeneratedResources())
}

func TestGenerateResources_DeferredMapperPreservesExactListScope(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resources []metav1.APIResource
	}{
		{
			name: "widget before widgetlist",
			resources: []metav1.APIResource{
				{Name: "widgets", SingularName: "widget", Kind: "Widget", Namespaced: true},
				{Name: "widgetlists", SingularName: "widgetlist", Kind: "WidgetList", Namespaced: false},
			},
		},
		{
			name: "widgetlist before widget",
			resources: []metav1.APIResource{
				{Name: "widgetlists", SingularName: "widgetlist", Kind: "WidgetList", Namespaced: false},
				{Name: "widgets", SingularName: "widget", Kind: "Widget", Namespaced: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discoveryClient := &clientgodiscoveryfake.FakeDiscovery{
				Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{{
					GroupVersion: "example.com/v1",
					APIResources: tc.resources,
				}}},
			}
			cached := memory.NewMemCacheClient(discoveryClient)
			mapper := clientrestmapper.NewDeferredDiscoveryRESTMapper(cached)
			fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
			require.NoError(t, err)
			fakeClient.SetDiscovery(cachedScopeDiscovery{
				IDiscovery: dclient.NewFakeDiscoveryClient(nil),
				cached:     cached,
			})

			cp := &contextProvider{
				client:        fakeClient,
				cliEvaluation: true,
				restMapper:    mapper,
			}
			cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

			err = cp.GenerateResources("tenant-ns", []map[string]any{{
				"apiVersion": "example.com/v1",
				"kind":       "WidgetList",
				"metadata":   map[string]any{"name": "widgets"},
				"items":      []any{},
			}})
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "cross-scope generation denied")
			assert.Empty(t, cp.GetGeneratedResources())
		})
	}
}

func TestGenerateResources_DeferredMapperWrapperDoesNotRefreshDiscovery(t *testing.T) {
	discoveryClient := &clientgodiscoveryfake.FakeDiscovery{
		Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "secrets", SingularName: "secret", Kind: "Secret", Namespaced: true},
			},
		}}},
	}
	cached := memory.NewMemCacheClient(discoveryClient)
	mapper := clientrestmapper.NewDeferredDiscoveryRESTMapper(cached)
	findCalls := 0
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	fakeClient.SetDiscovery(cachedScopeDiscovery{
		IDiscovery: dclient.NewFakeDiscoveryClient(nil),
		cached:     cached,
		findCalls:  &findCalls,
	})

	cp := &contextProvider{
		client:        fakeClient,
		cliEvaluation: true,
		restMapper:    mapper,
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	require.NoError(t, cp.GenerateResources("test-ns", []map[string]any{{
		"apiVersion": "v1",
		"kind":       "SecretList",
		"metadata":   map[string]any{"name": "secrets"},
		"items": []any{
			map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "s1"}},
		},
	}}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "s1", cp.GetGeneratedResources()[0].GetName())
	assert.Equal(t, "test-ns", cp.GetGeneratedResources()[0].GetNamespace())
	assert.Zero(t, findCalls, "wrapper-kind checks must not call FindResources/refetchOnMiss")
}

func TestGenerateResources_ExplicitMapperNegativeIsAuthoritative(t *testing.T) {
	mapper := restmapperutils.NewDiscoveryRESTMapper([]*clientrestmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "example.com",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "cats", SingularName: "cat", Kind: "Cat", Namespaced: true}},
		},
	}})
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{
		Group: "other.example.com", Version: "v1", Resource: "catlists",
	}}))

	cp := &contextProvider{
		client:        fakeClient,
		cliEvaluation: true,
		restMapper:    mapper,
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	require.NoError(t, cp.GenerateResources("test-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "CatList",
		"metadata":   map[string]any{"name": "cats"},
		"items": []any{
			map[string]any{"apiVersion": "example.com/v1", "kind": "Cat", "metadata": map[string]any{"name": "felix"}},
		},
	}}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "Cat", cp.GetGeneratedResources()[0].GetKind())
	assert.Equal(t, "test-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

func TestGenerateResources_DeferredMapperExplicitListKindWithItemsField(t *testing.T) {
	discoveryClient := &clientgodiscoveryfake.FakeDiscovery{
		Fake: &clienttesting.Fake{
			Resources: []*metav1.APIResourceList{{
				GroupVersion: "example.com/v1",
				APIResources: []metav1.APIResource{
					{Name: "widgets", SingularName: "widget", Kind: "Widget", Namespaced: true},
					{Name: "widgetlists", SingularName: "widgetlist", Kind: "WidgetList", Namespaced: true},
				},
			}},
		},
	}
	mapper := clientrestmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(discoveryClient))

	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{
		Group: "example.com", Version: "v1", Resource: "widgetlists",
	}}))

	cp := &contextProvider{
		client:        fakeClient,
		cliEvaluation: true,
		restMapper:    mapper,
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "WidgetList",
		"metadata":   map[string]any{"name": "widgets"},
		"items":      []any{},
	}}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "WidgetList", cp.GetGeneratedResources()[0].GetKind())
}

func TestGenerateResources_NamespacedPolicyRejectsUndiscoveredListKind(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "tenant-ns", "v1", "", "Namespace", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "v1",
		"kind":       "NamespaceList",
		"metadata":   map[string]any{"name": "ns-list"},
	}})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine scope")
	assert.Empty(t, cp.GetGeneratedResources())
}

func TestGenerateResources_RejectsListItemWithoutKind(t *testing.T) {
	cp := &contextProvider{
		cliEvaluation: true,
		restMapper:    generateTestRESTMapper(),
	}
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMapList",
		"items": []any{
			map[string]any{"metadata": map[string]any{"name": "data"}},
		},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine item kind")
	assert.Empty(t, cp.GetGeneratedResources())
}
