package libs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientrestmapper "k8s.io/client-go/restmapper"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
)

func TestNewFakeContextProvider(t *testing.T) {
	cp := NewFakeContextProvider()
	assert.Equal(
		t, &FakeContextProvider{
			resources:        map[string]map[string]map[string]*unstructured.Unstructured{},
			images:           map[string]map[string]any{},
			globalReferences: map[string]any{},
		},
		cp,
	)
}

func TestFakeContextProvider_GetGlobalReference(t *testing.T) {
	cp := &FakeContextProvider{}
	v, err := cp.GetGlobalReference("foo", "bar")
	assert.NoError(t, err)
	assert.Nil(t, v)

	cp2 := NewFakeContextProvider()
	v, err = cp2.GetGlobalReference("missing", "")
	assert.NoError(t, err)
	assert.Nil(t, v)

	cp2.AddGlobalReference("key", map[string]any{"hello": "world"})
	val, err := cp2.GetGlobalReference("key", "")
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"hello": "world"}, val)

	// Projection lookup: returns only the requested projection value
	cp3 := NewFakeContextProvider()
	cp3.AddGlobalReference("entry", map[string]any{
		"names": []interface{}{"dep-1", "dep-2"},
		"count": float64(2),
	})
	projVal, err := cp3.GetGlobalReference("entry", "names")
	assert.NoError(t, err)
	assert.Equal(t, []interface{}{"dep-1", "dep-2"}, projVal)

	projVal2, err := cp3.GetGlobalReference("entry", "count")
	assert.NoError(t, err)
	assert.Equal(t, float64(2), projVal2)

	// Missing projection returns error
	_, err = cp3.GetGlobalReference("entry", "nonexistent")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "projection")

	// Projection on non-map data returns error
	cp4 := NewFakeContextProvider()
	cp4.AddGlobalReference("list-entry", []interface{}{"a", "b"})
	_, err = cp4.GetGlobalReference("list-entry", "proj")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not an object")
}

func TestFakeContextProvider_AddGlobalReference_initializesNilMap(t *testing.T) {
	cp := &FakeContextProvider{}
	cp.AddGlobalReference("k", map[string]any{"v": true})
	got, err := cp.GetGlobalReference("k", "")
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"v": true}, got)
}

func TestFakeContextProvider_AddImageData(t *testing.T) {
	cp := NewFakeContextProvider()

	imageName := "nginx:latest"
	imageData := map[string]any{
		"image":    "nginx:latest",
		"registry": "index.docker.io",
		"digest":   "sha256:12345",
		"manifest": map[string]any{
			"annotations": map[string]any{
				"org.opencontainers.image.base.name": "debian:latest",
			},
		},
	}
	cp.AddImageData(imageName, imageData)
	got, err := cp.GetImageData(imageName, nil)
	assert.NoError(t, err)
	assert.Equal(t, imageData, got)
	got, err = cp.GetImageData("missing:latest", nil)
	assert.Error(t, err)
	assert.Nil(t, got)
}

func TestFakeContextProvider_PostResource(t *testing.T) {
	cp := &FakeContextProvider{}
	assert.Panics(t, func() { cp.PostResource("v1", "configmaps", "default", nil) })
}

func TestFakeContextProvider_AddResource(t *testing.T) {
	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "test-name",
		},
	}
	want, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	assert.NoError(t, err)
	cp := NewFakeContextProvider()
	assert.NoError(
		t,
		cp.AddResource(
			schema.GroupVersionResource{
				Version:  "v1",
				Resource: "configmaps",
			},
			cm,
		),
	)
	// get
	{
		got, err := cp.GetResource("v1", "configmaps", "test-ns", "test-name")
		assert.NoError(t, err)
		assert.Equal(t, want, got.Object)
	}
	{
		got, err := cp.GetResource("v1", "configmaps", "test-ns", "wrong-name")
		assert.Error(t, err)
		assert.Nil(t, got)
	}
	{
		got, err := cp.GetResource("v1", "configmaps", "wrong-ns", "test-name")
		assert.Error(t, err)
		assert.Nil(t, got)
	}
	{
		got, err := cp.GetResource("v1", "wrongs", "test-ns", "test-name")
		assert.Error(t, err)
		assert.Nil(t, got)
	}
	{
		got, err := cp.GetResource("wrong", "configmaps", "test-ns", "test-name")
		assert.Error(t, err)
		assert.Nil(t, got)
	}
	// list
	{
		got, err := cp.ListResources("v1", "configmaps", "test-ns", nil)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(got.Items))
	}
	{
		got, err := cp.ListResources("v1", "configmaps", "wrong-ns", nil)
		assert.NoError(t, err)
		assert.Equal(t, 0, len(got.Items))
	}
	{
		got, err := cp.ListResources("v1", "wrongs", "test-ns", nil)
		assert.Error(t, err)
		assert.Nil(t, got)
	}
	{
		got, err := cp.ListResources("wrong", "configmaps", "test-ns", nil)
		assert.Error(t, err)
		assert.Nil(t, got)
	}
}

