package cluster

import (
	"context"
	"testing"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestDClient_ConstructionDoesNotPanicWithWildcardMutateExisting(t *testing.T) {
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName("default")
	ns.SetLabels(map[string]string{"context": "invalid-value"})

	cluster := fakeCluster{}

	// DClient must not panic when building the client.
	var client any
	require.NotPanics(t, func() {
		var err error
		client, err = cluster.DClient([]runtime.Object{ns})
		require.NoError(t, err)
	}, "DClient() must not panic when registering Namespace objects")

	assert.NotNil(t, client)
}

// TestDClient_DuplicateObjects verifies that loading the same object twice, which the
// `kyverno test` command does when one object is listed as both a resource and a target
// resource, builds the client instead of panicking.
func TestDClient_DuplicateObjects(t *testing.T) {
	cm := func(marker string) runtime.Object {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("v1")
		u.SetKind("ConfigMap")
		u.SetNamespace("default")
		u.SetName("cm1")
		u.Object["data"] = map[string]interface{}{"marker": marker}
		return u
	}

	var err error
	var client dclient.Interface
	require.NotPanics(t, func() {
		client, err = fakeCluster{}.DClient([]runtime.Object{cm("first"), cm("second")})
		require.NoError(t, err)
	}, "DClient() must not panic when the same object is loaded twice")

	obj, err := client.GetResource(context.Background(), "v1", "ConfigMap", "default", "cm1")
	require.NoError(t, err)
	assert.Equal(t, "cm1", obj.GetName())
	marker, found, err := unstructured.NestedString(obj.Object, "data", "marker")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "first", marker, "the first loaded object should win")
}

// TestDClient_ListNamespacesSucceeds verifies that after DClient() is built
// with Namespace objects, a .List() call on namespaces completes without
// panicking and returns the expected resources.
func TestDClient_ListNamespacesSucceeds(t *testing.T) {
	ns1 := &unstructured.Unstructured{}
	ns1.SetAPIVersion("v1")
	ns1.SetKind("Namespace")
	ns1.SetName("default")

	ns2 := &unstructured.Unstructured{}
	ns2.SetAPIVersion("v1")
	ns2.SetKind("Namespace")
	ns2.SetName("kube-system")

	cluster := fakeCluster{}
	client, err := cluster.DClient([]runtime.Object{ns1, ns2})
	require.NoError(t, err)

	// This .List() call is exactly what panicked before the fix.
	// The engine calls this when evaluating mutateExisting with name: "*".
	var list *unstructured.UnstructuredList
	require.NotPanics(t, func() {
		list, err = client.ListResource(context.Background(), "v1", "Namespace", "", nil)
	}, "ListResource on Namespace must not panic")

	require.NoError(t, err)
	assert.Len(t, list.Items, 2)
}

// TestDClient_MultipleResourceTypesDoNotPanic verifies that DClient handles
// multiple different resource types without panicking, including when the same
// kind appears more than once (deduplication path).
func TestDClient_MultipleResourceTypesDoNotPanic(t *testing.T) {
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName("default")

	pod := &unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	pod.SetName("my-pod")
	pod.SetNamespace("default")

	ns2 := &unstructured.Unstructured{}
	ns2.SetAPIVersion("v1")
	ns2.SetKind("Namespace")
	ns2.SetName("kube-system")

	cluster := fakeCluster{}

	require.NotPanics(t, func() {
		client, err := cluster.DClient([]runtime.Object{ns, pod, ns2})
		require.NoError(t, err)
		assert.NotNil(t, client)
	})
}

// TestDClient_EmptyObjectListDoesNotPanic ensures a trivial empty case works.
func TestDClient_EmptyObjectListDoesNotPanic(t *testing.T) {
	cluster := fakeCluster{}
	require.NotPanics(t, func() {
		client, err := cluster.DClient([]runtime.Object{})
		require.NoError(t, err)
		assert.NotNil(t, client)
	})
}

