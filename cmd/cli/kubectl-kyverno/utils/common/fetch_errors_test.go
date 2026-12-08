package common

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
				constraints := makeMatchResources("alpha.example.com", "missing")
				if failure == "partial mapping" {
					constraints.ResourceRules[0].Resources = []string{"widgets", "missing"}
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
				if failure == "discovery" && !errors.Is(err, discoveryErr) {
					t.Errorf("discovery error was lost: %v", err)
				}
				if len(resources) != 0 {
					t.Errorf("failed extraction returned %d partial resources", len(resources))
				}
			})
		}
	}
}
