package policy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/background/gpol"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	kyvernoclient "github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	kyvernofake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/restmapper"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
)

// newFakeRESTMapper builds APIGroupResources by hand instead of hitting a
// live cluster's discovery API. It mimics how policyController builds
// pc.restMapper in production, letting the test
// register a resource under multiple concrete versions and exercise
// KindFor exactly the way the real mapper would.
func newFakeRESTMapper(t *testing.T) *restmapper.APIGroupResources {
	t.Helper()
	return &restmapper.APIGroupResources{
		Group: metav1.APIGroup{
			Name: "acm.services.k8s.aws",
			Versions: []metav1.GroupVersionForDiscovery{
				{GroupVersion: "acm.services.k8s.aws/v1alpha1", Version: "v1alpha1"},
				{GroupVersion: "acm.services.k8s.aws/v1", Version: "v1"},
			},
			PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "acm.services.k8s.aws/v1", Version: "v1"},
		},
		VersionedResources: map[string][]metav1.APIResource{
			"v1alpha1": {
				{Name: "certificates", Namespaced: true, Kind: "Certificate"},
			},
			"v1": {
				{Name: "certificates", Namespaced: true, Kind: "Certificate"},
			},
		},
	}
}

func TestGetGpolTriggers_WildcardAPIVersions(t *testing.T) {
	groupResources := []*restmapper.APIGroupResources{newFakeRESTMapper(t)}
	restMapper := restmapper.NewDiscoveryRESTMapper(groupResources)

	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "acm.services.k8s.aws", Version: "v1alpha1", Resource: "certificates"}: "CertificateList",
		{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"}:       "CertificateList",
	}

	certAV1alpha1 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "acm.services.k8s.aws/v1alpha1",
		"kind":       "Certificate",
		"metadata": map[string]interface{}{
			"name":      "cert-a",
			"namespace": "default",
		},
	}}
	certAV1 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "acm.services.k8s.aws/v1",
		"kind":       "Certificate",
		"metadata": map[string]interface{}{
			"name":      "cert-a",
			"namespace": "default",
		},
	}}
	certBV1alpha1 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "acm.services.k8s.aws/v1alpha1",
		"kind":       "Certificate",
		"metadata": map[string]interface{}{
			"name":      "cert-b",
			"namespace": "default",
		},
	}}
	certBV1 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "acm.services.k8s.aws/v1",
		"kind":       "Certificate",
		"metadata": map[string]interface{}{
			"name":      "cert-b",
			"namespace": "default",
		},
	}}

	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, certAV1alpha1, certAV1, certBV1alpha1, certBV1)
	assert.NoError(t, err)

	// The fake client does not configure discovery automatically.
	// Register both certificate versions so ListResource can find them.
	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{
		{Group: "acm.services.k8s.aws", Version: "v1alpha1", Resource: "certificates"},
		{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"},
	})
	disco.AddGVRToGVKMapping(
		schema.GroupVersionResource{Group: "acm.services.k8s.aws", Version: "v1alpha1", Resource: "certificates"},
		schema.GroupVersionKind{Group: "acm.services.k8s.aws", Version: "v1alpha1", Kind: "Certificate"},
	)
	disco.AddGVRToGVKMapping(
		schema.GroupVersionResource{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"},
		schema.GroupVersionKind{Group: "acm.services.k8s.aws", Version: "v1", Kind: "Certificate"},
	)
	fakeClient.SetDiscovery(disco)

	pc := &policyController{
		client:     fakeClient,
		restMapper: restMapper,
		log:        logr.Discard(),
	}

	match := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"acm.services.k8s.aws"},
						APIVersions: []string{"*"},
						Resources:   []string{"certificates"},
					},
				},
			},
		},
	}

	triggers := pc.getGpolTriggers(match, "")

	// Wildcard must resolve to a single (preferred version) and list once,
	// so each of the 2 distinct objects appears exactly once.
	assert.Len(t, triggers, 2)

	got := map[string]int{}
	for _, trigger := range triggers {
		got[trigger.GetName()]++
		assert.Equal(t, "acm.services.k8s.aws/v1", trigger.GetAPIVersion())
	}
	assert.Equal(t, 1, got["cert-a"])
	assert.Equal(t, 1, got["cert-b"])
}

func TestGetGpolTriggers_SubresourceTrigger(t *testing.T) {
	groupResources := []*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name:             "",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {
					{Name: "pods", Namespaced: true, Kind: "Pod"},
				},
			},
		},
	}
	restMapper := restmapper.NewDiscoveryRESTMapper(groupResources)

	scheme := runtime.NewScheme()
	gvrPods := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	gvrToListKind := map[schema.GroupVersionResource]string{
		gvrPods: "PodList",
	}

	pod := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]interface{}{
			"name":      "my-pod",
			"namespace": "default",
		},
	}}

	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, pod)
	assert.NoError(t, err)

	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{gvrPods})
	disco.AddGVRToGVKMapping(
		gvrPods,
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
	)
	fakeClient.SetDiscovery(disco)

	pc := &policyController{
		client:     fakeClient,
		restMapper: restMapper,
		log:        logr.Discard(),
	}

	match := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods/status"},
					},
				},
			},
		},
	}

	triggers := pc.getGpolTriggers(match, "")
	assert.Len(t, triggers, 1)
	assert.Equal(t, "status", triggers[0].SubResource)
}

func TestGetGpolTriggers_WildcardAPIVersions_Subresource(t *testing.T) {
	groupResources := []*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name:             "",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {
					{Name: "pods", Namespaced: true, Kind: "Pod"},
				},
			},
		},
	}
	restMapper := restmapper.NewDiscoveryRESTMapper(groupResources)

	scheme := runtime.NewScheme()
	gvrPods := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	gvrToListKind := map[schema.GroupVersionResource]string{
		gvrPods: "PodList",
	}

	pod := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]interface{}{
			"name":      "my-pod",
			"namespace": "default",
		},
	}}

	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, pod)
	assert.NoError(t, err)

	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{gvrPods})
	disco.AddGVRToGVKMapping(
		gvrPods,
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
	)
	fakeClient.SetDiscovery(disco)

	pc := &policyController{
		client:     fakeClient,
		restMapper: restMapper,
		log:        logr.Discard(),
	}

	match := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"*"},
						Resources:   []string{"pods/status"},
					},
				},
			},
		},
	}

	triggers := pc.getGpolTriggers(match, "")
	assert.Len(t, triggers, 1)
	assert.Equal(t, "status", triggers[0].SubResource)
	assert.Equal(t, "my-pod", triggers[0].GetName())
}