// TestDClient_ConfigMapListDoesNotPanic verifies the fix works for resource
// types other than Namespace (general non-CRD resource path).
func TestDClient_ConfigMapListDoesNotPanic(t *testing.T) {
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	cm.SetName("my-config")
	cm.SetNamespace("default")

	cluster := fakeCluster{}
	client, err := cluster.DClient([]runtime.Object{cm})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		_, err = client.ListResource(context.Background(), "v1", "ConfigMap", "default", nil)
	}, "ListResource on ConfigMap must not panic")

	assert.NoError(t, err)
}

// TestDClient_CustomResourceNonStandardPluralListSucceeds verifies that a CR instance
// is findable via resource.List when the CRD declares a plural name that differs from
// what meta.UnsafeGuessKindToResource would produce.
//
// Concretely: kind "TeleportRoleV8" has CRD plural "teleportrolesv8", but the heuristic
// produces "teleportrolev8s". tracker.Add stores instances under the heuristic key;
// DClient wraps the dynamic interface so that callers using the correct CRD plural
// ("teleportrolesv8") are transparently redirected to where the tracker stored them.
func TestDClient_CustomResourceNonStandardPluralListSucceeds(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "teleportrolesv8.resources.teleport.dev",
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "resources.teleport.dev",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "teleportrolesv8",
				Singular: "teleportrolev8",
				Kind:     "TeleportRoleV8",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true},
			},
		},
	}

	role := &unstructured.Unstructured{}
	role.SetAPIVersion("resources.teleport.dev/v1")
	role.SetKind("TeleportRoleV8")
	role.SetName("my-team-dev-role")
	role.SetNamespace("teleport")

	cluster := fakeCluster{}
	client, err := cluster.DClient([]runtime.Object{crd, role})
	require.NoError(t, err)

	// Query using the CRD-declared plural — this is exactly the GVR that CEL
	// resource.List("resources.teleport.dev/v1", "teleportrolesv8", "teleport") uses.
	list, err := client.GetDynamicInterface().
		Resource(schema.GroupVersionResource{
			Group:    "resources.teleport.dev",
			Version:  "v1",
			Resource: "teleportrolesv8",
		}).
		Namespace("teleport").
		List(context.Background(), metav1.ListOptions{})

	require.NoError(t, err)
	assert.Len(t, list.Items, 1,
		"resource.List should find the instance under the CRD-declared plural, not the heuristic guess")
}

// TestDClient_CustomResourceNonStandardPluralGetSucceeds verifies that a CR instance
// is findable via resource.Get when the CRD declares a plural name that differs from
// what meta.UnsafeGuessKindToResource would produce.
func TestDClient_CustomResourceNonStandardPluralGetSucceeds(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "teleportrolesv8.resources.teleport.dev",
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "resources.teleport.dev",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "teleportrolesv8",
				Singular: "teleportrolev8",
				Kind:     "TeleportRoleV8",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true},
			},
		},
	}

	role := &unstructured.Unstructured{}
	role.SetAPIVersion("resources.teleport.dev/v1")
	role.SetKind("TeleportRoleV8")
	role.SetName("my-team-dev-role")
	role.SetNamespace("teleport")

	cluster := fakeCluster{}
	client, err := cluster.DClient([]runtime.Object{crd, role})
	require.NoError(t, err)

	got, err := client.GetDynamicInterface().
		Resource(schema.GroupVersionResource{
			Group:    "resources.teleport.dev",
			Version:  "v1",
			Resource: "teleportrolesv8",
		}).
		Namespace("teleport").
		Get(context.Background(), "my-team-dev-role", metav1.GetOptions{})

	require.NoError(t, err)
	assert.Equal(t, "my-team-dev-role", got.GetName(),
		"resource.Get should find the instance under the CRD-declared plural, not the heuristic guess")
}

