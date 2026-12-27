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
	items, err := generatedItems(typed, nil)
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
