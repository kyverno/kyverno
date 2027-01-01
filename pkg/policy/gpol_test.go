package policy

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/restmapper"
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

// Admission never skips a cluster-scoped object other than a Namespace because
// of the namespace selector, and background discovery must agree.
func TestGetGpolTriggers_NamespaceSelectorClusterScoped(t *testing.T) {
	configMapGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	namespaceGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	nodeGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	// A custom cluster-scoped kind that is also called Namespace.
	tenantGVR := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "tenantnamespaces"}
	// A custom cluster-scoped resource whose plural is namespaces.
	otherNamespaceGVR := schema.GroupVersionResource{Group: "example.org", Version: "v1", Resource: "namespaces"}

	mapper := restmapper.NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name:             "",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "v1", Version: "v1"}},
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
				Name:             "example.com",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.com/v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.com/v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {{Name: "tenantnamespaces", Namespaced: false, Kind: "Namespace"}},
			},
		},
		{
			Group: metav1.APIGroup{
				Name:             "example.org",
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "example.org/v1", Version: "v1"}},
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "example.org/v1", Version: "v1"},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {{Name: "namespaces", Namespaced: false, Kind: "Namespace"}},
			},
		},
	})

	object := func(kind, namespace, name string, labels map[string]any) *unstructured.Unstructured {
		metadata := map[string]any{"name": name, "uid": name + "-uid"}
		if namespace != "" {
			metadata["namespace"] = namespace
		}
		if labels != nil {
			metadata["labels"] = labels
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": kind, "metadata": metadata}}
	}
	client, err := dclient.NewFakeClient(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			configMapGVR:      "ConfigMapList",
			namespaceGVR:      "NamespaceList",
			nodeGVR:           "NodeList",
			tenantGVR:         "NamespaceList",
			otherNamespaceGVR: "NamespaceList",
		},
		object("Namespace", "", "team-a", map[string]any{"team": "a"}),
		object("Namespace", "", "team-b", map[string]any{"team": "b"}),
		object("ConfigMap", "team-a", "config-a", nil),
		object("ConfigMap", "team-b", "config-b", nil),
		object("Node", "", "node-1", nil),
	)
	require.NoError(t, err)
	discovery := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{configMapGVR, namespaceGVR, nodeGVR, tenantGVR, otherNamespaceGVR})
	discovery.AddGVRToGVKMapping(configMapGVR, configMapGVR.GroupVersion().WithKind("ConfigMap"))
	discovery.AddGVRToGVKMapping(namespaceGVR, namespaceGVR.GroupVersion().WithKind("Namespace"))
	discovery.AddGVRToGVKMapping(nodeGVR, nodeGVR.GroupVersion().WithKind("Node"))
	discovery.AddGVRToGVKMapping(tenantGVR, tenantGVR.GroupVersion().WithKind("Namespace"))
	discovery.AddGVRToGVKMapping(otherNamespaceGVR, otherNamespaceGVR.GroupVersion().WithKind("Namespace"))
	client.SetDiscovery(discovery)
	// The fake tracker guesses "namespaces" from the kind, so create the
	// custom object through the discovery-backed client instead.
	tenant := object("Namespace", "", "tenant-1", map[string]any{"team": "a"})
	tenant.SetAPIVersion("example.com/v1")
	_, err = client.CreateResource(context.Background(), "example.com/v1", "Namespace", "", tenant, false)
	require.NoError(t, err)
	other := object("Namespace", "", "other-1", map[string]any{"team": "a"})
	other.SetAPIVersion("example.org/v1")
	_, err = client.CreateResource(context.Background(), "example.org/v1", "Namespace", "", other, false)
	require.NoError(t, err)

	pc := &policyController{client: client, restMapper: mapper, log: logr.Discard()}

	tests := []struct {
		name      string
		selector  *metav1.LabelSelector
		group     string
		resources []string
		wantNames []string
	}{
		{
			name:      "empty selector keeps nodes",
			selector:  &metav1.LabelSelector{},
			resources: []string{"nodes"},
			wantNames: []string{"node-1"},
		},
		{
			name:      "non-matching selector keeps nodes",
			selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"team": "c"}},
			resources: []string{"nodes"},
			wantNames: []string{"node-1"},
		},
		{
			name:      "selector still filters namespaced resources",
			selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}},
			resources: []string{"configmaps"},
			wantNames: []string{"config-a"},
		},
		{
			name:      "selector still filters namespaces by their own labels",
			selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"team": "b"}},
			resources: []string{"namespaces"},
			wantNames: []string{"team-b"},
		},
		{
			name:      "selector does not apply to a custom kind named Namespace",
			selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"team": "c"}},
			group:     "example.com",
			resources: []string{"tenantnamespaces"},
			wantNames: []string{"tenant-1"},
		},
		{
			name:      "selector applies to any namespaces resource, as in admission",
			selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"team": "c"}},
			group:     "example.org",
			resources: []string{"namespaces"},
		},
		{
			name:      "selector keeps a matching namespaces resource from another group",
			selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}},
			group:     "example.org",
			resources: []string{"namespaces"},
			wantNames: []string{"other-1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			match := &admissionregistrationv1.MatchResources{
				NamespaceSelector: tc.selector,
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{tc.group},
							APIVersions: []string{"v1"},
							Resources:   tc.resources,
						},
					},
				}},
			}
			var names []string
			for _, trigger := range pc.getGpolTriggers(match, "") {
				names = append(names, trigger.GetName())
			}
			assert.ElementsMatch(t, tc.wantNames, names)
		})
	}
}
