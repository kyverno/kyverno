package loader

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestNewClusterLoader(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		_, cancel := context.WithCancel(context.Background())
		loader, err := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
			Concurrency:   2,
			BatchSize:     100,
		})
		assert.NoError(t, err)
		assert.NotNil(t, loader)
		loader.Close(cancel)
	})

	t.Run("nil client", func(t *testing.T) {
		_, err := NewClusterLoader(nil, ResourceOptions{})
		assert.Error(t, err)
	})
}

func TestClusterLoader_LoadResources(t *testing.T) {
	t.Run("basic load", func(t *testing.T) {
		obj := &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]interface{}{
					"name":      "test-pod",
					"namespace": "default",
				},
			},
		}

		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil, obj)
		loader, _ := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{
				{
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			Concurrency: 2,
			BatchSize:   100, // Must be >= 100 per your validation
			Namespace:   "default",
			Timeout:     5 * time.Minute,
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer loader.Close(cancel)
		result, err := loader.LoadResources(ctx)
		assert.NoError(t, err)
		if assert.Len(t, result.Resources, 1) {
			assert.Equal(t, "test-pod", result.Resources[0].GetName())
		}
	})

	t.Run("closed loader", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		loader, _ := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{
				{
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			Concurrency: 2,
			BatchSize:   100,
			Timeout:     5 * time.Minute,
		})
		ctx, cancel := context.WithCancel(context.Background())
		loader.Close(cancel)
		_, err := loader.LoadResources(ctx)
		assert.Error(t, err)
	})
}

func TestClusterLoader_Options(t *testing.T) {
	t.Run("invalid options", func(t *testing.T) {
		loader := &ClusterLoader{}
		err := loader.validateOptions(ResourceOptions{})
		assert.Error(t, err)
	})

	t.Run("valid options", func(t *testing.T) {
		loader := &ClusterLoader{}
		err := loader.validateOptions(ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
			Concurrency:   2,
			BatchSize:     100,
		})
		assert.NoError(t, err)
	})
}

func TestClusterLoader_Tasks(t *testing.T) {
	t.Run("create tasks", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		loader := &ClusterLoader{
			resourceOptions: ResourceOptions{
				ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
				Namespace:     "test",
			},
			client: client,
		}

		tasks := loader.createLoadingTasks()
		assert.Len(t, tasks, 1)
		assert.Equal(t, "test", tasks[0].Namespace)
	})
}

func TestClusterLoader_Close(t *testing.T) {
	t.Run("double close", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		loader, _ := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
		})
		_, cancel := context.WithCancel(context.Background())
		assert.NoError(t, loader.Close(cancel))
		assert.NoError(t, loader.Close(cancel))
	})
}

func TestClusterLoader_LoadResourcesExceedingQueueSize(t *testing.T) {
	const totalKinds = 12
	apiResources := make([]metav1.APIResource, 0, totalKinds)
	gvks := make([]schema.GroupVersionKind, 0, totalKinds)
	listKinds := make(map[schema.GroupVersionResource]string, totalKinds)
	objects := make([]runtime.Object, 0, totalKinds)
	scheme := runtime.NewScheme()

	for i := 0; i < totalKinds; i++ {
		kind := fmt.Sprintf("Widget%d", i)
		plural := fmt.Sprintf("widget%ds", i)
		apiResources = append(apiResources, metav1.APIResource{
			Name:       plural,
			Kind:       kind,
			Namespaced: true,
		})
		gvk := schema.GroupVersionKind{Group: "alpha.example.com", Version: "v1", Kind: kind}
		gvks = append(gvks, gvk)
		gvr := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: plural}
		listKinds[gvr] = kind + "List"
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "alpha.example.com", Version: "v1", Kind: kind + "List"}, &unstructured.UnstructuredList{})
		objects = append(objects, &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "alpha.example.com/v1",
				"kind":       kind,
				"metadata": map[string]interface{}{
					"name":      fmt.Sprintf("item-%d", i),
					"namespace": "default",
				},
			},
		})
	}

	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objects...)
	delegate := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{
		Resources: []*metav1.APIResourceList{{
			GroupVersion: "alpha.example.com/v1",
			APIResources: apiResources,
		}},
	}}
	client := dclient.NewFakeClientWithDisco(dynClient, nil, dclient.NewServerResourcesDiscovery(delegate))

	loader, err := NewClusterLoader(client, ResourceOptions{
		ResourceTypes:   gvks,
		Concurrency:     2,
		BatchSize:       100,
		Namespace:       "default",
		ContinueOnError: true,
		Timeout:         5 * time.Second,
	})
	assert.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer loader.Close(cancel)

	result, err := loader.LoadResources(ctx)
	assert.NoError(t, err)
	assert.Len(t, result.Resources, totalKinds)
	assert.Empty(t, result.Report.Errors)
}
