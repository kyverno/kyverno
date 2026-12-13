package common

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

type trackingClusterClient struct {
	subresourceLoadingClient
	listedKinds           map[string]int
	requestedSubresources map[string]int
}

func (c *trackingClusterClient) ListResource(ctx context.Context, apiVersion, kind, namespace string, selector *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	c.listedKinds[kind]++
	return c.subresourceLoadingClient.ListResource(ctx, apiVersion, kind, namespace, selector)
}

func (c *trackingClusterClient) GetResource(ctx context.Context, apiVersion, kind, namespace, name string, subresources ...string) (*unstructured.Unstructured, error) {
	c.requestedSubresources[strings.Join(subresources, "/")]++
	return c.subresourceLoadingClient.GetResource(ctx, apiVersion, kind, namespace, name, subresources...)
}

func newWildcardTestFetcher(t *testing.T, lists []*metav1.APIResourceList, rule admissionregistrationv1.NamedRuleWithOperations, concurrency int) (*ResourceFetcher, *trackingClusterClient, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	listKinds := make(map[schema.GroupVersionResource]string)
	var objects []runtime.Object
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			t.Fatal(err)
		}
		for _, endpoint := range list.APIResources {
			if strings.Contains(endpoint.Name, "/") {
				continue
			}
			gvr := gv.WithResource(endpoint.Name)
			listKinds[gvr] = endpoint.Kind + "List"
			objects = append(objects, &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": gv.String(),
					"kind":       endpoint.Kind,
					"metadata": map[string]interface{}{
						"name":      "shared",
						"namespace": "default",
					},
				},
			})
		}
	}

	delegate := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: lists}}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
	client := &trackingClusterClient{
		subresourceLoadingClient: subresourceLoadingClient{
			discoveryGroupCollisionClient: discoveryGroupCollisionClient{
				discovery: dclient.NewServerResourcesDiscovery(delegate),
			},
			dynamicClient: dynClient,
		},
		listedKinds:           make(map[string]int),
		requestedSubresources: make(map[string]int),
	}
	fetcher := &ResourceFetcher{
		Client:    client,
		Namespace: "default",
		Out:       io.Discard,
		ResourceOptions: loader.ResourceOptions{
			Concurrency:     concurrency,
			BatchSize:       100,
			Namespace:       "default",
			ContinueOnError: true,
			Timeout:         5 * time.Second,
		},
		Policies: []engineapi.GenericPolicy{engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{rule},
				},
			},
		})},
	}
	return fetcher, client, dynClient
}

func resourceEndpointsByKind(resources []*unstructured.Unstructured) map[string]schema.GroupVersionKind {
	got := make(map[string]schema.GroupVersionKind, len(resources))
	for _, resource := range resources {
		parentKind := resource.GetAnnotations()["test.kyverno.io/parent-kind"]
		if parentKind == "" {
			parentKind = resource.GetKind()
		}
		endpoint := parentKind + "/" + resource.GetAnnotations()["test.kyverno.io/subresource"]
		got[endpoint] = resource.GroupVersionKind()
	}
	return got
}

