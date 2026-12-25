package restmapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/restmapper"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
)

type mockDiscoveryWithMapper struct {
	dclient.IDiscovery
	mapper meta.RESTMapper
}

func (m *mockDiscoveryWithMapper) RESTMapper() meta.RESTMapper {
	return m.mapper
}

type mockClientWithDiscovery struct {
	dclient.Interface
	disco dclient.IDiscovery
}

func (m *mockClientWithDiscovery) Discovery() dclient.IDiscovery {
	return m.disco
}

func TestGetRESTMapper_WithClientMapper(t *testing.T) {
	expectedMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{})
	client := &mockClientWithDiscovery{
		disco: &mockDiscoveryWithMapper{
			mapper: expectedMapper,
		},
	}

	mapper, err := GetRESTMapper(client)
	assert.NoError(t, err)
	assert.Same(t, expectedMapper, mapper)
}

func TestGetRESTMapper_FallbackForFakeClient(t *testing.T) {
	client := dclient.NewEmptyFakeClient()
	mapper, err := GetRESTMapper(client)
	assert.NoError(t, err)
	assert.NotNil(t, mapper)
}

// A CRD list alias must not overwrite an explicit kind mapping in the same group version,
// regardless of the order the resources are discovered in.
func TestNewDiscoveryRESTMapperPreservesExplicitKindOverListAlias(t *testing.T) {
	for _, resources := range [][]metav1.APIResource{
		{
			{Name: "cats", Kind: "Cat", Namespaced: true},
			{Name: "catlists", Kind: "CatList", Namespaced: false},
			{Name: "dogs", Kind: "Dog", Namespaced: true},
		},
		{
			{Name: "catlists", Kind: "CatList", Namespaced: false},
			{Name: "dogs", Kind: "Dog", Namespaced: true},
			{Name: "cats", Kind: "Cat", Namespaced: true},
		},
	} {
		mapper := NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{{
			Group: metav1.APIGroup{
				Name:             "example.com",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{"v1": resources},
		}})

		catList, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "CatList"}, "v1")
		require.NoError(t, err)
		assert.Equal(t, meta.RESTScopeNameRoot, catList.Scope.Name())
		assert.Equal(t, "catlists", catList.Resource.Resource)

		cat, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "Cat"}, "v1")
		require.NoError(t, err)
		assert.Equal(t, meta.RESTScopeNameNamespace, cat.Scope.Name())
		assert.Equal(t, "cats", cat.Resource.Resource)

		dogList, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "DogList"}, "v1")
		require.NoError(t, err)
		assert.Equal(t, meta.RESTScopeNameNamespace, dogList.Scope.Name())
	}
}

func TestNewDiscoveryRESTMapperPreservesExplicitListKind(t *testing.T) {
	mapper := NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "example.com",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "mylists", SingularName: "mylist", Kind: "List", Namespaced: true}},
		},
	}})

	mapping, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "List"}, "v1")
	require.NoError(t, err)
	assert.Equal(t, meta.RESTScopeNameNamespace, mapping.Scope.Name())
	assert.Equal(t, "mylists", mapping.Resource.Resource)
}

func TestNewDiscoveryRESTMapperExplicitMappingIgnoresListAliases(t *testing.T) {
	mapper := NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "example.com",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "dogs", SingularName: "dog", Kind: "Dog", Namespaced: true}},
		},
	}})

	_, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "DogList"}, "v1")
	require.NoError(t, err)

	explicitMapper, ok := mapper.(interface {
		ExplicitRESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error)
	})
	require.True(t, ok)
	_, err = explicitMapper.ExplicitRESTMapping(schema.GroupKind{Group: "example.com", Kind: "DogList"}, "v1")
	assert.Error(t, err)

	dog, err := explicitMapper.ExplicitRESTMapping(schema.GroupKind{Group: "example.com", Kind: "Dog"}, "v1")
	require.NoError(t, err)
	assert.Equal(t, meta.RESTScopeNameNamespace, dog.Scope.Name())
}

// A CRD supplied through --crd-paths can describe a kind that is also bundled with the CLI. The
// supplied definition must override the bundled one without creating an ambiguous mapping.
func TestGetRESTMapper_SuppliedCRDOverridesBundledWithoutAmbiguity(t *testing.T) {
	previous := data.GetProcessor()
	defer data.InjectProcessor(previous)

	supplied := data.NewCRDProcessor([]*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "policies.kyverno.io",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "policies.kyverno.io/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "policies.kyverno.io/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "validatingpolicies", Kind: "ValidatingPolicy", Namespaced: true}},
		},
	}})
	data.InjectProcessor(supplied)

	mapper, err := GetRESTMapper(dclient.NewEmptyFakeClient())
	require.NoError(t, err)
	mapping, err := mapper.RESTMapping(schema.GroupKind{Group: "policies.kyverno.io", Kind: "ValidatingPolicy"}, "v1")
	require.NoError(t, err)
	assert.Equal(t, meta.RESTScopeNameNamespace, mapping.Scope.Name(), "the supplied definition must win")
}
