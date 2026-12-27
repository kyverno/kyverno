package libs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestGeneratedItemsAPIVersionInheritance(t *testing.T) {
	typed := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMapList",
		"items": []any{
			map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": "typed"}},
		},
	}}
	explicit := func(apiVersion, kind string) bool {
		return apiVersion == "v1" && kind == "ConfigMap"
	}
	items, err := generatedItems(typed, explicit)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "v1", items[0].GetAPIVersion())
	assert.Equal(t, "ConfigMap", items[0].GetKind())

	generic := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "List",
		"items": []any{
			map[string]any{"kind": "NetworkPolicy", "metadata": map[string]any{"name": "unqualified"}},
		},
	}}
	items, err = generatedItems(generic, nil)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Empty(t, items[0].GetAPIVersion())
	assert.Equal(t, "NetworkPolicy", items[0].GetKind())
}

func TestGeneratedItemsExpandsOnlyConfirmedListWrappers(t *testing.T) {
	withItems := func(kind string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "example.com/v1",
			"kind":       kind,
			"metadata":   map[string]any{"name": "obj"},
			"items":      []any{},
		}}
	}

	items, err := generatedItems(withItems("Widget"), nil)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "Widget", items[0].GetKind())

	items, err = generatedItems(withItems("WidgetList"), func(apiVersion, kind string) bool {
		return apiVersion == "example.com/v1" && kind == "WidgetList"
	})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "WidgetList", items[0].GetKind())

	items, err = generatedItems(withItems("WidgetList"), func(apiVersion, kind string) bool {
		return apiVersion == "example.com/v1" && kind == "Widget"
	})
	require.NoError(t, err)
	assert.Empty(t, items)
}
