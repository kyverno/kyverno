package main

import (
	"testing"

	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Background scans rebuild autogen variants in this process, so a custom
// controller name must resolve here as it does in the admission controller.
//
//nolint:paralleltest // the resolvers are package globals
func TestInstallAutogenResolvers(t *testing.T) {
	t.Cleanup(func() { autogen.BareNameResolver, autogen.KindResolver = nil, nil })
	discovery := dclient.NewServerResourcesDiscovery(&fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{
		Resources: []*metav1.APIResourceList{{
			GroupVersion: "jobset.x-k8s.io/v1alpha2",
			APIResources: []metav1.APIResource{{Name: "jobsets", SingularName: "jobset", Kind: "JobSet", Namespaced: true}},
		}},
	}})

	installAutogenResolvers(discovery.RESTMapper())

	for _, name := range []string{"jobsets", "jobsets.v1alpha2.jobset.x-k8s.io"} {
		config := autogen.ResolveConfig(name)
		if assert.NotNil(t, config, name) {
			assert.Equal(t, "jobsets", config.Target.Resource)
			assert.Equal(t, "JobSet", config.Target.Kind)
			assert.Equal(t, autogen.ExtractionReplacementsRef, config.ReplacementsRef)
		}
	}

	// a resource discovery cannot map stays unresolved
	installAutogenResolvers(meta.NewDefaultRESTMapper(nil))

	assert.Nil(t, autogen.ResolveConfig("jobsets"))
	kind, ok := autogen.KindResolver(schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"})
	assert.False(t, ok)
	assert.Empty(t, kind)
}
