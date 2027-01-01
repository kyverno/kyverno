package data

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/restmapper"
)

// Report CRDs are embedded only for offline discovery; the policy schema set used to validate
// policy documents must not include them.
func TestPolicySchemaSetExcludesDiscoveryOnlyCRDs(t *testing.T) {
	crds, err := Crds()
	require.NoError(t, err)
	for _, name := range []string{
		"wgpolicyk8s.io_policyreports.yaml",
		"wgpolicyk8s.io_clusterpolicyreports.yaml",
		"reports.kyverno.io_ephemeralreports.yaml",
		"reports.kyverno.io_clusterephemeralreports.yaml",
	} {
		_, err := fs.Stat(crds, name)
		assert.ErrorIs(t, err, fs.ErrNotExist, "%s must not be in the policy schema set", name)
	}
}

func TestAPIGroupResourcesIncludesBundledCRDs(t *testing.T) {
	groups, err := APIGroupResources()
	require.NoError(t, err)
	mapper := restmapper.NewDiscoveryRESTMapper(groups)

	tests := []struct {
		group      string
		version    string
		kind       string
		namespaced bool
	}{
		{group: "policies.kyverno.io", version: "v1", kind: "GeneratingPolicy", namespaced: false},
		{group: "policies.kyverno.io", version: "v1", kind: "NamespacedValidatingPolicy", namespaced: true},
		{group: "wgpolicyk8s.io", version: "v1alpha2", kind: "PolicyReport", namespaced: true},
		{group: "wgpolicyk8s.io", version: "v1alpha2", kind: "ClusterPolicyReport", namespaced: false},
		{group: "reports.kyverno.io", version: "v1", kind: "EphemeralReport", namespaced: true},
		{group: "reports.kyverno.io", version: "v1", kind: "ClusterEphemeralReport", namespaced: false},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			mapping, err := mapper.RESTMapping(schema.GroupKind{Group: tt.group, Kind: tt.kind}, tt.version)
			require.NoError(t, err)
			assert.Equal(t, tt.namespaced, mapping.Scope.Name() == meta.RESTScopeNameNamespace)
		})
	}
}

func TestAPIGroupResourcesIncludesFeatureGatedBuiltins(t *testing.T) {
	groups, err := APIGroupResources()
	require.NoError(t, err)
	mapper := restmapper.NewDiscoveryRESTMapper(groups)

	for _, version := range []string{"v1", "v1alpha1", "v1beta1"} {
		for _, tt := range []struct {
			kind     string
			resource string
		}{
			{kind: "MutatingAdmissionPolicy", resource: "mutatingadmissionpolicies"},
			{kind: "MutatingAdmissionPolicyBinding", resource: "mutatingadmissionpolicybindings"},
		} {
			mapping, err := mapper.RESTMapping(schema.GroupKind{Group: "admissionregistration.k8s.io", Kind: tt.kind}, version)
			require.NoError(t, err, "%s/%s", version, tt.kind)
			assert.Equal(t, meta.RESTScopeNameRoot, mapping.Scope.Name())
			assert.Equal(t, tt.resource, mapping.Resource.Resource)
		}
	}
}

func TestAPIGroupResourcesFromBundledCRD_ServedAndPreferredVersions(t *testing.T) {
	crd := &bundledCRDDiscovery{Spec: bundledCRDSpec{
		Group: "example.com",
		Scope: "Namespaced",
		Names: bundledCRDNames{Kind: "Widget", Plural: "widgets"},
		Versions: []bundledCRDVersion{
			{Name: "v1alpha1", Served: false, Storage: false},
			{Name: "v1beta1", Served: true, Storage: true},
			{Name: "v1", Served: true, Storage: false},
		},
	}}

	group := apiGroupResourcesFromBundledCRD(crd)
	assert.Equal(t, "v1beta1", group.Group.PreferredVersion.Version)
	assert.Equal(t, []metav1.GroupVersionForDiscovery{
		{GroupVersion: "example.com/v1beta1", Version: "v1beta1"},
		{GroupVersion: "example.com/v1", Version: "v1"},
	}, group.Group.Versions)
	assert.Contains(t, group.VersionedResources, "v1beta1")
	assert.Contains(t, group.VersionedResources, "v1")
	assert.NotContains(t, group.VersionedResources, "v1alpha1")
}

