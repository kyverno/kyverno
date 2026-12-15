package dclient

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestNewFakeClientDoesNotPanicOnDuplicateObjects(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	objects := []runtime.Object{
		newUnstructuredWithSpec("v1", "ConfigMap", "ns-foo", "cm1", map[string]interface{}{"marker": "first"}),
		// same object loaded twice, e.g. the same manifest passed to apply twice
		newUnstructuredWithSpec("v1", "ConfigMap", "ns-foo", "cm1", map[string]interface{}{"marker": "second"}),
		// same name in another namespace is a different object and must be kept
		newUnstructured("v1", "ConfigMap", "ns-bar", "cm1"),
	}

	require.NotPanics(t, func() {
		client, err := NewFakeClient(runtime.NewScheme(), gvrToListKind, objects...)
		require.NoError(t, err)
		require.NotNil(t, client)
		client.SetDiscovery(NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "configmaps"}}))

		obj, err := client.GetResource(context.Background(), "v1", "ConfigMap", "ns-foo", "cm1")
		require.NoError(t, err)
		assert.Equal(t, "cm1", obj.GetName())
		marker, found, err := unstructured.NestedString(obj.Object, "spec", "marker")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "first", marker, "the first loaded object should win")

		obj, err = client.GetResource(context.Background(), "v1", "ConfigMap", "ns-bar", "cm1")
		require.NoError(t, err)
		assert.Equal(t, "ns-bar", obj.GetNamespace())
	})
}