func TestFakeContextProvider_Clone(t *testing.T) {
	original := &FakeContextProvider{
		generatedResources: make([]*unstructured.Unstructured, 0),
	}
	original.SetGenerateContext("policyA", "default", "triggerA", "default", "v1", "", "Pod", "123", true, false)

	// Pre-populate original to verify Clone() initializes an isolated, empty slice
	originalResource := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "ConfigMap"}}
	original.generatedResources = append(original.generatedResources, originalResource)

	cloneContext := original.Clone()
	clone, ok := cloneContext.(*FakeContextProvider)
	assert.True(t, ok, "cloned context should be of type *FakeContextProvider")

	clone.SetGenerateContext("policyB", "kube-system", "triggerB", "kube-system", "v1", "", "Service", "456", false, false)

	assert.Equal(t, "policyA", original.policyName)
	assert.Equal(t, true, original.restoreCache)

	assert.Equal(t, "policyB", clone.policyName)
	assert.Equal(t, false, clone.restoreCache)

	// Verify slice isolation
	assert.Len(t, original.generatedResources, 1)
	assert.Len(t, clone.generatedResources, 0)

	// Verify mutations don't leak to the original provider
	mockResource := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Pod"}}
	clone.generatedResources = append(clone.generatedResources, mockResource)

	assert.Len(t, original.generatedResources, 1)
	assert.Len(t, clone.generatedResources, 1)
}

