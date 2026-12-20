package background

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	reportresource "github.com/kyverno/kyverno/pkg/controllers/report/resource"
	reportcontrollerutils "github.com/kyverno/kyverno/pkg/controllers/report/utils"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/openreports"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

type failingValidatingPolicyLister struct {
	policiesv1beta1listers.ValidatingPolicyLister
}

func (f *failingValidatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.ValidatingPolicy, error) {
	return nil, errors.New("transient validating policy lister error")
}

type countingValidatingPolicyLister struct {
	policiesv1beta1listers.ValidatingPolicyLister
	listCalls int
}

func (l *countingValidatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.ValidatingPolicy, error) {
	l.listCalls++
	return nil, nil
}

type countingMutatingPolicyLister struct {
	policiesv1beta1listers.MutatingPolicyLister
	listCalls int
}

func (l *countingMutatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.MutatingPolicy, error) {
	l.listCalls++
	return nil, nil
}

type countingImageValidatingPolicyLister struct {
	policiesv1beta1listers.ImageValidatingPolicyLister
	listCalls int
}

func (l *countingImageValidatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.ImageValidatingPolicy, error) {
	l.listCalls++
	return nil, nil
}

type countingNamespacedValidatingPolicyLister struct {
	policiesv1beta1listers.NamespacedValidatingPolicyLister
	listCalls      int
	indexer        cache.Indexer
	namespaceCalls []string
}

func (l *countingNamespacedValidatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.NamespacedValidatingPolicy, error) {
	l.listCalls++
	return nil, errors.New("cluster-scoped reconcile attempted namespaced policy List")
}

func (l *countingNamespacedValidatingPolicyLister) NamespacedValidatingPolicies(namespace string) policiesv1beta1listers.NamespacedValidatingPolicyNamespaceLister {
	l.namespaceCalls = append(l.namespaceCalls, namespace)
	return policiesv1beta1listers.NewNamespacedValidatingPolicyLister(l.indexer).NamespacedValidatingPolicies(namespace)
}

type countingNamespacedMutatingPolicyLister struct {
	policiesv1beta1listers.NamespacedMutatingPolicyLister
	listCalls      int
	indexer        cache.Indexer
	namespaceCalls []string
}

func (l *countingNamespacedMutatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.NamespacedMutatingPolicy, error) {
	l.listCalls++
	return nil, errors.New("cluster-scoped reconcile attempted namespaced policy List")
}

func (l *countingNamespacedMutatingPolicyLister) NamespacedMutatingPolicies(namespace string) policiesv1beta1listers.NamespacedMutatingPolicyNamespaceLister {
	l.namespaceCalls = append(l.namespaceCalls, namespace)
	return policiesv1beta1listers.NewNamespacedMutatingPolicyLister(l.indexer).NamespacedMutatingPolicies(namespace)
}

type countingNamespacedImageValidatingPolicyLister struct {
	policiesv1beta1listers.NamespacedImageValidatingPolicyLister
	listCalls      int
	indexer        cache.Indexer
	namespaceCalls []string
}

func newTestPolicyIndexer() cache.Indexer {
	return cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
}

func (l *countingNamespacedImageValidatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.NamespacedImageValidatingPolicy, error) {
	l.listCalls++
	return nil, errors.New("cluster-scoped reconcile attempted namespaced policy List")
}

func (l *countingNamespacedImageValidatingPolicyLister) NamespacedImageValidatingPolicies(namespace string) policiesv1beta1listers.NamespacedImageValidatingPolicyNamespaceLister {
	l.namespaceCalls = append(l.namespaceCalls, namespace)
	return policiesv1beta1listers.NewNamespacedImageValidatingPolicyLister(l.indexer).NamespacedImageValidatingPolicies(namespace)
}

type fakeMetadataCache struct {
	resource reportresource.Resource
	gvk      schema.GroupVersionKind
	gvr      schema.GroupVersionResource
	exists   bool
}

func (f *fakeMetadataCache) GetResourceHash(types.UID) (reportresource.Resource, schema.GroupVersionKind, schema.GroupVersionResource, bool) {
	return f.resource, f.gvk, f.gvr, f.exists
}

func (f *fakeMetadataCache) GetAllResourceKeys() []string { return nil }

func (f *fakeMetadataCache) UpdateResourceHash(schema.GroupVersionResource, types.UID, reportresource.Resource) {
}

func (f *fakeMetadataCache) AddEventHandler(reportresource.EventHandler) {}

func (f *fakeMetadataCache) Warmup(context.Context) error { return nil }

type captureQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	lastDelay time.Duration
	lastKey   string
}

func (c *captureQueue) AddAfter(item string, delay time.Duration) {
	c.lastDelay = delay
	c.lastKey = item
	c.TypedRateLimitingInterface.AddAfter(item, delay)
}

func TestReconcile_NoReconcileNeeded_StillRearmed(t *testing.T) {
	const (
		namespace  = "default"
		uid        = "pod-uid-123"
		hash       = "test-hash"
		forceDelay = time.Hour
	)

	key := namespace + "/" + uid

	report := &reportsv1.EphemeralReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      uid,
			Namespace: namespace,
			Labels: map[string]string{
				reportutils.LabelResourceHash: hash,
			},
			Annotations: map[string]string{
				annotationLastScanTime: time.Now().Format(time.RFC3339),
			},
		},
	}

	reportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})
	if err := reportIndexer.Add(report); err != nil {
		t.Fatalf("failed to add report to indexer: %v", err)
	}

	baseQ := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-background-scan"},
	)
	cq := &captureQueue{TypedRateLimitingInterface: baseQ}

	ctrl := &controller{
		bgscanrLister: cache.NewGenericLister(
			reportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
		),
		metadataCache: &fakeMetadataCache{
			resource: reportresource.Resource{
				Name:      "test-pod",
				Namespace: namespace,
				Hash:      hash,
			},
			gvk:    schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			gvr:    schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
			exists: true,
		},
		queue:      cq,
		forceDelay: forceDelay,
	}

	if err := ctrl.reconcile(context.Background(), logr.Discard(), key, namespace, uid); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if cq.lastKey != key {
		t.Fatalf("expected key %q, got %q", key, cq.lastKey)
	}
	if cq.lastDelay != forceDelay {
		t.Fatalf("expected delay %v, got %v", forceDelay, cq.lastDelay)
	}
}

func TestReconcile_ListerError_StillRearmed(t *testing.T) {
	const (
		namespace  = "default"
		uid        = "pod-uid-err"
		forceDelay = time.Hour
	)

	key := namespace + "/" + uid

	baseQ := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-background-scan-err"},
	)
	cq := &captureQueue{TypedRateLimitingInterface: baseQ}

	ctrl := &controller{
		vpolLister: &failingValidatingPolicyLister{},
		metadataCache: &fakeMetadataCache{
			resource: reportresource.Resource{
				Name:      "test-pod",
				Namespace: namespace,
				Hash:      "hash",
			},
			gvk:    schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			gvr:    schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
			exists: true,
		},
		queue:      cq,
		forceDelay: forceDelay,
	}

	if err := ctrl.reconcile(context.Background(), logr.Discard(), key, namespace, uid); err == nil {
		t.Fatal("expected reconcile to return error")
	}

	if cq.lastKey != key {
		t.Fatalf("expected key %q, got %q", key, cq.lastKey)
	}
	if cq.lastDelay != forceDelay {
		t.Fatalf("expected delay %v, got %v", forceDelay, cq.lastDelay)
	}
}

func TestReconcile_ClusterScopedResourceDoesNotListNamespacedPolicies(t *testing.T) {
	const (
		name       = "cluster-node-k2"
		forceDelay = time.Hour
	)

	scheme := runtime.NewScheme()
	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
	}}
	fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
	if err != nil {
		t.Fatal(err)
	}
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

	nvpolLister := &countingNamespacedValidatingPolicyLister{indexer: newTestPolicyIndexer()}
	nmpolLister := &countingNamespacedMutatingPolicyLister{indexer: newTestPolicyIndexer()}
	nivpolLister := &countingNamespacedImageValidatingPolicyLister{indexer: newTestPolicyIndexer()}
	vpolLister := &countingValidatingPolicyLister{}
	mpolLister := &countingMutatingPolicyLister{}
	ivpolLister := &countingImageValidatingPolicyLister{}
	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-k2-cluster-scope"},
	)
	defer queue.ShutDown()

	ctrl := &controller{
		client:        fakeClient,
		kyvernoClient: versionedfake.NewSimpleClientset(),
		vpolLister:    vpolLister,
		mpolLister:    mpolLister,
		ivpolLister:   ivpolLister,
		nvpolLister:   nvpolLister,
		nmpolLister:   nmpolLister,
		nivpolLister:  nivpolLister,
		celpolexListener: celengine.NewPolicyExceptionLister(
			policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
		),
		cbgscanrLister: cache.NewGenericLister(
			clusterReportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
		),
		metadataCache: &fakeMetadataCache{
			resource: reportresource.Resource{Name: name, Hash: "cluster-node-k2-hash"},
			gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
			gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
			exists:   true,
		},
		queue:      queue,
		forceDelay: forceDelay,
		config:     config.NewDefaultConfiguration(false),
	}

	if err := ctrl.reconcile(context.Background(), logr.Discard(), name, "", name); err != nil {
		t.Fatalf("reconcile cluster-scoped resource: %v", err)
	}
	if nvpolLister.listCalls != 0 || nmpolLister.listCalls != 0 || nivpolLister.listCalls != 0 {
		t.Fatalf("cluster-scoped reconcile must not list namespaced policies: nvpol=%d nmpol=%d nivpol=%d", nvpolLister.listCalls, nmpolLister.listCalls, nivpolLister.listCalls)
	}
	if vpolLister.listCalls != 1 {
		t.Fatalf("cluster-scoped reconcile must keep listing cluster-scoped policies: got %d List calls", vpolLister.listCalls)
	}
	if mpolLister.listCalls != 1 || ivpolLister.listCalls != 1 {
		t.Fatalf("cluster-scoped reconcile must keep listing cluster-scoped mutation/image policies: mpol=%d ivpol=%d", mpolLister.listCalls, ivpolLister.listCalls)
	}
}

