package common

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/restmapper"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
)

func writeTestCRD(t *testing.T, dir, name, kind, plural string) string {
	t.Helper()
	content := `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: ` + plural + `.example.com
spec:
  group: example.com
  names:
    kind: ` + kind + `
    plural: ` + plural + `
    singular: ` + name + `
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
`
	path := filepath.Join(dir, name+".yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestLoadCrdsFromPathAccumulatesMultipleFiles(t *testing.T) {
	previous := data.GetProcessor()
	defer data.InjectProcessor(previous)
	data.InjectProcessor(data.NewCRDProcessor(nil))

	dir := t.TempDir()
	first := writeTestCRD(t, dir, "widget", "Widget", "widgets")
	second := writeTestCRD(t, dir, "gadget", "Gadget", "gadgets")

	require.NoError(t, LoadCrdsFromPath(first))
	require.NoError(t, LoadCrdsFromPath(second))
	// Reloading an earlier file must not duplicate or drop the others.
	require.NoError(t, LoadCrdsFromPath(first))

	groups := data.GetProcessor().GetResourceGroups()
	require.Len(t, groups, 1)
	assert.Len(t, groups[0].VersionedResources["v1"], 2)

	mapper := restmapper.NewDiscoveryRESTMapper(groups)
	for _, kind := range []string{"Widget", "Gadget"} {
		_, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: kind}, "v1")
		require.NoError(t, err, "kind %s must remain mapped", kind)
	}
}