func TestFakeContextProvider_ListResources(t *testing.T) {
	cp := NewFakeContextProvider()
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	crGVR := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}

	require.NoError(t, cp.AddResource(cmGVR, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-a",
			Namespace: "ns-a",
			Labels:    map[string]string{"app": "web", "tier": "frontend"},
		},
	}))
	require.NoError(t, cp.AddResource(cmGVR, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "db-a",
			Namespace: "ns-a",
			Labels:    map[string]string{"app": "db"},
		},
	}))
	require.NoError(t, cp.AddResource(cmGVR, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-b",
			Namespace: "ns-b",
			Labels:    map[string]string{"app": "web"},
		},
	}))
	require.NoError(t, cp.AddResource(cmGVR, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unlabeled-b",
			Namespace: "ns-b",
		},
	}))

	require.NoError(t, cp.AddResource(crGVR, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "role-a",
			Labels: map[string]string{"rbac": "admin"},
		},
	}))
	require.NoError(t, cp.AddResource(crGVR, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: "role-b",
		},
	}))

	itemIDs := func(list *unstructured.UnstructuredList) []string {
		ids := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			if item.GetNamespace() != "" {
				ids = append(ids, item.GetNamespace()+"/"+item.GetName())
			} else {
				ids = append(ids, item.GetName())
			}
		}
		return ids
	}

	tests := []struct {
		name       string
		apiVersion string
		resource   string
		namespace  string
		labels     map[string]string
		wantIDs    []string
		wantErr    bool
	}{
		{
			name:       "namespace-specific without selector",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "ns-a",
			labels:     nil,
			wantIDs:    []string{"ns-a/db-a", "ns-a/web-a"},
		},
		{
			name:       "all-namespaces with nil selector includes unlabeled",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "",
			labels:     nil,
			wantIDs:    []string{"ns-a/db-a", "ns-a/web-a", "ns-b/unlabeled-b", "ns-b/web-b"},
		},
		{
			name:       "all-namespaces with empty map selector",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "",
			labels:     map[string]string{},
			wantIDs:    []string{"ns-a/db-a", "ns-a/web-a", "ns-b/unlabeled-b", "ns-b/web-b"},
		},
		{
			name:       "namespace-specific with matching selector",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "ns-a",
			labels:     map[string]string{"app": "web"},
			wantIDs:    []string{"ns-a/web-a"},
		},
		{
			name:       "all-namespaces with matching selector excludes unlabeled",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "",
			labels:     map[string]string{"app": "web"},
			wantIDs:    []string{"ns-a/web-a", "ns-b/web-b"},
		},
		{
			name:       "namespace-specific with multi-label exact match",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "ns-a",
			labels:     map[string]string{"app": "web", "tier": "frontend"},
			wantIDs:    []string{"ns-a/web-a"},
		},
		{
			name:       "multi-label selector requires all labels to match same resource",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "ns-a",
			labels:     map[string]string{"app": "db", "tier": "frontend"},
			wantIDs:    []string{},
		},
		{
			name:       "unmatched selector in namespace returns empty list",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "ns-a",
			labels:     map[string]string{"app": "none"},
			wantIDs:    []string{},
		},
		{
			name:       "unmatched selector across all namespaces returns empty list",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "",
			labels:     map[string]string{"app": "none"},
			wantIDs:    []string{},
		},
		{
			name:       "unmatched namespace returns empty list",
			apiVersion: "v1",
			resource:   "configmaps",
			namespace:  "ns-missing",
			labels:     nil,
			wantIDs:    []string{},
		},
		{
			name:       "cluster-scoped resources in empty namespace without selector",
			apiVersion: "rbac.authorization.k8s.io/v1",
			resource:   "clusterroles",
			namespace:  "",
			labels:     nil,
			wantIDs:    []string{"role-a", "role-b"},
		},
		{
			name:       "cluster-scoped resources in empty namespace with selector",
			apiVersion: "rbac.authorization.k8s.io/v1",
			resource:   "clusterroles",
			namespace:  "",
			labels:     map[string]string{"rbac": "admin"},
			wantIDs:    []string{"role-a"},
		},
		{
			name:       "unknown resource returns error",
			apiVersion: "v1",
			resource:   "wrongs",
			namespace:  "ns-a",
			wantErr:    true,
		},
		{
			name:       "unknown apiVersion returns error",
			apiVersion: "wrong",
			resource:   "configmaps",
			namespace:  "ns-a",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cp.ListResources(tt.apiVersion, tt.resource, tt.namespace, tt.labels)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantIDs, itemIDs(got))
		})
	}
}

// A namespaced GeneratingPolicy passes its own namespace as the apply() argument, which satisfies
// the namespace-boundary check, but a cluster-scoped resource still escapes that namespace. The
// fake provider must reject it like the real one does, so an offline test cannot pass for a
// generation the cluster would deny.
func TestFakeGenerateResources_NamespacedPolicyRejectsClusterScoped(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(generateTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{clusterRoleBinding()})
	assert.Error(t, err, "namespaced policy must not generate a cluster-scoped resource")
	assert.Contains(t, err.Error(), "cross-scope generation denied")
	assert.Empty(t, cp.GetGeneratedResources())
}

// A namespaced resource generated into the policy namespace is still allowed.
func TestFakeGenerateResources_NamespacedPolicyAllowsNamespaced(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(generateTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "data", "namespace": "tenant-ns"},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{cm}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "tenant-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

// A cluster-scoped policy uses an empty namespace argument and may still generate cluster-scoped
// resources.
func TestFakeGenerateResources_ClusterScopedPolicyAllowsClusterScoped(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(generateTestRESTMapper())
	cp.SetGenerateContext("test-gpol", "", "trigger", "", "v1", "", "Namespace", "trigger-uid", false, false)

	require.NoError(t, cp.GenerateResources("", []map[string]any{clusterRoleBinding()}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Empty(t, cp.GetGeneratedResources()[0].GetNamespace())
}

// A List containing a cluster-scoped item is subject to the same cross-scope check.
func TestFakeGenerateResources_NamespacedPolicyRejectsClusterScopedListItem(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(generateTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "List",
		"items":      []any{clusterRoleBinding()},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cross-scope generation denied")
	assert.Empty(t, cp.GetGeneratedResources())
}

func fakeScopeTestRESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Version: "v1"},
		{Group: "rbac.authorization.k8s.io", Version: "v1"},
	})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
	mapper.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"}, meta.RESTScopeRoot)
	return mapper
}