func TestGetGpolTriggers_DeduplicateTriggers(t *testing.T) {
	groupResources := []*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name:             "",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {
					{Name: "pods", Namespaced: true, Kind: "Pod"},
				},
			},
		},
	}
	restMapper := restmapper.NewDiscoveryRESTMapper(groupResources)

	scheme := runtime.NewScheme()
	gvrPods := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	gvrToListKind := map[schema.GroupVersionResource]string{
		gvrPods: "PodList",
	}

	pod := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]interface{}{
			"name":      "my-pod",
			"namespace": "default",
		},
	}}

	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, pod)
	assert.NoError(t, err)

	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{gvrPods})
	disco.AddGVRToGVKMapping(
		gvrPods,
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
	)
	fakeClient.SetDiscovery(disco)

	pc := &policyController{
		client:     fakeClient,
		restMapper: restMapper,
		log:        logr.Discard(),
	}

	match := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods", "pods/status"},
					},
				},
			},
		},
	}

	triggers := pc.getGpolTriggers(match, "")
	// Different admission subresources may have different mutation match conditions.
	// Deduplicate repeated versions of the same context, not the base and status
	// contexts of the same Kubernetes object.
	require.Len(t, triggers, 2)
	assert.ElementsMatch(t, []string{"", "status"}, []string{
		triggers[0].SubResource,
		triggers[1].SubResource,
	})
}

func TestGetGpolTriggers_ConcreteAPIVersionUnaffected(t *testing.T) {
	groupResources := []*restmapper.APIGroupResources{newFakeRESTMapper(t)}
	restMapper := restmapper.NewDiscoveryRESTMapper(groupResources)

	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"}: "CertificateList",
	}

	cert := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "acm.services.k8s.aws/v1",
		"kind":       "Certificate",
		"metadata": map[string]interface{}{
			"name":      "cert-stable",
			"namespace": "default",
		},
	}}

	fakeClient, err := dclient.NewFakeClient(scheme, gvrToListKind, cert)
	assert.NoError(t, err)

	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{
		{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"},
	})
	disco.AddGVRToGVKMapping(
		schema.GroupVersionResource{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"},
		schema.GroupVersionKind{Group: "acm.services.k8s.aws", Version: "v1", Kind: "Certificate"},
	)
	fakeClient.SetDiscovery(disco)

	pc := &policyController{
		client:     fakeClient,
		restMapper: restMapper,
		log:        logr.Discard(),
	}

	match := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"acm.services.k8s.aws"},
						APIVersions: []string{"v1"},
						Resources:   []string{"certificates"},
					},
				},
			},
		},
	}

	triggers := pc.getGpolTriggers(match, "")

	assert.Len(t, triggers, 1)
}

// TestHandleGenerateExistingPropagatesSynchronization verifies both generating
// policy scopes keep one parent RuleContext even when base and status match.
func TestHandleGenerateExistingPropagatesSynchronization(t *testing.T) {
	groupResources := []*restmapper.APIGroupResources{newFakeRESTMapper(t)}
	restMapper := restmapper.NewDiscoveryRESTMapper(groupResources)
	gvr := schema.GroupVersionResource{Group: "acm.services.k8s.aws", Version: "v1", Resource: "certificates"}
	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{gvr})
	disco.AddGVRToGVKMapping(gvr, schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: "Certificate"})
	certificate := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "acm.services.k8s.aws/v1",
		"kind":       "Certificate",
		"metadata": map[string]any{
			"name":      "cert-a",
			"namespace": "team-a",
		},
	}}
	// The second resource is deliberately outside the namespaced policy's
	// namespace. The generation caller must not create a RuleContext for it.
	otherNamespaceCertificate := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "acm.services.k8s.aws/v1",
		"kind":       "Certificate",
		"metadata": map[string]any{
			"name":      "cert-b",
			"namespace": "team-b",
		},
	}}
	matchConstraints := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"*"},
					APIVersions: []string{"v1"},
					Resources:   []string{"certificates", "certificates/status"},
				},
			},
		}},
	}
	tests := []struct {
		name        string
		namespaced  bool
		synchronize bool
	}{
		{"generating policy synchronization enabled", false, true},
		{"generating policy synchronization disabled", false, false},
		{"namespaced generating policy synchronization enabled", true, true},
		{"namespaced generating policy synchronization disabled", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "CertificateList"}, certificate, otherNamespaceCertificate)
			require.NoError(t, err)
			fakeClient.SetDiscovery(disco)

			generator := &captureURGenerator{}
			controller := &policyController{
				client:      fakeClient,
				restMapper:  restMapper,
				urGenerator: generator,
				log:         logr.Discard(),
			}

			spec := policiesv1beta1.GeneratingPolicySpec{
				MatchConstraints: matchConstraints,
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: new(tc.synchronize)},
				},
			}

			if tc.namespaced {
				err = controller.handleNamespacedGenerateExisting(&policiesv1beta1.NamespacedGeneratingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "team-a"},
					Spec:       spec,
				})
			} else {
				err = controller.handleGenerateExisting(&policiesv1beta1.GeneratingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test"},
					Spec:       spec,
				})
			}

			require.NoError(t, err)
			require.Len(t, generator.captured, 1)

			// Global generation includes both namespaces; a namespaced
			// policy must create only team-a's context. Base and status
			// matches still collapse into a single context per parent.
			wantTriggers := []string{"team-a/cert-a", "team-b/cert-b"}
			wantNamespace := ""
			if tc.namespaced {
				wantTriggers = []string{"team-a/cert-a"}
				wantNamespace = "team-a"
			}
			for _, action := range fakeClient.GetDynamicInterface().(*dynamicfake.FakeDynamicClient).Actions() {
				if action.Matches("list", "certificates") {
					assert.Equal(t, wantNamespace, action.GetNamespace())
				}
			}
			contexts := generator.captured[0].Spec.RuleContext
			require.Len(t, contexts, len(wantTriggers))
			gotTriggers := make([]string, 0, len(contexts))
			for _, ruleContext := range contexts {
				gotTriggers = append(gotTriggers, ruleContext.Trigger.Namespace+"/"+ruleContext.Trigger.Name)
				assert.Equal(t, tc.synchronize, ruleContext.Synchronize)
			}
			assert.ElementsMatch(t, wantTriggers, gotTriggers)
		})
	}
}

