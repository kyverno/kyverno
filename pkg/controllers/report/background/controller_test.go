package background

import (
	"context"
	"errors"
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