// A cluster-scoped policy may pass a non-empty namespace argument, but the cluster-scoped target
// must not keep that namespace, for a single resource and for items of a typed List.
func TestFakeGenerateResources_ClusterScopedPolicyClearsNamespace(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{clusterRoleBinding()}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Empty(t, cp.GetGeneratedResources()[0].GetNamespace())

	cp.ClearGeneratedResources()
	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "NamespaceList",
		"items": []any{
			map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "ns-one"}},
		},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{list}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Empty(t, cp.GetGeneratedResources()[0].GetNamespace())
	assert.Equal(t, "Namespace", cp.GetGeneratedResources()[0].GetKind())
	assert.Equal(t, "v1", cp.GetGeneratedResources()[0].GetAPIVersion())
}

// List items that omit kind cannot be typed safely from the list kind alone.
func TestFakeGenerateResources_RejectsListItemWithoutKind(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "NamespaceList",
		"items": []any{
			map[string]any{"metadata": map[string]any{"name": "ns-one"}},
		},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine item kind")
	assert.Empty(t, cp.GetGeneratedResources())
}

// List items keep their own type metadata, so scope checks see the item's actual type.
func TestFakeGenerateResources_NamespacedPolicyRejectsTypedClusterScopedList(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []any{
			map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "should-not-exist"}},
		},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cross-scope generation denied")
	assert.Empty(t, cp.GetGeneratedResources())
}

func TestFakeGenerateResources_NamespacedPolicyAllowsTypedNamespacedList(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMapList",
		"items": []any{
			map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "allowed"}},
		},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{list}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "ConfigMap", cp.GetGeneratedResources()[0].GetKind())
	assert.Equal(t, "tenant-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

// A list item that carries kind but omits apiVersion inherits the list's apiVersion.
func TestFakeGenerateResources_ListItemInheritsAPIVersion(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMapList",
		"items": []any{
			map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "inherited"}},
		},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{list}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "v1", cp.GetGeneratedResources()[0].GetAPIVersion())
	assert.Equal(t, "ConfigMap", cp.GetGeneratedResources()[0].GetKind())
	assert.Equal(t, "tenant-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

func TestFakeGenerateResources_AllowsFeatureGatedBuiltin(t *testing.T) {
	groups, err := data.APIGroupResources()
	require.NoError(t, err)

	cp := NewFakeContextProvider()
	cp.SetRESTMapper(restmapperutils.NewDiscoveryRESTMapper(groups))
	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	err = cp.GenerateResources("", []map[string]any{{
		"apiVersion": "admissionregistration.k8s.io/v1alpha1",
		"kind":       "MutatingAdmissionPolicy",
		"metadata":   map[string]any{"name": "generated-map"},
	}})
	require.NoError(t, err)
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "MutatingAdmissionPolicy", cp.GetGeneratedResources()[0].GetKind())
	assert.Empty(t, cp.GetGeneratedResources()[0].GetNamespace())
}

func TestFakeGenerateResources_PreservesExplicitKindWithItemsField(t *testing.T) {
	mapper := restmapperutils.NewDiscoveryRESTMapper([]*clientrestmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "example.com",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "widgets", SingularName: "widget", Kind: "Widget", Namespaced: false}},
		},
	}})

	cp := NewFakeContextProvider()
	cp.SetRESTMapper(mapper)
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": "widget"},
		"items":      []any{},
	}})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cross-scope generation denied")
	assert.Empty(t, cp.GetGeneratedResources())

	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)
	require.NoError(t, cp.GenerateResources("", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": "widget"},
		"items":      []any{map[string]any{"name": "ordinary-field"}},
	}}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "Widget", cp.GetGeneratedResources()[0].GetKind())
	items, found, err := unstructured.NestedSlice(cp.GetGeneratedResources()[0].Object, "items")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Len(t, items, 1)
}