// TestDeduplicateGenerationTriggers verifies that parent generation ignores
// version/subresource aliases without conflating different Kubernetes objects.
func TestDeduplicateGenerationTriggers(t *testing.T) {
	newTrigger := func(apiVersion, kind, namespace, name, uid, subresource string) gpolTrigger {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]any{
				"namespace": namespace,
				"name":      name,
				"uid":       uid,
			},
		}}
		return gpolTrigger{Unstructured: object, SubResource: subresource}
	}

	triggers := []gpolTrigger{
		newTrigger("example.io/v1alpha1", "Widget", "team-a", "widget", "uid-a", ""),
		newTrigger("example.io/v1", "Widget", "team-a", "widget", "uid-a", "status"),
		newTrigger("example.io/v1", "Widget", "team-a", "widget", "uid-a", ""),
		newTrigger("example.io/v1alpha1", "Widget", "team-a", "widget", "uid-a", "scale"),
		newTrigger("other.io/v1", "Widget", "team-a", "widget", "uid-a", ""),
		newTrigger("example.io/v1", "Widget", "team-b", "widget", "uid-a", ""),
		newTrigger("example.io/v1", "Widget", "team-a", "widget", "uid-new", ""),
	}

	got := deduplicateGenerationTriggers(triggers)
	require.Len(t, got, 4)
	assert.Same(t, triggers[0].Unstructured, got[0].Unstructured)
	assert.Equal(t, "", got[0].SubResource)
	assert.Equal(t, "other.io/v1", got[1].GetAPIVersion())
	assert.Equal(t, "team-b", got[2].GetNamespace())
	assert.Equal(t, "uid-new", string(got[3].GetUID()))
}