func TestReconcile_NamespacedResourceListsPoliciesFromItsNamespace(t *testing.T) {
	const (
		name           = "tenant-a-config-k2"
		namespace      = "tenant-a"
		otherNamespace = "tenant-b"
	)

	scheme := runtime.NewScheme()
	resource := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
	}}
	fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, resource)
	if err != nil {
		t.Fatal(err)
	}
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "configmaps"}}))

	cmMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
				},
			},
		}},
	}
	mutateExistingEnabled := true

	nvpolIndexer := newTestPolicyIndexer()
	for _, pol := range []*policiesv1beta1.NamespacedValidatingPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-nvpol", Namespace: namespace, ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a nvpol"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-b-nvpol", Namespace: otherNamespace, ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-b nvpol"}},
			},
		},
	} {
		if err := nvpolIndexer.Add(pol); err != nil {
			t.Fatal(err)
		}
	}

	nmpolIndexer := newTestPolicyIndexer()
	for _, pol := range []*policiesv1beta1.NamespacedMutatingPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-nmpol", Namespace: namespace, ResourceVersion: "1"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: cmMatch,
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExistingEnabled},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[]`},
				}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-b-nmpol", Namespace: otherNamespace, ResourceVersion: "1"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: cmMatch,
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
					MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExistingEnabled},
				},
				Mutations: []admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: `[]`},
				}},
			},
		},
	} {
		if err := nmpolIndexer.Add(pol); err != nil {
			t.Fatal(err)
		}
	}

	nivpolIndexer := newTestPolicyIndexer()
	for _, pol := range []*policiesv1beta1.NamespacedImageValidatingPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-nivpol", Namespace: namespace, ResourceVersion: "1"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: cmMatch},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-b-nivpol", Namespace: otherNamespace, ResourceVersion: "1"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: cmMatch},
		},
	} {
		if err := nivpolIndexer.Add(pol); err != nil {
			t.Fatal(err)
		}
	}

	nvpolLister := &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer}
	nmpolLister := &countingNamespacedMutatingPolicyLister{indexer: nmpolIndexer}
	nivpolLister := &countingNamespacedImageValidatingPolicyLister{indexer: nivpolIndexer}
	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	namespacedReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	namespaceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, nsName := range []string{namespace, otherNamespace} {
		if err := namespaceIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}); err != nil {
			t.Fatal(err)
		}
	}
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-k2-namespaced-scope"},
	)
	defer queue.ShutDown()

	recScanner := &recordingScanner{}
	ctrl := &controller{
		client:        fakeClient,
		kyvernoClient: versionedfake.NewSimpleClientset(),
		nvpolLister:   nvpolLister,
		nmpolLister:   nmpolLister,
		nivpolLister:  nivpolLister,
		nsLister:      corev1listers.NewNamespaceLister(namespaceIndexer),
		celpolexListener: celengine.NewPolicyExceptionLister(
			policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
		),
		cbgscanrLister: cache.NewGenericLister(
			clusterReportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
		),
		bgscanrLister: cache.NewGenericLister(
			namespacedReportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
		),
		metadataCache: &fakeMetadataCache{
			resource: reportresource.Resource{Name: name, Namespace: namespace, Hash: "tenant-a-config-k2-hash"},
			gvk:      schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			gvr:      schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			exists:   true,
		},
		queue:      queue,
		forceDelay: time.Hour,
		config:     config.NewDefaultConfiguration(false),
		scanner:    recScanner,
	}

	if err := ctrl.reconcile(context.Background(), logr.Discard(), name, namespace, name); err != nil {
		t.Fatalf("reconcile namespaced resource: %v", err)
	}
	for name, calls := range map[string][]string{
		"nvpol":  nvpolLister.namespaceCalls,
		"nmpol":  nmpolLister.namespaceCalls,
		"nivpol": nivpolLister.namespaceCalls,
	} {
		if len(calls) != 1 || calls[0] != namespace {
			t.Fatalf("namespaced reconcile must query %s in %q, got %v", name, namespace, calls)
		}
	}
	if nvpolLister.listCalls != 0 || nmpolLister.listCalls != 0 || nivpolLister.listCalls != 0 {
		t.Fatalf("namespaced reconcile must not use cluster-wide lister List: nvpol=%d nmpol=%d nivpol=%d", nvpolLister.listCalls, nmpolLister.listCalls, nivpolLister.listCalls)
	}

	gotScanned := recScanner.snapshot()
	wantScanned := []string{
		reportutils.LabelPrefixImageValidatingPolicy + "tenant-a/tenant-a-nivpol",
		reportutils.LabelPrefixMutatingPolicy + "tenant-a/tenant-a-nmpol",
		reportutils.LabelPrefixValidatingPolicy + "tenant-a/tenant-a-nvpol",
	}
	if !slices.Equal(gotScanned, wantScanned) {
		t.Fatalf("expected scanner to receive only eligible tenant-a policies %v, got %v", wantScanned, gotScanned)
	}
}

type recordingScanner struct {
	mu      sync.Mutex
	scanned []string
}

func (r *recordingScanner) ScanResource(
	_ context.Context,
	_ unstructured.Unstructured,
	_ schema.GroupVersionResource,
	_ string,
	_ *corev1.Namespace,
	_ []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	_ []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	_ []*policiesv1beta1.PolicyException,
	policies ...engineapi.GenericPolicy,
) map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	results := make(map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult, len(policies))
	for i := range policies {
		r.scanned = append(r.scanned, reportutils.PolicyLabelPrefix(policies[i])+cache.MetaObjectToName(policies[i]).String())
		results[&policies[i]] = reportcontrollerutils.ScanResult{}
	}
	return results
}

func (r *recordingScanner) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := slices.Clone(r.scanned)
	slices.Sort(cp)
	return cp
}

type noopEventGen struct{}

func (noopEventGen) Add(...event.Info) {}

func TestReconcile_ClusterScopedReportPrunesStaleNamespacedPolicyResults(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		name       = "cluster-node-k2"
		uid        = "cluster-node-uid-k2"
		forceDelay = time.Hour
	)

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
	}}
	hash := reportutils.CalculateResourceHash(*node)

	nodeMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"nodes"},
				},
			},
		}},
	}
	clusterVPol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "cluster-node-vpol",
			ResourceVersion: "1",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: nodeMatch,
			Validations: []admissionregistrationv1.Validation{{
				Expression: "false",
				Message:    "cluster policy violation",
			}},
		},
	}
	tenantNVPol := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "tenant-a-nvpol",
			Namespace:       "tenant-a",
			ResourceVersion: "1",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: nodeMatch,
			Validations: []admissionregistrationv1.Validation{{
				Expression: "false",
				Message:    "stale leaked namespaced result",
			}},
		},
	}

	clusterLabel := reportutils.PolicyLabel(engineapi.NewValidatingPolicy(clusterVPol))
	staleNamespacedLabel := reportutils.PolicyLabel(engineapi.NewNamespacedValidatingPolicy(tenantNVPol))

	newControllerWithReport := func(t *testing.T, existingReport *reportsv1.ClusterEphemeralReport, withClusterPolicy bool) (*controller, *versionedfake.Clientset) {
		t.Helper()
		scheme := runtime.NewScheme()
		if err := kubescheme.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
		if err != nil {
			t.Fatal(err)
		}
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

		vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if withClusterPolicy {
			if err := vpolIndexer.Add(clusterVPol); err != nil {
				t.Fatal(err)
			}
		}
		nvpolIndexer := newTestPolicyIndexer()
		if err := nvpolIndexer.Add(tenantNVPol); err != nil {
			t.Fatal(err)
		}
		nvpolLister := &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer}
		celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := clusterReportIndexer.Add(existingReport); err != nil {
			t.Fatal(err)
		}
		kyvernoClient := versionedfake.NewSimpleClientset(existingReport)
		queue := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-k2-prune-stale"},
		)
		t.Cleanup(queue.ShutDown)

		return &controller{
			client:        fakeClient,
			kyvernoClient: kyvernoClient,
			vpolLister:    policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
			nvpolLister:   nvpolLister,
			celpolexListener: celengine.NewPolicyExceptionLister(
				policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
			),
			cbgscanrLister: cache.NewGenericLister(
				clusterReportIndexer,
				schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
			),
			metadataCache: &fakeMetadataCache{
				resource: reportresource.Resource{Name: name, Hash: hash},
				gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
				gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
				exists:   true,
			},
			queue:         queue,
			forceDelay:    forceDelay,
			config:        config.NewDefaultConfiguration(false),
			eventGen:      noopEventGen{},
			policyReports: true,
		}, kyvernoClient
	}

	t.Run("retains valid cluster policy and drops stale namespaced policy result", func(t *testing.T) {
		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            uid,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: hash,
					clusterLabel:                  "1",
					staleNamespacedLabel:          "1",
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      "cluster-node-vpol",
						Result:      openreports.StatusFail,
						Description: "cluster policy violation",
					},
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      "tenant-a/tenant-a-nvpol",
						Result:      openreports.StatusFail,
						Description: "stale leaked namespaced result",
					},
				},
			},
		}

		ctrl, kyvernoClient := newControllerWithReport(t, existingReport, true)
		if err := ctrl.reconcile(context.Background(), logr.Discard(), uid, "", uid); err != nil {
			t.Fatalf("reconcile cluster-scoped report: %v", err)
		}

		updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), uid, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get updated cluster report: %v", err)
		}
		if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Policy != "cluster-node-vpol" {
			t.Fatalf("expected only cluster-node-vpol result after pruning stale namespaced policy, got %+v", updated.Spec.Results)
		}
		if _, exists := updated.Labels[staleNamespacedLabel]; exists {
			t.Fatalf("expected stale namespaced policy label %q to be removed, got labels %v", staleNamespacedLabel, updated.Labels)
		}
		if updated.Labels[clusterLabel] != "1" {
			t.Fatalf("expected cluster policy label %q=1, got %v", clusterLabel, updated.Labels)
		}
	})

	t.Run("deletes cluster report when stale namespaced policy was the only result", func(t *testing.T) {
		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            uid,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: hash,
					staleNamespacedLabel:          "1",
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      "tenant-a/tenant-a-nvpol",
						Result:      openreports.StatusFail,
						Description: "stale leaked namespaced result",
					},
				},
			},
		}

		ctrl, kyvernoClient := newControllerWithReport(t, existingReport, false)
		if err := ctrl.reconcile(context.Background(), logr.Discard(), uid, "", uid); err != nil {
			t.Fatalf("reconcile cluster-scoped report: %v", err)
		}

		_, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), uid, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected empty cluster report to be deleted after pruning stale namespaced policy result, got err=%v", err)
		}
	})

	t.Run("keeps partial reconcile when policy set only grows or updates", func(t *testing.T) {
		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            uid,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: hash,
					clusterLabel:                  "1",
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
		}

		ctrl, _ := newControllerWithReport(t, existingReport, true)

		addedVPol := clusterVPol.DeepCopy()
		addedVPol.Name = "cluster-node-vpol-2"
		_, reconcile, full, err := ctrl.needsReconcile("", uid, hash, nil, nil, engineapi.NewValidatingPolicy(clusterVPol), engineapi.NewValidatingPolicy(addedVPol))
		if err != nil {
			t.Fatalf("needsReconcile on added policy: %v", err)
		}
		if !reconcile || full {
			t.Fatalf("expected partial reconcile (reconcile=true, full=false) when policy is added, got reconcile=%v full=%v", reconcile, full)
		}

		updatedVPol := clusterVPol.DeepCopy()
		updatedVPol.ResourceVersion = "2"
		_, reconcile, full, err = ctrl.needsReconcile("", uid, hash, nil, nil, engineapi.NewValidatingPolicy(updatedVPol))
		if err != nil {
			t.Fatalf("needsReconcile on updated policy: %v", err)
		}
		if !reconcile || full {
			t.Fatalf("expected partial reconcile (reconcile=true, full=false) when policy RV changes, got reconcile=%v full=%v", reconcile, full)
		}

		_, reconcile, full, err = ctrl.needsReconcile("", uid, hash, nil, nil, engineapi.NewValidatingPolicy(clusterVPol))
		if err != nil {
			t.Fatalf("needsReconcile on unchanged policy: %v", err)
		}
		if reconcile || full {
			t.Fatalf("expected no reconcile when policy set is unchanged, got reconcile=%v full=%v", reconcile, full)
		}

		_, reconcile, full, err = ctrl.needsReconcile("", uid, hash, nil, nil)
		if err != nil {
			t.Fatalf("needsReconcile on removed policy: %v", err)
		}
		if !reconcile || full {
			t.Fatalf("expected partial reconcile (reconcile=true, full=false) when policy is removed, got reconcile=%v full=%v", reconcile, full)
		}
	})
}

func TestReconcile_RemovedPolicyPrunedWithoutRescanningUnchangedVAPWithMissingParam(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		name       = "cluster-node-r2"
		uid        = "cluster-node-uid-r2"
		forceDelay = time.Hour
	)

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": name},
	}}
	hash := reportutils.CalculateResourceHash(*node)

	nodeMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"nodes"},
				},
			},
		}},
	}

	unchangedBrokenVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "unchanged-broken-vap",
			ResourceVersion: "1",
			Labels: map[string]string{
				kyverno.LabelEnableVAPReporting: "true",
			},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			ParamKind: &admissionregistrationv1.ParamKind{
				APIVersion: "v1",
				Kind:       "ConfigMap",
			},
			MatchConstraints: nodeMatch,
			Validations: []admissionregistrationv1.Validation{{
				Expression: "true",
			}},
		},
	}
	denyAction := admissionregistrationv1.DenyAction
	unchangedBrokenVAPBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "unchanged-broken-vap-binding",
			ResourceVersion: "1",
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        unchangedBrokenVAP.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			ParamRef: &admissionregistrationv1.ParamRef{
				Name:                    "missing-param-cm",
				ParameterNotFoundAction: &denyAction,
			},
		},
	}
	addedVPol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "new-cluster-vpol",
			ResourceVersion: "1",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: nodeMatch,
			Validations: []admissionregistrationv1.Validation{{
				Expression: "false",
				Message:    "new cluster policy violation",
			}},
		},
	}

	vapLabel := reportutils.PolicyLabel(engineapi.NewValidatingAdmissionPolicy(unchangedBrokenVAP))
	vapBindingLabel := reportutils.ValidatingAdmissionPolicyBindingLabel(*unchangedBrokenVAPBinding)
	removedLabel := reportutils.LabelPrefixValidatingPolicy + "removed-vpol"
	addedLabel := reportutils.PolicyLabel(engineapi.NewValidatingPolicy(addedVPol))

	existingReport := &reportsv1.ClusterEphemeralReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:            uid,
			ResourceVersion: "10",
			Labels: map[string]string{
				reportutils.LabelResourceHash: hash,
				vapLabel:                      "1",
				vapBindingLabel:               "1",
				removedLabel:                  "1",
			},
			Annotations: map[string]string{
				annotationLastScanTime: time.Now().Format(time.RFC3339),
			},
		},
		Spec: reportsv1.EphemeralReportSpec{
			Results: []openreportsv1alpha1.ReportResult{
				{
					Source:      reportutils.SourceValidatingAdmissionPolicy,
					Policy:      unchangedBrokenVAP.Name,
					Properties:  map[string]string{"binding": unchangedBrokenVAPBinding.Name},
					Result:      openreports.StatusPass,
					Description: "existing vap pass",
				},
				{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      "removed-vpol",
					Result:      openreports.StatusFail,
					Description: "stale removed policy result",
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := kubescheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
	if err != nil {
		t.Fatal(err)
	}
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := vapIndexer.Add(unchangedBrokenVAP); err != nil {
		t.Fatal(err)
	}
	vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := vapBindingIndexer.Add(unchangedBrokenVAPBinding); err != nil {
		t.Fatal(err)
	}
	vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := vpolIndexer.Add(addedVPol); err != nil {
		t.Fatal(err)
	}
	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := clusterReportIndexer.Add(existingReport); err != nil {
		t.Fatal(err)
	}
	kyvernoClient := versionedfake.NewSimpleClientset(existingReport)
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r2-missing-vap-param"},
	)
	t.Cleanup(queue.ShutDown)

	ctrl := &controller{
		client:           fakeClient,
		kyvernoClient:    kyvernoClient,
		vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
		vapBindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
		vpolLister:       policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
		celpolexListener: celengine.NewPolicyExceptionLister(
			policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
		),
		cbgscanrLister: cache.NewGenericLister(
			clusterReportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
		),
		metadataCache: &fakeMetadataCache{
			resource: reportresource.Resource{Name: name, Hash: hash},
			gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
			gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
			exists:   true,
		},
		queue:         queue,
		forceDelay:    forceDelay,
		config:        config.NewDefaultConfiguration(false),
		eventGen:      noopEventGen{},
		policyReports: true,
	}

	reconcileErr := ctrl.reconcile(context.Background(), logr.Discard(), uid, "", uid)
	stored, getErr := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), uid, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get stored cluster report: %v", getErr)
	}
	t.Logf("reconcileErr=%v labels=%v results=%+v", reconcileErr, stored.Labels, stored.Spec.Results)

	if reconcileErr != nil {
		t.Errorf("expected partial reconcile to skip unchanged VAP with missing param, got error: %v", reconcileErr)
	}
	if _, stillHasRemovedLabel := stored.Labels[removedLabel]; stillHasRemovedLabel {
		t.Errorf("expected removed policy label %q to be pruned, got labels %v", removedLabel, stored.Labels)
	}
	if stored.Labels[addedLabel] != "1" {
		t.Errorf("expected newly added CEL policy label %q=1, got labels %v", addedLabel, stored.Labels)
	}

	var hasRemovedResult, hasUnchangedVAPResult, hasAddedResult bool
	for _, r := range stored.Spec.Results {
		switch r.Policy {
		case "removed-vpol":
			hasRemovedResult = true
		case unchangedBrokenVAP.Name:
			hasUnchangedVAPResult = true
		case addedVPol.Name:
			hasAddedResult = true
		}
	}
	if hasRemovedResult {
		t.Errorf("expected removed-vpol result to be pruned, got results %+v", stored.Spec.Results)
	}
	if !hasUnchangedVAPResult {
		t.Errorf("expected unchanged VAP result to be preserved without rescan, got results %+v", stored.Spec.Results)
	}
	if !hasAddedResult {
		t.Errorf("expected newly added CEL policy %q result to be recorded, got results %+v", addedVPol.Name, stored.Spec.Results)
	}
}

func TestPolicyLabelMatchesResultPolicyAcrossNamespacedKinds(t *testing.T) {
	ruleResp := *engineapi.RuleFail("check", engineapi.Validation, "violation", nil)

	t.Run("report-producing namespaced and cluster policy kinds map 1:1 between ns/name and policy label", func(t *testing.T) {
		cases := []struct {
			name        string
			pol         engineapi.GenericPolicy
			wantMetaKey string
			wantLabel   string
			wantSource  string
		}{
			{
				name: "NamespacedValidatingPolicy",
				pol: engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "nvpol-sample"},
				}),
				wantMetaKey: "tenant-a/nvpol-sample",
				wantLabel:   "vpol.kyverno.io/nvpol-sample",
				wantSource:  reportutils.SourceValidatingPolicy,
			},
			{
				name: "NamespacedImageValidatingPolicy",
				pol: engineapi.NewNamespacedImageValidatingPolicy(&policiesv1beta1.NamespacedImageValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "nivpol-sample"},
				}),
				wantMetaKey: "tenant-a/nivpol-sample",
				wantLabel:   "ivpol.kyverno.io/nivpol-sample",
				wantSource:  reportutils.SourceImageValidatingPolicy,
			},
			{
				name: "NamespacedMutatingPolicy",
				pol: engineapi.NewNamespacedMutatingPolicy(&policiesv1beta1.NamespacedMutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "nmpol-sample"},
				}),
				wantMetaKey: "tenant-a/nmpol-sample",
				wantLabel:   "mpol.kyverno.io/nmpol-sample",
				wantSource:  reportutils.SourceMutatingPolicy,
			},
			{
				name: "NamespacedGeneratingPolicy",
				pol: engineapi.NewNamespacedGeneratingPolicy(&policiesv1beta1.NamespacedGeneratingPolicy{
					ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "ngpol-sample"},
				}),
				wantMetaKey: "tenant-a/ngpol-sample",
				wantLabel:   "gpol.kyverno.io/ngpol-sample",
				wantSource:  reportutils.SourceGeneratingPolicy,
			},
			{
				name: "ValidatingPolicy",
				pol: engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "vpol-sample"},
				}),
				wantMetaKey: "vpol-sample",
				wantLabel:   "vpol.kyverno.io/vpol-sample",
				wantSource:  reportutils.SourceValidatingPolicy,
			},
			{
				name: "ValidatingAdmissionPolicy",
				pol: engineapi.NewValidatingAdmissionPolicy(&admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "vap-sample"},
				}),
				wantMetaKey: "vap-sample",
				wantLabel:   "validatingadmissionpolicy.apiserver.io/vap-sample",
				wantSource:  reportutils.SourceValidatingAdmissionPolicy,
			},
			{
				name: "MutatingAdmissionPolicy",
				pol: engineapi.NewMutatingAdmissionPolicy(&admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "map-sample"},
				}),
				wantMetaKey: "map-sample",
				wantLabel:   "mutatingadmissionpolicy.apiserver.io/map-sample",
				wantSource:  reportutils.SourceMutatingAdmissionPolicy,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if gotMeta := cache.MetaObjectToName(tc.pol).String(); gotMeta != tc.wantMetaKey {
					t.Fatalf("MetaObjectToName=%q, want %q", gotMeta, tc.wantMetaKey)
				}
				if gotLabel := reportutils.PolicyLabel(tc.pol); gotLabel != tc.wantLabel {
					t.Fatalf("PolicyLabel=%q, want %q", gotLabel, tc.wantLabel)
				}
				polRule := ruleResp
				if tc.pol.AsValidatingAdmissionPolicy() != nil || tc.pol.AsMutatingAdmissionPolicy() != nil {
					polRule = *engineapi.RuleFail(tc.pol.GetName(), engineapi.Validation, "violation", nil)
				}
				res := reportutils.ToPolicyReportResult(tc.pol, polRule, nil)
				if res.Policy != tc.wantMetaKey {
					t.Fatalf("ReportResult.Policy=%q, want %q", res.Policy, tc.wantMetaKey)
				}
				if res.Source != tc.wantSource {
					t.Fatalf("ReportResult.Source=%q, want %q", res.Source, tc.wantSource)
				}
				_, splitName, err := cache.SplitMetaNamespaceKey(res.Policy)
				if err != nil || splitName != tc.pol.GetName() {
					t.Fatalf("SplitMetaNamespaceKey(%q)=(%q, %v), want name %q", res.Policy, splitName, err, tc.pol.GetName())
				}
				mappedLabel, ok := policyLabelFromResult(res)
				if !ok || mappedLabel != tc.wantLabel {
					t.Fatalf("policyLabelFromResult(%+v)=(%q, %v), want (%q, true)", res, mappedLabel, ok, tc.wantLabel)
				}
			})
		}
	})

	t.Run("NamespacedDeletingPolicy shares ns/name key and classic SourceKyverno stays unmapped", func(t *testing.T) {
		ndpol := engineapi.NewNamespacedDeletingPolicy(&policiesv1beta1.NamespacedDeletingPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "ndpol-sample"},
		})
		if gotMeta := cache.MetaObjectToName(ndpol).String(); gotMeta != "tenant-a/ndpol-sample" {
			t.Fatalf("MetaObjectToName=%q, want tenant-a/ndpol-sample", gotMeta)
		}
		if gotLabel := reportutils.PolicyLabel(ndpol); gotLabel != "dpol.kyverno.io/ndpol-sample" {
			t.Fatalf("PolicyLabel=%q, want dpol.kyverno.io/ndpol-sample", gotLabel)
		}
		for _, classicPolicy := range []string{"classic-cluster-policy", "tenant-a/classic-namespaced-policy"} {
			classicRes := openreportsv1alpha1.ReportResult{
				Source: reportutils.SourceKyverno,
				Policy: classicPolicy,
				Result: openreports.StatusFail,
			}
			if gotLabel, ok := policyLabelFromResult(classicRes); ok || gotLabel != "" {
				t.Fatalf("classic Kyverno policy %q must not map to a prunable CEL label, got (%q, %v)", classicPolicy, gotLabel, ok)
			}
		}
	})
}

func TestReconcile_PartialPrunePreservesClassicKyvernoExceptionsAndBindings(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		namespace  = "tenant-a"
		resName    = "tenant-a-cm-preserve"
		uid        = "tenant-a-cm-uid-preserve"
		forceDelay = time.Hour
	)

	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": resName, "namespace": namespace},
	}}
	hash := reportutils.CalculateResourceHash(*cm)

	cmMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"configmaps"},
				},
			},
		}},
	}

	keptVPol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "kept-vpol", ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: cmMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	keptVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "kept-vap",
			ResourceVersion: "1",
			Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: cmMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	keptVAPBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kept-vap-binding", ResourceVersion: "1"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        keptVAP.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}

	keptVPolLabel := reportutils.PolicyLabel(engineapi.NewValidatingPolicy(keptVPol))
	keptVAPLabel := reportutils.PolicyLabel(engineapi.NewValidatingAdmissionPolicy(keptVAP))
	keptVAPBindingLabel := reportutils.ValidatingAdmissionPolicyBindingLabel(*keptVAPBinding)
	removedNVPolLabel := reportutils.LabelPrefixValidatingPolicy + "removed-nvpol"
	removedNIVPolLabel := reportutils.LabelPrefixImageValidatingPolicy + "removed-nivpol"
	removedNMPolLabel := reportutils.LabelPrefixMutatingPolicy + "removed-nmpol"
	classicCPolLabel := reportutils.LabelPrefixClusterPolicy + "classic-cpol"

	existingReport := &reportsv1.EphemeralReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:            uid,
			Namespace:       namespace,
			ResourceVersion: "10",
			Labels: map[string]string{
				reportutils.LabelResourceHash: hash,
				keptVPolLabel:                 "1",
				keptVAPLabel:                  "1",
				keptVAPBindingLabel:           "1",
				removedNVPolLabel:             "1",
				removedNIVPolLabel:            "1",
				removedNMPolLabel:             "1",
				classicCPolLabel:              "1",
			},
			Annotations: map[string]string{
				annotationLastScanTime: time.Now().Format(time.RFC3339),
			},
		},
		Spec: reportsv1.EphemeralReportSpec{
			Results: []openreportsv1alpha1.ReportResult{
				{
					Source:      reportutils.SourceKyverno,
					Policy:      "classic-cpol",
					Result:      openreports.StatusFail,
					Description: "classic cluster policy result",
				},
				{
					Source:      reportutils.SourceKyverno,
					Policy:      "tenant-a/classic-ns-pol",
					Result:      openreports.StatusWarn,
					Description: "classic namespaced policy result",
				},
				{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      keptVPol.Name,
					Properties:  map[string]string{"exceptions": "allow-cm-exc"},
					Result:      openreports.StatusSkip,
					Description: "kept vpol with exception",
				},
				{
					Source:      reportutils.SourceValidatingAdmissionPolicy,
					Policy:      keptVAP.Name,
					Properties:  map[string]string{"binding": keptVAPBinding.Name},
					Result:      openreports.StatusPass,
					Description: "kept vap with binding",
				},
				{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      "tenant-a/removed-nvpol",
					Result:      openreports.StatusFail,
					Description: "stale removed nvpol",
				},
				{
					Source:      reportutils.SourceImageValidatingPolicy,
					Policy:      "tenant-a/removed-nivpol",
					Result:      openreports.StatusFail,
					Description: "stale removed nivpol",
				},
				{
					Source:      reportutils.SourceMutatingPolicy,
					Policy:      "tenant-a/removed-nmpol",
					Result:      openreports.StatusFail,
					Description: "stale removed nmpol",
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := kubescheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, cm)
	if err != nil {
		t.Fatal(err)
	}
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "configmaps"}}))

	vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := vpolIndexer.Add(keptVPol); err != nil {
		t.Fatal(err)
	}
	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := vapIndexer.Add(keptVAP); err != nil {
		t.Fatal(err)
	}
	vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := vapBindingIndexer.Add(keptVAPBinding); err != nil {
		t.Fatal(err)
	}
	namespaceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := namespaceIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	reportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := reportIndexer.Add(existingReport); err != nil {
		t.Fatal(err)
	}
	kyvernoClient := versionedfake.NewSimpleClientset(existingReport)
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r2-preserve-classic"},
	)
	t.Cleanup(queue.ShutDown)

	ctrl := &controller{
		client:           fakeClient,
		kyvernoClient:    kyvernoClient,
		vpolLister:       policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
		nvpolLister:      &countingNamespacedValidatingPolicyLister{indexer: newTestPolicyIndexer()},
		nmpolLister:      &countingNamespacedMutatingPolicyLister{indexer: newTestPolicyIndexer()},
		nivpolLister:     &countingNamespacedImageValidatingPolicyLister{indexer: newTestPolicyIndexer()},
		vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
		vapBindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
		nsLister:         corev1listers.NewNamespaceLister(namespaceIndexer),
		celpolexListener: celengine.NewPolicyExceptionLister(
			policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
		),
		bgscanrLister: cache.NewGenericLister(
			reportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
		),
		metadataCache: &fakeMetadataCache{
			resource: reportresource.Resource{Name: resName, Namespace: namespace, Hash: hash},
			gvk:      schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			gvr:      schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			exists:   true,
		},
		queue:         queue,
		forceDelay:    forceDelay,
		config:        config.NewDefaultConfiguration(false),
		eventGen:      noopEventGen{},
		policyReports: true,
	}

	key := namespace + "/" + uid
	if err := ctrl.reconcile(context.Background(), logr.Discard(), key, namespace, uid); err != nil {
		t.Fatalf("partial reconcile failed: %v", err)
	}

	updated, err := kyvernoClient.ReportsV1().EphemeralReports(namespace).Get(context.Background(), uid, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get updated namespaced report: %v", err)
	}

	var gotPolicies []string
	for _, r := range updated.Spec.Results {
		gotPolicies = append(gotPolicies, r.Source+":"+r.Policy)
	}
	slices.Sort(gotPolicies)
	wantPolicies := []string{
		reportutils.SourceValidatingPolicy + ":" + keptVPol.Name,
		reportutils.SourceValidatingAdmissionPolicy + ":" + keptVAP.Name,
		reportutils.SourceKyverno + ":classic-cpol",
		reportutils.SourceKyverno + ":tenant-a/classic-ns-pol",
	}
	slices.Sort(wantPolicies)
	if !slices.Equal(gotPolicies, wantPolicies) {
		t.Fatalf("expected preserved results %v and pruned removed nvpol/nivpol/nmpol, got %v", wantPolicies, gotPolicies)
	}
}

func TestReconcile_NamespaceCollisionPrunesStaleNamespacedResult(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		nodeName   = "cluster-node-r3"
		nodeUID    = "cluster-node-uid-r3"
		nsName     = "tenant-a"
		cmName     = "tenant-a-cm-r3"
		cmUID      = "tenant-a-cm-uid-r3"
		forceDelay = time.Hour
	)

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": nodeName},
	}}
	nodeHash := reportutils.CalculateResourceHash(*node)

	nodeMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"nodes"},
				},
			},
		}},
	}

	clusterFoo := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: nodeMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo"}},
		},
	}
	tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: "1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: nodeMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo"}},
		},
	}
	keptVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "kept-vap",
			ResourceVersion: "1",
			Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: nodeMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	keptVAPBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kept-vap-binding", ResourceVersion: "1"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        keptVAP.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}

	fooLabel := reportutils.PolicyLabel(engineapi.NewValidatingPolicy(clusterFoo))
	vapLabel := reportutils.PolicyLabel(engineapi.NewValidatingAdmissionPolicy(keptVAP))
	vapBindingLabel := reportutils.ValidatingAdmissionPolicyBindingLabel(*keptVAPBinding)

	clusterCases := []struct {
		name      string
		useMeta   bool
		fooLabelV string
	}{
		{
			name:      "matching resource version with full report in lister",
			useMeta:   false,
			fooLabelV: "1",
		},
		{
			name:      "matching resource version with PartialObjectMetadata in lister",
			useMeta:   true,
			fooLabelV: "1",
		},
		{
			name:      "partial reconcile triggered by another label difference still prunes tenant-a/foo",
			useMeta:   false,
			fooLabelV: "1",
		},
	}

	for _, tc := range clusterCases {
		t.Run(tc.name, func(t *testing.T) {
			reportLabels := map[string]string{
				reportutils.LabelResourceHash: nodeHash,
				fooLabel:                      tc.fooLabelV,
				vapLabel:                      "1",
				vapBindingLabel:               "1",
			}
			if tc.name == "partial reconcile triggered by another label difference still prunes tenant-a/foo" {
				reportLabels[reportutils.LabelPrefixValidatingPolicy+"removed-other"] = "1"
			}
			existingReport := &reportsv1.ClusterEphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            nodeUID,
					ResourceVersion: "10",
					Labels:          reportLabels,
					Annotations: map[string]string{
						annotationLastScanTime: time.Now().Format(time.RFC3339),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      "foo",
							Result:      openreports.StatusFail,
							Description: "cluster foo",
						},
						{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      "tenant-a/foo",
							Result:      openreports.StatusFail,
							Description: "stale tenant-a foo",
						},
						{
							Source:      reportutils.SourceValidatingAdmissionPolicy,
							Policy:      keptVAP.Name,
							Properties:  map[string]string{"binding": keptVAPBinding.Name},
							Result:      openreports.StatusPass,
							Description: "kept admission policy result",
						},
					},
				},
			}

			scheme := runtime.NewScheme()
			if err := kubescheme.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
			if err != nil {
				t.Fatal(err)
			}
			fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

			vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vpolIndexer.Add(clusterFoo); err != nil {
				t.Fatal(err)
			}
			nvpolIndexer := newTestPolicyIndexer()
			if err := nvpolIndexer.Add(tenantFoo); err != nil {
				t.Fatal(err)
			}
			vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vapIndexer.Add(keptVAP); err != nil {
				t.Fatal(err)
			}
			vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vapBindingIndexer.Add(keptVAPBinding); err != nil {
				t.Fatal(err)
			}
			celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if tc.useMeta {
				if err := clusterReportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := clusterReportIndexer.Add(existingReport.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}

			kyvernoClient := versionedfake.NewSimpleClientset(existingReport.DeepCopy())
			queue := workqueue.NewTypedRateLimitingQueueWithConfig(
				workqueue.DefaultTypedControllerRateLimiter[string](),
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r3-ns-collision"},
			)
			t.Cleanup(queue.ShutDown)

			recScanner := &recordingScanner{}
			ctrl := &controller{
				client:           fakeClient,
				kyvernoClient:    kyvernoClient,
				vpolLister:       policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
				nvpolLister:      &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer},
				vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
				vapBindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
				celpolexListener: celengine.NewPolicyExceptionLister(
					policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
				),
				cbgscanrLister: cache.NewGenericLister(
					clusterReportIndexer,
					schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
				),
				metadataCache: &fakeMetadataCache{
					resource: reportresource.Resource{Name: nodeName, Hash: nodeHash},
					gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
					gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
					exists:   true,
				},
				queue:         queue,
				forceDelay:    forceDelay,
				config:        config.NewDefaultConfiguration(false),
				eventGen:      noopEventGen{},
				policyReports: true,
				scanner:       recScanner,
			}

			_, wantReconcile, full, err := ctrl.needsReconcile(
				"",
				nodeUID,
				nodeHash,
				[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*keptVAPBinding},
				nil,
				engineapi.NewValidatingPolicy(clusterFoo),
				engineapi.NewValidatingAdmissionPolicy(keptVAP),
			)
			if err != nil {
				t.Fatalf("needsReconcile: %v", err)
			}
			if !wantReconcile || full {
				t.Fatalf("expected partial reconcile (reconcile=true, full=false) to prune tenant-a/foo, got reconcile=%v full=%v", wantReconcile, full)
			}

			if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
				t.Fatalf("expected unchanged foo and kept-vap not to be rescanned, got scanned=%v", gotScanned)
			}

			updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get updated cluster report: %v", err)
			}
			var gotPolicies []string
			for _, r := range updated.Spec.Results {
				gotPolicies = append(gotPolicies, r.Source+":"+r.Policy)
			}
			slices.Sort(gotPolicies)
			wantPolicies := []string{
				reportutils.SourceValidatingAdmissionPolicy + ":" + keptVAP.Name,
				reportutils.SourceValidatingPolicy + ":foo",
			}
			slices.Sort(wantPolicies)
			if !slices.Equal(gotPolicies, wantPolicies) {
				t.Fatalf("expected cluster foo and kept-vap retained and tenant-a/foo pruned, want %v got %v", wantPolicies, gotPolicies)
			}

			// Refresh lister metadata with persisted report and confirm steady-state quiescence.
			clusterReportIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := clusterReportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *updated.ObjectMeta.DeepCopy()}); err != nil {
				t.Fatal(err)
			}
			ctrl.cbgscanrLister = cache.NewGenericLister(
				clusterReportIndexer,
				schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
			)
			_, wantReconcile, full, err = ctrl.needsReconcile(
				"",
				nodeUID,
				nodeHash,
				[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*keptVAPBinding},
				nil,
				engineapi.NewValidatingPolicy(clusterFoo),
				engineapi.NewValidatingAdmissionPolicy(keptVAP),
			)
			if err != nil {
				t.Fatalf("steady-state needsReconcile: %v", err)
			}
			if wantReconcile || full {
				t.Fatalf("expected steady-state needsReconcile=(false,false) after pruning, got reconcile=%v full=%v", wantReconcile, full)
			}
		})
	}

	t.Run("namespaced report with PartialObjectMetadata lister prunes deleted tenant-a/foo while retaining cluster foo at matching RV", func(t *testing.T) {
		cm := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": cmName, "namespace": nsName},
		}}
		cmHash := reportutils.CalculateResourceHash(*cm)
		cmMatch := &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"configmaps"},
					},
				},
			}},
		}
		clusterCMFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster cm foo"}},
			},
		}
		tenantCMFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant cm foo"}},
			},
		}

		scheme := runtime.NewScheme()
		if err := kubescheme.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, cm)
		if err != nil {
			t.Fatal(err)
		}
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "configmaps"}}))

		vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := vpolIndexer.Add(clusterCMFoo); err != nil {
			t.Fatal(err)
		}
		nvpolIndexer := newTestPolicyIndexer()
		if err := nvpolIndexer.Add(tenantCMFoo); err != nil {
			t.Fatal(err)
		}
		namespaceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := namespaceIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}); err != nil {
			t.Fatal(err)
		}
		celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		reportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		initialReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "1",
			},
		}
		kyvernoClient := versionedfake.NewSimpleClientset(initialReport)
		queue := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r3-ns-report-collision"},
		)
		t.Cleanup(queue.ShutDown)

		ctrl := &controller{
			client:        fakeClient,
			kyvernoClient: kyvernoClient,
			vpolLister:    policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
			nvpolLister:   &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer},
			nsLister:      corev1listers.NewNamespaceLister(namespaceIndexer),
			celpolexListener: celengine.NewPolicyExceptionLister(
				policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
			),
			bgscanrLister: cache.NewGenericLister(
				reportIndexer,
				schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
			),
			metadataCache: &fakeMetadataCache{
				resource: reportresource.Resource{Name: cmName, Namespace: nsName, Hash: cmHash},
				gvk:      schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
				gvr:      schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				exists:   true,
			},
			queue:         queue,
			forceDelay:    forceDelay,
			config:        config.NewDefaultConfiguration(false),
			eventGen:      noopEventGen{},
			policyReports: true,
		}

		// Turn 1: full scan produces both "foo" and "tenant-a/foo" at RV=1.
		key := nsName + "/" + cmUID
		if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
			t.Fatalf("initial reconcile: %v", err)
		}
		turn1, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get turn1 report: %v", err)
		}
		if len(turn1.Spec.Results) != 2 {
			t.Fatalf("expected 2 results on turn1 (foo + tenant-a/foo), got %+v", turn1.Spec.Results)
		}

		// Mirror production metadata-only informer in bgscanrLister, then delete tenant-a/foo.
		if err := reportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *turn1.ObjectMeta.DeepCopy()}); err != nil {
			t.Fatal(err)
		}
		if err := nvpolIndexer.Delete(tenantCMFoo); err != nil {
			t.Fatal(err)
		}
		recScanner := &recordingScanner{}
		ctrl.scanner = recScanner

		if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
			t.Fatalf("turn2 reconcile after deleting tenant-a/foo: %v", err)
		}
		if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("expected unchanged cluster foo not to be rescanned on turn2, got %v", gotScanned)
		}
		turn2, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get turn2 report: %v", err)
		}
		if len(turn2.Spec.Results) != 1 || turn2.Spec.Results[0].Policy != "foo" {
			t.Fatalf("expected only cluster foo after deleting tenant-a/foo, got %+v", turn2.Spec.Results)
		}
	})
}

func TestReconcile_SameNameDifferentKindAndBindingCollisionPruning(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		nodeName   = "cluster-node-kind-r3"
		nodeUID    = "cluster-node-uid-kind-r3"
		forceDelay = time.Hour
	)

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": nodeName},
	}}
	nodeHash := reportutils.CalculateResourceHash(*node)

	nodeMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"nodes"},
				},
			},
		}},
	}

	remainingIVPol := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", ResourceVersion: "1"},
		Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: nodeMatch},
	}
	keptVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "kept-vap",
			ResourceVersion: "1",
			Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: nodeMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	collidingVAPBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-bind", ResourceVersion: "1"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        keptVAP.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	keptMAP := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "kept-map",
			ResourceVersion: "1",
			Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
		},
	}
	collidingMAPBinding := &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-map-bind", ResourceVersion: "1"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
			PolicyName: keptMAP.Name,
		},
	}

	cases := []struct {
		name         string
		reportLabels map[string]string
		results      []openreportsv1alpha1.ReportResult
		wantPolicies []string
	}{
		{
			name: "removed ValidatingPolicy named shared is pruned while remaining ImageValidatingPolicy named shared is retained without rescan",
			reportLabels: map[string]string{
				reportutils.LabelResourceHash:                                               nodeHash,
				reportutils.LabelPrefixValidatingPolicy + "shared":                          "1",
				reportutils.PolicyLabel(engineapi.NewImageValidatingPolicy(remainingIVPol)): "1",
				reportutils.PolicyLabel(engineapi.NewValidatingAdmissionPolicy(keptVAP)):    "1",
				reportutils.ValidatingAdmissionPolicyBindingLabel(*collidingVAPBinding):     "1",
				reportutils.PolicyLabel(engineapi.NewMutatingAdmissionPolicy(keptMAP)):      "1",
				reportutils.MutatingAdmissionPolicyBindingLabel(collidingMAPBinding):        "1",
			},
			results: []openreportsv1alpha1.ReportResult{
				{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      "shared",
					Result:      openreports.StatusFail,
					Description: "removed vpol shared",
				},
				{
					Source:      reportutils.SourceImageValidatingPolicy,
					Policy:      "shared",
					Result:      openreports.StatusPass,
					Description: "remaining ivpol shared",
				},
			},
			wantPolicies: []string{
				reportutils.SourceImageValidatingPolicy + ":shared",
			},
		},
		{
			name: "removed policies colliding with remaining VAP and MAP binding names are pruned without rescanning unchanged policies",
			reportLabels: map[string]string{
				reportutils.LabelResourceHash:                                               nodeHash,
				reportutils.LabelPrefixValidatingPolicy + "shared-bind":                     "1",
				reportutils.LabelPrefixMutatingPolicy + "shared-map-bind":                   "1",
				reportutils.PolicyLabel(engineapi.NewImageValidatingPolicy(remainingIVPol)): "1",
				reportutils.PolicyLabel(engineapi.NewValidatingAdmissionPolicy(keptVAP)):    "1",
				reportutils.ValidatingAdmissionPolicyBindingLabel(*collidingVAPBinding):     "1",
				reportutils.PolicyLabel(engineapi.NewMutatingAdmissionPolicy(keptMAP)):      "1",
				reportutils.MutatingAdmissionPolicyBindingLabel(collidingMAPBinding):        "1",
			},
			results: []openreportsv1alpha1.ReportResult{
				{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      "shared-bind",
					Result:      openreports.StatusFail,
					Description: "removed vpol colliding with VAP binding name",
				},
				{
					Source:      reportutils.SourceMutatingPolicy,
					Policy:      "shared-map-bind",
					Result:      openreports.StatusFail,
					Description: "removed mpol colliding with MAP binding name",
				},
				{
					Source:      reportutils.SourceValidatingAdmissionPolicy,
					Policy:      keptVAP.Name,
					Properties:  map[string]string{"binding": collidingVAPBinding.Name},
					Result:      openreports.StatusPass,
					Description: "kept vap result",
				},
				{
					Source:      reportutils.SourceMutatingAdmissionPolicy,
					Policy:      keptMAP.Name,
					Properties:  map[string]string{"mapBinding": collidingMAPBinding.Name},
					Result:      openreports.StatusPass,
					Description: "kept map result",
				},
			},
			wantPolicies: []string{
				reportutils.SourceMutatingAdmissionPolicy + ":" + keptMAP.Name,
				reportutils.SourceValidatingAdmissionPolicy + ":" + keptVAP.Name,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existingReport := &reportsv1.ClusterEphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            nodeUID,
					ResourceVersion: "10",
					Labels:          tc.reportLabels,
					Annotations: map[string]string{
						annotationLastScanTime: time.Now().Format(time.RFC3339),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: tc.results,
				},
			}

			scheme := runtime.NewScheme()
			if err := kubescheme.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
			if err != nil {
				t.Fatal(err)
			}
			fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

			ivpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := ivpolIndexer.Add(remainingIVPol); err != nil {
				t.Fatal(err)
			}
			vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vapIndexer.Add(keptVAP); err != nil {
				t.Fatal(err)
			}
			vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vapBindingIndexer.Add(collidingVAPBinding); err != nil {
				t.Fatal(err)
			}
			mapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := mapIndexer.Add(keptMAP); err != nil {
				t.Fatal(err)
			}
			mapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := mapBindingIndexer.Add(collidingMAPBinding); err != nil {
				t.Fatal(err)
			}
			celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := clusterReportIndexer.Add(existingReport.DeepCopy()); err != nil {
				t.Fatal(err)
			}

			kyvernoClient := versionedfake.NewSimpleClientset(existingReport.DeepCopy())
			queue := workqueue.NewTypedRateLimitingQueueWithConfig(
				workqueue.DefaultTypedControllerRateLimiter[string](),
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r3-kind-collision"},
			)
			t.Cleanup(queue.ShutDown)

			recScanner := &recordingScanner{}
			ctrl := &controller{
				client:           fakeClient,
				kyvernoClient:    kyvernoClient,
				ivpolLister:      policiesv1beta1listers.NewImageValidatingPolicyLister(ivpolIndexer),
				vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
				vapBindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
				mapLister:        admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyLister(mapIndexer),
				mapBindingLister: admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyBindingLister(mapBindingIndexer),
				celpolexListener: celengine.NewPolicyExceptionLister(
					policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
				),
				cbgscanrLister: cache.NewGenericLister(
					clusterReportIndexer,
					schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
				),
				metadataCache: &fakeMetadataCache{
					resource: reportresource.Resource{Name: nodeName, Hash: nodeHash},
					gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
					gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
					exists:   true,
				},
				queue:         queue,
				forceDelay:    forceDelay,
				config:        config.NewDefaultConfiguration(false),
				eventGen:      noopEventGen{},
				policyReports: true,
				scanner:       recScanner,
			}

			if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
				t.Fatalf("expected unchanged remaining policies not to be rescanned, got %v", gotScanned)
			}

			updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get updated cluster report: %v", err)
			}
			var gotPolicies []string
			for _, r := range updated.Spec.Results {
				gotPolicies = append(gotPolicies, r.Source+":"+r.Policy)
			}
			slices.Sort(gotPolicies)
			wantPolicies := slices.Clone(tc.wantPolicies)
			slices.Sort(wantPolicies)
			if !slices.Equal(gotPolicies, wantPolicies) {
				t.Fatalf("expected results %v after pruning colliding kind/binding names, got %v", wantPolicies, gotPolicies)
			}
		})
	}
}

// TestReconcile_LegacyClusterReportPrunesOrphanedNamespacedResult covers a report written before
// policy-version annotations existed that holds a namespaced policy's result with neither its label
// nor an annotation entry left on the report. Unannotated legacy pruning now also drops that
// result, while T6_annotated_cluster_report_prunes_untracked_cross_namespace_orphan isolates the
// cross-namespace guard on annotated reports.
func TestReconcile_LegacyClusterReportPrunesOrphanedNamespacedResult(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		nodeName   = "cluster-node-legacy"
		nodeUID    = "cluster-node-uid-legacy"
		forceDelay = time.Hour
	)

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": nodeName},
	}}
	nodeHash := reportutils.CalculateResourceHash(*node)

	nodeMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"nodes"},
				},
			},
		}},
	}
	keptVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "kept-vap",
			ResourceVersion: "1",
			Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: nodeMatch,
			Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	keptVAPBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kept-vap-binding", ResourceVersion: "1"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        keptVAP.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	vapLabel := reportutils.PolicyLabel(engineapi.NewValidatingAdmissionPolicy(keptVAP))
	vapBindingLabel := reportutils.ValidatingAdmissionPolicyBindingLabel(*keptVAPBinding)

	for name, useMeta := range map[string]bool{"full report in lister": false, "PartialObjectMetadata in lister": true} {
		t.Run(name, func(t *testing.T) {
			// No policy-versions annotation and no vpol.kyverno.io/foo label: only the result remains.
			existingReport := &reportsv1.ClusterEphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            nodeUID,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash: nodeHash,
						vapLabel:                      "1",
						vapBindingLabel:               "1",
					},
					Annotations: map[string]string{
						annotationLastScanTime: time.Now().Format(time.RFC3339),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      "tenant-a/foo",
							Result:      openreports.StatusFail,
							Description: "orphaned tenant-a foo",
						},
						{
							Source:      reportutils.SourceValidatingAdmissionPolicy,
							Policy:      keptVAP.Name,
							Properties:  map[string]string{"binding": keptVAPBinding.Name},
							Result:      openreports.StatusPass,
							Description: "kept admission policy result",
						},
					},
				},
			}

			scheme := runtime.NewScheme()
			if err := kubescheme.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
			if err != nil {
				t.Fatal(err)
			}
			fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

			vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			nvpolIndexer := newTestPolicyIndexer()
			vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vapIndexer.Add(keptVAP); err != nil {
				t.Fatal(err)
			}
			vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := vapBindingIndexer.Add(keptVAPBinding); err != nil {
				t.Fatal(err)
			}
			celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if useMeta {
				if err := clusterReportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := clusterReportIndexer.Add(existingReport.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}

			kyvernoClient := versionedfake.NewSimpleClientset(existingReport.DeepCopy())
			queue := workqueue.NewTypedRateLimitingQueueWithConfig(
				workqueue.DefaultTypedControllerRateLimiter[string](),
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-legacy-orphan"},
			)
			t.Cleanup(queue.ShutDown)

			recScanner := &recordingScanner{}
			ctrl := &controller{
				client:           fakeClient,
				kyvernoClient:    kyvernoClient,
				vpolLister:       policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
				nvpolLister:      &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer},
				vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
				vapBindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
				celpolexListener: celengine.NewPolicyExceptionLister(
					policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
				),
				cbgscanrLister: cache.NewGenericLister(
					clusterReportIndexer,
					schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
				),
				metadataCache: &fakeMetadataCache{
					resource: reportresource.Resource{Name: nodeName, Hash: nodeHash},
					gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
					gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
					exists:   true,
				},
				queue:         queue,
				forceDelay:    forceDelay,
				config:        config.NewDefaultConfiguration(false),
				eventGen:      noopEventGen{},
				policyReports: true,
				scanner:       recScanner,
			}

			_, wantReconcile, full, err := ctrl.needsReconcile(
				"",
				nodeUID,
				nodeHash,
				[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*keptVAPBinding},
				nil,
				engineapi.NewValidatingAdmissionPolicy(keptVAP),
			)
			if err != nil {
				t.Fatalf("needsReconcile: %v", err)
			}
			if !wantReconcile || full {
				t.Fatalf("expected partial reconcile (reconcile=true, full=false), got reconcile=%v full=%v", wantReconcile, full)
			}

			if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
				t.Fatalf("expected the unchanged admission policy not to be rescanned, got scanned=%v", gotScanned)
			}

			updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get updated cluster report: %v", err)
			}
			var gotPolicies []string
			for _, r := range updated.Spec.Results {
				gotPolicies = append(gotPolicies, r.Source+":"+r.Policy)
			}
			wantPolicies := []string{reportutils.SourceValidatingAdmissionPolicy + ":" + keptVAP.Name}
			if !slices.Equal(gotPolicies, wantPolicies) {
				t.Fatalf("expected the orphaned tenant-a/foo result pruned and kept-vap retained, want %v got %v", wantPolicies, gotPolicies)
			}
		})
	}
}

func TestReconcile_LegacyLabellessReportCleanupAndQuiescence(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		nodeName   = "cluster-node-r4"
		nodeUID    = "cluster-node-uid-r4"
		nsName     = "tenant-a"
		cmName     = "tenant-a-cm-r4"
		cmUID      = "tenant-a-cm-uid-r4"
		forceDelay = time.Hour
	)

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": nodeName},
	}}
	nodeHash := reportutils.CalculateResourceHash(*node)

	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": cmName, "namespace": nsName},
	}}
	cmHash := reportutils.CalculateResourceHash(*cm)

	nodeMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"nodes"},
				},
			},
		}},
	}

	newClusterHarness := func(t *testing.T, existingReport *reportsv1.ClusterEphemeralReport, vpols ...*policiesv1beta1.ValidatingPolicy) (*controller, *versionedfake.Clientset, *recordingScanner) {
		t.Helper()
		scheme := runtime.NewScheme()
		if err := kubescheme.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, node)
		if err != nil {
			t.Fatal(err)
		}
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "nodes"}}))

		vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, vp := range vpols {
			if err := vpolIndexer.Add(vp); err != nil {
				t.Fatal(err)
			}
		}
		nvpolIndexer := newTestPolicyIndexer()
		celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		clusterReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := clusterReportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
			t.Fatal(err)
		}

		kyvernoClient := versionedfake.NewSimpleClientset(existingReport.DeepCopy())
		queue := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r4-cluster"},
		)
		t.Cleanup(queue.ShutDown)

		recScanner := &recordingScanner{}
		ctrl := &controller{
			client:        fakeClient,
			kyvernoClient: kyvernoClient,
			vpolLister:    policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
			nvpolLister:   &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer},
			celpolexListener: celengine.NewPolicyExceptionLister(
				policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
			),
			cbgscanrLister: cache.NewGenericLister(
				clusterReportIndexer,
				schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
			),
			metadataCache: &fakeMetadataCache{
				resource: reportresource.Resource{Name: nodeName, Hash: nodeHash},
				gvk:      schema.GroupVersionKind{Version: "v1", Kind: "Node"},
				gvr:      schema.GroupVersionResource{Version: "v1", Resource: "nodes"},
				exists:   true,
			},
			queue:         queue,
			forceDelay:    forceDelay,
			config:        config.NewDefaultConfiguration(false),
			eventGen:      noopEventGen{},
			policyReports: true,
			scanner:       recScanner,
		}
		return ctrl, kyvernoClient, recScanner
	}

	newNamespacedHarness := func(t *testing.T, existingReport *reportsv1.EphemeralReport, nvpols ...*policiesv1beta1.NamespacedValidatingPolicy) (*controller, *versionedfake.Clientset, *recordingScanner) {
		t.Helper()
		scheme := runtime.NewScheme()
		if err := kubescheme.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		fakeClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, cm)
		if err != nil {
			t.Fatal(err)
		}
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "configmaps"}}))

		vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		nvpolIndexer := newTestPolicyIndexer()
		for _, nvp := range nvpols {
			if err := nvpolIndexer.Add(nvp); err != nil {
				t.Fatal(err)
			}
		}
		namespaceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := namespaceIndexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}); err != nil {
			t.Fatal(err)
		}
		celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		reportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		if err := reportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
			t.Fatal(err)
		}

		kyvernoClient := versionedfake.NewSimpleClientset(existingReport.DeepCopy())
		queue := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-r4-ns"},
		)
		t.Cleanup(queue.ShutDown)

		recScanner := &recordingScanner{}
		ctrl := &controller{
			client:        fakeClient,
			kyvernoClient: kyvernoClient,
			vpolLister:    policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
			nvpolLister:   &countingNamespacedValidatingPolicyLister{indexer: nvpolIndexer},
			nsLister:      corev1listers.NewNamespaceLister(namespaceIndexer),
			celpolexListener: celengine.NewPolicyExceptionLister(
				policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*",
			),
			bgscanrLister: cache.NewGenericLister(
				reportIndexer,
				schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
			),
			metadataCache: &fakeMetadataCache{
				resource: reportresource.Resource{Name: cmName, Namespace: nsName, Hash: cmHash},
				gvk:      schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
				gvr:      schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				exists:   true,
			},
			queue:         queue,
			forceDelay:    forceDelay,
			config:        config.NewDefaultConfiguration(false),
			eventGen:      noopEventGen{},
			policyReports: true,
			scanner:       recScanner,
		}
		return ctrl, kyvernoClient, recScanner
	}

	t.Run("T1_metadata_only_labelless_cluster_report_prunes_orphan_and_deletes_report", func(t *testing.T) {
		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            nodeUID,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: nodeHash,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      "tenant-a/foo",
					Result:      openreports.StatusFail,
					Description: "orphaned cross-namespace result without policy label or annotation",
				}},
			},
		}

		ctrl, kyvernoClient, recScanner := newClusterHarness(t, existingReport)

		_, wantReconcile, full, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil)
		if err != nil {
			t.Fatalf("needsReconcile: %v", err)
		}
		if !wantReconcile || full {
			t.Fatalf("T1: expected partial reconcile (reconcile=true, full=false) on unannotated metadata-only report, got reconcile=%v full=%v", wantReconcile, full)
		}

		if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("T1: expected 0 policy scans, got %v", gotScanned)
		}

		_, err = kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("T1: expected empty report to be deleted after pruning orphan, got err=%v", err)
		}
	})

	t.Run("T2_metadata_only_labelless_report_with_classic_kyverno_result_stamps_empty_versions_and_quiesces", func(t *testing.T) {
		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            nodeUID,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: nodeHash,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      "tenant-a/foo",
						Result:      openreports.StatusFail,
						Description: "orphaned cross-namespace result",
					},
					{
						Source:      reportutils.SourceKyverno,
						Policy:      "classic-cpol",
						Result:      openreports.StatusFail,
						Description: "preserved classic Kyverno result",
					},
				},
			},
		}

		ctrl, kyvernoClient, recScanner := newClusterHarness(t, existingReport)

		_, wantReconcile, full, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil)
		if err != nil {
			t.Fatalf("turn1 needsReconcile: %v", err)
		}
		if !wantReconcile || full {
			t.Fatalf("T2: expected turn1 partial reconcile (reconcile=true, full=false), got reconcile=%v full=%v", wantReconcile, full)
		}

		if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
			t.Fatalf("turn1 reconcile: %v", err)
		}
		if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("T2: expected 0 policy scans on turn1, got %v", gotScanned)
		}

		updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get turn1 report: %v", err)
		}
		if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Source != reportutils.SourceKyverno || updated.Spec.Results[0].Policy != "classic-cpol" {
			t.Fatalf("T2: expected only classic-cpol preserved after pruning CEL orphan, got %+v", updated.Spec.Results)
		}

		// Refresh metadata-only lister with persisted report and prove turn 2 quiesces (no reconcile loop).
		refreshedIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := refreshedIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *updated.ObjectMeta.DeepCopy()}); err != nil {
			t.Fatal(err)
		}
		ctrl.cbgscanrLister = cache.NewGenericLister(
			refreshedIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
		)

		_, wantReconcile2, full2, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil)
		if err != nil {
			t.Fatalf("turn2 needsReconcile: %v", err)
		}
		if wantReconcile2 || full2 {
			t.Fatalf("T2: reconcile loop detected — expected turn2 steady-state quiescence (reconcile=false, full=false), got reconcile=%v full=%v", wantReconcile2, full2)
		}
		if gotAnn := updated.Annotations[annotationPolicyVersions]; gotAnn != "{}" {
			t.Fatalf("T2: expected %s=%q on surviving report with 0 CEL policies, got %q", annotationPolicyVersions, "{}", gotAnn)
		}
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
			t.Fatalf("turn2 reconcile: %v", err)
		}
		if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("T2: expected 0 scans on turn2, got %v", gotScanned)
		}
	})

	t.Run("T3_same_scope_unlabeled_orphan_pruned_while_live_policy_retained_without_rescan", func(t *testing.T) {
		keptVPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "kept-vpol", ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: nodeMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "kept cluster vpol"}},
			},
		}
		keptLabel := reportutils.PolicyLabel(engineapi.NewValidatingPolicy(keptVPol))

		t3Cases := []struct {
			name string
			run  func(t *testing.T)
		}{
			{
				name: "cluster_report_with_live_policy_and_unlabeled_deleted_foo",
				run: func(t *testing.T) {
					existingReport := &reportsv1.ClusterEphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            nodeUID,
							ResourceVersion: "10",
							Labels: map[string]string{
								reportutils.LabelResourceHash: nodeHash,
								keptLabel:                     "1",
							},
							Annotations: map[string]string{
								annotationLastScanTime: time.Now().Format(time.RFC3339),
							},
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: []openreportsv1alpha1.ReportResult{
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      "foo",
									Result:      openreports.StatusFail,
									Description: "same-scope orphaned foo without label or annotation",
								},
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      keptVPol.Name,
									Result:      openreports.StatusFail,
									Description: "live expected policy result",
								},
							},
						},
					}

					ctrl, kyvernoClient, recScanner := newClusterHarness(t, existingReport, keptVPol)

					_, wantReconcile, full, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil, engineapi.NewValidatingPolicy(keptVPol))
					if err != nil {
						t.Fatalf("needsReconcile: %v", err)
					}
					if !wantReconcile || full {
						t.Fatalf("T3: expected partial reconcile (reconcile=true, full=false), got reconcile=%v full=%v", wantReconcile, full)
					}

					if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
					if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
						t.Fatalf("T3: expected live policy %q not to be rescanned, got scanned=%v", keptVPol.Name, gotScanned)
					}

					updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get updated report: %v", err)
					}
					if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Policy != keptVPol.Name {
						t.Fatalf("T3: expected orphaned same-scope foo pruned and %q retained, got %+v", keptVPol.Name, updated.Spec.Results)
					}
				},
			},
			{
				name: "namespaced_labelless_report_prunes_same_namespace_orphan_foo",
				run: func(t *testing.T) {
					existingReport := &reportsv1.EphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            cmUID,
							Namespace:       nsName,
							ResourceVersion: "10",
							Labels: map[string]string{
								reportutils.LabelResourceHash: cmHash,
							},
							Annotations: map[string]string{
								annotationLastScanTime: time.Now().Format(time.RFC3339),
							},
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: []openreportsv1alpha1.ReportResult{
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      nsName + "/foo",
									Result:      openreports.StatusFail,
									Description: "same-namespace orphaned tenant-a/foo with zero policy labels",
								},
								{
									Source:      reportutils.SourceKyverno,
									Policy:      nsName + "/classic-pol",
									Result:      openreports.StatusPass,
									Description: "classic namespaced policy result",
								},
							},
						},
					}

					ctrl, kyvernoClient, recScanner := newNamespacedHarness(t, existingReport)
					key := nsName + "/" + cmUID
					if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
					if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
						t.Fatalf("T3: expected 0 scans, got %v", gotScanned)
					}
					updated, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get updated namespaced report: %v", err)
					}
					if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Policy != nsName+"/classic-pol" {
						t.Fatalf("T3: expected same-namespace orphan %q pruned and classic result kept, got %+v", nsName+"/foo", updated.Spec.Results)
					}
				},
			},
		}

		for _, tc := range t3Cases {
			t.Run(tc.name, tc.run)
		}
	})

	t.Run("T4_legacy_labelless_report_preserves_generating_policy_result", func(t *testing.T) {
		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: cmHash,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{{
					Source:      reportutils.SourceGeneratingPolicy,
					Policy:      nsName + "/keep-ngpol",
					Result:      openreports.StatusPass,
					Description: "generating policy result not managed by background listers",
				}},
			},
		}

		ctrl, kyvernoClient, recScanner := newNamespacedHarness(t, existingReport)
		key := nsName + "/" + cmUID
		if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("T4: expected 0 scans, got %v", gotScanned)
		}

		updated, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("T4: expected report with SourceGeneratingPolicy result to survive, got err=%v", err)
		}
		if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Source != reportutils.SourceGeneratingPolicy || updated.Spec.Results[0].Policy != nsName+"/keep-ngpol" {
			t.Fatalf("T4: expected SourceGeneratingPolicy result preserved, got %+v", updated.Spec.Results)
		}

		// Cross-namespace SourceGeneratingPolicy remains stale via the namespace guard.
		if !isStaleResult("", openreportsv1alpha1.ReportResult{
			Source: reportutils.SourceGeneratingPolicy,
			Policy: nsName + "/foreign-ngpol",
		}, nil, nil, nil, false) {
			t.Fatalf("T4: expected cross-namespace SourceGeneratingPolicy in cluster report to be marked stale")
		}
	})

	t.Run("T6_annotated_cluster_report_prunes_untracked_cross_namespace_orphan", func(t *testing.T) {
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: nodeMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "live cluster foo"}},
			},
		}
		clusterFooGeneric := engineapi.NewValidatingPolicy(clusterFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGeneric)
		expectedIDs, _ := buildExpectedPolicyState(nil, nil, clusterFooGeneric)

		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            nodeUID,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: nodeHash,
					fooLabel:                      "1",
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      clusterFoo.Name,
						Result:      openreports.StatusFail,
						Description: "live cluster foo result",
					},
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      nsName + "/foo",
						Result:      openreports.StatusFail,
						Description: "orphaned cross-namespace result absent from policy-versions annotation",
					},
				},
			},
		}
		setPolicyVersionsAnnotation(existingReport, expectedIDs)

		ctrl, kyvernoClient, recScanner := newClusterHarness(t, existingReport, clusterFoo)

		// Put the full ReportInterface in the lister so needsReconcile inspects Results via isStaleResult
		// when expectedLabels/actualLabels and expectedIdentities/actualIdentities already match.
		fullReportIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := fullReportIndexer.Add(existingReport.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		ctrl.cbgscanrLister = cache.NewGenericLister(
			fullReportIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
		)

		_, wantReconcile, full, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil, clusterFooGeneric)
		if err != nil {
			t.Fatalf("needsReconcile: %v", err)
		}
		if !wantReconcile || full {
			t.Fatalf("T6: expected partial reconcile (reconcile=true, full=false) on annotated cluster report with untracked cross-namespace orphan, got reconcile=%v full=%v", wantReconcile, full)
		}

		if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("T6: expected live cluster policy %q not to be rescanned, got scanned=%v", clusterFoo.Name, gotScanned)
		}

		updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get updated cluster report: %v", err)
		}
		if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Policy != clusterFoo.Name {
			t.Fatalf("T6: expected untracked cross-namespace orphan %q pruned and %q retained, got %+v", nsName+"/foo", clusterFoo.Name, updated.Spec.Results)
		}
	})

	t.Run("T7_corrupt_policy_versions_annotation_prunes_orphan_rewrites_valid_json_and_quiesces", func(t *testing.T) {
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: nodeMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "live cluster foo"}},
			},
		}
		clusterFooGeneric := engineapi.NewValidatingPolicy(clusterFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGeneric)
		barLabel := reportutils.LabelPrefixValidatingPolicy + "bar"
		expectedIDs, _ := buildExpectedPolicyState(nil, nil, clusterFooGeneric)

		listerVariants := []struct {
			name    string
			useMeta bool
		}{
			{name: "PartialObjectMetadata_in_lister", useMeta: true},
			{name: "full_ReportInterface_in_lister", useMeta: false},
		}

		for _, lv := range listerVariants {
			t.Run(lv.name, func(t *testing.T) {
				existingReport := &reportsv1.ClusterEphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            nodeUID,
						ResourceVersion: "10",
						Labels: map[string]string{
							reportutils.LabelResourceHash: nodeHash,
							fooLabel:                      "1",
							barLabel:                      "1",
						},
						Annotations: map[string]string{
							annotationLastScanTime:   time.Now().Format(time.RFC3339),
							annotationPolicyVersions: "{corrupt",
						},
					},
					Spec: reportsv1.EphemeralReportSpec{
						Results: []openreportsv1alpha1.ReportResult{
							{
								Source:      reportutils.SourceValidatingPolicy,
								Policy:      clusterFoo.Name,
								Result:      openreports.StatusFail,
								Description: "live cluster foo result",
							},
							{
								Source:      reportutils.SourceValidatingPolicy,
								Policy:      "bar",
								Result:      openreports.StatusFail,
								Description: "deleted bar result with label still present",
							},
						},
					},
				}

				ctrl, kyvernoClient, recScanner := newClusterHarness(t, existingReport, clusterFoo)
				if !lv.useMeta {
					fullIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
					if err := fullIndexer.Add(existingReport.DeepCopy()); err != nil {
						t.Fatal(err)
					}
					ctrl.cbgscanrLister = cache.NewGenericLister(
						fullIndexer,
						schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
					)
				}

				_, wantReconcile, full, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil, clusterFooGeneric)
				if err != nil {
					t.Fatalf("turn1 needsReconcile: %v", err)
				}
				if !wantReconcile || full {
					t.Fatalf("T7: expected turn1 partial reconcile (reconcile=true, full=false), got reconcile=%v full=%v", wantReconcile, full)
				}

				if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				if gotScanned := recScanner.snapshot(); len(gotScanned) != 0 {
					t.Fatalf("T7: expected unchanged %q not to be rescanned on corrupt annotation fallback, got scanned=%v", clusterFoo.Name, gotScanned)
				}

				updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 cluster report: %v", err)
				}
				if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Policy != clusterFoo.Name {
					t.Fatalf("T7: expected deleted bar pruned and %q retained, got %+v", clusterFoo.Name, updated.Spec.Results)
				}
				if _, hasBar := updated.Labels[barLabel]; hasBar {
					t.Fatalf("T7: expected removed policy label %q deleted, got labels=%v", barLabel, updated.Labels)
				}

				rawAnn, hasAnn := updated.Annotations[annotationPolicyVersions]
				if !hasAnn {
					t.Fatalf("T7: expected %s annotation rewritten on saved report, got annotations=%v", annotationPolicyVersions, updated.Annotations)
				}
				parsedAnn := map[string]string{}
				if err := json.Unmarshal([]byte(rawAnn), &parsedAnn); err != nil {
					t.Fatalf("T7: expected valid JSON in rewritten %s, got %q (err=%v)", annotationPolicyVersions, rawAnn, err)
				}
				if !maps.Equal(parsedAnn, expectedIDs) {
					t.Fatalf("T7: expected rewritten %s=%v, got %v", annotationPolicyVersions, expectedIDs, parsedAnn)
				}

				refreshedIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				if lv.useMeta {
					if err := refreshedIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *updated.ObjectMeta.DeepCopy()}); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := refreshedIndexer.Add(updated.DeepCopy()); err != nil {
						t.Fatal(err)
					}
				}
				ctrl.cbgscanrLister = cache.NewGenericLister(
					refreshedIndexer,
					schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
				)

				_, wantReconcile2, full2, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil, clusterFooGeneric)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if wantReconcile2 || full2 {
					t.Fatalf("T7: expected turn2 steady-state quiescence (reconcile=false, full=false), got reconcile=%v full=%v", wantReconcile2, full2)
				}
			})
		}
	})

	t.Run("T8_metadata_only_labelless_unannotated_report_retains_live_policy_and_prunes_gone", func(t *testing.T) {
		liveVPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "live", ResourceVersion: "1"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: nodeMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "live cluster policy violation"}},
			},
		}
		liveGeneric := engineapi.NewValidatingPolicy(liveVPol)
		expectedIDs, _ := buildExpectedPolicyState(nil, nil, liveGeneric)

		existingReport := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            nodeUID,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: nodeHash,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      liveVPol.Name,
						Result:      openreports.StatusFail,
						Description: "preexisting live result",
					},
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      "gone",
						Result:      openreports.StatusFail,
						Description: "orphaned gone result",
					},
				},
			},
		}

		ctrl, kyvernoClient, _ := newClusterHarness(t, existingReport, liveVPol)
		// Use the real background scanner so missing RV exercises actual rescan alongside retained keepResult.
		ctrl.scanner = nil

		_, wantReconcile, full, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil, liveGeneric)
		if err != nil {
			t.Fatalf("turn1 needsReconcile: %v", err)
		}
		if !wantReconcile || full {
			t.Fatalf("T8: expected turn1 partial reconcile (reconcile=true, full=false), got reconcile=%v full=%v", wantReconcile, full)
		}

		if err := ctrl.reconcile(context.Background(), logr.Discard(), nodeUID, "", nodeUID); err != nil {
			t.Fatalf("turn1 reconcile: %v", err)
		}

		updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get turn1 cluster report: %v", err)
		}

		// Do not assert an exact count for live: keepResult plus rescan on missing RV can append a fresh result alongside the retained one, which the aggregator deduplicates by Source/Policy/uid.
		var liveCount, goneCount int
		var retainedPreexistingLive bool
		for _, r := range updated.Spec.Results {
			switch r.Policy {
			case liveVPol.Name:
				liveCount++
				if r.Description == "preexisting live result" {
					retainedPreexistingLive = true
				}
			case "gone":
				goneCount++
			}
		}
		if goneCount != 0 {
			t.Fatalf("T8: expected orphaned gone result pruned, got %+v", updated.Spec.Results)
		}
		if liveCount < 1 || !retainedPreexistingLive {
			t.Fatalf("T8: expected preexisting result of active policy %q not to be pruned (liveCount=%d, retainedPreexisting=%v), got %+v", liveVPol.Name, liveCount, retainedPreexistingLive, updated.Spec.Results)
		}

		parsedAnn := map[string]string{}
		if err := json.Unmarshal([]byte(updated.Annotations[annotationPolicyVersions]), &parsedAnn); err != nil {
			t.Fatalf("T8: expected valid JSON in %s, got %q (err=%v)", annotationPolicyVersions, updated.Annotations[annotationPolicyVersions], err)
		}
		if !maps.Equal(parsedAnn, expectedIDs) {
			t.Fatalf("T8: expected %s=%v, got %v", annotationPolicyVersions, expectedIDs, parsedAnn)
		}

		refreshedIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := refreshedIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *updated.ObjectMeta.DeepCopy()}); err != nil {
			t.Fatal(err)
		}
		ctrl.cbgscanrLister = cache.NewGenericLister(
			refreshedIndexer,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "clusterephemeralreports"}.GroupResource(),
		)

		_, wantReconcile2, full2, err := ctrl.needsReconcile("", nodeUID, nodeHash, nil, nil, liveGeneric)
		if err != nil {
			t.Fatalf("turn2 needsReconcile: %v", err)
		}
		if wantReconcile2 || full2 {
			t.Fatalf("T8: expected turn2 steady-state quiescence (reconcile=false, full=false), got reconcile=%v full=%v", wantReconcile2, full2)
		}
	})
}
