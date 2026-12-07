package common

import (
	"errors"
	"io"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type errorFile struct {
	billy.File
}

func (errorFile) Read([]byte) (int, error) {
	return 0, errors.New("read error")
}

type errorFS struct {
	billy.Filesystem
}

func (fs errorFS) Open(filename string) (billy.File, error) {
	file, err := fs.Filesystem.Open(filename)
	if err != nil {
		return nil, err
	}
	return errorFile{File: file}, nil
}

func TestReadResourceBytes_ReadError(t *testing.T) {
	baseFS := memfs.New()
	file, err := baseFS.Create("resource.yaml")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := file.Write([]byte("apiVersion: v1\nkind: ConfigMap\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	fs := errorFS{Filesystem: baseFS}
	_, err = readResourceBytes(fs, "resource.yaml")
	if err == nil {
		t.Fatalf("expected readResourceBytes to return an error")
	}
	if errors.Is(err, errOpenResourceFile) {
		t.Fatalf("expected a read error, got open error: %v", err)
	}
}

func makeMatchResources(group, resource string) *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{group},
						APIVersions: []string{"v1"},
						Resources:   []string{resource},
					},
				},
			},
		},
	}
}

func TestGenericPolicy_AsMutatingPolicy(t *testing.T) {
	// The 4 lines added to extractResourcesFromPolicies branch on
	// policy.AsMutatingPolicy() and policy.AsNamespacedMutatingPolicy().
	// This test verifies those calls work correctly for both policy types.
	mc := makeMatchResources("apps", "deployments")

	mp := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mpol"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: mc,
		},
	}

	gp := engineapi.NewMutatingPolicy(mp)

	// AsMutatingPolicy should return non-nil
	if got := gp.AsMutatingPolicy(); got == nil {
		t.Fatal("expected AsMutatingPolicy() to return non-nil for MutatingPolicy")
	}
	// AsNamespacedMutatingPolicy should return nil for a cluster-scoped policy
	if got := gp.AsNamespacedMutatingPolicy(); got != nil {
		t.Errorf("expected AsNamespacedMutatingPolicy() to return nil for MutatingPolicy, got %v", got)
	}
	// MatchConstraints should be preserved
	if got := gp.AsMutatingPolicy(); got.Spec.MatchConstraints == nil {
		t.Error("expected MatchConstraints to be set on MutatingPolicy")
	}
}

func TestGenericPolicy_AsNamespacedMutatingPolicy(t *testing.T) {
	mc := makeMatchResources("", "pods")

	nmp := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol", Namespace: "default"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: mc,
		},
	}

	gp := engineapi.NewNamespacedMutatingPolicy(nmp)

	// AsNamespacedMutatingPolicy should return non-nil
	if got := gp.AsNamespacedMutatingPolicy(); got == nil {
		t.Fatal("expected AsNamespacedMutatingPolicy() to return non-nil for NamespacedMutatingPolicy")
	}
	// AsMutatingPolicy should return nil for a namespaced policy
	if got := gp.AsMutatingPolicy(); got != nil {
		t.Errorf("expected AsMutatingPolicy() to return nil for NamespacedMutatingPolicy, got %v", got)
	}
	// MatchConstraints should be preserved
	if got := gp.AsNamespacedMutatingPolicy(); got.Spec.MatchConstraints == nil {
		t.Error("expected MatchConstraints to be set on NamespacedMutatingPolicy")
	}
}

func TestGenericPolicy_AsGeneratingPolicy(t *testing.T) {
	// The lines added to extractResourcesFromPolicies branch on
	// policy.AsGeneratingPolicy() and policy.AsNamespacedGeneratingPolicy().
	// This test verifies AsGeneratingPolicy() works correctly.
	mc := makeMatchResources("apps", "deployments")

	gp := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gpol"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: mc,
		},
	}

	generic := engineapi.NewGeneratingPolicy(gp)

	// AsGeneratingPolicy should return non-nil
	if got := generic.AsGeneratingPolicy(); got == nil {
		t.Fatal("expected AsGeneratingPolicy() to return non-nil for GeneratingPolicy")
	}
	// AsNamespacedGeneratingPolicy should return nil for a cluster-scoped policy
	if got := generic.AsNamespacedGeneratingPolicy(); got != nil {
		t.Errorf("expected AsNamespacedGeneratingPolicy() to return nil for GeneratingPolicy, got %v", got)
	}
	// MatchConstraints should be preserved
	if got := generic.AsGeneratingPolicy(); got.Spec.MatchConstraints == nil {
		t.Error("expected MatchConstraints to be set on GeneratingPolicy")
	}
}

