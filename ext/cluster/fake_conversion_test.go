package cluster

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func TestConvertCRDToAPIGroupResourcesSkipsUnservedVersions(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "widgets",
				Kind:   "Widget",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: false, Storage: false},
				{Name: "v2", Served: true, Storage: true},
			},
		},
	}

	groups := convertCRDToAPIGroupResources(crd)
	require.Len(t, groups.Group.Versions, 1)
	assert.Equal(t, "v2", groups.Group.Versions[0].Version)
	assert.Equal(t, "v2", groups.Group.PreferredVersion.Version)
	_, hasUnserved := groups.VersionedResources["v1"]
	assert.False(t, hasUnserved)
	assert.Len(t, groups.VersionedResources["v2"], 1)
}
