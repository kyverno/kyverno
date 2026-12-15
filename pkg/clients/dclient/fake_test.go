package dclient

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestNewFakeClientDoesNotPanicOnDuplicateObjects(t *testing.T) {
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}
	objects := []runtime.Object{
		newUnstructured("v1", "ConfigMap", "ns-foo", "cm1"),
		// same object loaded twice, e.g. the same manifest passed to apply twice
		newUnstructured("v1", "ConfigMap", "ns-foo", "cm1"),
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

		obj, err = client.GetResource(context.Background(), "v1", "ConfigMap", "ns-bar", "cm1")
		require.NoError(t, err)
		assert.Equal(t, "ns-bar", obj.GetNamespace())
	})
}