func TestGenericPolicy_AsNamespacedGeneratingPolicy(t *testing.T) {
	// Verifies Fix 3: AsNamespacedGeneratingPolicy() branch in
	// extractResourcesFromPolicies correctly handles namespaced generating policies.
	mc := makeMatchResources("", "pods")

	ngp := &policiesv1beta1.NamespacedGeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ngpol", Namespace: "default"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: mc,
		},
	}

	generic := engineapi.NewNamespacedGeneratingPolicy(ngp)

	// AsNamespacedGeneratingPolicy should return non-nil
	if got := generic.AsNamespacedGeneratingPolicy(); got == nil {
		t.Fatal("expected AsNamespacedGeneratingPolicy() to return non-nil for NamespacedGeneratingPolicy")
	}
	// AsGeneratingPolicy should return nil for a namespaced policy
	if got := generic.AsGeneratingPolicy(); got != nil {
		t.Errorf("expected AsGeneratingPolicy() to return nil for NamespacedGeneratingPolicy, got %v", got)
	}
	// MatchConstraints should be preserved
	if got := generic.AsNamespacedGeneratingPolicy(); got.Spec.MatchConstraints == nil {
		t.Error("expected MatchConstraints to be set on NamespacedGeneratingPolicy")
	}
}

func TestExtractResourcesFromPolicies_NewBranches(t *testing.T) {
	// Exercises the 6 lines added to extractResourcesFromPolicies for
	// NamespacedGeneratingPolicy, MutatingPolicy, and NamespacedMutatingPolicy.
	mc := makeMatchResources("apps", "deployments")

	mp := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mpol"},
		Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: mc},
	}
	nmp := &policiesv1beta1.NamespacedMutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol", Namespace: "default"},
		Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: mc},
	}
	ngp := &policiesv1beta1.NamespacedGeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ngpol", Namespace: "default"},
		Spec:       policiesv1beta1.GeneratingPolicySpec{MatchConstraints: mc},
	}

	dClient, err := dclient.NewFakeClient(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{},
	)
	if err != nil {
		t.Fatalf("failed to create fake client: %v", err)
	}
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	tests := []struct {
		name   string
		policy engineapi.GenericPolicy
	}{
		{"MutatingPolicy", engineapi.NewMutatingPolicy(mp)},
		{"NamespacedMutatingPolicy", engineapi.NewNamespacedMutatingPolicy(nmp)},
		{"NamespacedGeneratingPolicy", engineapi.NewNamespacedGeneratingPolicy(ngp)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rf := &ResourceFetcher{
				Policies: []engineapi.GenericPolicy{tt.policy},
				Client:   dClient,
			}
			info := &resourceTypeInfo{
				gvkMap:         make(map[schema.GroupVersionKind]bool),
				subresourceMap: make(map[schema.GroupVersionKind]v1alpha1.Subresource),
			}
			// Should not panic; the branch assigns matchResources
			// and getKindsFromPolicy handles the fake client gracefully.
			rf.extractResourcesFromPolicies(info)
		})
	}
}

func TestGetFromCluster_HyphenatedResource(t *testing.T) {
	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      "my-test-pod",
				"namespace": "kube-system",
			},
		},
	}

	dClient, err := dclient.NewFakeClient(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}: "PodList",
		},
		pod,
	)
	if err != nil {
		t.Fatalf("failed to create fake client: %v", err)
	}
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{
		{Group: "", Version: "v1", Resource: "pods"},
	}))

	testPaths := []string{
		"my-test-pod",
		"my-test-pod.yaml",
		"manifests/my-test-pod.yaml",
		"/path/to/my-test-pod.yml",
	}

	for _, resourcePath := range testPaths {
		t.Run(resourcePath, func(t *testing.T) {
			rf := &ResourceFetcher{
				Client:        dClient,
				Cluster:       true,
				Out:           io.Discard,
				ResourcePaths: []string{resourcePath},
				Policies: []engineapi.GenericPolicy{
					engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{
						Spec: policiesv1beta1.MutatingPolicySpec{
							MatchConstraints: makeMatchResources("", "pods"),
						},
					}),
				},
			}

			resources, err := rf.getFromCluster()
			if err != nil {
				t.Fatalf("getFromCluster() error = %v", err)
			}

			if len(resources) != 1 {
				t.Fatalf("expected 1 resource, got %d", len(resources))
			}

			if resources[0].GetName() != "my-test-pod" {
				t.Errorf("expected resource name 'my-test-pod', got %v", resources[0].GetName())
			}
		})
	}
}