func TestGetFromClusterWildcardExpansion(t *testing.T) {
	lists := []*metav1.APIResourceList{
		{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "pods/status", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "patch", "update"}},
				{Name: "pods/resize", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "patch"}},
				{Name: "bindings", Kind: "Binding", Namespaced: true, Verbs: metav1.Verbs{"create"}},
			},
		},
		{
			GroupVersion: "alpha.example.com/v1",
			APIResources: []metav1.APIResource{
				{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "widgets/status", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "patch", "update"}},
				{Name: "widgets/resize", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "patch"}},
			},
		},
	}
	podGVK := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}
	widgetGVK := schema.GroupVersionKind{Group: "alpha.example.com", Version: "v1", Kind: "Widget"}

	tests := []struct {
		name string
		rule admissionregistrationv1.NamedRuleWithOperations
		want map[string]schema.GroupVersionKind
	}{
		{
			name: "star excludes subresources",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}},
				},
			},
			want: map[string]schema.GroupVersionKind{
				"Pod/":    podGVK,
				"Widget/": widgetGVK,
			},
		},
		{
			name: "star slash star retains parents and object subresources",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*/*"}},
				},
			},
			want: map[string]schema.GroupVersionKind{
				"Pod/":          podGVK,
				"Pod/status":    podGVK,
				"Pod/resize":    podGVK,
				"Widget/":       widgetGVK,
				"Widget/status": widgetGVK,
				"Widget/resize": widgetGVK,
			},
		},
		{
			name: "star slash status retains only status endpoints",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*/status"}},
				},
			},
			want: map[string]schema.GroupVersionKind{
				"Pod/status":    podGVK,
				"Widget/status": widgetGVK,
			},
		},
		{
			name: "core group star expands core parents only",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"*"}},
				},
			},
			want: map[string]schema.GroupVersionKind{
				"Pod/": podGVK,
			},
		},
		{
			name: "widgets slash star retains parent and object subresources",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{"alpha.example.com"}, APIVersions: []string{"v1"}, Resources: []string{"widgets/*"}},
				},
			},
			want: map[string]schema.GroupVersionKind{
				"Widget/":       widgetGVK,
				"Widget/status": widgetGVK,
				"Widget/resize": widgetGVK,
			},
		},
		{
			name: "partial resource wildcard does not match globs",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pod*"}},
				},
			},
			want: map[string]schema.GroupVersionKind{},
		},
		{
			name: "partial subresource wildcard does not match globs",
			rule: admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{"alpha.example.com"}, APIVersions: []string{"v1"}, Resources: []string{"widgets/st*"}},
				},
			},
			want: map[string]schema.GroupVersionKind{},
		},
	}

	for _, tt := range tests {
		for _, concurrency := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/concurrency=%d", tt.name, concurrency), func(t *testing.T) {
				fetcher, _, _ := newWildcardTestFetcher(t, lists, tt.rule, concurrency)
				resources, err := fetcher.getFromCluster()
				if err != nil {
					t.Fatal(err)
				}
				if len(resources) != len(tt.want) {
					t.Fatalf("got %d resources, want %d: %+v", len(resources), len(tt.want), resourceEndpointsByKind(resources))
				}
				got := resourceEndpointsByKind(resources)
				for endpoint, wantGVK := range tt.want {
					if gotGVK, ok := got[endpoint]; !ok || gotGVK != wantGVK {
						t.Errorf("endpoint %s: got (%v, %t), want (%v, true)", endpoint, gotGVK, ok, wantGVK)
					}
				}
			})
		}
	}
}