func TestGetGpolTriggers_WildcardAPIGroups(t *testing.T) {
	const customGroup = "example.test.io"
	coreGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	coreNamespaceGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	coreNodeGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	customAlphaGVR := schema.GroupVersionResource{Group: customGroup, Version: "v1alpha1", Resource: "configmaps"}
	customV1GVR := schema.GroupVersionResource{Group: customGroup, Version: "v1", Resource: "configmaps"}

	mapper := restmapper.NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name: "",
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: "v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {
					{Name: "configmaps", Namespaced: true, Kind: "ConfigMap"},
					{Name: "namespaces", Namespaced: false, Kind: "Namespace"},
					{Name: "nodes", Namespaced: false, Kind: "Node"},
				},
			},
		},
		{
			Group: metav1.APIGroup{
				Name: customGroup,
				Versions: []metav1.GroupVersionForDiscovery{
					{GroupVersion: customGroup + "/v1alpha1", Version: "v1alpha1"},
					{GroupVersion: customGroup + "/v1", Version: "v1"},
				},
				PreferredVersion: metav1.GroupVersionForDiscovery{
					GroupVersion: customGroup + "/v1",
					Version:      "v1",
				},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1alpha1": {{Name: "configmaps", Namespaced: true, Kind: "ExampleConfigMap"}},
				"v1":       {{Name: "configmaps", Namespaced: true, Kind: "ExampleConfigMap"}},
			},
		},
	})

	newResource := func(apiVersion, kind, name, uid string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]any{
				"name":      name,
				"namespace": "default",
				"uid":       uid,
			},
		}}
	}
	client, err := dclient.NewFakeClient(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			coreGVR:          "ConfigMapList",
			coreNamespaceGVR: "NamespaceList",
			coreNodeGVR:      "NodeList",
			customAlphaGVR:   "ExampleConfigMapList",
			customV1GVR:      "ExampleConfigMapList",
		},
		newResource("v1", "ConfigMap", "core-config", "core-uid"),
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": "existing-ns", "uid": "namespace-uid"},
		}},
	)
	require.NoError(t, err)

	discovery := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{coreGVR, coreNamespaceGVR, coreNodeGVR, customAlphaGVR, customV1GVR})
	discovery.AddGVRToGVKMapping(coreGVR, coreGVR.GroupVersion().WithKind("ConfigMap"))
	discovery.AddGVRToGVKMapping(coreNamespaceGVR, coreNamespaceGVR.GroupVersion().WithKind("Namespace"))
	discovery.AddGVRToGVKMapping(customAlphaGVR, customAlphaGVR.GroupVersion().WithKind("ExampleConfigMap"))
	discovery.AddGVRToGVKMapping(customV1GVR, customV1GVR.GroupVersion().WithKind("ExampleConfigMap"))
	client.SetDiscovery(discovery)

	// NewFakeClient's object tracker guesses the resource plural from Kind.
	// In this fixture the custom kind deliberately uses "configmaps", so seed
	// through the discovery-backed client to store it under the correct GVR.
	for _, version := range []string{"v1alpha1", "v1"} {
		apiVersion := customGroup + "/" + version
		_, err := client.CreateResource(context.Background(), apiVersion, "ExampleConfigMap", "default",
			newResource(apiVersion, "ExampleConfigMap", "custom-config", "custom-uid"), false)
		require.NoError(t, err)
	}
	for _, version := range []string{"v1alpha1", "v1"} {
		listed, err := client.ListResource(context.Background(), customGroup+"/"+version, "ExampleConfigMap", "", nil)
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
	}

	pc := &policyController{client: client, restMapper: mapper, log: logr.Discard()}
	namespacedScope := admissionregistrationv1.NamespacedScope
	clusterScope := admissionregistrationv1.ClusterScope
	tests := []struct {
		name                 string
		groups               []string
		versions             []string
		resourceNames        []string
		resource             string
		scope                *admissionregistrationv1.ScopeType
		policyNamespace      string
		wantNoList           bool
		excludeCore          bool
		excludeAlpha         bool
		excludeStatus        bool
		overlapCore          bool
		wantNames            []string
		wantSubresource      string
		wantCustomAPIVersion string
	}{
		{
			name:   "wildcard group with v1 matches both groups",
			groups: []string{"*"}, versions: []string{"v1"},
			wantNames: []string{"core-config", "custom-config"},
		},
		{
			name:   "wildcard group respects explicit version",
			groups: []string{"*"}, versions: []string{"v1alpha1"},
			wantNames: []string{"custom-config"},
		},
		{
			name:   "wildcard group and version use one preferred version per group",
			groups: []string{"*"}, versions: []string{"*"},
			wantNames:            []string{"core-config", "custom-config"},
			wantCustomAPIVersion: customGroup + "/v1",
		},
		{
			name:   "multiple explicit versions retain eligible matches",
			groups: []string{"*"}, versions: []string{"v1alpha1", "v1"},
			wantNames:            []string{"core-config", "custom-config"},
			wantCustomAPIVersion: customGroup + "/v1alpha1",
		},
		{
			name:   "excluded earlier version does not hide a later match",
			groups: []string{"*"}, versions: []string{"v1alpha1", "v1"},
			excludeAlpha: true, wantNames: []string{"core-config", "custom-config"},
			wantCustomAPIVersion: customGroup + "/v1",
		},
		{
			name:   "concrete core group is unchanged",
			groups: []string{""}, versions: []string{"v1"},
			wantNames: []string{"core-config"},
		},
		{
			name:   "concrete custom group wildcard version is unchanged",
			groups: []string{customGroup}, versions: []string{"*"},
			wantNames: []string{"custom-config"},
		},
		{
			name:   "overlapping wildcard and concrete rules are deduplicated",
			groups: []string{"*"}, versions: []string{"v1"},
			overlapCore: true, wantNames: []string{"core-config", "custom-config"},
		},
		{
			name:   "wildcard group preserves core group exclusions",
			groups: []string{"*"}, versions: []string{"v1"},
			excludeCore: true, wantNames: []string{"custom-config"},
		},
		{
			name:   "wildcard group preserves subresource identity",
			groups: []string{"*"}, versions: []string{"v1"}, resource: "configmaps/status",
			wantNames: []string{"core-config", "custom-config"}, wantSubresource: "status",
		},
		{
			name:   "wildcard group honors subresource exclusion",
			groups: []string{"*"}, versions: []string{"v1"}, resource: "configmaps/status",
			excludeStatus: true,
		},
		{
			name:   "resource names are still respected",
			groups: []string{"*"}, versions: []string{"v1"},
			resourceNames: []string{"core-config"}, wantNames: []string{"core-config"},
		},
		{
			name:   "namespaced scope includes namespaced resources",
			groups: []string{"*"}, versions: []string{"v1"}, scope: &namespacedScope,
			wantNames: []string{"core-config", "custom-config"},
		},
		{
			name:   "cluster scope excludes namespaced resources",
			groups: []string{"*"}, versions: []string{"v1"}, scope: &clusterScope,
		},
		{
			name:   "cluster scope includes cluster-scoped resources",
			groups: []string{"*"}, versions: []string{"v1"}, resource: "namespaces", scope: &clusterScope,
			wantNames: []string{"existing-ns"},
		},
		{
			name:   "namespaced scope excludes cluster-scoped resources",
			groups: []string{"*"}, versions: []string{"v1"}, resource: "namespaces", scope: &namespacedScope,
		},
		{
			name:   "namespaced policy can match its Namespace",
			groups: []string{""}, versions: []string{"v1"}, resource: "namespaces", policyNamespace: "existing-ns",
			wantNames: []string{"existing-ns"},
		},
		{
			name:   "namespaced policy skips other Namespaces",
			groups: []string{""}, versions: []string{"v1"}, resource: "namespaces", policyNamespace: "other-ns",
		},
		{
			name:   "namespaced policy skips Nodes before listing",
			groups: []string{""}, versions: []string{"v1"}, resource: "nodes", policyNamespace: "existing-ns",
			wantNoList: true,
		},
		{
			name:   "unserved version does not produce a trigger",
			groups: []string{"*"}, versions: []string{"v2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resource := tc.resource
			if resource == "" {
				resource = "configmaps"
			}
			match := &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					ResourceNames: tc.resourceNames,
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   tc.groups,
							APIVersions: tc.versions,
							Resources:   []string{resource},
							Scope:       tc.scope,
						},
					},
				}},
			}
			if tc.overlapCore {
				// Wildcards must be the sole element of APIGroups. Model overlap
				// with separate valid match rules instead of ["*", ""].
				match.ResourceRules = append(match.ResourceRules, admissionregistrationv1.NamedRuleWithOperations{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				})
			}
			if tc.excludeAlpha {
				match.ExcludeResourceRules = append(match.ExcludeResourceRules, admissionregistrationv1.NamedRuleWithOperations{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{customGroup},
							APIVersions: []string{"v1alpha1"},
							Resources:   []string{"configmaps"},
						},
					},
				})
			}
			if tc.excludeStatus {
				match.ExcludeResourceRules = append(match.ExcludeResourceRules, admissionregistrationv1.NamedRuleWithOperations{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"*"},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps/status"},
						},
					},
				})
			}
			if tc.excludeCore {
				match.ExcludeResourceRules = []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"*"},
							Resources:   []string{"configmaps"},
						},
					},
				}}
			}
			dynamicClient := client.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
			dynamicClient.ClearActions()
			triggers := pc.getGpolTriggers(match, tc.policyNamespace)
			if tc.wantNoList {
				for _, action := range dynamicClient.Actions() {
					assert.False(t, action.Matches("list", resource), "unexpected LIST for %s", resource)
				}
			}
			gotNames := make([]string, 0, len(triggers))
			for _, trigger := range triggers {
				gotNames = append(gotNames, trigger.GetName())
				if tc.wantSubresource != "" {
					assert.Equal(t, tc.wantSubresource, trigger.SubResource)
				}
				if trigger.GetName() == "custom-config" {
					if tc.wantCustomAPIVersion != "" {
						assert.Equal(t, tc.wantCustomAPIVersion, trigger.GetAPIVersion())
					}
				}
			}
			assert.ElementsMatch(t, tc.wantNames, gotNames)
		})
	}
	// The base resource and its status subresource represent distinct admission
	// contexts. A mutating policy can accept only status updates, so processing
	// a base rule first must not suppress the status trigger in another version.
	t.Run("base and status contexts remain distinct across API versions", func(t *testing.T) {
		makeRule := func(version, resource string) admissionregistrationv1.NamedRuleWithOperations {
			return admissionregistrationv1.NamedRuleWithOperations{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{customGroup},
						APIVersions: []string{version},
						Resources:   []string{resource},
					},
				},
			}
		}
		match := &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
				makeRule("v1alpha1", "configmaps"),
				makeRule("v1", "configmaps/status"),
				makeRule("v1alpha1", "configmaps/status"),
			},
		}
		triggers := pc.getGpolTriggers(match, "")
		require.Len(t, triggers, 2)
		versionsBySubresource := make(map[string]string, len(triggers))
		for _, trigger := range triggers {
			assert.Equal(t, "custom-config", trigger.GetName())
			versionsBySubresource[trigger.SubResource] = trigger.GetAPIVersion()
		}
		assert.Equal(t, map[string]string{
			"":       customGroup + "/v1alpha1",
			"status": customGroup + "/v1",
		}, versionsBySubresource)
	})

}

