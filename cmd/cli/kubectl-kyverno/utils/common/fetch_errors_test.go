package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

type failedResourceDiscovery struct {
	dclient.IDiscovery
	err error
}

// FindResources fails after successful REST mapping to exercise discovery-error propagation.
func (d failedResourceDiscovery) FindResources(group, version, kind, subresource string) (map[dclient.TopLevelApiDescription]metav1.APIResource, error) {
	return nil, d.err
}

type failingResourceMapper struct {
	meta.RESTMapper
	err error
}

func (m failingResourceMapper) KindFor(gvr schema.GroupVersionResource) (schema.GroupVersionKind, error) {
	if gvr.Resource == "unavailable" {
		return schema.GroupVersionKind{}, m.err
	}
	return m.RESTMapper.KindFor(gvr)
}

type discoveryWithMapper struct {
	dclient.IDiscovery
	mapper meta.RESTMapper
}

func (d discoveryWithMapper) RESTMapper() meta.RESTMapper { return d.mapper }

// TestGetFromClusterReturnsExtractionErrors prevents failed or partial discovery from becoming empty successful scans.
func TestGetFromClusterReturnsExtractionErrors(t *testing.T) {
	discoveryErr := errors.New("discovery unavailable")
	for _, concurrency := range []int{1, 2, 4} {
		for _, failure := range []string{"mapping", "partial mapping", "discovery"} {
			t.Run(fmt.Sprintf("%s/concurrency=%d", failure, concurrency), func(t *testing.T) {
				delegate := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{{
					GroupVersion: "alpha.example.com/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}},
				}}}}
				var discovery dclient.IDiscovery = dclient.NewServerResourcesDiscovery(delegate)
				constraints := makeMatchResources("alpha.example.com", "unavailable")
				discovery = discoveryWithMapper{IDiscovery: discovery, mapper: failingResourceMapper{RESTMapper: discovery.RESTMapper(), err: discoveryErr}}
				if failure == "partial mapping" {
					constraints.ResourceRules[0].Resources = []string{"widgets", "unavailable"}
				}
				if failure == "discovery" {
					discovery = failedResourceDiscovery{IDiscovery: discovery, err: discoveryErr}
					constraints.ResourceRules[0].Resources = []string{"widgets"}
				}
				fetcher := &ResourceFetcher{
					Out:             io.Discard,
					Client:          discoveryGroupCollisionClient{discovery: discovery},
					ResourceOptions: loader.ResourceOptions{Concurrency: concurrency, BatchSize: 100},
					Policies: []engineapi.GenericPolicy{engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "require-allowed"},
						Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: constraints},
					})},
				}
				resources, err := fetcher.getFromCluster()
				if err == nil || !strings.Contains(err.Error(), "require-allowed") {
					t.Fatalf("expected contextual extraction error, got resources %v, error %v", resources, err)
				}
				if !errors.Is(err, discoveryErr) {
					t.Errorf("discovery error was lost: %v", err)
				}
				if len(resources) != 0 {
					t.Errorf("failed extraction returned %d partial resources", len(resources))
				}
			})
		}
	}
}

// TestClusterResourceSelectionSkipsUnservedAlternatives covers absent group/resource combinations,
// unserved versions, and absent subresources alongside served endpoints.
func TestClusterResourceSelectionSkipsUnservedAlternatives(t *testing.T) {
	delegate := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{
		{GroupVersion: "alpha.example.com/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget"}}},
		{GroupVersion: "beta.example.com/v1", APIResources: []metav1.APIResource{
			{Name: "gadgets", Kind: "Gadget"}, {Name: "gadgets/status", Kind: "Gadget"},
		}},
	}}}
	fetcher := &ResourceFetcher{Client: discoveryGroupCollisionClient{discovery: dclient.NewServerResourcesDiscovery(delegate)}}
	constraints := makeMatchResources("alpha.example.com", "widgets")
	rule := &constraints.ResourceRules[0]
	rule.APIGroups = []string{"alpha.example.com", "beta.example.com"}
	rule.APIVersions = []string{"v1", "v2"}
	rule.Resources = []string{"widgets", "gadgets", "widgets/status", "gadgets/status"}
	info := &resourceTypeInfo{gvkMap: map[schema.GroupVersionKind]bool{}, subresourceMap: map[subresourceKey]v1alpha1.Subresource{}}
	if err := fetcher.getKindsFromPolicy(constraints, info); err != nil {
		t.Fatal(err)
	}
	widget := schema.GroupVersionKind{Group: "alpha.example.com", Version: "v1", Kind: "Widget"}
	gadget := schema.GroupVersionKind{Group: "beta.example.com", Version: "v1", Kind: "Gadget"}
	status := subresourceKey{GroupVersionKind: gadget, parent: gadget.GroupVersion().WithResource("gadgets"), name: "status"}
	if len(info.gvkMap) != 2 || !info.gvkMap[widget] || !info.gvkMap[gadget] || len(info.subresourceMap) != 1 || info.subresourceMap[status].Subresource.Name != "gadgets/status" {
		t.Fatalf("unexpected endpoints: parents %v, subresources %v", info.gvkMap, info.subresourceMap)
	}
}

type discoveryWithCachedClient struct {
	dclient.IDiscovery
	cached discovery.CachedDiscoveryInterface
}

func (d discoveryWithCachedClient) CachedDiscoveryInterface() discovery.CachedDiscoveryInterface {
	return d.cached
}

type partialDiscoveryClient struct {
	discovery.CachedDiscoveryInterface
	err error
}