func TestFakeGenerateResources_RejectsUndiscoveredKindWithItemsField(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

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

func TestFakeGenerateResources_PreservesExplicitListKindWithItemsField(t *testing.T) {
	mapper := restmapperutils.NewDiscoveryRESTMapper([]*clientrestmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "example.com",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "widgetlists", SingularName: "widgetlist", Kind: "WidgetList", Namespaced: true}},
		},
	}})

	cp := NewFakeContextProvider()
	cp.SetRESTMapper(mapper)
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "WidgetList",
		"metadata":   map[string]any{"name": "widgets"},
		"items":      []any{},
	}}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "WidgetList", cp.GetGeneratedResources()[0].GetKind())
}

func TestFakeListResourcesIncludesListMetadataAndGenerates(t *testing.T) {
	cp := NewFakeContextProvider()
	configMap := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "source", "namespace": "default"},
	}}
	require.NoError(t, cp.AddResource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, configMap))

	list, err := cp.ListResources("v1", "configmaps", "default", nil)
	require.NoError(t, err)
	assert.Equal(t, "v1", list.GetAPIVersion())
	assert.Equal(t, "List", list.GetKind())

	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)
	require.NoError(t, cp.GenerateResources("test-ns", []map[string]any{list.UnstructuredContent()}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "ConfigMap", cp.GetGeneratedResources()[0].GetKind())
	assert.Equal(t, "test-ns", cp.GetGeneratedResources()[0].GetNamespace())
}

func TestFakeGenerateResources_RejectsUndiscoveredListKindAlias(t *testing.T) {
	mapper := restmapperutils.NewDiscoveryRESTMapper([]*clientrestmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "example.com",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "dogs", SingularName: "dog", Kind: "Dog", Namespaced: true}},
		},
	}})

	cp := NewFakeContextProvider()
	cp.SetRESTMapper(mapper)
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "example.com/v1", "", "Dog", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "DogList",
		"metadata":   map[string]any{"name": "dogs"},
	}})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine scope")
	assert.Empty(t, cp.GetGeneratedResources())
}

func TestFakeGenerateResources_RejectsListWithMissingAPIVersion(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"kind": "ConfigMapList",
		"items": []any{
			map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "no-version"}},
		},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine scope")
	assert.Empty(t, cp.GetGeneratedResources())
}

// When the offline mapper does not know a generated kind, a namespaced policy must not be assumed
// to generate a namespaced resource; the scope is reported as indeterminate.
func TestFakeGenerateResources_NamespacedPolicyRejectsUnknownScope(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-ngpol", "tenant-ns", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": "widget"},
	}})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine scope")
	assert.Contains(t, err.Error(), "--crd-paths")
	assert.Empty(t, cp.GetGeneratedResources())
}

func TestFakeGenerateResources_ClusterScopedPolicyRejectsUnknownScope(t *testing.T) {
	cp := NewFakeContextProvider()
	cp.SetRESTMapper(fakeScopeTestRESTMapper())
	cp.SetGenerateContext("test-gpol", "", "trigger", "tenant-ns", "v1", "", "ConfigMap", "trigger-uid", false, false)

	err := cp.GenerateResources("tenant-ns", []map[string]any{{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": "widget"},
	}})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine scope")
	assert.Empty(t, cp.GetGeneratedResources())
}

// A confirmed typed list may not contain items without a kind; they are rejected instead of
// being assigned a guessed kind.
func TestFakeGenerateResources_RejectsListWithUntypedItems(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "example.com", Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Cat"}, meta.RESTScopeNamespace)

	cp := NewFakeContextProvider()
	cp.SetRESTMapper(mapper)
	cp.SetGenerateContext("test-gpol", "", "trigger", "default", "v1", "", "ConfigMap", "trigger-uid", false, false)

	list := map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "CatList",
		"items": []any{
			map[string]any{"metadata": map[string]any{"name": "felix"}},
		},
	}
	err := cp.GenerateResources("tenant-ns", []map[string]any{list})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unable to determine item kind")
	assert.Empty(t, cp.GetGeneratedResources())

	// Items that carry their own type still work in a typed list.
	list["items"] = []any{
		map[string]any{
			"apiVersion": "example.com/v1",
			"kind":       "Cat",
			"metadata":   map[string]any{"name": "felix"},
		},
	}
	require.NoError(t, cp.GenerateResources("tenant-ns", []map[string]any{list}))
	require.Len(t, cp.GetGeneratedResources(), 1)
	assert.Equal(t, "Cat", cp.GetGeneratedResources()[0].GetKind())
}
