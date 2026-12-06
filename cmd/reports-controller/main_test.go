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
	// discovery must list some group: with none, the deferred mapper retries a miss forever
	fake := &clienttesting.Fake{Resources: []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "pods", SingularName: "pod", Kind: "Pod", Namespaced: true}},
	}}}
	mapper := dclient.NewServerResourcesDiscovery(&fakediscovery.FakeDiscovery{Fake: fake}).RESTMapper()
	gvr := schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"}

	installAutogenResolvers(mapper)

	// a resource that discovery cannot map stays unresolved
	assert.Nil(t, autogen.ResolveConfig("jobsets"))
	kind, ok := autogen.KindResolver(gvr)
	assert.False(t, ok)
	assert.Empty(t, kind)

	// a CRD installed later resolves after a mapper refresh, without reinstalling the resolvers
	fake.Resources = append(fake.Resources, &metav1.APIResourceList{
		GroupVersion: "jobset.x-k8s.io/v1alpha2",
		APIResources: []metav1.APIResource{{Name: "jobsets", SingularName: "jobset", Kind: "JobSet", Namespaced: true}},
	})
	meta.MaybeResetRESTMapper(mapper)

	for _, name := range []string{"jobsets", "jobsets.v1alpha2.jobset.x-k8s.io"} {
		config := autogen.ResolveConfig(name)
		if assert.NotNil(t, config, name) {
			assert.Equal(t, "jobsets", config.Target.Resource)
			assert.Equal(t, "JobSet", config.Target.Kind)
			assert.Equal(t, autogen.ExtractionReplacementsRef, config.ReplacementsRef)
		}
	}
}