func TestGetFromClusterSkipsNonObjectAndStreamingSubresources(t *testing.T) {
	lists := []*metav1.APIResourceList{
		{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "pods/status", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get", "patch", "update"}},
				{Name: "pods/log", Kind: "Pod", Namespaced: true, Verbs: metav1.Verbs{"get"}},
				{Name: "pods/exec", Kind: "PodExecOptions", Namespaced: true, Verbs: metav1.Verbs{"create", "get"}},
				{Name: "pods/attach", Kind: "PodAttachOptions", Namespaced: true, Verbs: metav1.Verbs{"create", "get"}},
				{Name: "pods/portforward", Kind: "PodPortForwardOptions", Namespaced: true, Verbs: metav1.Verbs{"create", "get"}},
				{Name: "pods/proxy", Kind: "PodProxyOptions", Namespaced: true, Verbs: metav1.Verbs{"create", "get"}},
				{Name: "pods/eviction", Kind: "Eviction", Namespaced: true, Verbs: metav1.Verbs{"create"}},
				{Name: "pods/binding", Kind: "Binding", Namespaced: true, Verbs: metav1.Verbs{"create"}},
				{Name: "bindings", Kind: "Binding", Namespaced: true, Verbs: metav1.Verbs{"create"}},
			},
		},
		{
			GroupVersion: "alpha.example.com/v1",
			APIResources: []metav1.APIResource{
				{Name: "backupoptionses", Kind: "BackupOptions", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "backupoptionses/status", Kind: "BackupOptions", Namespaced: true, Verbs: metav1.Verbs{"get", "update"}},
				{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
				{Name: "widgets/log", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get"}},
			},
		},
	}

	t.Run("star slash star skips core streaming and non-object subresources but keeps custom ones", func(t *testing.T) {
		rule := admissionregistrationv1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*/*"}},
			},
		}
		fetcher, client, dynClient := newWildcardTestFetcher(t, lists, rule, 2)
		resources, err := fetcher.getFromCluster()
		if err != nil {
			t.Fatal(err)
		}
		got := resourceEndpointsByKind(resources)
		if len(got) != 6 ||
			got["Pod/"] == (schema.GroupVersionKind{}) ||
			got["Pod/status"] == (schema.GroupVersionKind{}) ||
			got["BackupOptions/"] == (schema.GroupVersionKind{}) ||
			got["BackupOptions/status"] == (schema.GroupVersionKind{}) ||
			got["Widget/"] == (schema.GroupVersionKind{}) ||
			got["Widget/log"] == (schema.GroupVersionKind{}) {
			t.Fatalf("unexpected endpoints loaded: %+v", got)
		}
		if client.requestedSubresources["status"] != 2 || client.requestedSubresources["log"] != 1 || len(client.requestedSubresources) != 2 {
			t.Fatalf("unexpected subresource requests: %+v", client.requestedSubresources)
		}
		if client.listedKinds["Binding"] != 0 {
			t.Fatalf("expected no list requests for non-listable Binding, got %d", client.listedKinds["Binding"])
		}
		for _, action := range dynClient.Actions() {
			if action.GetResource().Resource == "bindings" {
				t.Fatalf("unexpected concurrent list for non-listable resource bindings")
			}
		}
	})

	t.Run("explicit pods/log is skipped", func(t *testing.T) {
		rule := admissionregistrationv1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods/log"}},
			},
		}
		fetcher, client, _ := newWildcardTestFetcher(t, lists, rule, 1)
		resources, err := fetcher.getFromCluster()
		if err != nil {
			t.Fatal(err)
		}
		if len(resources) != 0 {
			t.Fatalf("expected 0 resources for pods/log, got %d", len(resources))
		}
		if len(client.requestedSubresources) != 0 {
			t.Fatalf("expected zero subresource GetResource calls, got %+v", client.requestedSubresources)
		}
	})
}

func TestGetFromClusterUsesFetcherNamespaceForConcurrentLoad(t *testing.T) {
	lists := []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{
			{Name: "namespaces", Kind: "Namespace", Namespaced: false, Verbs: metav1.Verbs{"get", "list"}},
		},
	}}
	rule := admissionregistrationv1.NamedRuleWithOperations{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
		},
	}
	fetcher, _, dynClient := newWildcardTestFetcher(t, lists, rule, 2)
	fetcher.Namespace = ""
	fetcher.ResourceOptions.Namespace = "stale-ns"

	resources, err := fetcher.getFromCluster()
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 namespace resource, got %d", len(resources))
	}
	for _, action := range dynClient.Actions() {
		if action.GetNamespace() != "" {
			t.Fatalf("expected concurrent loader to list with empty namespace, got %q", action.GetNamespace())
		}
	}
}

func TestGetFromClusterReusesParentListsAcrossSubresources(t *testing.T) {
	lists := []*metav1.APIResourceList{{
		GroupVersion: "alpha.example.com/v1",
		APIResources: []metav1.APIResource{
			{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "list"}},
			{Name: "widgets/status", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "update"}},
			{Name: "widgets/resize", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get", "patch"}},
		},
	}}
	rule := admissionregistrationv1.NamedRuleWithOperations{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Rule: admissionregistrationv1.Rule{APIGroups: []string{"alpha.example.com"}, APIVersions: []string{"v1"}, Resources: []string{"widgets", "widgets/status", "widgets/resize"}},
		},
	}
	for _, concurrency := range []int{1, 2} {
		t.Run(fmt.Sprintf("concurrency=%d", concurrency), func(t *testing.T) {
			fetcher, client, dynClient := newWildcardTestFetcher(t, lists, rule, concurrency)
			resources, err := fetcher.getFromCluster()
			if err != nil {
				t.Fatal(err)
			}
			if len(resources) != 3 {
				t.Fatalf("expected 3 resources (parent + 2 subresources), got %d", len(resources))
			}
			if concurrency == 1 {
				if client.listedKinds["Widget"] != 1 {
					t.Fatalf("expected Widget to be listed once sequentially, got %d", client.listedKinds["Widget"])
				}
			} else {
				if len(dynClient.Actions()) != 1 {
					t.Fatalf("expected 1 concurrent dynamic list action, got %d", len(dynClient.Actions()))
				}
				if client.listedKinds["Widget"] != 1 {
					t.Fatalf("expected one parent list shared by subresources, got %d sequential list calls", client.listedKinds["Widget"])
				}
			}
		})
	}
}

func TestGetFromClusterWildcardConcurrentManyKinds(t *testing.T) {
	const totalKinds = 14
	apiResources := make([]metav1.APIResource, 0, totalKinds)
	for i := 0; i < totalKinds; i++ {
		apiResources = append(apiResources, metav1.APIResource{
			Name:       fmt.Sprintf("widget%ds", i),
			Kind:       fmt.Sprintf("Widget%d", i),
			Namespaced: true,
			Verbs:      metav1.Verbs{"get", "list"},
		})
	}
	lists := []*metav1.APIResourceList{{
		GroupVersion: "alpha.example.com/v1",
		APIResources: apiResources,
	}}
	rule := admissionregistrationv1.NamedRuleWithOperations{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Rule: admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}},
		},
	}

	fetcher, _, dynClient := newWildcardTestFetcher(t, lists, rule, 2)
	resources, err := fetcher.getFromCluster()
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != totalKinds {
		t.Fatalf("got %d resources, want %d", len(resources), totalKinds)
	}
	if len(dynClient.Actions()) != totalKinds {
		t.Fatalf("got %d concurrent dynamic list actions, want %d", len(dynClient.Actions()), totalKinds)
	}
}

func TestWildcardSelectionMatchesAdmissionRuntime(t *testing.T) {
	gv := schema.GroupVersion{Group: "alpha.example.com", Version: "v1"}
	gvr := gv.WithResource("widgets")
	lists := []*metav1.APIResourceList{{GroupVersion: gv.String(), APIResources: []metav1.APIResource{
		{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"list"}},
		{Name: "widgets/status", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get"}},
	}}}
	for _, selector := range []string{"widgets", "widgets/*", "*", "*/*", "*/status"} {
		t.Run(selector, func(t *testing.T) {
			rule := admissionregistrationv1.RuleWithOperations{Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create}, Rule: admissionregistrationv1.Rule{APIGroups: []string{gv.Group}, APIVersions: []string{gv.Version}, Resources: []string{selector}}}
			fetcher, _, _ := newWildcardTestFetcher(t, lists, admissionregistrationv1.NamedRuleWithOperations{RuleWithOperations: rule}, 1)
			resources, err := fetcher.getFromCluster()
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]bool{}
			for _, resource := range resources {
				found[resource.GetAnnotations()["test.kyverno.io/subresource"]] = true
			}
			for _, sub := range []string{"", "status"} {
				attr := admission.NewAttributesRecord(nil, nil, gv.WithKind("Widget"), "default", "shared", gvr, sub, admission.Create, nil, false, nil)
				matcher := rules.Matcher{Rule: rule, Attr: attr}
				if want := matcher.Matches(); found[sub] != want {
					t.Errorf("subresource %q: selected %v, runtime matcher %v", sub, found[sub], want)
				}
			}
		})
	}
}

func TestFailedConcurrentParentListDoesNotSuppressSubresource(t *testing.T) {
	gv := schema.GroupVersion{Group: "alpha.example.com", Version: "v1"}
	lists := []*metav1.APIResourceList{{GroupVersion: gv.String(), APIResources: []metav1.APIResource{
		{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"list"}},
		{Name: "widgets/status", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"get"}},
	}}}
	rule := admissionregistrationv1.NamedRuleWithOperations{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
		Rule: admissionregistrationv1.Rule{APIGroups: []string{gv.Group}, APIVersions: []string{gv.Version}, Resources: []string{"widgets", "widgets/status"}},
	}}
	fetcher, client, dyn := newWildcardTestFetcher(t, lists, rule, 2)
	fetcher.ResourceOptions.ContinueOnError = true
	dyn.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("ordinary list failed")
	})
	resources, err := fetcher.getFromCluster()
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != 1 || resources[0].GetAnnotations()["test.kyverno.io/subresource"] != "status" || client.requestedSubresources["status"] != 1 {
		t.Fatalf("expected status after a failed ordinary list; resources %v, GET calls %v", resources, client.requestedSubresources)
	}
}