func (d partialDiscoveryClient) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	groups, resources, _ := d.CachedDiscoveryInterface.ServerGroupsAndResources()
	return groups, resources, d.err
}

// TestClusterResourceSelectionPropagatesSelectedDiscoveryFailure distinguishes
// unavailable discovery from a resource the cluster genuinely does not serve.
func TestClusterResourceSelectionPropagatesSelectedDiscoveryFailure(t *testing.T) {
	gv := schema.GroupVersion{Group: "beta.example.com", Version: "v1"}
	failure := errors.New("discovery request failed")
	delegate := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{
		{GroupVersion: "alpha.example.com/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget"}}},
	}}}
	disco := dclient.NewServerResourcesDiscovery(delegate)
	var warnings bytes.Buffer
	fetcher := ResourceFetcher{WarningOut: &warnings, Client: discoveryGroupCollisionClient{discovery: discoveryWithCachedClient{
		IDiscovery: disco, cached: partialDiscoveryClient{
			CachedDiscoveryInterface: disco.CachedDiscoveryInterface(),
			err:                      &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{gv: failure}},
		},
	}}}
	info := &resourceTypeInfo{gvkMap: map[schema.GroupVersionKind]bool{}}
	if err := fetcher.getKindsFromPolicy(makeMatchResources(gv.Group, "widgets"), info); !errors.Is(err, failure) {
		t.Fatalf("expected selected discovery failure, got %v", err)
	}
	if err := fetcher.getKindsFromPolicy(makeMatchResources("alpha.example.com", "widgets"), info); err != nil || len(info.gvkMap) != 1 {
		t.Fatalf("expected one served kind despite unrelated discovery failure, got %v, %v", info.gvkMap, err)
	}

	wildcardConstraints := makeMatchResources("*", "widgets")
	wildcardConstraints.ResourceRules[0].APIVersions = []string{"*"}
	if err := fetcher.getKindsFromPolicy(wildcardConstraints, info); !errors.Is(err, failure) {
		t.Fatalf("expected strict wildcard discovery to fail, got %v", err)
	}
	fetcher.ResourceOptions.ContinueOnError = true
	info.gvkMap = map[schema.GroupVersionKind]bool{}
	widget := schema.GroupVersionKind{Group: "alpha.example.com", Version: "v1", Kind: "Widget"}
	if err := fetcher.getKindsFromPolicy(wildcardConstraints, info); err != nil || len(info.gvkMap) != 1 || !info.gvkMap[widget] {
		t.Fatalf("expected the served Widget to survive wildcard discovery, got %v, %v", info.gvkMap, err)
	}
	if !strings.Contains(warnings.String(), "cluster scan is incomplete") || !strings.Contains(warnings.String(), gv.String()) {
		t.Fatalf("expected a visible warning about %s, got %q", gv, warnings.String())
	}
	wildcardConstraints.ResourceRules = append(wildcardConstraints.ResourceRules, makeMatchResources(gv.Group, "widgets").ResourceRules...)
	if err := fetcher.getKindsFromPolicy(wildcardConstraints, info); !errors.Is(err, failure) {
		t.Fatalf("expected an explicit discovery failure despite continue-on-error, got %v", err)
	}
	if err := fetcher.handlePartialDiscovery(wildcardConstraints.ResourceRules[:1], &discovery.ErrGroupDiscoveryFailed{
		Groups: map[schema.GroupVersion]error{gv: context.DeadlineExceeded},
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error despite continue-on-error, got %v", err)
	}

	unrelatedGV := schema.GroupVersion{Group: "gamma.example.com", Version: "v1"}
	explicitAlphaRules := makeMatchResources("alpha.example.com", "widgets").ResourceRules
	if err := fetcher.handlePartialDiscovery(explicitAlphaRules, &discovery.ErrGroupDiscoveryFailed{
		Groups: map[schema.GroupVersion]error{unrelatedGV: failure},
	}); err != nil {
		t.Fatalf("expected unrelated non-canceled discovery failure to be nonfatal, got %v", err)
	}
	for _, cancelCause := range []error{context.Canceled, context.DeadlineExceeded} {
		if err := fetcher.handlePartialDiscovery(explicitAlphaRules, &discovery.ErrGroupDiscoveryFailed{
			Groups: map[schema.GroupVersion]error{unrelatedGV: cancelCause},
		}); !errors.Is(err, cancelCause) {
			t.Fatalf("expected unrelated %v discovery failure to fail, got %v", cancelCause, err)
		}
	}

	emptyDelegate := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	emptyDisco := dclient.NewServerResourcesDiscovery(emptyDelegate)
	emptyFetcher := ResourceFetcher{
		ResourceOptions: loader.ResourceOptions{ContinueOnError: true},
		Client: discoveryGroupCollisionClient{discovery: discoveryWithCachedClient{
			IDiscovery: emptyDisco,
			cached: partialDiscoveryClient{
				CachedDiscoveryInterface: emptyDisco.CachedDiscoveryInterface(),
				err:                      &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{gv: failure}},
			},
		}},
	}
	var discErr *discovery.ErrGroupDiscoveryFailed
	if err := emptyFetcher.getKindsFromPolicy(makeMatchResources("alpha.example.com", "widgets"), &resourceTypeInfo{gvkMap: map[schema.GroupVersionKind]bool{}}); !errors.As(err, &discErr) || !strings.Contains(err.Error(), failure.Error()) {
		t.Fatalf("expected empty served discovery with error to fail even with ContinueOnError, got %v", err)
	}
}