func TestMergeAPIGroupResources(t *testing.T) {
	base := []*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "policies.kyverno.io",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "policies.kyverno.io/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "policies.kyverno.io/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {
				{Name: "validatingpolicies", Kind: "ValidatingPolicy", Namespaced: false},
				{Name: "mutatingpolicies", Kind: "MutatingPolicy", Namespaced: false},
			},
		},
	}}
	overrides := []*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "policies.kyverno.io",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "policies.kyverno.io/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "policies.kyverno.io/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {
				{Name: "validatingpolicies", Kind: "ValidatingPolicy", Namespaced: true},
				{Name: "generatingpolicies", Kind: "GeneratingPolicy", Namespaced: true},
			},
		},
	}}

	merged := MergeAPIGroupResources(base, overrides)
	require.Len(t, merged, 1)
	resources := merged[0].VersionedResources["v1"]
	require.Len(t, resources, 3)
	assert.Equal(t, "validatingpolicies", resources[0].Name)
	assert.True(t, resources[0].Namespaced, "the later supplied definition must win")
	assert.Equal(t, "mutatingpolicies", resources[1].Name)
	assert.Equal(t, "generatingpolicies", resources[2].Name)

	mapper := restmapper.NewDiscoveryRESTMapper(merged)
	mapping, err := mapper.RESTMapping(schema.GroupKind{Group: "policies.kyverno.io", Kind: "ValidatingPolicy"}, "v1")
	require.NoError(t, err)
	assert.Equal(t, meta.RESTScopeNameNamespace, mapping.Scope.Name())
}

func TestMergeAPIGroupResourcesReplacesOmittedVersions(t *testing.T) {
	base := []*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "wgpolicyk8s.io",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "wgpolicyk8s.io/v1alpha2", Version: "v1alpha2"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "wgpolicyk8s.io/v1alpha2", Version: "v1alpha2"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1alpha2": {
				{Name: "policyreports", Kind: "PolicyReport", Namespaced: true},
				{Name: "clusterpolicyreports", Kind: "ClusterPolicyReport", Namespaced: false},
			},
		},
	}}
	overrides := []*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "wgpolicyk8s.io",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "wgpolicyk8s.io/v1", Version: "v1"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "wgpolicyk8s.io/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {{Name: "policyreports", Kind: "PolicyReport", Namespaced: false}},
		},
	}}

	merged := MergeAPIGroupResources(base, overrides)
	require.Len(t, merged, 1)
	// The supplied CRD serves only v1; the bundled v1alpha2 mapping for the same resource must
	// not remain available, while unrelated resources in the group are preserved.
	require.Len(t, merged[0].VersionedResources["v1alpha2"], 1)
	assert.Equal(t, "clusterpolicyreports", merged[0].VersionedResources["v1alpha2"][0].Name)
	require.Len(t, merged[0].VersionedResources["v1"], 1)
	assert.False(t, merged[0].VersionedResources["v1"][0].Namespaced)
}

func TestMergeAPIGroupResourcesRemovesOmittedSubresources(t *testing.T) {
	base := []*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name: "example.com",
			Versions: []metav1.GroupVersionForDiscovery{
				{GroupVersion: "example.com/v1", Version: "v1"},
				{GroupVersion: "example.com/v2", Version: "v2"},
			},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v2", Version: "v2"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1": {
				{Name: "widgets", Kind: "Widget", Namespaced: false},
				{Name: "widgets/status", Kind: "Widget", Namespaced: false},
			},
			"v2": {
				{Name: "widgets", Kind: "Widget", Namespaced: false},
				{Name: "widgets/status", Kind: "Widget", Namespaced: false},
			},
		},
	}}
	overrides := []*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name: "example.com",
			Versions: []metav1.GroupVersionForDiscovery{
				{GroupVersion: "example.com/v2", Version: "v2"},
			},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v2", Version: "v2"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v2": {{Name: "widgets", Kind: "Widget", Namespaced: true}},
		},
	}}

	merged := MergeAPIGroupResources(base, overrides)
	require.Len(t, merged, 1)
	assert.Empty(t, merged[0].VersionedResources["v1"])
	require.Len(t, merged[0].VersionedResources["v2"], 1)
	assert.Equal(t, "widgets", merged[0].VersionedResources["v2"][0].Name)
	assert.True(t, merged[0].VersionedResources["v2"][0].Namespaced)
}

func TestMergeAPIGroupResourcesCombinesSameGroup(t *testing.T) {
	entry := func(kind, plural string) *restmapper.APIGroupResources {
		return &restmapper.APIGroupResources{
			Group: metav1.APIGroup{
				Name:             "example.com",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {{Name: plural, Kind: kind, Namespaced: true}},
			},
		}
	}

	merged := MergeAPIGroupResources(
		[]*restmapper.APIGroupResources{entry("Widget", "widgets")},
		[]*restmapper.APIGroupResources{entry("Gadget", "gadgets")},
	)
	require.Len(t, merged, 1)
	assert.Len(t, merged[0].VersionedResources["v1"], 2)
}
