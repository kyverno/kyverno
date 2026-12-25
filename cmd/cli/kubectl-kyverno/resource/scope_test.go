package resource

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/restmapper"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
)

// A CRD supplied through --crd-paths can override a bundled kind's scope; resource namespace
// defaulting must use the supplied definition rather than the earlier bundled mapping.
func TestIsClusterScopedKindUsesSuppliedOverride(t *testing.T) {
	previous := data.GetProcessor()
	defer data.InjectProcessor(previous)
	data.InjectProcessor(data.NewCRDProcessor([]*restmapper.APIGroupResources{{
		Group: metav1.APIGroup{
			Name:             "wgpolicyk8s.io",
			Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "wgpolicyk8s.io/v1alpha2", Version: "v1alpha2"}},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "wgpolicyk8s.io/v1alpha2", Version: "v1alpha2"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1alpha2": {{Name: "policyreports", Kind: "PolicyReport", Namespaced: false}},
		},
	}}))

	assert.True(t, isClusterScopedKind("wgpolicyk8s.io/v1alpha2", "PolicyReport"))
}