type scriptedURGenerator struct {
	mu       sync.Mutex
	calls    int
	captured []*kyvernov2.UpdateRequest
	fn       func(call int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error)
}

func (g *scriptedURGenerator) Generate(_ context.Context, _ kyvernoclient.Interface, resource *kyvernov2.UpdateRequest, _ logr.Logger) (*kyvernov2.UpdateRequest, error) {
	g.mu.Lock()
	g.calls++
	call := g.calls
	cp := resource.DeepCopy()
	g.captured = append(g.captured, cp)
	g.mu.Unlock()
	return g.fn(call, cp)
}

type failingKeyGpolLister struct {
	policiesv1beta1listers.GeneratingPolicyLister
	failName string
	calls    *atomic.Int32
}

func (l *failingKeyGpolLister) Get(name string) (*policiesv1beta1.GeneratingPolicy, error) {
	if name == l.failName {
		l.calls.Add(1)
		return nil, errors.New("simulated lister failure")
	}
	return l.GeneratingPolicyLister.Get(name)
}

func (l *failingKeyGpolLister) List(selector labels.Selector) ([]*policiesv1beta1.GeneratingPolicy, error) {
	return l.GeneratingPolicyLister.List(selector)
}

func TestRequeueGeneratingPolicyTriggers_SubmitsSynchronizedUR(t *testing.T) {
	t.Parallel()

	makeTriggers := func(n int) []kyverno.ResourceSpec {
		out := make([]kyverno.ResourceSpec, n)
		for i := range out {
			out[i] = kyverno.ResourceSpec{
				APIVersion: "v1",
				Kind:       "Namespace",
				Name:       fmt.Sprintf("target-ns-%d", i+1),
				UID:        types.UID(fmt.Sprintf("uid-%d", i+1)),
			}
		}
		return out
	}

	tests := []struct {
		name               string
		triggers           []kyverno.ResourceSpec
		withQueue          bool
		failStatusUpdate   bool
		genFn              func(call int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error)
		wantErr            bool
		wantCalls          int
		wantUnsubmittedLen int
		wantQueuedPending  int
	}{
		{
			name:      "single batch succeeds with Synchronize true",
			triggers:  makeTriggers(2),
			genFn:     func(_ int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) { return ur, nil },
			wantCalls: 1,
		},
		{
			name:     "101 triggers first batch fails and second batch still submits",
			triggers: makeTriggers(generateBatchSize + 1),
			genFn: func(call int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) {
				if call == 1 {
					return nil, errors.New("apiserver create failed")
				}
				return ur, nil
			},
			wantErr:            true,
			wantCalls:          2,
			wantUnsubmittedLen: generateBatchSize,
		},
		{
			name:      "threshold skip queues unsubmitted batch onto controller rate-limited queue",
			triggers:  makeTriggers(generateBatchSize + 1),
			withQueue: true,
			genFn: func(call int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) {
				if call == 1 {
					return nil, nil // updateRequestThreshold reached
				}
				return ur, nil
			},
			wantErr:            true,
			wantCalls:          2,
			wantUnsubmittedLen: 0, // owned by pc.queue
			wantQueuedPending:  generateBatchSize,
		},
		{
			name:             "post-create UpdateStatus failure is not retried because empty-state recovery handles it",
			triggers:         makeTriggers(2),
			withQueue:        true,
			failStatusUpdate: true,
			genFn: func(_ int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) {
				ur.Name = "ur-created-1"
				return ur, nil
			},
			wantErr:            false,
			wantCalls:          1,
			wantUnsubmittedLen: 0,
			wantQueuedPending:  0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gen := &scriptedURGenerator{fn: tc.genFn}
			pc := &policyController{
				urGenerator: gen,
				log:         logr.Discard(),
			}
			if tc.withQueue {
				pc.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
				t.Cleanup(pc.queue.ShutDown)
			}
			if tc.failStatusUpdate {
				fakeKyverno := kyvernofake.NewSimpleClientset()
				fakeKyverno.PrependReactor("update", "updaterequests", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("status conflict")
				})
				pc.kyvernoClient = fakeKyverno
			}

			unsubmitted, err := pc.requeueGeneratingPolicyTriggers(context.Background(), "clone-secret-pol", tc.triggers)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls, gen.calls)
			assert.Len(t, unsubmitted, tc.wantUnsubmittedLen)
			assert.Len(t, pc.pendingTriggerRequeues["clone-secret-pol"], tc.wantQueuedPending)

			for _, ur := range gen.captured {
				assert.Equal(t, kyvernov2.CELGenerate, ur.Spec.Type)
				assert.Equal(t, "clone-secret-pol", ur.Spec.Policy)
				for _, rc := range ur.Spec.RuleContext {
					assert.True(t, rc.Synchronize)
					assert.False(t, rc.CacheRestore)
					assert.False(t, rc.DeleteDownstream)
				}
			}
		})
	}

	t.Run("populated gpolLister and ngpolLister allow active policies and discard deleted or sync-disabled policies", func(t *testing.T) {
		t.Parallel()
		listerCases := []struct {
			name        string
			policyKey   string
			gpolObjs    []*policiesv1beta1.GeneratingPolicy
			ngpolObjs   []*policiesv1beta1.NamespacedGeneratingPolicy
			wantSubmits int
		}{
			{
				name:      "active cluster policy submits",
				policyKey: "active-gpol",
				gpolObjs: []*policiesv1beta1.GeneratingPolicy{{
					ObjectMeta: metav1.ObjectMeta{Name: "active-gpol"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
							SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
						},
					},
				}},
				wantSubmits: 1,
			},
			{
				name:        "deleted cluster policy discards pending work",
				policyKey:   "deleted-gpol",
				wantSubmits: 0,
			},
			{
				name:      "sync-disabled cluster policy discards pending work",
				policyKey: "nosync-gpol",
				gpolObjs: []*policiesv1beta1.GeneratingPolicy{{
					ObjectMeta: metav1.ObjectMeta{Name: "nosync-gpol"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
							SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(false)},
						},
					},
				}},
				wantSubmits: 0,
			},
			{
				name:      "active namespaced policy submits",
				policyKey: "team-a/active-ngpol",
				ngpolObjs: []*policiesv1beta1.NamespacedGeneratingPolicy{{
					ObjectMeta: metav1.ObjectMeta{Name: "active-ngpol", Namespace: "team-a"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
							SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
						},
					},
				}},
				wantSubmits: 1,
			},
			{
				name:        "deleted namespaced policy discards pending work",
				policyKey:   "team-a/deleted-ngpol",
				wantSubmits: 0,
			},
			{
				name:      "sync-disabled namespaced policy discards pending work",
				policyKey: "team-a/nosync-ngpol",
				ngpolObjs: []*policiesv1beta1.NamespacedGeneratingPolicy{{
					ObjectMeta: metav1.ObjectMeta{Name: "nosync-ngpol", Namespace: "team-a"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
							SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(false)},
						},
					},
				}},
				wantSubmits: 0,
			},
		}

		for _, lc := range listerCases {
			t.Run(lc.name, func(t *testing.T) {
				t.Parallel()
				gpolIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				for _, obj := range lc.gpolObjs {
					require.NoError(t, gpolIdx.Add(obj))
				}
				ngpolIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
				for _, obj := range lc.ngpolObjs {
					require.NoError(t, ngpolIdx.Add(obj))
				}
				gen := &captureURGenerator{}
				pc := &policyController{
					gpolLister:  policiesv1beta1listers.NewGeneratingPolicyLister(gpolIdx),
					ngpolLister: policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(ngpolIdx),
					urGenerator: gen,
					log:         logr.Discard(),
				}
				rawTriggers := makeTriggers(2)
				pc.pendingTriggerRequeues = map[string][]pendingTriggerRequeue{
					lc.policyKey: {
						{trigger: rawTriggers[0], op: admissionv1.Create},
						{trigger: rawTriggers[1], op: admissionv1.Create},
					},
				}
				require.NoError(t, pc.flushPendingTriggerRequeue(context.Background(), lc.policyKey))
				assert.Len(t, gen.captured, lc.wantSubmits)
				assert.Empty(t, pc.pendingTriggerRequeues[lc.policyKey])
			})
		}
	})

	t.Run("pending retries preserve distinct CREATE UPDATE and empty operations in separate batches", func(t *testing.T) {
		t.Parallel()
		block := true
		failCreate := false
		var captured []*kyvernov2.UpdateRequest
		gen := &scriptedURGenerator{
			fn: func(_ int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) {
				if block {
					return nil, nil
				}
				if failCreate && ur.Spec.Context.AdmissionRequestInfo.Operation == admissionv1.Create {
					return nil, errors.New("simulated CREATE batch failure")
				}
				captured = append(captured, ur)
				return ur, nil
			},
		}
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
		t.Cleanup(q.ShutDown)
		pc := &policyController{
			urGenerator: gen,
			queue:       q,
			log:         logr.Discard(),
		}

		// Queue the SAME trigger UID under CREATE (twice, testing deduplication), UPDATE, and empty operation!
		sameTrigger := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-same", UID: "uid-same"}

		_, err := pc.requeueGeneratingPolicyTriggers(gpol.WithSourceEventOperation(context.Background(), admissionv1.Create), "mixed-op-pol", []kyverno.ResourceSpec{sameTrigger})
		require.Error(t, err)
		// Duplicate (uid-same, CREATE) must deduplicate rather than append a second entry.
		_, err = pc.requeueGeneratingPolicyTriggers(gpol.WithSourceEventOperation(context.Background(), admissionv1.Create), "mixed-op-pol", []kyverno.ResourceSpec{sameTrigger})
		require.Error(t, err)
		_, err = pc.requeueGeneratingPolicyTriggers(gpol.WithSourceEventOperation(context.Background(), admissionv1.Update), "mixed-op-pol", []kyverno.ResourceSpec{sameTrigger})
		require.Error(t, err)
		_, err = pc.requeueGeneratingPolicyTriggers(context.Background(), "mixed-op-pol", []kyverno.ResourceSpec{sameTrigger})
		require.Error(t, err)

		// Partial flush failure: CREATE fails while UPDATE and empty operation succeed!
		block = false
		failCreate = true
		err = pc.flushPendingTriggerRequeue(context.Background(), "mixed-op-pol")
		require.Error(t, err)
		require.Len(t, captured, 2, "UPDATE and empty-operation batches must succeed even when CREATE fails")
		assert.Equal(t, admissionv1.Update, captured[0].Spec.Context.AdmissionRequestInfo.Operation)
		require.Len(t, captured[0].Spec.RuleContext, 1)
		assert.Equal(t, types.UID("uid-same"), captured[0].Spec.RuleContext[0].Trigger.UID)

		assert.Empty(t, captured[1].Spec.Context.AdmissionRequestInfo.Operation)
		require.Len(t, captured[1].Spec.RuleContext, 1)
		assert.Equal(t, types.UID("uid-same"), captured[1].Spec.RuleContext[0].Trigger.UID)

		// Only the failed (uid-same, CREATE) item must remain pending!
		require.Len(t, pc.pendingTriggerRequeues["mixed-op-pol"], 1)
		assert.Equal(t, admissionv1.Create, pc.pendingTriggerRequeues["mixed-op-pol"][0].op)
		assert.Equal(t, types.UID("uid-same"), pc.pendingTriggerRequeues["mixed-op-pol"][0].trigger.UID)

		// Restore CREATE capacity: only CREATE is submitted with its original operation!
		captured = nil
		failCreate = false
		require.NoError(t, pc.flushPendingTriggerRequeue(context.Background(), "mixed-op-pol"))
		require.Len(t, captured, 1)
		assert.Equal(t, admissionv1.Create, captured[0].Spec.Context.AdmissionRequestInfo.Operation)
		require.Len(t, captured[0].Spec.RuleContext, 1)
		assert.Equal(t, types.UID("uid-same"), captured[0].Spec.RuleContext[0].Trigger.UID)
		assert.Empty(t, pc.pendingTriggerRequeues["mixed-op-pol"])
	})

	t.Run("worker retries pending requeue past maxRetries until capacity returns while normal policy obeys maxRetries", func(t *testing.T) {
		t.Parallel()
		var (
			blockRequeue    atomic.Bool
			requeueTries    atomic.Int32
			failingPolCalls atomic.Int32
			submittedMu     sync.Mutex
			submittedUIDs   []types.UID
		)
		blockRequeue.Store(true)

		gen := &scriptedURGenerator{
			fn: func(_ int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) {
				requeueTries.Add(1)
				if blockRequeue.Load() {
					return nil, nil // threshold blocked
				}
				submittedMu.Lock()
				for _, rc := range ur.Spec.RuleContext {
					submittedUIDs = append(submittedUIDs, rc.Trigger.UID)
				}
				submittedMu.Unlock()
				return ur, nil
			},
		}
		fastLimiter := workqueue.NewTypedItemExponentialFailureRateLimiter[any](100*time.Microsecond, 500*time.Microsecond)
		q := workqueue.NewTypedRateLimitingQueue(fastLimiter)
		t.Cleanup(q.ShutDown)

		gpolIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, gpolIdx.Add(&policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "clone-secret-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
			},
		}))
		pc := &policyController{
			gpolLister: &failingKeyGpolLister{
				GeneratingPolicyLister: policiesv1beta1listers.NewGeneratingPolicyLister(gpolIdx),
				failName:               "failing-pol",
				calls:                  &failingPolCalls,
			},
			urGenerator: gen,
			queue:       q,
			log:         logr.Discard(),
		}

		// Control ordinary policy key: "gpol/failing-pol" fails in syncPolicy and must stop at maxRetries + 1 attempts.
		q.Add("gpol/failing-pol")

		// Source requeue key: blocked past maxRetries, then unblocked without a new source event!
		expectedTriggers := makeTriggers(3)
		_, err := pc.requeueGeneratingPolicyTriggers(context.Background(), "clone-secret-pol", expectedTriggers)
		require.Error(t, err)

		workerCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go pc.worker(workerCtx)

		require.Eventually(t, func() bool {
			return requeueTries.Load() >= int32(maxRetries+4) && failingPolCalls.Load() >= int32(maxRetries+1)
		}, 3*time.Second, 2*time.Millisecond, "requeue item must keep retrying past maxRetries while ordinary key reaches maxRetries")

		// Restore capacity: worker must automatically submit the exact same 3 trigger UIDs with no new source event!
		blockRequeue.Store(false)
		require.Eventually(t, func() bool {
			submittedMu.Lock()
			defer submittedMu.Unlock()
			return len(submittedUIDs) == 3
		}, 3*time.Second, 2*time.Millisecond, "worker must submit pending triggers once capacity returns")

		submittedMu.Lock()
		gotUIDs := append([]types.UID(nil), submittedUIDs...)
		submittedMu.Unlock()
		assert.ElementsMatch(t, []types.UID{"uid-1", "uid-2", "uid-3"}, gotUIDs)

		pc.pendingRequeueMu.Lock()
		finalPending := len(pc.pendingTriggerRequeues["clone-secret-pol"])
		pc.pendingRequeueMu.Unlock()
		assert.Zero(t, finalPending)
		assert.Equal(t, int32(maxRetries+1), failingPolCalls.Load(), "ordinary policy key must execute 1 initial + maxRetries retries and stop")
		assert.Zero(t, q.NumRequeues("gpol/failing-pol"), "ordinary policy key must be forgotten after maxRetries")
	})

	t.Run("PolicyException delete and update requeue skipped generating policy triggers", func(t *testing.T) {
		t.Parallel()
		gpolIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, gpolIdx.Add(&policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "polex-sync-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
			},
		}))
		ngpolIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, ngpolIdx.Add(&policiesv1beta1.NamespacedGeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ns-polex-pol", Namespace: "tenant-a"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
			},
		}))

		var (
			submittedMu sync.Mutex
			submitted   []*kyvernov2.UpdateRequest
		)
		gen := &scriptedURGenerator{
			fn: func(_ int, ur *kyvernov2.UpdateRequest) (*kyvernov2.UpdateRequest, error) {
				submittedMu.Lock()
				submitted = append(submitted, ur.DeepCopy())
				submittedMu.Unlock()
				return ur, nil
			},
		}
		wm := gpol.NewWatchManager(logr.Discard(), dclient.NewEmptyFakeClient())
		t.Cleanup(wm.Shutdown)

		pc := &policyController{
			gpolLister:     policiesv1beta1listers.NewGeneratingPolicyLister(gpolIdx),
			ngpolLister:    policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(ngpolIdx),
			exceptionScope: celengine.ExceptionScopeAll,
			urGenerator:    gen,
			watchManager:   wm,
			log:            logr.Discard(),
		}
		wm.SetRequeueTriggerFunc(pc.requeueGeneratingPolicyTriggers)

		trCluster := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-1", UID: "uid-polex-tr-1"}
		trNamespaced := kyverno.ResourceSpec{APIVersion: "v1", Kind: "ConfigMap", Namespace: "tenant-a", Name: "cm-1", UID: "uid-polex-tr-2"}
		wm.MarkTriggerSkipped("polex-sync-pol", &trCluster)
		wm.MarkTriggerSkipped("tenant-a/ns-polex-pol", &trNamespaced)

		polex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "exempt-both", Namespace: "tenant-a"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				Namespaces: []string{"tenant-a"},
				PolicyRefs: []policiesv1beta1.PolicyRef{
					{Name: "polex-sync-pol", Kind: "GeneratingPolicy"},
					{Name: "ns-polex-pol", Kind: "NamespacedGeneratingPolicy"},
				},
			},
		}

		// Deleting the PolicyException must requeue skipped triggers for both cluster and namespaced GeneratingPolicies.
		pc.deletePolicyException(polex)
		submittedMu.Lock()
		gotAfterDelete := append([]*kyvernov2.UpdateRequest(nil), submitted...)
		submitted = nil
		submittedMu.Unlock()
		require.Len(t, gotAfterDelete, 2)
		assert.ElementsMatch(t, []string{"polex-sync-pol", "tenant-a/ns-polex-pol"}, []string{
			gotAfterDelete[0].Spec.Policy,
			gotAfterDelete[1].Spec.Policy,
		})

		// Updating the PolicyException spec must also requeue affected policies; identical spec+labels update is a no-op.
		pc.updatePolicyException(polex, polex.DeepCopy())
		submittedMu.Lock()
		assert.Empty(t, submitted, "unchanged PolicyException spec and labels must not requeue triggers")
		submittedMu.Unlock()

		// Updating polex.kyverno.io/priority label must requeue affected policies even when Spec is unchanged.
		priorityUpdated := polex.DeepCopy()
		priorityUpdated.SetLabels(map[string]string{"polex.kyverno.io/priority": "10"})
		pc.updatePolicyException(polex, priorityUpdated)
		submittedMu.Lock()
		gotAfterPriority := append([]*kyvernov2.UpdateRequest(nil), submitted...)
		submitted = nil
		submittedMu.Unlock()
		require.Len(t, gotAfterPriority, 2, "priority label change must requeue affected generating policies")

		updatedPolex := polex.DeepCopy()
		updatedPolex.Spec.PolicyRefs = []policiesv1beta1.PolicyRef{{Name: "polex-sync-pol", Kind: "GeneratingPolicy"}}
		pc.updatePolicyException(polex, updatedPolex)
		submittedMu.Lock()
		gotAfterUpdate := append([]*kyvernov2.UpdateRequest(nil), submitted...)
		submitted = nil
		submittedMu.Unlock()
		require.Len(t, gotAfterUpdate, 2, "both removed and retained PolicyRef policies must re-evaluate triggers")

		// Out-of-scope PolicyException (namespace tenant-a when exceptionScope is "kyverno") must not requeue triggers.
		pcScoped := &policyController{
			gpolLister:     policiesv1beta1listers.NewGeneratingPolicyLister(gpolIdx),
			ngpolLister:    policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(ngpolIdx),
			exceptionScope: celengine.ExceptionScope("kyverno"),
			urGenerator:    gen,
			watchManager:   wm,
			log:            logr.Discard(),
		}
		pcScoped.deletePolicyException(polex)
		pcScoped.updatePolicyException(polex, updatedPolex)
		submittedMu.Lock()
		assert.Empty(t, submitted, "out-of-scope PolicyException must not requeue generating policy triggers")
		submittedMu.Unlock()

		// Table-driven fallback enqueue recovery when WatchManager remembers no triggers.
		require.NoError(t, gpolIdx.Add(&policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "disabled-gpol"},
			Spec:       policiesv1beta1.GeneratingPolicySpec{},
		}))
		fallbackCases := []struct {
			name         string
			ref          policiesv1beta1.PolicyRef
			namespaces   []string
			wantEnqueued []string
		}{
			{
				name:         "eligible cluster GeneratingPolicy enqueued on delete and ref removal",
				ref:          policiesv1beta1.PolicyRef{Name: "polex-sync-pol", Kind: "GeneratingPolicy"},
				wantEnqueued: []string{"gpol/polex-sync-pol"},
			},
			{
				name:         "eligible NamespacedGeneratingPolicy enqueued on delete and ref removal",
				ref:          policiesv1beta1.PolicyRef{Name: "ns-polex-pol", Kind: "NamespacedGeneratingPolicy"},
				namespaces:   []string{"tenant-a"},
				wantEnqueued: []string{"ngpol/tenant-a/ns-polex-pol"},
			},
			{
				name: "disabled GeneratingPolicy is not enqueued",
				ref:  policiesv1beta1.PolicyRef{Name: "disabled-gpol", Kind: "GeneratingPolicy"},
			},
			{
				name: "missing GeneratingPolicy is not enqueued",
				ref:  policiesv1beta1.PolicyRef{Name: "nonexistent-gpol", Kind: "GeneratingPolicy"},
			},
		}
		for _, fc := range fallbackCases {
			t.Run(fc.name, func(t *testing.T) {
				emptyWM := gpol.NewWatchManager(logr.Discard(), dclient.NewEmptyFakeClient())
				t.Cleanup(emptyWM.Shutdown)

				for _, mode := range []string{"delete", "remove-ref"} {
					q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
					t.Cleanup(q.ShutDown)
					pcFallback := &policyController{
						gpolLister:     policiesv1beta1listers.NewGeneratingPolicyLister(gpolIdx),
						ngpolLister:    policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(ngpolIdx),
						exceptionScope: celengine.ExceptionScopeAll,
						queue:          q,
						watchManager:   emptyWM,
						log:            logr.Discard(),
					}
					ex := &policiesv1beta1.PolicyException{
						ObjectMeta: metav1.ObjectMeta{Name: "ex-fallback", Namespace: "tenant-a"},
						Spec: policiesv1beta1.PolicyExceptionSpec{
							Namespaces: fc.namespaces,
							PolicyRefs: []policiesv1beta1.PolicyRef{fc.ref},
						},
					}
					if mode == "delete" {
						pcFallback.deletePolicyException(ex)
					} else {
						cleared := ex.DeepCopy()
						cleared.Spec.PolicyRefs = nil
						pcFallback.updatePolicyException(ex, cleared)
					}
					var got []string
					for q.Len() > 0 {
						item, _ := q.Get()
						if s, ok := item.(string); ok {
							got = append(got, s)
						}
						q.Done(item)
					}
					assert.Equal(t, fc.wantEnqueued, got, "mode=%s", mode)
				}
			})
		}
	})
}