// TestExtractResourcesFromPolicies_AllPolicyKinds checks that every CEL policy
// kind resolves the kinds named in its match constraints, so that a policy the
// CLI is asked to apply against a cluster actually fetches resources to
// evaluate. A kind missing from extractResourcesFromPolicies resolves nothing
// and the policy is then evaluated against an empty resource set, which reads
// as a pass instead of an error.
func TestExtractResourcesFromPolicies_AllPolicyKinds(t *testing.T) {
	mc := makeMatchResources("apps", "deployments")

	dClient, err := dclient.NewFakeClient(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{},
	)
	if err != nil {
		t.Fatalf("failed to create fake client: %v", err)
	}
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	tests := []struct {
		name   string
		policy engineapi.GenericPolicy
	}{
		{"ValidatingPolicy", engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
			Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: mc},
		})},
		{"NamespacedValidatingPolicy", engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nvpol", Namespace: "default"},
			Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: mc},
		})},
		{"ImageValidatingPolicy", engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: mc},
		})},
		{"NamespacedImageValidatingPolicy", engineapi.NewNamespacedImageValidatingPolicy(&policiesv1beta1.NamespacedImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nivpol", Namespace: "default"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: mc},
		})},
		{"MutatingPolicy", engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mpol"},
			Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: mc},
		})},
		{"NamespacedMutatingPolicy", engineapi.NewNamespacedMutatingPolicy(&policiesv1beta1.NamespacedMutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol", Namespace: "default"},
			Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: mc},
		})},
		{"GeneratingPolicy", engineapi.NewGeneratingPolicy(&policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-gpol"},
			Spec:       policiesv1beta1.GeneratingPolicySpec{MatchConstraints: mc},
		})},
		{"NamespacedGeneratingPolicy", engineapi.NewNamespacedGeneratingPolicy(&policiesv1beta1.NamespacedGeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ngpol", Namespace: "default"},
			Spec:       policiesv1beta1.GeneratingPolicySpec{MatchConstraints: mc},
		})},
	}

	want := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rf := &ResourceFetcher{
				Policies: []engineapi.GenericPolicy{tt.policy},
				Client:   dClient,
			}
			info := &resourceTypeInfo{
				gvkMap:         make(map[schema.GroupVersionKind]bool),
				subresourceMap: make(map[schema.GroupVersionKind]v1alpha1.Subresource),
			}

			rf.extractResourcesFromPolicies(info)

			if !info.gvkMap[want] {
				t.Errorf("match constraints were not resolved: got %d kinds, want %v", len(info.gvkMap), want)
			}
		})
	}
}

// TestListResources_InvalidSubresourceName checks that a subresource whose name
// is not of the form <parent>/<subresource> is skipped instead of panicking
// with an index out of range.
func TestListResources_InvalidSubresourceName(t *testing.T) {
	deployment := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]interface{}{
				"name":      "nginx",
				"namespace": "default",
			},
		},
	}
	dClient, err := dclient.NewFakeClient(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList",
		},
		deployment,
	)
	if err != nil {
		t.Fatalf("failed to create fake client: %v", err)
	}

	for _, name := range []string{"scale", "", "deployments/", "/scale"} {
		t.Run(name, func(t *testing.T) {
			rf := &ResourceFetcher{Client: dClient, Namespace: "default"}
			info := &resourceTypeInfo{
				gvkMap: map[schema.GroupVersionKind]bool{},
				subresourceMap: map[schema.GroupVersionKind]v1alpha1.Subresource{
					{Group: "autoscaling", Version: "v1", Kind: "Scale"}: {
						Subresource: metav1.APIResource{
							Name:    name,
							Group:   "autoscaling",
							Version: "v1",
							Kind:    "Scale",
						},
						ParentResource: metav1.APIResource{
							Name:    "deployments",
							Group:   "apps",
							Version: "v1",
							Kind:    "Deployment",
						},
					},
				},
			}

			result, err := rf.listResources(info)
			if err != nil {
				t.Fatalf("listResources() error = %v", err)
			}
			if len(result) != 0 {
				t.Errorf("expected invalid subresource to be skipped, got %d resources", len(result))
			}
		})
	}
}