// TestDClient_UnstructuredCRDDuplicateRetainsCRDRegistration verifies that when a CRD
// is loaded once as an unstructured object (for example from resources) and again as a
// typed object (from cluster resources), the duplicate does not hide the CRD's declared
// GVR from registration.
func TestDClient_UnstructuredCRDDuplicateRetainsCRDRegistration(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        "teleportrolesv8.resources.teleport.dev",
			Annotations: map[string]string{"source": "typed"},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "resources.teleport.dev",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "teleportrolesv8",
				Singular: "teleportrolev8",
				Kind:     "TeleportRoleV8",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true},
			},
		},
	}
	unstructuredCRD, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
	require.NoError(t, err)
	unstructuredCopy := &unstructured.Unstructured{Object: unstructuredCRD}
	unstructuredCopy.SetAnnotations(map[string]string{"source": "unstructured"})

	role := &unstructured.Unstructured{}
	role.SetAPIVersion("resources.teleport.dev/v1")
	role.SetKind("TeleportRoleV8")
	role.SetName("my-team-dev-role")
	role.SetNamespace("teleport")

	cluster := fakeCluster{}
	client, err := cluster.DClient([]runtime.Object{
		unstructuredCopy,
		crd,
		role,
	})
	require.NoError(t, err)

	list, err := client.GetDynamicInterface().
		Resource(schema.GroupVersionResource{
			Group:    "resources.teleport.dev",
			Version:  "v1",
			Resource: "teleportrolesv8",
		}).
		Namespace("teleport").
		List(context.Background(), metav1.ListOptions{})

	require.NoError(t, err)
	assert.Len(t, list.Items, 1,
		"the typed CRD's declared plural should still be registered when an unstructured duplicate is loaded first")
}

// TestNormalizeCRDsKeepsFirstCopyAsTypedCRD verifies that normalization
// converts the unstructured copy and that deduplication after it keeps the
// first copy (its annotations) as a typed CustomResourceDefinition.
func TestNormalizeCRDsKeepsFirstCopyAsTypedCRD(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        "teleportrolesv8.resources.teleport.dev",
			Annotations: map[string]string{"source": "typed"},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "resources.teleport.dev",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "teleportrolesv8",
				Singular: "teleportrolev8",
				Kind:     "TeleportRoleV8",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true},
			},
		},
	}
	unstructuredCRD, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
	require.NoError(t, err)
	unstructuredCopy := &unstructured.Unstructured{Object: unstructuredCRD}
	unstructuredCopy.SetAnnotations(map[string]string{"source": "unstructured"})

	normalized := normalizeCRDs([]runtime.Object{unstructuredCopy, crd})
	require.Len(t, normalized, 2)

	first, ok := normalized[0].(*apiextensionsv1.CustomResourceDefinition)
	require.True(t, ok, "the unstructured CRD should be normalized to its typed form")
	assert.Equal(t, "unstructured", first.GetAnnotations()["source"],
		"normalization should preserve the first copy's annotations")

	deduped := dclient.RemoveDuplicateObjects(normalized)
	require.Len(t, deduped, 1)
	kept, ok := deduped[0].(*apiextensionsv1.CustomResourceDefinition)
	require.True(t, ok, "deduplication should keep the typed CRD")
	assert.Equal(t, "unstructured", kept.GetAnnotations()["source"],
		"deduplication should keep the first loaded copy")
}

// TestNormalizeCRDsKeepsOriginalWhenConversionFails verifies that a CRD-shaped
// unstructured object that cannot be converted is returned unchanged rather
// than dropped.
func TestNormalizeCRDsKeepsOriginalWhenConversionFails(t *testing.T) {
	bad := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": "bad.example.com"},
		"spec":       "not-an-object",
	}}

	normalized := normalizeCRDs([]runtime.Object{bad})
	require.Len(t, normalized, 1)
	assert.Same(t, bad, normalized[0],
		"an object that cannot be converted should be kept as it was")
}

// TestDClient_CRDListDoesNotPanic verifies the list behavior works for custom resources.
func TestDClient_CRDListDoesNotPanic(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "widgets.example.com",
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:   "widgets",
				Singular: "widget",
				Kind:     "Widget",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Served:  true,
					Storage: true,
				},
			},
		},
	}

	cluster := fakeCluster{}
	client, err := cluster.DClient([]runtime.Object{crd})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		_, err = client.ListResource(context.Background(), "example.com/v1", "Widget", "default", nil)
	}, "ListResource on CRD must not panic")

	assert.NoError(t, err)
}
