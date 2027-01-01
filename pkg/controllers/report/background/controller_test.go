package background

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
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
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	apimachineryutilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

var (
	errUnexpectedNamespacedList = errors.New("cluster-scoped reconcile attempted namespaced policy List")
	errInjectedScan             = errors.New("injected second identity scan error")
	errInjectedConflict         = errors.New("optimistic concurrency conflict")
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
	return nil, errUnexpectedNamespacedList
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
	return nil, errUnexpectedNamespacedList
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
	return nil, errUnexpectedNamespacedList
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
					annotationLastScanTime:   time.Now().Format(time.RFC3339),
					annotationPolicyVersions: "{}",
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
		name       = "cluster-node-missing-vap"
		uid        = "cluster-node-uid-missing-vap"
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
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-missing-vap-param"},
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
	policyLabelFromResult := func(result openreportsv1alpha1.ReportResult) (string, bool) {
		id, ok := policyIdentityFromResult(result)
		return id.label, ok
	}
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
					Description: "kept active validating policy result",
				},
				{
					Source:      reportutils.SourceValidatingAdmissionPolicy,
					Policy:      keptVAP.Name,
					Properties:  map[string]string{"binding": keptVAPBinding.Name},
					Result:      openreports.StatusPass,
					Description: "kept active admission policy result",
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
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-preserve-classic"},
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
		t.Fatalf("expected non-stale classic and active policy results preserved %v and removed nvpol/nivpol/nmpol pruned, got %v", wantPolicies, gotPolicies)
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
		nodeName   = "cluster-node-ns-collision"
		nodeUID    = "cluster-node-uid-ns-collision"
		nsName     = "tenant-a"
		cmName     = "tenant-a-cm-ns-collision"
		cmUID      = "tenant-a-cm-uid-ns-collision"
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
		name    string
		useMeta bool
	}{
		{
			name:    "matching resource version with full report in lister",
			useMeta: false,
		},
		{
			name:    "matching resource version with PartialObjectMetadata in lister",
			useMeta: true,
		},
		{
			name:    "partial reconcile triggered by another label difference still prunes tenant-a/foo",
			useMeta: false,
		},
	}

	for _, tc := range clusterCases {
		t.Run(tc.name, func(t *testing.T) {
			reportLabels := map[string]string{
				reportutils.LabelResourceHash: nodeHash,
				fooLabel:                      "1",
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
							Description: "preexisting cluster foo",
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
							Description: "kept active admission policy result",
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
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-ns-collision"},
			)
			t.Cleanup(queue.ShutDown)

			cfg := config.NewDefaultConfiguration(false)
			scanCounter := newCountingRealScanner(fakeClient, cfg)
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
				config:        cfg,
				eventGen:      noopEventGen{},
				policyReports: true,
				scanner:       scanCounter,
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
			wantScanned := []string{fooLabel}
			if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
				t.Fatalf("expected foo rescanned once (%v) because shared label is untrusted and kept-vap not rescanned, got scanned=%v", wantScanned, gotScanned)
			}

			updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get updated cluster report: %v", err)
			}
			var gotPolicies []string
			var fooDescs []string
			for _, r := range updated.Spec.Results {
				gotPolicies = append(gotPolicies, r.Source+":"+r.Policy)
				if r.Policy == "foo" {
					fooDescs = append(fooDescs, r.Description)
				}
			}
			slices.Sort(gotPolicies)
			wantPolicies := []string{
				reportutils.SourceValidatingAdmissionPolicy + ":" + keptVAP.Name,
				reportutils.SourceValidatingPolicy + ":foo",
			}
			slices.Sort(wantPolicies)
			if !slices.Equal(gotPolicies, wantPolicies) {
				t.Fatalf("expected single fresh cluster foo and active kept-vap with tenant-a/foo pruned, want %v got %v", wantPolicies, gotPolicies)
			}
			if !slices.Equal(fooDescs, []string{"cluster foo"}) {
				t.Fatalf("expected preexisting cluster foo replaced by fresh scan result, got %v", fooDescs)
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
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-ns-report-collision"},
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
		nodeName   = "cluster-node-kind-collision"
		nodeUID    = "cluster-node-uid-kind-collision"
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
				workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-kind-collision"},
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
				t.Fatalf("expected non-stale active results %v preserved after pruning removed policies, got %v", wantPolicies, gotPolicies)
			}
		})
	}
}

// TestReconcile_LegacyClusterReportPrunesOrphanedNamespacedResult covers an unannotated cluster
// report holding a namespaced policy's result with neither its label nor an annotation entry left
// on the report while retaining non-stale active results.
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
				t.Fatalf("expected the orphaned tenant-a/foo result pruned and non-stale kept-vap preserved, want %v got %v", wantPolicies, gotPolicies)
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
		nodeName   = "cluster-node-labelless"
		nodeUID    = "cluster-node-uid-labelless"
		nsName     = "tenant-a"
		cmName     = "tenant-a-cm-labelless"
		cmUID      = "tenant-a-cm-uid-labelless"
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
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-labelless-cluster"},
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
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-labelless-ns"},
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
			t.Fatalf("T2: reconcile loop detected - expected turn2 steady-state quiescence (reconcile=false, full=false), got reconcile=%v full=%v", wantReconcile2, full2)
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
		}, nil, nil) {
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
		setPolicyVersionsAnnotation(existingReport, map[string]string{})

		ctrl, kyvernoClient, harnessScanner := newClusterHarness(t, existingReport, clusterFoo)
		if harnessScanner == nil {
			t.Fatal("expected non-nil default harness scanner")
		}
		scanCounter := newCountingRealScanner(ctrl.client, ctrl.config)
		ctrl.scanner = scanCounter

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
		wantScanned := []string{fooLabel}
		if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
			t.Fatalf("T6: expected live cluster policy %q rescanned once (%v) when foreign orphan shares its label under {}, got scanned=%v", clusterFoo.Name, wantScanned, gotScanned)
		}

		updated, err := kyvernoClient.ReportsV1().ClusterEphemeralReports().Get(context.Background(), nodeUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get updated cluster report: %v", err)
		}
		if len(updated.Spec.Results) != 1 || updated.Spec.Results[0].Policy != clusterFoo.Name || updated.Spec.Results[0].Description != "live cluster foo" {
			t.Fatalf("T6: expected untracked cross-namespace orphan %q pruned and %q replaced by fresh scan, got %+v", nsName+"/foo", clusterFoo.Name, updated.Spec.Results)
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
		expectedIDs := map[string]string{}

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
		expectedIDs := map[string]string{}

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
		// Use the real background scanner so a missing policy version triggers an actual rescan alongside the retained result.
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

		// Non-colliding live is not in rescanIdentities, so Loop 1 retains the existing result and Loop 2 appends a fresh scan (deduplicated by the aggregator).
		var liveCount, goneCount int
		var retainedPreexistingLive, hasFreshScannedLive bool
		for _, r := range updated.Spec.Results {
			switch r.Policy {
			case liveVPol.Name:
				liveCount++
				if r.Description == "preexisting live result" {
					retainedPreexistingLive = true
				}
				if r.Result == openreports.StatusFail && r.Description == "live cluster policy violation" {
					hasFreshScannedLive = true
				}
			case "gone":
				goneCount++
			}
		}
		if goneCount != 0 {
			t.Fatalf("T8: expected orphaned gone result pruned, got %+v", updated.Spec.Results)
		}
		if liveCount != 2 || !retainedPreexistingLive {
			t.Fatalf("T8: expected exactly 2 results for active policy %q (retained preexisting + fresh rescan; liveCount=%d, retainedPreexisting=%v), got %+v", liveVPol.Name, liveCount, retainedPreexistingLive, updated.Spec.Results)
		}
		if !hasFreshScannedLive {
			t.Fatalf("T8: expected fresh failing scan result for %q with Description %q, got %+v", liveVPol.Name, "live cluster policy violation", updated.Spec.Results)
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

type countingRealScanner struct {
	mu      sync.Mutex
	scanned []string
	inner   reportcontrollerutils.Scanner
}

func newCountingRealScanner(client dclient.Interface, cfg config.Configuration) *countingRealScanner {
	return &countingRealScanner{
		inner: reportcontrollerutils.NewScanner(
			logr.Discard(),
			cfg,
			client,
			nil,
			nil,
			nil,
			nil,
			celengine.ExceptionScope("*"),
		),
	}
}

func (r *countingRealScanner) ScanResource(
	ctx context.Context,
	target unstructured.Unstructured,
	gvr schema.GroupVersionResource,
	subResource string,
	ns *corev1.Namespace,
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	exceptions []*policiesv1beta1.PolicyException,
	policies ...engineapi.GenericPolicy,
) map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult {
	r.mu.Lock()
	for i := range policies {
		r.scanned = append(r.scanned, reportutils.PolicyLabelPrefix(policies[i])+cache.MetaObjectToName(policies[i]).String())
	}
	r.mu.Unlock()
	return r.inner.ScanResource(ctx, target, gvr, subResource, ns, vapBindings, mapBindings, exceptions, policies...)
}

func (r *countingRealScanner) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := slices.Clone(r.scanned)
	slices.Sort(cp)
	return cp
}

func (r *countingRealScanner) reset() {
	r.mu.Lock()
	r.scanned = nil
	r.mu.Unlock()
}

type selectiveErrorScanner struct {
	mu         sync.Mutex
	failPolicy string
	failErr    error
	inner      *countingRealScanner
}

func (s *selectiveErrorScanner) clearFailure() {
	s.mu.Lock()
	s.failErr = nil
	s.mu.Unlock()
}

func (s *selectiveErrorScanner) ScanResource(
	ctx context.Context,
	target unstructured.Unstructured,
	gvr schema.GroupVersionResource,
	subResource string,
	ns *corev1.Namespace,
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	exceptions []*policiesv1beta1.PolicyException,
	policies ...engineapi.GenericPolicy,
) map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult {
	s.mu.Lock()
	failPol := s.failPolicy
	failErr := s.failErr
	s.mu.Unlock()
	for i := range policies {
		if failErr != nil && policyIdentityKey(policies[i]) == failPol {
			return map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult{
				&policies[i]: {Error: failErr},
			}
		}
	}
	return s.inner.ScanResource(ctx, target, gvr, subResource, ns, vapBindings, mapBindings, exceptions, policies...)
}

func TestReconcile_PolicyVersionsAnnotationTracksCollidingLabels(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		nsName     = "tenant-a"
		otherNS    = "tenant-b"
		cmName     = "tenant-a-cm-collision"
		cmUID      = "tenant-a-cm-uid-collision"
		forceDelay = time.Hour
	)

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

	type listerVariant struct {
		name    string
		useMeta bool
	}
	bothListers := []listerVariant{
		{name: "full_ReportInterface_in_lister", useMeta: false},
		{name: "PartialObjectMetadata_in_lister", useMeta: true},
	}

	newCollisionNamespacedHarness := func(
		t *testing.T,
		existingReport *reportsv1.EphemeralReport,
		useMeta bool,
		vpols []*policiesv1beta1.ValidatingPolicy,
		nvpols []*policiesv1beta1.NamespacedValidatingPolicy,
	) (*controller, *versionedfake.Clientset, *countingRealScanner) {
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
		for _, vp := range vpols {
			if err := vpolIndexer.Add(vp); err != nil {
				t.Fatal(err)
			}
		}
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
		if existingReport != nil {
			if useMeta {
				if err := reportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := reportIndexer.Add(existingReport.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}
		}

		var kyvernoClient *versionedfake.Clientset
		if existingReport != nil {
			kyvernoClient = versionedfake.NewSimpleClientset(existingReport.DeepCopy())
		} else {
			kyvernoClient = versionedfake.NewSimpleClientset()
		}
		queue := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-collision-ns"},
		)
		t.Cleanup(queue.ShutDown)

		cfg := config.NewDefaultConfiguration(false)
		scanCounter := newCountingRealScanner(fakeClient, cfg)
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
			config:        cfg,
			eventGen:      noopEventGen{},
			policyReports: true,
			scanner:       scanCounter,
		}
		return ctrl, kyvernoClient, scanCounter
	}

	refreshNamespacedLister := func(t *testing.T, ctrl *controller, stored *reportsv1.EphemeralReport, useMeta bool) {
		t.Helper()
		idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		if useMeta {
			if err := idx.Add(&metav1.PartialObjectMetadata{ObjectMeta: *stored.ObjectMeta.DeepCopy()}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := idx.Add(stored.DeepCopy()); err != nil {
				t.Fatal(err)
			}
		}
		ctrl.bgscanrLister = cache.NewGenericLister(
			idx,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
		)
	}

	decodePolicyVersions := func(t *testing.T, obj metav1.Object) map[string]string {
		t.Helper()
		raw, ok := obj.GetAnnotations()[annotationPolicyVersions]
		if !ok {
			t.Fatalf("missing %s annotation on %v", annotationPolicyVersions, obj.GetAnnotations())
		}
		out := map[string]string{}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("invalid JSON in %s=%q: %v", annotationPolicyVersions, raw, err)
		}
		return out
	}

	t.Run("legacy_unannotated_collision_appears_equal_rvs", func(t *testing.T) {
		// Equal resource versions on cluster foo and tenant-a/foo verify that legacy reports rescan both colliding policies instead of trusting the shared label.
		const equalCollidingRV = "100"

		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: equalCollidingRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh cluster foo"}},
			},
		}
		tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: equalCollidingRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh tenant-a foo"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		tenantFooGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				existingReport := &reportsv1.EphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            cmUID,
						Namespace:       nsName,
						ResourceVersion: "10",
						Labels: map[string]string{
							reportutils.LabelResourceHash: cmHash,
							fooLabel:                      equalCollidingRV,
						},
						Annotations: map[string]string{
							annotationLastScanTime: time.Now().Format(time.RFC3339),
						},
					},
					Spec: reportsv1.EphemeralReportSpec{
						Results: []openreportsv1alpha1.ReportResult{{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      "foo",
							Result:      openreports.StatusFail,
							Description: "stale cluster foo before collision",
						}},
					},
				}

				ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
					t, existingReport, lv.useMeta,
					[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
					[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
				)

				_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen, tenantFooGen)
				if err != nil {
					t.Fatalf("needsReconcile: %v", err)
				}
				if !wantReconcile || full {
					t.Fatalf("(%s): expected partial reconcile (true,false) when legacy label becomes ambiguous, got (%v,%v)", lv.name, wantReconcile, full)
				}

				key := nsName + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
					t.Fatalf("reconcile: %v", err)
				}

				wantScanned := []string{
					reportutils.LabelPrefixValidatingPolicy + "foo",
					reportutils.LabelPrefixValidatingPolicy + nsName + "/foo",
				}
				slices.Sort(wantScanned)
				if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
					t.Fatalf("(%s): expected both colliding identities scanned %v, got %v", lv.name, wantScanned, gotScanned)
				}

				stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get stored report: %v", err)
				}
				var clusterDescs, tenantDescs []string
				for _, r := range stored.Spec.Results {
					switch r.Policy {
					case "foo":
						clusterDescs = append(clusterDescs, r.Description)
					case nsName + "/foo":
						tenantDescs = append(tenantDescs, r.Description)
					}
				}
				if !slices.Equal(tenantDescs, []string{"fresh tenant-a foo"}) {
					t.Fatalf("(%s): expected 1 fresh tenant-a/foo result, got %v (all=%+v)", lv.name, tenantDescs, stored.Spec.Results)
				}
				if !slices.Equal(clusterDescs, []string{"fresh cluster foo"}) {
					t.Fatalf("(%s): expected cluster foo old result replaced (not duplicated), got %v (all=%+v)", lv.name, clusterDescs, stored.Spec.Results)
				}

				wantAnn := map[string]string{
					reportutils.LabelPrefixValidatingPolicy + "foo":           equalCollidingRV,
					reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": equalCollidingRV,
				}
				if gotAnn := decodePolicyVersions(t, stored); !maps.Equal(gotAnn, wantAnn) {
					t.Fatalf("(%s): expected annotation %v, got %v", lv.name, wantAnn, gotAnn)
				}
			})
		}
	})

	t.Run("legacy_unannotated_collision_disappears_different_rvs", func(t *testing.T) {
		// Cluster foo RV ("100") differs from deleted namespaced foo RV ("200") left on the shared label.
		const (
			clusterFooRV           = "100"
			deletedNamespacedFooRV = "200"
		)

		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: clusterFooRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo rv100"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: cmHash,
					fooLabel:                      deletedNamespacedFooRV,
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
						Description: "preexisting cluster foo",
					},
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      nsName + "/foo",
						Result:      openreports.StatusFail,
						Description: "deleted tenant-a foo",
					},
				},
			},
		}

		ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(
			t, existingReport, true,
			[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
			nil,
		)

		key := nsName + "/" + cmUID
		if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}

		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		// Deleted tenant-a/foo marks the shared label untrusted, so surviving cluster foo is in rescanIdentities and its old result is replaced rather than duplicated.
		var clusterCount, tenantCount int
		var hasFreshCluster bool
		for _, r := range stored.Spec.Results {
			switch r.Policy {
			case "foo":
				clusterCount++
				if r.Description == "cluster foo rv100" {
					hasFreshCluster = true
				}
			case nsName + "/foo":
				tenantCount++
			}
		}
		if tenantCount != 0 {
			t.Fatalf("expected deleted tenant-a/foo pruned, got %+v", stored.Spec.Results)
		}
		if clusterCount != 1 || !hasFreshCluster {
			t.Fatalf("expected 1 fresh result replacing preexisting cluster foo, got %+v", stored.Spec.Results)
		}
		if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
			t.Fatalf("expected bounded annotation %q once collision disappears, got %q", "{}", rawAnn)
		}
	})

	t.Run("annotated_empty_collision_appears_equal_rvs", func(t *testing.T) {
		// Equal resource versions on cluster foo and tenant-a/foo verify that an empty annotation triggers a rescan when a label collision appears.
		const equalCollidingRV = "100"

		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: equalCollidingRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh cluster foo"}},
			},
		}
		tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: equalCollidingRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh tenant-a foo"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		tenantFooGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				existingReport := &reportsv1.EphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            cmUID,
						Namespace:       nsName,
						ResourceVersion: "10",
						Labels: map[string]string{
							reportutils.LabelResourceHash: cmHash,
							fooLabel:                      equalCollidingRV,
						},
						Annotations: map[string]string{
							annotationLastScanTime:   time.Now().Format(time.RFC3339),
							annotationPolicyVersions: "{}",
						},
					},
					Spec: reportsv1.EphemeralReportSpec{
						Results: []openreportsv1alpha1.ReportResult{{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      "foo",
							Result:      openreports.StatusFail,
							Description: "stale cluster foo before collision",
						}},
					},
				}

				ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
					t, existingReport, lv.useMeta,
					[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
					[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
				)

				_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen, tenantFooGen)
				if err != nil {
					t.Fatalf("needsReconcile: %v", err)
				}
				if !wantReconcile || full {
					t.Fatalf("(%s): expected partial reconcile (true,false) when collision appears on annotated {} report, got (%v,%v)", lv.name, wantReconcile, full)
				}

				key := nsName + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, nsName, cmUID); err != nil {
					t.Fatalf("reconcile: %v", err)
				}

				wantScanned := []string{
					reportutils.LabelPrefixValidatingPolicy + "foo",
					reportutils.LabelPrefixValidatingPolicy + nsName + "/foo",
				}
				slices.Sort(wantScanned)
				if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
					t.Fatalf("(%s): expected both colliding identities scanned %v, got %v", lv.name, wantScanned, gotScanned)
				}

				stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get stored report: %v", err)
				}
				var clusterDescs, tenantDescs []string
				for _, r := range stored.Spec.Results {
					switch r.Policy {
					case "foo":
						clusterDescs = append(clusterDescs, r.Description)
					case nsName + "/foo":
						tenantDescs = append(tenantDescs, r.Description)
					}
				}
				if !slices.Equal(tenantDescs, []string{"fresh tenant-a foo"}) {
					t.Fatalf("(%s): expected 1 fresh tenant-a/foo result, got %v (all=%+v)", lv.name, tenantDescs, stored.Spec.Results)
				}
				if !slices.Equal(clusterDescs, []string{"fresh cluster foo"}) {
					t.Fatalf("(%s): expected cluster foo old result replaced (not duplicated), got %v (all=%+v)", lv.name, clusterDescs, stored.Spec.Results)
				}

				wantAnn := map[string]string{
					reportutils.LabelPrefixValidatingPolicy + "foo":           equalCollidingRV,
					reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": equalCollidingRV,
				}
				if gotAnn := decodePolicyVersions(t, stored); !maps.Equal(gotAnn, wantAnn) {
					t.Fatalf("(%s): expected annotation %v, got %v", lv.name, wantAnn, gotAnn)
				}
			})
		}
	})

	t.Run("annotated_one_side_removed_no_rescan", func(t *testing.T) {
		// Cluster foo has RV "100" while tenant-a/foo has RV "200" (written last to shared label foo="200").
		const (
			clusterFooRV = "100"
			tenantFooRV  = "200"
		)

		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: clusterFooRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo rv100"}},
			},
		}
		tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: tenantFooRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo rv200"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		tenantFooGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)
		initialAnnBytes, err := json.Marshal(map[string]string{
			reportutils.LabelPrefixValidatingPolicy + "foo":           clusterFooRV,
			reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": tenantFooRV,
		})
		if err != nil {
			t.Fatal(err)
		}

		makeInitialCollidingReport := func() *reportsv1.EphemeralReport {
			return &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash: cmHash,
						fooLabel:                      tenantFooRV,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: string(initialAnnBytes),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      "foo",
							Result:      openreports.StatusFail,
							Description: "kept cluster foo",
						},
						{
							Source:      reportutils.SourceValidatingPolicy,
							Policy:      nsName + "/foo",
							Result:      openreports.StatusFail,
							Description: "kept tenant-a foo",
						},
					},
				},
			}
		}

		t.Run("i_tenant_foo_deleted_cluster_foo_kept_without_rescan", func(t *testing.T) {
			for _, lv := range bothListers {
				t.Run(lv.name, func(t *testing.T) {
					ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
						t, makeInitialCollidingReport(), lv.useMeta,
						[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
						nil,
					)
					_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen)
					if err != nil {
						t.Fatalf("needsReconcile: %v", err)
					}
					if !wantReconcile || full {
						t.Fatalf("(%s): expected partial reconcile (true,false), got (%v,%v)", lv.name, wantReconcile, full)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
					if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
						t.Fatalf("(%s): expected 0 scanner calls for cluster foo (annotation entry wins over the shared label), got %v", lv.name, gotScanned)
					}
					stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get stored report: %v", err)
					}
					if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != "foo" || stored.Spec.Results[0].Description != "kept cluster foo" {
						t.Fatalf("(%s): expected only kept cluster foo result, got %+v", lv.name, stored.Spec.Results)
					}
					if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
						t.Fatalf("(%s): expected annotation %q, got %q", lv.name, "{}", rawAnn)
					}
				})
			}
		})

		t.Run("ii_mirror_cluster_foo_deleted_tenant_foo_kept_without_rescan", func(t *testing.T) {
			for _, lv := range bothListers {
				t.Run(lv.name, func(t *testing.T) {
					ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
						t, makeInitialCollidingReport(), lv.useMeta,
						nil,
						[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
					)
					_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, tenantFooGen)
					if err != nil {
						t.Fatalf("needsReconcile: %v", err)
					}
					if !wantReconcile || full {
						t.Fatalf("(%s): expected partial reconcile (true,false), got (%v,%v)", lv.name, wantReconcile, full)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
					if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
						t.Fatalf("(%s): expected 0 scanner calls for tenant-a/foo, got %v", lv.name, gotScanned)
					}
					stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get stored report: %v", err)
					}
					if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != nsName+"/foo" || stored.Spec.Results[0].Description != "kept tenant-a foo" {
						t.Fatalf("(%s): expected only kept tenant-a/foo result, got %+v", lv.name, stored.Spec.Results)
					}
					if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
						t.Fatalf("(%s): expected annotation %q, got %q", lv.name, "{}", rawAnn)
					}
				})
			}
		})
	})

	t.Run("annotation_stays_bounded_with_many_policies", func(t *testing.T) {
		// Standard RV string for synthetic scale test policies.
		const scaleRV = "12345"

		nonColliding := make([]engineapi.GenericPolicy, 0, 2000)
		for i := range 500 {
			nonColliding = append(nonColliding, engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cluster-vpol-%04d", i), ResourceVersion: scaleRV},
			}))
		}
		for i := range 400 {
			nonColliding = append(nonColliding, engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cluster-ivpol-%04d", i), ResourceVersion: scaleRV},
			}))
		}
		for i := range 400 {
			nonColliding = append(nonColliding, engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cluster-mpol-%04d", i), ResourceVersion: scaleRV},
			}))
		}
		for i := range 100 {
			nonColliding = append(nonColliding, engineapi.NewValidatingAdmissionPolicy(&admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cluster-vap-%04d", i), ResourceVersion: scaleRV},
			}))
		}
		for i := range 200 {
			nonColliding = append(nonColliding, engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ns-nvpol-%04d", i), Namespace: nsName, ResourceVersion: scaleRV},
			}))
		}
		for i := range 200 {
			nonColliding = append(nonColliding, engineapi.NewNamespacedImageValidatingPolicy(&policiesv1beta1.NamespacedImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ns-nivpol-%04d", i), Namespace: nsName, ResourceVersion: scaleRV},
			}))
		}
		for i := range 200 {
			nonColliding = append(nonColliding, engineapi.NewNamespacedMutatingPolicy(&policiesv1beta1.NamespacedMutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ns-nmpol-%04d", i), Namespace: nsName, ResourceVersion: scaleRV},
			}))
		}
		if len(nonColliding) != 2000 {
			t.Fatalf("expected 2000 non-colliding policies, got %d", len(nonColliding))
		}

		vapBindings := make([]admissionregistrationv1.ValidatingAdmissionPolicyBinding, 25)
		for i := range vapBindings {
			vapBindings[i] = admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("vap-bind-%02d", i), ResourceVersion: scaleRV},
			}
		}
		mapBindings := make([]admissionregistrationv1beta1.MutatingAdmissionPolicyBinding, 25)
		for i := range mapBindings {
			mapBindings[i] = admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("map-bind-%02d", i), ResourceVersion: scaleRV},
			}
		}

		fullIDs2000, _ := buildExpectedPolicyState(vapBindings, mapBindings, nonColliding...)
		fullBytes2000, err := json.Marshal(fullIDs2000)
		if err != nil {
			t.Fatal(err)
		}
		amb2000 := ambiguousPolicyIdentities(nonColliding...)
		rep2000 := &reportsv1.EphemeralReport{}
		setPolicyVersionsAnnotation(rep2000, amb2000)
		got2000 := rep2000.Annotations[annotationPolicyVersions]
		t.Logf("[2000 non-colliding + 50 bindings]: full_list_bytes=%d bounded_bytes=%d bounded_entries=%d", len(fullBytes2000), len(got2000), len(amb2000))
		if got2000 != "{}" || len(amb2000) != 0 {
			t.Fatalf("expected exact {} (0 entries) for 2000 non-colliding policies + bindings, got len=%d bytes=%d", len(amb2000), len(got2000))
		}

		with50Pairs := slices.Clone(nonColliding)
		e2eVPols := make([]*policiesv1beta1.ValidatingPolicy, 0, 52)
		e2eNVPols := make([]*policiesv1beta1.NamespacedValidatingPolicy, 0, 50)
		for i := range 50 {
			pairName := fmt.Sprintf("colliding-pair-%02d", i)
			cvp := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: pairName, ResourceVersion: scaleRV},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster pair"}},
				},
			}
			nvp := &policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: pairName, Namespace: nsName, ResourceVersion: scaleRV},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "ns pair"}},
				},
			}
			e2eVPols = append(e2eVPols, cvp)
			e2eNVPols = append(e2eNVPols, nvp)
			with50Pairs = append(with50Pairs, engineapi.NewValidatingPolicy(cvp), engineapi.NewNamespacedValidatingPolicy(nvp))
		}
		// Include two non-colliding policies in the reconcile pass to verify that non-colliding identities are omitted from the persisted annotation.
		for i := range 2 {
			e2eVPols = append(e2eVPols, &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("distinct-extra-%d", i), ResourceVersion: scaleRV},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "distinct extra"}},
				},
			})
		}

		fullIDs2100, _ := buildExpectedPolicyState(vapBindings, mapBindings, with50Pairs...)
		fullBytes2100, err := json.Marshal(fullIDs2100)
		if err != nil {
			t.Fatal(err)
		}
		amb2100 := ambiguousPolicyIdentities(with50Pairs...)
		rep2100 := &reportsv1.EphemeralReport{}
		setPolicyVersionsAnnotation(rep2100, amb2100)
		got2100 := rep2100.Annotations[annotationPolicyVersions]
		t.Logf("[2000 non-colliding + 50 colliding pairs + 50 bindings]: full_list_bytes=%d bounded_bytes=%d bounded_entries=%d", len(fullBytes2100), len(got2100), len(amb2100))
		if len(amb2100) != 100 {
			t.Fatalf("expected exactly 100 ambiguous entries for 2000 + 50 colliding pairs, got %d", len(amb2100))
		}

		initialE2EReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "1",
			},
		}
		ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, initialE2EReport, true, e2eVPols, e2eNVPols)
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("e2e 50-pair reconcile: %v", err)
		}
		storedE2E, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get e2e 50-pair report: %v", err)
		}
		rawE2E := storedE2E.Annotations[annotationPolicyVersions]
		parsedE2E := decodePolicyVersions(t, storedE2E)
		t.Logf("[E2E reconcile 50 colliding pairs + 2 non-colliding]: bounded_bytes=%d bounded_entries=%d", len(rawE2E), len(parsedE2E))
		if len(parsedE2E) != 100 {
			t.Fatalf("expected exactly 100 annotation entries for 50 colliding pairs (+2 non-colliding), got %d", len(parsedE2E))
		}
	})

	t.Run("annotation_listing_all_policies", func(t *testing.T) {
		t.Run("i_all_rvs_equal_rewrites_bounded_without_rescan_and_quiesces", func(t *testing.T) {
			// Non-colliding resource versions match across an annotation listing every policy, the report labels, and the live policies.
			const (
				fooRV = "100"
				barRV = "200"
			)
			fooPol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: fooRV},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "foo violation"}},
				},
			}
			barPol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "bar", ResourceVersion: barRV},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "bar violation"}},
				},
			}
			fooGen := engineapi.NewValidatingPolicy(fooPol)
			barGen := engineapi.NewValidatingPolicy(barPol)
			fullAnn, err := json.Marshal(map[string]string{
				policyIdentityKey(fooGen): fooRV,
				policyIdentityKey(barGen): barRV,
			})
			if err != nil {
				t.Fatal(err)
			}

			existingReport := &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash:   cmHash,
						reportutils.PolicyLabel(fooGen): fooRV,
						reportutils.PolicyLabel(barGen): barRV,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: string(fullAnn),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "kept foo"},
						{Source: reportutils.SourceValidatingPolicy, Policy: "bar", Result: openreports.StatusFail, Description: "kept bar"},
					},
				},
			}

			ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
				t, existingReport, true,
				[]*policiesv1beta1.ValidatingPolicy{fooPol, barPol},
				nil,
			)
			_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, fooGen, barGen)
			if err != nil {
				t.Fatalf("needsReconcile: %v", err)
			}
			if !wantReconcile || full {
				t.Fatalf("expected one partial reconcile to rewrite annotation listing every policy to bounded set, got (%v,%v)", wantReconcile, full)
			}
			if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
				t.Fatalf("expected 0 rescans when all RVs in annotation listing every policy match expected, got %v", gotScanned)
			}
			stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get stored report: %v", err)
			}
			if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
				t.Fatalf("expected rewritten bounded annotation %q, got %q", "{}", rawAnn)
			}
			refreshNamespacedLister(t, ctrl, stored, true)
			_, wantReconcile2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, fooGen, barGen)
			if err != nil {
				t.Fatalf("turn2 needsReconcile: %v", err)
			}
			if wantReconcile2 || full2 {
				t.Fatalf("expected quiescence after rewriting annotation listing every policy, got (%v,%v)", wantReconcile2, full2)
			}
		})

		t.Run("ii_one_non_ambiguous_entry_rv_differs_rescanned_once", func(t *testing.T) {
			// The annotation still records foo at RV "100" while the shared label holds "101" from a deleted peer and live foo is at "101", so the annotation entry forces a single rescan.
			const (
				oldFooAnnRV  = "100"
				liveFooRV    = "101"
				unchangedBar = "200"
			)
			fooPol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: liveFooRV},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh foo rv101"}},
				},
			}
			barPol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "bar", ResourceVersion: unchangedBar},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "bar rv200"}},
				},
			}
			fooGen := engineapi.NewValidatingPolicy(fooPol)
			barGen := engineapi.NewValidatingPolicy(barPol)
			fullAnn, err := json.Marshal(map[string]string{
				policyIdentityKey(fooGen): oldFooAnnRV,
				policyIdentityKey(barGen): unchangedBar,
			})
			if err != nil {
				t.Fatal(err)
			}

			existingReport := &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash:   cmHash,
						reportutils.PolicyLabel(fooGen): liveFooRV,
						reportutils.PolicyLabel(barGen): unchangedBar,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: string(fullAnn),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old foo rv100"},
						{Source: reportutils.SourceValidatingPolicy, Policy: "bar", Result: openreports.StatusFail, Description: "kept bar rv200"},
					},
				},
			}

			ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
				t, existingReport, true,
				[]*policiesv1beta1.ValidatingPolicy{fooPol, barPol},
				nil,
			)
			if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			wantScanned := []string{policyIdentityKey(fooGen)}
			if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
				t.Fatalf("expected only foo rescanned once (%v), got %v", wantScanned, gotScanned)
			}
			stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get stored report: %v", err)
			}
			// Non-colliding foo has no foreign stale peer (not in rescanIdentities), so Loop 1 retains the old result alongside Loop 2's fresh scan.
			var fooCount int
			var hasOldFoo, hasFreshFoo bool
			for _, r := range stored.Spec.Results {
				if r.Policy == "foo" {
					fooCount++
					if r.Description == "old foo rv100" {
						hasOldFoo = true
					}
					if r.Description == "fresh foo rv101" {
						hasFreshFoo = true
					}
				}
			}
			if fooCount != 2 || !hasOldFoo || !hasFreshFoo {
				t.Fatalf("expected 2 foo results (retained old + fresh scan), got %+v", stored.Spec.Results)
			}
			if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
				t.Fatalf("expected rewritten bounded annotation %q, got %q", "{}", rawAnn)
			}
		})
	})

	t.Run("quiescence_after_legacy_and_annotated_reconciles", func(t *testing.T) {
		// Equal RV string "100" for colliding pair and "50" for non-colliding policy to verify turn-2 quiescence across both listers.
		const (
			equalCollidingRV = "100"
			soloRV           = "50"
		)
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: equalCollidingRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo"}},
			},
		}
		tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: equalCollidingRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo"}},
			},
		}
		soloPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "solo", ResourceVersion: soloRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "solo vpol"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		tenantFooGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)
		soloGen := engineapi.NewValidatingPolicy(soloPol)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				for _, startAnnotated := range []bool{false, true} {
					anns := map[string]string{annotationLastScanTime: time.Now().Format(time.RFC3339)}
					if startAnnotated {
						anns[annotationPolicyVersions] = "{}"
					}
					rep := &reportsv1.EphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            cmUID,
							Namespace:       nsName,
							ResourceVersion: "10",
							Labels:          map[string]string{reportutils.LabelResourceHash: cmHash, fooLabel: equalCollidingRV},
							Annotations:     anns,
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: []openreportsv1alpha1.ReportResult{{
								Source:      reportutils.SourceValidatingPolicy,
								Policy:      "foo",
								Result:      openreports.StatusFail,
								Description: "old cluster foo",
							}},
						},
					}
					ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(
						t, rep, lv.useMeta,
						[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
						[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
					)
					_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen, tenantFooGen)
					if err != nil {
						t.Fatalf("turn1 needsReconcile: %v", err)
					}
					if !want1 || full1 {
						t.Fatalf("(%s, annotated=%v): expected turn1 partial reconcile, got (%v,%v)", lv.name, startAnnotated, want1, full1)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("turn1 reconcile: %v", err)
					}
					stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get stored report: %v", err)
					}
					refreshNamespacedLister(t, ctrl, stored, lv.useMeta)
					_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen, tenantFooGen)
					if err != nil {
						t.Fatalf("turn2 needsReconcile: %v", err)
					}
					if want2 || full2 {
						t.Fatalf("(%s, annotated=%v): expected turn2 quiescence (false,false), got (%v,%v)", lv.name, startAnnotated, want2, full2)
					}
				}

				// A report with no colliding policies persists "{}" so the next reconcile check sees a present annotation and stays quiescent.
				soloRep := &reportsv1.EphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            cmUID,
						Namespace:       nsName,
						ResourceVersion: "10",
						Labels:          map[string]string{reportutils.LabelResourceHash: cmHash},
						Annotations:     map[string]string{annotationLastScanTime: time.Now().Format(time.RFC3339)},
					},
				}
				ctrlSolo, kyvernoClientSolo, _ := newCollisionNamespacedHarness(
					t, soloRep, lv.useMeta,
					[]*policiesv1beta1.ValidatingPolicy{soloPol},
					nil,
				)
				if err := ctrlSolo.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
					t.Fatalf("solo turn1 reconcile: %v", err)
				}
				storedSolo, err := kyvernoClientSolo.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get stored solo report: %v", err)
				}
				if gotAnn := storedSolo.Annotations[annotationPolicyVersions]; gotAnn != "{}" {
					t.Fatalf("(%s): expected {} annotation persisted on non-colliding report, got %q", lv.name, gotAnn)
				}
				refreshNamespacedLister(t, ctrlSolo, storedSolo, lv.useMeta)
				_, wantSolo2, fullSolo2, err := ctrlSolo.needsReconcile(nsName, cmUID, cmHash, nil, nil, soloGen)
				if err != nil {
					t.Fatalf("solo turn2 needsReconcile: %v", err)
				}
				if wantSolo2 || fullSolo2 {
					t.Fatalf("(%s): expected non-colliding {} report to quiesce on turn2, got (%v,%v)", lv.name, wantSolo2, fullSolo2)
				}
			})
		}
	})

	t.Run("colliding_annotated_single_side_rv_change", func(t *testing.T) {
		// Initial colliding RVs: cluster foo="100", tenant-a/foo="200" (shared label holds "200").
		const (
			clusterRVInit = "100"
			clusterRVNext = "101"
			tenantRVInit  = "200"
			tenantRVNext  = "201"
		)
		initAnnBytes, err := json.Marshal(map[string]string{
			reportutils.LabelPrefixValidatingPolicy + "foo":           clusterRVInit,
			reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": tenantRVInit,
		})
		if err != nil {
			t.Fatal(err)
		}
		fooLabel := reportutils.LabelPrefixValidatingPolicy + "foo"

		makeBaseReport := func() *reportsv1.EphemeralReport {
			return &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash: cmHash,
						fooLabel:                      tenantRVInit,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: string(initAnnBytes),
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "cluster foo rv100"},
						{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "tenant-a foo rv200"},
					},
				},
			}
		}

		t.Run("i_only_cluster_foo_rv_changes", func(t *testing.T) {
			clusterFoo := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: clusterRVNext},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo rv101"}},
				},
			}
			tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: tenantRVInit},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo rv200"}},
				},
			}
			clusterGen := engineapi.NewValidatingPolicy(clusterFoo)
			tenantGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)

			for _, lv := range bothListers {
				t.Run(lv.name, func(t *testing.T) {
					ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
						t, makeBaseReport(), lv.useMeta,
						[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
						[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
					)
					_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterGen, tenantGen)
					if err != nil {
						t.Fatalf("needsReconcile: %v", err)
					}
					if !wantReconcile || full {
						t.Fatalf("(%s): expected partial reconcile when only cluster foo RV changed while shared label kept ns RV, got (%v,%v)", lv.name, wantReconcile, full)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
					wantScanned := []string{reportutils.LabelPrefixValidatingPolicy + "foo"}
					if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
						t.Fatalf("(%s): expected ONLY cluster foo rescanned (%v), got %v", lv.name, wantScanned, gotScanned)
					}
					stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get stored report: %v", err)
					}
					var clusterDescs, tenantDescs []string
					for _, r := range stored.Spec.Results {
						switch r.Policy {
						case "foo":
							clusterDescs = append(clusterDescs, r.Description)
						case nsName + "/foo":
							tenantDescs = append(tenantDescs, r.Description)
						}
					}
					if !slices.Equal(clusterDescs, []string{"cluster foo rv101"}) || !slices.Equal(tenantDescs, []string{"tenant-a foo rv200"}) {
						t.Fatalf("(%s): expected 1 result per identity (cluster=%v, tenant=%v), all=%+v", lv.name, clusterDescs, tenantDescs, stored.Spec.Results)
					}
				})
			}
		})

		t.Run("ii_mirror_only_namespaced_foo_rv_changes", func(t *testing.T) {
			clusterFoo := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: clusterRVInit},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo rv100"}},
				},
			}
			tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: tenantRVNext},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: cmMatch,
					Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo rv201"}},
				},
			}
			clusterGen := engineapi.NewValidatingPolicy(clusterFoo)
			tenantGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)

			for _, lv := range bothListers {
				t.Run(lv.name, func(t *testing.T) {
					ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
						t, makeBaseReport(), lv.useMeta,
						[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
						[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
					)
					_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterGen, tenantGen)
					if err != nil {
						t.Fatalf("needsReconcile: %v", err)
					}
					if !wantReconcile || full {
						t.Fatalf("(%s): expected partial reconcile when namespaced foo RV changed, got (%v,%v)", lv.name, wantReconcile, full)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
					wantScanned := []string{reportutils.LabelPrefixValidatingPolicy + nsName + "/foo"}
					if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
						t.Fatalf("(%s): expected ONLY tenant-a/foo rescanned (%v), got %v", lv.name, wantScanned, gotScanned)
					}
					stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get stored report: %v", err)
					}
					var clusterDescs, tenantDescs []string
					for _, r := range stored.Spec.Results {
						switch r.Policy {
						case "foo":
							clusterDescs = append(clusterDescs, r.Description)
						case nsName + "/foo":
							tenantDescs = append(tenantDescs, r.Description)
						}
					}
					if !slices.Equal(clusterDescs, []string{"cluster foo rv100"}) || !slices.Equal(tenantDescs, []string{"tenant-a foo rv201"}) {
						t.Fatalf("(%s): expected 1 result per identity (cluster=%v, tenant=%v), all=%+v", lv.name, clusterDescs, tenantDescs, stored.Spec.Results)
					}
				})
			}
		})
	})

	t.Run("colliding_annotated_both_sides_change_rv", func(t *testing.T) {
		// Both colliding identities advance RV ("100" -> "101" and "200" -> "201").
		const (
			clusterRVInit = "100"
			clusterRVNext = "101"
			tenantRVInit  = "200"
			tenantRVNext  = "201"
		)
		initAnnBytes, err := json.Marshal(map[string]string{
			reportutils.LabelPrefixValidatingPolicy + "foo":           clusterRVInit,
			reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": tenantRVInit,
		})
		if err != nil {
			t.Fatal(err)
		}
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: clusterRVNext},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo rv101"}},
			},
		}
		tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: tenantRVNext},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo rv201"}},
			},
		}
		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash:                   cmHash,
					reportutils.LabelPrefixValidatingPolicy + "foo": tenantRVInit,
				},
				Annotations: map[string]string{
					annotationLastScanTime:   time.Now().Format(time.RFC3339),
					annotationPolicyVersions: string(initAnnBytes),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "cluster foo rv100"},
					{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "tenant-a foo rv200"},
				},
			},
		}

		ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
			t, existingReport, true,
			[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
			[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
		)
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		wantScanned := []string{
			reportutils.LabelPrefixValidatingPolicy + "foo",
			reportutils.LabelPrefixValidatingPolicy + nsName + "/foo",
		}
		slices.Sort(wantScanned)
		if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
			t.Fatalf("expected both sides rescanned once (%v), got %v", wantScanned, gotScanned)
		}
		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		var clusterDescs, tenantDescs []string
		for _, r := range stored.Spec.Results {
			switch r.Policy {
			case "foo":
				clusterDescs = append(clusterDescs, r.Description)
			case nsName + "/foo":
				tenantDescs = append(tenantDescs, r.Description)
			}
		}
		if !slices.Equal(clusterDescs, []string{"cluster foo rv101"}) || !slices.Equal(tenantDescs, []string{"tenant-a foo rv201"}) {
			t.Fatalf("expected 1 replaced result per side, got cluster=%v tenant=%v (all=%+v)", clusterDescs, tenantDescs, stored.Spec.Results)
		}
	})

	t.Run("colliding_annotated_both_sides_change_rv_failure_and_retry", func(t *testing.T) {
		const (
			clusterRVInit = "100"
			clusterRVNext = "101"
			tenantRVInit  = "200"
			tenantRVNext  = "201"
		)
		initAnnBytes, err := json.Marshal(map[string]string{
			reportutils.LabelPrefixValidatingPolicy + "foo":           clusterRVInit,
			reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": tenantRVInit,
		})
		if err != nil {
			t.Fatal(err)
		}
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: clusterRVNext},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "cluster foo rv101"}},
			},
		}
		tenantFoo := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: tenantRVNext},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "tenant-a foo rv201"}},
			},
		}
		clusterGen := engineapi.NewValidatingPolicy(clusterFoo)
		tenantGen := engineapi.NewNamespacedValidatingPolicy(tenantFoo)
		fooLabel := reportutils.LabelPrefixValidatingPolicy + "foo"

		failureCases := []struct {
			name    string
			setupFn func(ctrl *controller, kyvernoClient *versionedfake.Clientset, scanCounter *countingRealScanner) (clearFn func(), checkErr func(error) bool)
		}{
			{
				name: "second_identity_scan_error",
				setupFn: func(ctrl *controller, _ *versionedfake.Clientset, scanCounter *countingRealScanner) (func(), func(error) bool) {
					wrapper := &selectiveErrorScanner{
						failPolicy: reportutils.LabelPrefixValidatingPolicy + nsName + "/foo",
						failErr:    errInjectedScan,
						inner:      scanCounter,
					}
					ctrl.scanner = wrapper
					return wrapper.clearFailure, func(err error) bool {
						return errors.Is(err, errInjectedScan)
					}
				},
			},
			{
				name: "report_update_conflict",
				setupFn: func(_ *controller, kyvernoClient *versionedfake.Clientset, _ *countingRealScanner) (func(), func(error) bool) {
					var mu sync.Mutex
					failActive := true
					kyvernoClient.PrependReactor("update", "ephemeralreports", func(_ k8stesting.Action) (bool, runtime.Object, error) {
						mu.Lock()
						active := failActive
						mu.Unlock()
						if !active {
							return false, nil, nil
						}
						return true, nil, apierrors.NewConflict(
							schema.GroupResource{Group: "reports.kyverno.io", Resource: "ephemeralreports"},
							cmUID,
							errInjectedConflict,
						)
					})
					return func() {
						mu.Lock()
						failActive = false
						mu.Unlock()
					}, apierrors.IsConflict
				},
			},
		}

		for _, fc := range failureCases {
			t.Run(fc.name, func(t *testing.T) {
				for _, lv := range bothListers {
					t.Run(lv.name, func(t *testing.T) {
						existingReport := &reportsv1.EphemeralReport{
							ObjectMeta: metav1.ObjectMeta{
								Name:            cmUID,
								Namespace:       nsName,
								ResourceVersion: "10",
								Labels: map[string]string{
									reportutils.LabelResourceHash: cmHash,
									fooLabel:                      tenantRVInit,
								},
								Annotations: map[string]string{
									annotationLastScanTime:   time.Now().Format(time.RFC3339),
									annotationPolicyVersions: string(initAnnBytes),
								},
							},
							Spec: reportsv1.EphemeralReportSpec{
								Results: []openreportsv1alpha1.ReportResult{
									{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "cluster foo rv100"},
									{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "tenant-a foo rv200"},
								},
							},
						}
						beforeSnapshot := existingReport.DeepCopy()

						ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
							t, existingReport, lv.useMeta,
							[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
							[]*policiesv1beta1.NamespacedValidatingPolicy{tenantFoo},
						)
						clearFailure, checkErr := fc.setupFn(ctrl, kyvernoClient, scanCounter)

						reconcileErr := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID)
						if reconcileErr == nil || !checkErr(reconcileErr) {
							t.Fatalf("(%s/%s): expected failure error on first reconcile, got %v", fc.name, lv.name, reconcileErr)
						}

						afterFail, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
						if err != nil {
							t.Fatalf("get stored report after failed reconcile: %v", err)
						}
						if !reflect.DeepEqual(afterFail.Spec.Results, beforeSnapshot.Spec.Results) {
							t.Fatalf("(%s/%s): expected persisted results unchanged after error, want %+v, got %+v", fc.name, lv.name, beforeSnapshot.Spec.Results, afterFail.Spec.Results)
						}
						if !maps.Equal(afterFail.Labels, beforeSnapshot.Labels) {
							t.Fatalf("(%s/%s): expected persisted labels unchanged after error, want %v, got %v", fc.name, lv.name, beforeSnapshot.Labels, afterFail.Labels)
						}
						if afterFail.Annotations[annotationPolicyVersions] != beforeSnapshot.Annotations[annotationPolicyVersions] {
							t.Fatalf("(%s/%s): expected persisted policy-versions annotation unchanged after error, want %q, got %q", fc.name, lv.name, beforeSnapshot.Annotations[annotationPolicyVersions], afterFail.Annotations[annotationPolicyVersions])
						}

						if fc.name == "second_identity_scan_error" {
							wantFirstOnly := []string{reportutils.LabelPrefixValidatingPolicy + "foo"}
							if gotBefore := scanCounter.snapshot(); !slices.Equal(gotBefore, wantFirstOnly) {
								t.Fatalf("(%s/%s): expected first identity scanned (%v) before second identity scan error, got %v", fc.name, lv.name, wantFirstOnly, gotBefore)
							}
						}
						clearFailure()
						scanCounter.reset()

						if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
							t.Fatalf("(%s/%s): retry reconcile failed: %v", fc.name, lv.name, err)
						}
						wantScanned := []string{
							reportutils.LabelPrefixValidatingPolicy + "foo",
							reportutils.LabelPrefixValidatingPolicy + nsName + "/foo",
						}
						slices.Sort(wantScanned)
						if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
							t.Fatalf("(%s/%s): expected both sides scanned on retry (%v), got %v", fc.name, lv.name, wantScanned, gotScanned)
						}

						afterRetry, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
						if err != nil {
							t.Fatalf("get stored report after retry: %v", err)
						}
						var clusterDescs, tenantDescs []string
						for _, r := range afterRetry.Spec.Results {
							switch r.Policy {
							case "foo":
								clusterDescs = append(clusterDescs, r.Description)
							case nsName + "/foo":
								tenantDescs = append(tenantDescs, r.Description)
							}
						}
						if !slices.Equal(clusterDescs, []string{"cluster foo rv101"}) || !slices.Equal(tenantDescs, []string{"tenant-a foo rv201"}) {
							t.Fatalf("(%s/%s): expected 1 fresh result per identity after retry, got cluster=%v tenant=%v (all=%+v)", fc.name, lv.name, clusterDescs, tenantDescs, afterRetry.Spec.Results)
						}
						wantAnn := map[string]string{
							reportutils.LabelPrefixValidatingPolicy + "foo":           clusterRVNext,
							reportutils.LabelPrefixValidatingPolicy + nsName + "/foo": tenantRVNext,
						}
						if gotAnn := decodePolicyVersions(t, afterRetry); !maps.Equal(gotAnn, wantAnn) {
							t.Fatalf("(%s/%s): expected annotation %v after retry, got %v", fc.name, lv.name, wantAnn, gotAnn)
						}

						refreshNamespacedLister(t, ctrl, afterRetry, lv.useMeta)
						_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterGen, tenantGen)
						if err != nil {
							t.Fatalf("turn2 needsReconcile: %v", err)
						}
						if want2 || full2 {
							t.Fatalf("(%s/%s): expected quiescence after retry, got (%v,%v)", fc.name, lv.name, want2, full2)
						}
					})
				}
			})
		}
	})

	t.Run("annotated_generating_policy_label_rule", func(t *testing.T) {
		t.Run("i_keeps_same_namespace_generating_result_when_label_absent", func(t *testing.T) {
			// Removed vpol label "1" triggers reconcile on an annotated "{}" report whose GeneratingPolicy label is absent.
			const removedLabelRV = "1"
			existingReport := &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash:                         cmHash,
						reportutils.LabelPrefixValidatingPolicy + "gone-vpol": removedLabelRV,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: "{}",
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{{
						Source:      reportutils.SourceGeneratingPolicy,
						Policy:      nsName + "/keep-ngpol",
						Result:      openreports.StatusPass,
						Description: "annotated generating result without gpol label",
					}},
				},
			}
			ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, existingReport, false, nil, nil)
			if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("expected annotated report with GeneratingPolicy result (label absent) to survive, got err=%v", err)
			}
			if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != nsName+"/keep-ngpol" {
				t.Fatalf("expected GeneratingPolicy result preserved on annotated report when label absent, got %+v", stored.Spec.Results)
			}
		})

		t.Run("ii_prunes_same_namespace_generating_result_when_label_present", func(t *testing.T) {
			// When a GeneratingPolicy label remains on an annotated report after the policy is gone, isStaleResult marks the GeneratingPolicy result stale via that label.
			const staleGPolLabelRV = "1"
			existingReport := &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash:                           cmHash,
						reportutils.LabelPrefixGeneratingPolicy + "prune-ngpol": staleGPolLabelRV,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: "{}",
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{
							Source:      reportutils.SourceGeneratingPolicy,
							Policy:      nsName + "/prune-ngpol",
							Result:      openreports.StatusPass,
							Description: "annotated generating result with gpol label present",
						},
						{
							Source:      reportutils.SourceKyverno,
							Policy:      nsName + "/classic-keep",
							Result:      openreports.StatusPass,
							Description: "classic result keeps report alive",
						},
					},
				},
			}
			ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, existingReport, false, nil, nil)
			if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get stored report: %v", err)
			}
			if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != nsName+"/classic-keep" {
				t.Fatalf("expected GeneratingPolicy result pruned when its gpol label is present on annotated report, got %+v", stored.Spec.Results)
			}
		})
	})

	t.Run("bindings_and_exceptions_with_bounded_annotation", func(t *testing.T) {
		t.Run("i_annotation_excludes_bindings_and_binding_rv_change_triggers_rescan", func(t *testing.T) {
			// Initial RV "1" for VAP, MAP, VPol, and bindings; each table case advances only one binding RV to "2".
			const (
				initRV        = "1"
				nextBindingRV = "2"
			)
			cases := []struct {
				name        string
				advanceMAP  bool
				wantScanned string
			}{
				{
					name:        "vap_binding_rv_change",
					advanceMAP:  false,
					wantScanned: reportutils.LabelPrefixValidatingAdmissionPolicy + "binding-test-vap",
				},
				{
					name:        "map_binding_rv_change",
					advanceMAP:  true,
					wantScanned: reportutils.LabelPrefixMutatingAdmissionPolicy + "binding-test-map",
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					vpol := &policiesv1beta1.ValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "binding-test-vpol", ResourceVersion: initRV},
						Spec: policiesv1beta1.ValidatingPolicySpec{
							MatchConstraints: cmMatch,
							Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "binding test vpol"}},
						},
					}
					vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "binding-test-vap",
							ResourceVersion: initRV,
							Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
						},
						Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
							MatchConstraints: cmMatch,
							Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
						},
					}
					vapBind := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{Name: "binding-test-vap-bind", ResourceVersion: initRV},
						Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
							PolicyName:        vap.Name,
							ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
						},
					}
					mapPol := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "binding-test-map",
							ResourceVersion: initRV,
							Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
						},
					}
					mapBind := &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{Name: "binding-test-map-bind", ResourceVersion: initRV},
						Spec:       admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{PolicyName: mapPol.Name},
					}

					existingReport := &reportsv1.EphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            cmUID,
							Namespace:       nsName,
							ResourceVersion: "10",
							Labels:          map[string]string{reportutils.LabelResourceHash: cmHash},
							Annotations:     map[string]string{annotationLastScanTime: time.Now().Format(time.RFC3339)},
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: []openreportsv1alpha1.ReportResult{{
								Source:      reportutils.SourceKyverno,
								Policy:      nsName + "/classic-keep-bind",
								Result:      openreports.StatusPass,
								Description: "classic result",
							}},
						},
					}

					ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, existingReport, true, []*policiesv1beta1.ValidatingPolicy{vpol}, nil)
					vapIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
					if err := vapIdx.Add(vap); err != nil {
						t.Fatal(err)
					}
					vapBindIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
					if err := vapBindIdx.Add(vapBind); err != nil {
						t.Fatal(err)
					}
					mapIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
					if err := mapIdx.Add(mapPol); err != nil {
						t.Fatal(err)
					}
					mapBindIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
					if err := mapBindIdx.Add(mapBind); err != nil {
						t.Fatal(err)
					}
					ctrl.vapLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIdx)
					ctrl.vapBindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindIdx)
					ctrl.mapLister = admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyLister(mapIdx)
					ctrl.mapBindingLister = admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyBindingLister(mapBindIdx)
					rec1 := &recordingScanner{}
					ctrl.scanner = rec1

					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("turn1 reconcile: %v", err)
					}
					stored1, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get turn1 report: %v", err)
					}
					if rawAnn := stored1.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
						t.Fatalf("annotation must never contain binding keys or non-colliding policies, want {}, got %q", rawAnn)
					}

					refreshNamespacedLister(t, ctrl, stored1, true)
					vapBindForTurn2 := vapBind.DeepCopy()
					mapBindForTurn2 := mapBind.DeepCopy()
					if tc.advanceMAP {
						mapBindForTurn2.ResourceVersion = nextBindingRV
						if err := mapBindIdx.Update(mapBindForTurn2); err != nil {
							t.Fatal(err)
						}
					} else {
						vapBindForTurn2.ResourceVersion = nextBindingRV
						if err := vapBindIdx.Update(vapBindForTurn2); err != nil {
							t.Fatal(err)
						}
					}
					rec2 := &recordingScanner{}
					ctrl.scanner = rec2

					_, want2, full2, err := ctrl.needsReconcile(
						nsName, cmUID, cmHash,
						[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*vapBindForTurn2},
						[]admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{*mapBindForTurn2},
						engineapi.NewValidatingPolicy(vpol),
						engineapi.NewValidatingAdmissionPolicy(vap),
						engineapi.NewMutatingAdmissionPolicy(mapPol),
					)
					if err != nil {
						t.Fatalf("turn2 needsReconcile: %v", err)
					}
					if !want2 || full2 {
						t.Fatalf("expected binding RV change to trigger partial reconcile, got (%v,%v)", want2, full2)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("turn2 reconcile: %v", err)
					}
					wantScanned := []string{tc.wantScanned}
					if gotScanned := rec2.snapshot(); !slices.Equal(gotScanned, wantScanned) {
						t.Fatalf("expected only %v rescanned via binding label key, got %v", wantScanned, gotScanned)
					}
					stored2, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get turn2 report: %v", err)
					}
					if rawAnn2 := stored2.Annotations[annotationPolicyVersions]; rawAnn2 != "{}" {
						t.Fatalf("persisted annotation after binding rescan must remain {}, got %q", rawAnn2)
					}

					refreshNamespacedLister(t, ctrl, stored2, true)
					_, want3, full3, err := ctrl.needsReconcile(
						nsName, cmUID, cmHash,
						[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*vapBindForTurn2},
						[]admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{*mapBindForTurn2},
						engineapi.NewValidatingPolicy(vpol),
						engineapi.NewValidatingAdmissionPolicy(vap),
						engineapi.NewMutatingAdmissionPolicy(mapPol),
					)
					if err != nil {
						t.Fatalf("turn3 needsReconcile: %v", err)
					}
					if want3 || full3 {
						t.Fatalf("expected quiescence after binding rescan, got (%v,%v)", want3, full3)
					}
				})
			}
		})

		t.Run("ii_untracked_exception_label_preserves_classic_result_with_bounded_annotation", func(t *testing.T) {
			// An untracked polex.kyverno.io label on an existing report must not drop classic Kyverno results that background scans never regenerate.
			const oldExcRV = "1"
			existingReport := &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       nsName,
					ResourceVersion: "10",
					Labels: map[string]string{
						reportutils.LabelResourceHash:                      cmHash,
						reportutils.LabelPrefixPolicyException + "exc-old": oldExcRV,
					},
					Annotations: map[string]string{
						annotationLastScanTime:   time.Now().Format(time.RFC3339),
						annotationPolicyVersions: "{}",
					},
				},
				Spec: reportsv1.EphemeralReportSpec{
					Results: []openreportsv1alpha1.ReportResult{
						{
							Source:      reportutils.SourceKyverno,
							Policy:      nsName + "/excepted-pol",
							Properties:  map[string]string{"exceptions": "exc-old"},
							Result:      openreports.StatusSkip,
							Description: "classic result referencing exception metadata",
						},
						{
							Source:      reportutils.SourceKyverno,
							Policy:      nsName + "/unaffected-pol",
							Result:      openreports.StatusPass,
							Description: "unaffected classic result",
						},
					},
				},
			}
			ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(t, existingReport, true, nil, nil)
			if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
				t.Fatalf("expected 0 scans when no CEL policies exist, got %v", gotScanned)
			}
			stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get stored report: %v", err)
			}
			var gotPolicies []string
			for _, r := range stored.Spec.Results {
				gotPolicies = append(gotPolicies, r.Policy)
			}
			slices.Sort(gotPolicies)
			wantPolicies := []string{nsName + "/excepted-pol", nsName + "/unaffected-pol"}
			if !slices.Equal(gotPolicies, wantPolicies) {
				t.Fatalf("expected classic Kyverno result referencing untracked exception label to be preserved (%v), got %+v", wantPolicies, stored.Spec.Results)
			}
			if _, hasPolexLabel := stored.Labels[reportutils.LabelPrefixPolicyException+"exc-old"]; hasPolexLabel {
				t.Fatalf("expected stale exception label removed from desired labels, got %v", stored.Labels)
			}
			if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
				t.Fatalf("expected bounded annotation {}, got %q", rawAnn)
			}
			refreshNamespacedLister(t, ctrl, stored, true)
			_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil)
			if err != nil {
				t.Fatalf("turn2 needsReconcile: %v", err)
			}
			if want2 || full2 {
				t.Fatalf("expected quiescence after clearing stale exception label, got (%v,%v)", want2, full2)
			}
		})
	})

	t.Run("duplicate_policy_delivery_not_ambiguous", func(t *testing.T) {
		// Delivering the same policy identity more than once (in a slice or across v1beta1 and v1 MutatingAdmissionPolicy listers) records a single identity per label and stays non-ambiguous.
		const dupRV = "1"
		vp := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "dup-vpol", ResourceVersion: dupRV},
		})
		if got := ambiguousPolicyIdentities(vp, vp); len(got) != 0 {
			t.Fatalf("expected same policy twice in slice not to be ambiguous, got %v", got)
		}

		mapBeta := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "dup-map",
				ResourceVersion: dupRV,
				Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
			},
		}
		mapV1 := &admissionregistrationv1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "dup-map",
				ResourceVersion: dupRV,
				Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
			},
		}

		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels:          map[string]string{reportutils.LabelResourceHash: cmHash},
				Annotations:     map[string]string{annotationLastScanTime: time.Now().Format(time.RFC3339)},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{{
					Source:      reportutils.SourceKyverno,
					Policy:      nsName + "/classic-keep-dup",
					Result:      openreports.StatusPass,
					Description: "keeps report persisted",
				}},
			},
		}
		ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, existingReport, true, nil, nil)
		betaIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := betaIdx.Add(mapBeta); err != nil {
			t.Fatal(err)
		}
		v1Idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := v1Idx.Add(mapV1); err != nil {
			t.Fatal(err)
		}
		ctrl.mapLister = admissionregistrationv1beta1listers.NewMutatingAdmissionPolicyLister(betaIdx)
		ctrl.mapV1Lister = admissionregistrationv1listers.NewMutatingAdmissionPolicyLister(v1Idx)
		recScanner := &recordingScanner{}
		ctrl.scanner = recScanner

		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		mapKey := reportutils.LabelPrefixMutatingAdmissionPolicy + mapBeta.Name
		wantDeliveredTwice := []string{mapKey, mapKey}
		if gotScanned := recScanner.snapshot(); !slices.Equal(gotScanned, wantDeliveredTwice) {
			t.Fatalf("expected both mapLister and mapV1Lister to deliver %s (%v), got %v", mapBeta.Name, wantDeliveredTwice, gotScanned)
		}
		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
			t.Fatalf("expected annotation {} when same MAP is delivered by mapLister and mapV1Lister, got %q", rawAnn)
		}
	})

	t.Run("foreign_namespace_generating_policy_pruned_in_namespaced_report", func(t *testing.T) {
		// On an annotated report with no policy labels, the namespace check in isStaleResult prunes a GeneratingPolicy result from another namespace.
		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels:          map[string]string{reportutils.LabelResourceHash: cmHash},
				Annotations: map[string]string{
					annotationLastScanTime:   time.Now().Format(time.RFC3339),
					annotationPolicyVersions: "{}",
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceGeneratingPolicy,
						Policy:      otherNS + "/foreign-ngpol",
						Result:      openreports.StatusPass,
						Description: "foreign namespace generating policy result",
					},
					{
						Source:      reportutils.SourceGeneratingPolicy,
						Policy:      nsName + "/local-ngpol",
						Result:      openreports.StatusPass,
						Description: "same namespace generating policy result",
					},
				},
			},
		}

		ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, existingReport, false, nil, nil)
		_, wantReconcile, full, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil)
		if err != nil {
			t.Fatalf("needsReconcile: %v", err)
		}
		if !wantReconcile || full {
			t.Fatalf("expected partial reconcile triggered by foreign-namespace GeneratingPolicy result, got (%v,%v)", wantReconcile, full)
		}
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != nsName+"/local-ngpol" {
			t.Fatalf("expected foreign-namespace GeneratingPolicy pruned and local kept, got %+v", stored.Spec.Results)
		}
	})

	t.Run("non_ambiguous_rv_change_preserves_preexisting_keepResult_alongside_rescan", func(t *testing.T) {
		// For a non-colliding policy whose label version changed, Loop 1 retains the existing result and Loop 2 appends a fresh scan; aggregation selects the latest entry per key via mergeLatestResult.
		const (
			oldSoloRV = "1"
			newSoloRV = "2"
		)
		soloPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "solo-keep", ResourceVersion: newSoloRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh solo rv2 violation"}},
			},
		}
		soloLabel := reportutils.PolicyLabel(engineapi.NewValidatingPolicy(soloPol))

		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: cmHash,
					soloLabel:                     oldSoloRV,
				},
				Annotations: map[string]string{
					annotationLastScanTime:   time.Now().Format(time.RFC3339),
					annotationPolicyVersions: "{}",
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      soloPol.Name,
					Result:      openreports.StatusFail,
					Description: "preexisting solo rv1 result",
				}},
			},
		}

		ctrl, kyvernoClient, _ := newCollisionNamespacedHarness(t, existingReport, true, []*policiesv1beta1.ValidatingPolicy{soloPol}, nil)
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		var hasPreexisting, hasFresh bool
		for _, r := range stored.Spec.Results {
			if r.Policy == soloPol.Name {
				if r.Description == "preexisting solo rv1 result" {
					hasPreexisting = true
				}
				if r.Description == "fresh solo rv2 violation" {
					hasFresh = true
				}
			}
		}
		if len(stored.Spec.Results) != 2 || !hasPreexisting || !hasFresh {
			t.Fatalf("expected 2 results (retained previous result=%v and fresh rescan result=%v) for non-colliding version change, results=%+v", hasPreexisting, hasFresh, stored.Spec.Results)
		}
	})

	t.Run("legacy_unannotated_stale_shared_label_rescans_missing_surviving_policy", func(t *testing.T) {
		const equalRV = "100"
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: equalRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "repaired cluster foo"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				existingReport := &reportsv1.EphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            cmUID,
						Namespace:       nsName,
						ResourceVersion: "10",
						Labels: map[string]string{
							reportutils.LabelResourceHash: cmHash,
							fooLabel:                      equalRV,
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
								Description: "deleted tenant-a foo",
							},
							{
								Source:      reportutils.SourceKyverno,
								Policy:      nsName + "/classic-keep",
								Result:      openreports.StatusPass,
								Description: "classic result keeps report alive",
							},
						},
					},
				}

				ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
					t, existingReport, lv.useMeta,
					[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
					nil,
				)
				_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen)
				if err != nil {
					t.Fatalf("turn1 needsReconcile: %v", err)
				}
				if !want1 || full1 {
					t.Fatalf("(%s): expected partial reconcile (true,false), got (%v,%v)", lv.name, want1, full1)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
					t.Fatalf("reconcile: %v", err)
				}

				wantScanned := []string{reportutils.LabelPrefixValidatingPolicy + "foo"}
				if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
					t.Fatalf("(%s): expected surviving cluster foo scanned once (%v) when shared label came from stale result, got %v", lv.name, wantScanned, gotScanned)
				}

				stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get stored report: %v", err)
				}
				var clusterDescs, tenantDescs []string
				for _, r := range stored.Spec.Results {
					switch r.Policy {
					case "foo":
						clusterDescs = append(clusterDescs, r.Description)
					case nsName + "/foo":
						tenantDescs = append(tenantDescs, r.Description)
					}
				}
				if len(tenantDescs) != 0 {
					t.Fatalf("(%s): expected stale tenant-a/foo pruned, got %v", lv.name, tenantDescs)
				}
				if !slices.Equal(clusterDescs, []string{"repaired cluster foo"}) {
					t.Fatalf("(%s): expected fresh cluster foo result present, got %v (all=%+v)", lv.name, clusterDescs, stored.Spec.Results)
				}
				if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
					t.Fatalf("(%s): expected annotation {}, got %q", lv.name, rawAnn)
				}

				refreshNamespacedLister(t, ctrl, stored, lv.useMeta)
				_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if want2 || full2 {
					t.Fatalf("(%s): expected turn2 quiescence (false,false), got (%v,%v)", lv.name, want2, full2)
				}
			})
		}
	})

	t.Run("legacy_unannotated_trusted_label_without_stale_peer_skips_rescan", func(t *testing.T) {
		const equalRV = "100"
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: equalRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "should not rescan"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: cmHash,
					fooLabel:                      equalRV,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{{
					Source:      reportutils.SourceKyverno,
					Policy:      nsName + "/classic-keep",
					Result:      openreports.StatusPass,
					Description: "classic result without foreign stale peer",
				}},
			},
		}

		ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
			t, existingReport, true,
			[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
			nil,
		)
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("expected 0 scans when shared label is not carried by any stale result, got %v", gotScanned)
		}
		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
			t.Fatalf("expected annotation {}, got %q", rawAnn)
		}
		refreshNamespacedLister(t, ctrl, stored, true)
		_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen)
		if err != nil {
			t.Fatalf("turn2 needsReconcile: %v", err)
		}
		if want2 || full2 {
			t.Fatalf("expected turn2 quiescence (false,false), got (%v,%v)", want2, full2)
		}
	})

	t.Run("legacy_unannotated_stale_shared_label_rescans_and_replaces_present_surviving_result", func(t *testing.T) {
		const equalRV = "100"
		clusterFoo := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: equalRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "rescanned cluster foo"}},
			},
		}
		clusterFooGen := engineapi.NewValidatingPolicy(clusterFoo)
		fooLabel := reportutils.PolicyLabel(clusterFooGen)

		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				existingReport := &reportsv1.EphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            cmUID,
						Namespace:       nsName,
						ResourceVersion: "10",
						Labels: map[string]string{
							reportutils.LabelResourceHash: cmHash,
							fooLabel:                      equalRV,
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
								Description: "preexisting cluster foo",
							},
							{
								Source:      reportutils.SourceValidatingPolicy,
								Policy:      nsName + "/foo",
								Result:      openreports.StatusFail,
								Description: "deleted tenant-a foo",
							},
						},
					},
				}

				ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
					t, existingReport, lv.useMeta,
					[]*policiesv1beta1.ValidatingPolicy{clusterFoo},
					nil,
				)
				_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen)
				if err != nil {
					t.Fatalf("turn1 needsReconcile: %v", err)
				}
				if !want1 || full1 {
					t.Fatalf("(%s): expected partial reconcile (true,false), got (%v,%v)", lv.name, want1, full1)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				wantScanned := []string{policyIdentityKey(clusterFooGen)}
				if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
					t.Fatalf("(%s): expected surviving cluster foo rescanned once (%v) when shared label is untrusted, got %v", lv.name, wantScanned, gotScanned)
				}

				stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get stored report: %v", err)
				}
				if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != "foo" || stored.Spec.Results[0].Description != "rescanned cluster foo" {
					t.Fatalf("(%s): expected preexisting cluster foo replaced (not duplicated) and stale tenant-a/foo pruned, got %+v", lv.name, stored.Spec.Results)
				}
				if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
					t.Fatalf("(%s): expected annotation {}, got %q", lv.name, rawAnn)
				}

				refreshNamespacedLister(t, ctrl, stored, lv.useMeta)
				_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, clusterFooGen)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if want2 || full2 {
					t.Fatalf("(%s): expected turn2 quiescence (false,false), got (%v,%v)", lv.name, want2, full2)
				}
			})
		}
	})

	t.Run("unannotated_full_report_with_matching_labels_migrates_once", func(t *testing.T) {
		const soloRV = "100"
		soloPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "solo-migrate", ResourceVersion: soloRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "solo migrate violation"}},
			},
		}
		soloGen := engineapi.NewValidatingPolicy(soloPol)
		soloLabel := reportutils.PolicyLabel(soloGen)

		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: cmHash,
					soloLabel:                     soloRV,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{{
					Source:      reportutils.SourceValidatingPolicy,
					Policy:      soloPol.Name,
					Result:      openreports.StatusFail,
					Description: "kept solo result",
				}},
			},
		}

		ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
			t, existingReport, false,
			[]*policiesv1beta1.ValidatingPolicy{soloPol},
			nil,
		)
		_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, soloGen)
		if err != nil {
			t.Fatalf("turn1 needsReconcile: %v", err)
		}
		if !want1 || full1 {
			t.Fatalf("expected one partial reconcile (true,false) to migrate unannotated full report with matching labels, got (%v,%v)", want1, full1)
		}
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("expected 0 rescans during unannotated full-report migration, got %v", gotScanned)
		}

		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
			t.Fatalf("expected migrated annotation {}, got %q", rawAnn)
		}
		if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Description != "kept solo result" {
			t.Fatalf("expected kept solo result preserved, got %+v", stored.Spec.Results)
		}

		refreshNamespacedLister(t, ctrl, stored, false)
		_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, soloGen)
		if err != nil {
			t.Fatalf("turn2 needsReconcile: %v", err)
		}
		if want2 || full2 {
			t.Fatalf("expected quiescence (false,false) after full-report annotation migration, got (%v,%v)", want2, full2)
		}
	})

	t.Run("unannotated_full_report_with_stale_result_and_matching_live_labels_reconciles_once", func(t *testing.T) {
		const soloRV = "100"
		soloPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "solo-with-stale", ResourceVersion: soloRV},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: cmMatch,
				Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "solo with stale violation"}},
			},
		}
		soloGen := engineapi.NewValidatingPolicy(soloPol)
		soloLabel := reportutils.PolicyLabel(soloGen)

		existingReport := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       nsName,
				ResourceVersion: "10",
				Labels: map[string]string{
					reportutils.LabelResourceHash: cmHash,
					soloLabel:                     soloRV,
				},
				Annotations: map[string]string{
					annotationLastScanTime: time.Now().Format(time.RFC3339),
				},
			},
			Spec: reportsv1.EphemeralReportSpec{
				Results: []openreportsv1alpha1.ReportResult{
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      soloPol.Name,
						Result:      openreports.StatusFail,
						Description: "kept solo result",
					},
					{
						Source:      reportutils.SourceValidatingPolicy,
						Policy:      nsName + "/deleted-unlabeled-peer",
						Result:      openreports.StatusFail,
						Description: "stale unlabeled peer result",
					},
				},
			},
		}

		ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(
			t, existingReport, false,
			[]*policiesv1beta1.ValidatingPolicy{soloPol},
			nil,
		)
		_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, soloGen)
		if err != nil {
			t.Fatalf("turn1 needsReconcile: %v", err)
		}
		if !want1 || full1 {
			t.Fatalf("expected one partial reconcile (true,false) on unannotated full report with stale result, got (%v,%v)", want1, full1)
		}
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("expected 0 rescans when live policy label matches, got %v", gotScanned)
		}

		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != soloPol.Name {
			t.Fatalf("expected stale result pruned and live solo result kept, got %+v", stored.Spec.Results)
		}
		if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
			t.Fatalf("expected migrated annotation {}, got %q", rawAnn)
		}

		refreshNamespacedLister(t, ctrl, stored, false)
		_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, soloGen)
		if err != nil {
			t.Fatalf("turn2 needsReconcile: %v", err)
		}
		if want2 || full2 {
			t.Fatalf("expected quiescence (false,false) on turn2, got (%v,%v)", want2, full2)
		}
	})

	t.Run("unannotated_labelless_full_report_with_same_namespace_generating_result_migrates_once", func(t *testing.T) {
		// Same-namespace GeneratingPolicy without its label is not marked stale by isStaleResult, so only
		// readActualPolicyState's mapped-result scan triggers one partial reconcile (empty-report quiescence is covered by TestReconcile_NoReconcileNeeded_StillRearmed).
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
					Description: "same-namespace generating result without gpol label",
				}},
			},
		}

		ctrl, kyvernoClient, scanCounter := newCollisionNamespacedHarness(t, existingReport, false, nil, nil)
		_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil)
		if err != nil {
			t.Fatalf("turn1 needsReconcile: %v", err)
		}
		if !want1 || full1 {
			t.Fatalf("expected one partial reconcile (true,false) on unannotated labelless full report holding a mapped result, got (%v,%v)", want1, full1)
		}
		if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if gotScanned := scanCounter.snapshot(); len(gotScanned) != 0 {
			t.Fatalf("expected 0 scans when no policies are listed, got %v", gotScanned)
		}

		stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		if rawAnn := stored.Annotations[annotationPolicyVersions]; rawAnn != "{}" {
			t.Fatalf("expected migrated annotation {}, got %q", rawAnn)
		}
		if len(stored.Spec.Results) != 1 || stored.Spec.Results[0].Policy != nsName+"/keep-ngpol" {
			t.Fatalf("expected same-namespace GeneratingPolicy result preserved, got %+v", stored.Spec.Results)
		}

		refreshNamespacedLister(t, ctrl, stored, false)
		_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil)
		if err != nil {
			t.Fatalf("turn2 needsReconcile: %v", err)
		}
		if want2 || full2 {
			t.Fatalf("expected quiescence (false,false) on turn2 after migrating annotation, got (%v,%v)", want2, full2)
		}
	})
}

func TestReconcile_EqualResourceVersionCollisionMatrix(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	const (
		nsName      = "tenant-a"
		cmName      = "tenant-a-cm-matrix"
		cmUID       = "tenant-a-cm-uid-matrix"
		forceDelay  = time.Hour
		equalRV     = "100"
		nextEqualRV = "200"
		stepRV      = "101"
	)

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

	type listerVariant struct {
		name    string
		useMeta bool
	}
	bothListers := []listerVariant{
		{name: "full_ReportInterface_in_lister", useMeta: false},
		{name: "PartialObjectMetadata_in_lister", useMeta: true},
	}
	// Metadata-only listers see matching labels and {} annotation without results, so cleanup of an
	// unexpected result under {} waits for the periodic full scan (forceDelay); full-report listers detect it via needsReconcile's result check.
	fullOnlyLister := []listerVariant{bothListers[0]}

	clusterSample := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "foo"},
	})
	tenantSample := engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName},
	})
	fooID := policyIdentityKey(clusterSample)
	tenantFooID := policyIdentityKey(tenantSample)
	fooLabel := reportutils.PolicyLabel(clusterSample)

	mustJSON := func(t *testing.T, m map[string]string) string {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	annPtr := func(s string) *string {
		return &s
	}

	type matrixCell struct {
		name            string
		listers         []listerVariant
		rawAnn          *string
		labelRV         string
		initialResults  []openreportsv1alpha1.ReportResult
		liveClusterRV   string
		liveTenantRV    string
		wantScanned     []string
		wantClusterDesc []string
		wantTenantDesc  []string
		wantAnn         map[string]string
	}

	equalPairAnn := mustJSON(t, map[string]string{fooID: equalRV, tenantFooID: equalRV})
	singleClusterAnn := mustJSON(t, map[string]string{fooID: equalRV})

	cells := []matrixCell{
		{
			name:            "corrupt_annotation_collision_appears_equal_rvs",
			listers:         bothListers,
			rawAnn:          annPtr("{corrupt"),
			labelRV:         equalRV,
			initialResults:  []openreportsv1alpha1.ReportResult{{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo"}},
			liveClusterRV:   equalRV,
			liveTenantRV:    equalRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 100"},
			wantTenantDesc:  []string{"fresh tenant foo 100"},
			wantAnn:         map[string]string{fooID: equalRV, tenantFooID: equalRV},
		},
		{
			name:    "corrupt_annotation_collision_disappears_present_result_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr("{corrupt"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "stale tenant foo 100"},
			},
			liveClusterRV:   equalRV,
			wantScanned:     []string{fooID},
			wantClusterDesc: []string{"fresh cluster foo 100"},
			wantTenantDesc:  nil,
			wantAnn:         map[string]string{},
		},
		{
			name:    "corrupt_annotation_collision_disappears_missing_result_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr("{corrupt"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "stale tenant foo 100"},
				{Source: reportutils.SourceKyverno, Policy: nsName + "/classic-keep", Result: openreports.StatusPass, Description: "classic"},
			},
			liveClusterRV:   equalRV,
			wantScanned:     []string{fooID},
			wantClusterDesc: []string{"fresh cluster foo 100"},
			wantTenantDesc:  nil,
			wantAnn:         map[string]string{},
		},
		{
			name:    "annotated_empty_collision_disappears_present_result_full_lister_equal_rvs",
			listers: fullOnlyLister,
			rawAnn:  annPtr("{}"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "stale tenant foo 100"},
			},
			liveClusterRV:   equalRV,
			wantScanned:     []string{fooID},
			wantClusterDesc: []string{"fresh cluster foo 100"},
			wantTenantDesc:  nil,
			wantAnn:         map[string]string{},
		},
		{
			name:    "annotated_empty_collision_disappears_missing_result_full_lister_equal_rvs",
			listers: fullOnlyLister,
			rawAnn:  annPtr("{}"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "stale tenant foo 100"},
				{Source: reportutils.SourceKyverno, Policy: nsName + "/classic-keep", Result: openreports.StatusPass, Description: "classic"},
			},
			liveClusterRV:   equalRV,
			wantScanned:     []string{fooID},
			wantClusterDesc: []string{"fresh cluster foo 100"},
			wantTenantDesc:  nil,
			wantAnn:         map[string]string{},
		},
		{
			name:            "annotated_entries_collision_appears_from_single_entry_equal_rvs",
			listers:         bothListers,
			rawAnn:          annPtr(singleClusterAnn),
			labelRV:         equalRV,
			initialResults:  []openreportsv1alpha1.ReportResult{{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "kept cluster foo 100"}},
			liveClusterRV:   equalRV,
			liveTenantRV:    equalRV,
			wantScanned:     []string{tenantFooID},
			wantClusterDesc: []string{"kept cluster foo 100"},
			wantTenantDesc:  []string{"fresh tenant foo 100"},
			wantAnn:         map[string]string{fooID: equalRV, tenantFooID: equalRV},
		},
		{
			name:    "annotated_entries_tenant_removed_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr(equalPairAnn),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "kept cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "kept tenant foo 100"},
			},
			liveClusterRV:   equalRV,
			wantScanned:     nil,
			wantClusterDesc: []string{"kept cluster foo 100"},
			wantTenantDesc:  nil,
			wantAnn:         map[string]string{},
		},
		{
			name:    "annotated_entries_cluster_removed_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr(equalPairAnn),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "kept cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "kept tenant foo 100"},
			},
			liveTenantRV:    equalRV,
			wantScanned:     nil,
			wantClusterDesc: nil,
			wantTenantDesc:  []string{"kept tenant foo 100"},
			wantAnn:         map[string]string{},
		},
		{
			name:    "annotated_entries_only_cluster_advances_from_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr(equalPairAnn),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "kept cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "kept tenant foo 100"},
			},
			liveClusterRV:   stepRV,
			liveTenantRV:    equalRV,
			wantScanned:     []string{fooID},
			wantClusterDesc: []string{"fresh cluster foo 101"},
			wantTenantDesc:  []string{"kept tenant foo 100"},
			wantAnn:         map[string]string{fooID: stepRV, tenantFooID: equalRV},
		},
		{
			name:    "annotated_entries_only_tenant_advances_from_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr(equalPairAnn),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "kept cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "kept tenant foo 100"},
			},
			liveClusterRV:   equalRV,
			liveTenantRV:    stepRV,
			wantScanned:     []string{tenantFooID},
			wantClusterDesc: []string{"kept cluster foo 100"},
			wantTenantDesc:  []string{"fresh tenant foo 101"},
			wantAnn:         map[string]string{fooID: equalRV, tenantFooID: stepRV},
		},
		{
			name:    "legacy_unannotated_single_side_advances_from_equal_rvs",
			listers: bothListers,
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   stepRV,
			liveTenantRV:    equalRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 101"},
			wantTenantDesc:  []string{"fresh tenant foo 100"},
			wantAnn:         map[string]string{fooID: stepRV, tenantFooID: equalRV},
		},
		{
			name:    "annotated_empty_single_side_advances_from_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr("{}"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   stepRV,
			liveTenantRV:    equalRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 101"},
			wantTenantDesc:  []string{"fresh tenant foo 100"},
			wantAnn:         map[string]string{fooID: stepRV, tenantFooID: equalRV},
		},
		{
			name:    "corrupt_annotation_single_side_advances_from_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr("{corrupt"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   stepRV,
			liveTenantRV:    equalRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 101"},
			wantTenantDesc:  []string{"fresh tenant foo 100"},
			wantAnn:         map[string]string{fooID: stepRV, tenantFooID: equalRV},
		},
		{
			name:    "legacy_unannotated_both_sides_advance_equal_rvs",
			listers: bothListers,
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   nextEqualRV,
			liveTenantRV:    nextEqualRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 200"},
			wantTenantDesc:  []string{"fresh tenant foo 200"},
			wantAnn:         map[string]string{fooID: nextEqualRV, tenantFooID: nextEqualRV},
		},
		{
			name:    "annotated_empty_both_sides_advance_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr("{}"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   nextEqualRV,
			liveTenantRV:    nextEqualRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 200"},
			wantTenantDesc:  []string{"fresh tenant foo 200"},
			wantAnn:         map[string]string{fooID: nextEqualRV, tenantFooID: nextEqualRV},
		},
		{
			name:    "annotated_entries_both_sides_advance_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr(equalPairAnn),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   nextEqualRV,
			liveTenantRV:    nextEqualRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 200"},
			wantTenantDesc:  []string{"fresh tenant foo 200"},
			wantAnn:         map[string]string{fooID: nextEqualRV, tenantFooID: nextEqualRV},
		},
		{
			name:    "corrupt_annotation_both_sides_advance_equal_rvs",
			listers: bothListers,
			rawAnn:  annPtr("{corrupt"),
			labelRV: equalRV,
			initialResults: []openreportsv1alpha1.ReportResult{
				{Source: reportutils.SourceValidatingPolicy, Policy: "foo", Result: openreports.StatusFail, Description: "old cluster foo 100"},
				{Source: reportutils.SourceValidatingPolicy, Policy: nsName + "/foo", Result: openreports.StatusFail, Description: "old tenant foo 100"},
			},
			liveClusterRV:   nextEqualRV,
			liveTenantRV:    nextEqualRV,
			wantScanned:     []string{fooID, tenantFooID},
			wantClusterDesc: []string{"fresh cluster foo 200"},
			wantTenantDesc:  []string{"fresh tenant foo 200"},
			wantAnn:         map[string]string{fooID: nextEqualRV, tenantFooID: nextEqualRV},
		},
	}

	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			var vpols []*policiesv1beta1.ValidatingPolicy
			var nvpols []*policiesv1beta1.NamespacedValidatingPolicy
			var genPols []engineapi.GenericPolicy
			if cell.liveClusterRV != "" {
				cf := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: cell.liveClusterRV},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						MatchConstraints: cmMatch,
						Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh cluster foo " + cell.liveClusterRV}},
					},
				}
				vpols = append(vpols, cf)
				genPols = append(genPols, engineapi.NewValidatingPolicy(cf))
			}
			if cell.liveTenantRV != "" {
				tf := &policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: nsName, ResourceVersion: cell.liveTenantRV},
					Spec: policiesv1beta1.ValidatingPolicySpec{
						MatchConstraints: cmMatch,
						Validations:      []admissionregistrationv1.Validation{{Expression: "false", Message: "fresh tenant foo " + cell.liveTenantRV}},
					},
				}
				nvpols = append(nvpols, tf)
				genPols = append(genPols, engineapi.NewNamespacedValidatingPolicy(tf))
			}

			for _, lv := range cell.listers {
				t.Run(lv.name, func(t *testing.T) {
					anns := map[string]string{annotationLastScanTime: time.Now().Format(time.RFC3339)}
					if cell.rawAnn != nil {
						anns[annotationPolicyVersions] = *cell.rawAnn
					}
					existingReport := &reportsv1.EphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            cmUID,
							Namespace:       nsName,
							ResourceVersion: "10",
							Labels: map[string]string{
								reportutils.LabelResourceHash: cmHash,
								fooLabel:                      cell.labelRV,
							},
							Annotations: anns,
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: slices.Clone(cell.initialResults),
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
					for _, vp := range vpols {
						if err := vpolIndexer.Add(vp); err != nil {
							t.Fatal(err)
						}
					}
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
					if lv.useMeta {
						if err := reportIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := reportIndexer.Add(existingReport.DeepCopy()); err != nil {
							t.Fatal(err)
						}
					}
					kyvernoClient := versionedfake.NewSimpleClientset(existingReport.DeepCopy())
					queue := workqueue.NewTypedRateLimitingQueueWithConfig(
						workqueue.DefaultTypedControllerRateLimiter[string](),
						workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-collision-matrix"},
					)
					t.Cleanup(queue.ShutDown)
					cfg := config.NewDefaultConfiguration(false)
					scanCounter := newCountingRealScanner(fakeClient, cfg)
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
						config:        cfg,
						eventGen:      noopEventGen{},
						policyReports: true,
						scanner:       scanCounter,
					}

					_, want1, full1, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, genPols...)
					if err != nil {
						t.Fatalf("turn1 needsReconcile: %v", err)
					}
					if !want1 || full1 {
						t.Fatalf("(%s/%s): expected partial reconcile (true,false), got (%v,%v)", cell.name, lv.name, want1, full1)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), nsName+"/"+cmUID, nsName, cmUID); err != nil {
						t.Fatalf("reconcile: %v", err)
					}

					wantScanned := slices.Clone(cell.wantScanned)
					slices.Sort(wantScanned)
					if gotScanned := scanCounter.snapshot(); !slices.Equal(gotScanned, wantScanned) {
						t.Fatalf("(%s/%s): expected scanned=%v, got %v", cell.name, lv.name, wantScanned, gotScanned)
					}

					stored, err := kyvernoClient.ReportsV1().EphemeralReports(nsName).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get stored report: %v", err)
					}
					var clusterDescs, tenantDescs []string
					for _, r := range stored.Spec.Results {
						switch r.Policy {
						case "foo":
							clusterDescs = append(clusterDescs, r.Description)
						case nsName + "/foo":
							tenantDescs = append(tenantDescs, r.Description)
						}
					}
					if !slices.Equal(clusterDescs, cell.wantClusterDesc) || !slices.Equal(tenantDescs, cell.wantTenantDesc) {
						t.Fatalf("(%s/%s): expected cluster=%v tenant=%v, got cluster=%v tenant=%v (all=%+v)", cell.name, lv.name, cell.wantClusterDesc, cell.wantTenantDesc, clusterDescs, tenantDescs, stored.Spec.Results)
					}
					rawStoredAnn, ok := stored.GetAnnotations()[annotationPolicyVersions]
					if !ok {
						t.Fatalf("(%s/%s): missing %s annotation", cell.name, lv.name, annotationPolicyVersions)
					}
					gotAnn := map[string]string{}
					if err := json.Unmarshal([]byte(rawStoredAnn), &gotAnn); err != nil {
						t.Fatalf("(%s/%s): invalid JSON in %s=%q: %v", cell.name, lv.name, annotationPolicyVersions, rawStoredAnn, err)
					}
					if !maps.Equal(gotAnn, cell.wantAnn) {
						t.Fatalf("(%s/%s): expected annotation %v, got %v", cell.name, lv.name, cell.wantAnn, gotAnn)
					}

					refreshedIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
					if lv.useMeta {
						if err := refreshedIdx.Add(&metav1.PartialObjectMetadata{ObjectMeta: *stored.ObjectMeta.DeepCopy()}); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := refreshedIdx.Add(stored.DeepCopy()); err != nil {
							t.Fatal(err)
						}
					}
					ctrl.bgscanrLister = cache.NewGenericLister(
						refreshedIdx,
						schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
					)
					_, want2, full2, err := ctrl.needsReconcile(nsName, cmUID, cmHash, nil, nil, genPols...)
					if err != nil {
						t.Fatalf("turn2 needsReconcile: %v", err)
					}
					if want2 || full2 {
						t.Fatalf("(%s/%s): expected turn2 quiescence (false,false), got (%v,%v)", cell.name, lv.name, want2, full2)
					}
				})
			}
		})
	}
}

func TestAmbiguousPolicyIdentities(t *testing.T) {
	sameVPol := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "10"},
	})

	cases := []struct {
		name     string
		policies []engineapi.GenericPolicy
		want     map[string]string
	}{
		{
			name: "image_validating_policy_cluster_and_namespaced_collide",
			policies: []engineapi.GenericPolicy{
				engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "11"},
				}),
				engineapi.NewNamespacedImageValidatingPolicy(&policiesv1beta1.NamespacedImageValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "tenant-a", ResourceVersion: "22"},
				}),
			},
			want: map[string]string{
				reportutils.LabelPrefixImageValidatingPolicy + "foo":          "11",
				reportutils.LabelPrefixImageValidatingPolicy + "tenant-a/foo": "22",
			},
		},
		{
			name: "mutating_policy_cluster_and_namespaced_collide",
			policies: []engineapi.GenericPolicy{
				engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "33"},
				}),
				engineapi.NewNamespacedMutatingPolicy(&policiesv1beta1.NamespacedMutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "tenant-a", ResourceVersion: "44"},
				}),
			},
			want: map[string]string{
				reportutils.LabelPrefixMutatingPolicy + "foo":          "33",
				reportutils.LabelPrefixMutatingPolicy + "tenant-a/foo": "44",
			},
		},
		{
			name: "different_policy_families_same_name_do_not_collide",
			policies: []engineapi.GenericPolicy{
				engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "10"},
				}),
				engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "20"},
				}),
			},
			want: map[string]string{},
		},
		{
			name:     "same_validating_policy_twice_not_ambiguous",
			policies: []engineapi.GenericPolicy{sameVPol, sameVPol},
			want:     map[string]string{},
		},
		{
			name: "validating_policy_cluster_and_namespaced_keep_distinct_rvs",
			policies: []engineapi.GenericPolicy{
				engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", ResourceVersion: "100"},
				}),
				engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "tenant-a", ResourceVersion: "200"},
				}),
			},
			want: map[string]string{
				reportutils.LabelPrefixValidatingPolicy + "foo":          "100",
				reportutils.LabelPrefixValidatingPolicy + "tenant-a/foo": "200",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ambiguousPolicyIdentities(tc.policies...)
			if !maps.Equal(got, tc.want) {
				t.Fatalf("ambiguousPolicyIdentities() = %v, want %v", got, tc.want)
			}
		})
	}
}

type syntheticResultScanner struct {
	mu             sync.Mutex
	scanned        []string
	skipIdentities map[string]bool
	failIdentities map[string]error
}

func (s *syntheticResultScanner) ScanResource(
	_ context.Context,
	target unstructured.Unstructured,
	_ schema.GroupVersionResource,
	_ string,
	_ *corev1.Namespace,
	_ []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	_ []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	_ []*policiesv1beta1.PolicyException,
	policies ...engineapi.GenericPolicy,
) map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	results := make(map[*engineapi.GenericPolicy]reportcontrollerutils.ScanResult, len(policies))
	for i := range policies {
		id := policyIdentityKey(policies[i])
		s.scanned = append(s.scanned, id)
		if err := s.failIdentities[id]; err != nil {
			results[&policies[i]] = reportcontrollerutils.ScanResult{Error: err}
			continue
		}
		var rules []engineapi.RuleResponse
		if !s.skipIdentities[id] {
			ruleName := "check"
			if policies[i].AsValidatingAdmissionPolicy() != nil || policies[i].AsMutatingAdmissionPolicy() != nil {
				ruleName = policies[i].GetName()
			}
			rules = []engineapi.RuleResponse{
				*engineapi.RuleFail(ruleName, engineapi.Validation, "rv="+policies[i].GetResourceVersion(), nil),
			}
		}
		resp := engineapi.EngineResponse{
			Resource: target,
			PolicyResponse: engineapi.PolicyResponse{
				Rules: rules,
			},
		}.WithPolicy(policies[i])
		results[&policies[i]] = reportcontrollerutils.ScanResult{EngineResponse: &resp}
	}
	return results
}

func (s *syntheticResultScanner) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := slices.Clone(s.scanned)
	slices.Sort(cp)
	return cp
}

func (s *syntheticResultScanner) reset() {
	s.mu.Lock()
	s.scanned = nil
	s.mu.Unlock()
}

func TestReconcile_OversizedCollisionAnnotationBoundedAndQuiescent(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevReportingCfg
	})

	// Max-length DNS-1123 namespace (63 chars) and policy names (63 chars) so 1,500 colliding
	// cluster/namespaced pairs exceed Kubernetes's 256 KiB total annotation limit in raw JSON
	// while their 1,500 shared policy labels remain well under any object size cap.
	maxNS := "ns-" + strings.Repeat("a", 56) + "-end"
	if len(maxNS) != 63 {
		t.Fatalf("expected 63-char namespace, got %d", len(maxNS))
	}
	const (
		cmName     = "oversized-collision-cm"
		cmUID      = "oversized-collision-cm-uid"
		pairCount  = 1500
		forceDelay = time.Hour
	)

	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": cmName, "namespace": maxNS},
	}}
	cmHash := reportutils.CalculateResourceHash(*cm)
	fldPath := field.NewPath("metadata", "annotations")

	type listerVariant struct {
		name    string
		useMeta bool
	}
	bothListers := []listerVariant{
		{name: "full_ReportInterface_in_lister", useMeta: false},
		{name: "PartialObjectMetadata_in_lister", useMeta: true},
	}

	make63CharPolicyName := func(idx int) string {
		name := fmt.Sprintf("pol-%04d-%s", idx, strings.Repeat("p", 54))
		if len(name) != 63 {
			t.Fatalf("expected 63-char policy name, got %d (%q)", len(name), name)
		}
		return name
	}

	buildCollidingPairs := func(count int, clusterRV, namespacedRV string) (
		[]*policiesv1beta1.ValidatingPolicy,
		[]*policiesv1beta1.NamespacedValidatingPolicy,
		[]engineapi.GenericPolicy,
	) {
		vpols := make([]*policiesv1beta1.ValidatingPolicy, count)
		nvpols := make([]*policiesv1beta1.NamespacedValidatingPolicy, count)
		generics := make([]engineapi.GenericPolicy, 0, count*2)
		for i := range count {
			pName := make63CharPolicyName(i)
			vp := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: pName, ResourceVersion: clusterRV},
			}
			nvp := &policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: pName, Namespace: maxNS, ResourceVersion: namespacedRV},
			}
			vpols[i] = vp
			nvpols[i] = nvp
			generics = append(generics, engineapi.NewValidatingPolicy(vp), engineapi.NewNamespacedValidatingPolicy(nvp))
		}
		return vpols, nvpols, generics
	}

	newOversizedHarness := func(
		t *testing.T,
		existingReport *reportsv1.EphemeralReport,
		useMeta bool,
		vpols []*policiesv1beta1.ValidatingPolicy,
		nvpols []*policiesv1beta1.NamespacedValidatingPolicy,
	) (
		*controller,
		*versionedfake.Clientset,
		cache.Indexer,
		cache.Indexer,
		*syntheticResultScanner,
		*int,
		*int,
	) {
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

		vpolIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, vp := range vpols {
			if err := vpolIdx.Add(vp); err != nil {
				t.Fatal(err)
			}
		}
		nvpolIdx := newTestPolicyIndexer()
		for _, nvp := range nvpols {
			if err := nvpolIdx.Add(nvp); err != nil {
				t.Fatal(err)
			}
		}
		nsIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		if err := nsIdx.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: maxNS}}); err != nil {
			t.Fatal(err)
		}
		celpolexIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		reportIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		if existingReport != nil {
			if useMeta {
				if err := reportIdx.Add(&metav1.PartialObjectMetadata{ObjectMeta: *existingReport.ObjectMeta.DeepCopy()}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := reportIdx.Add(existingReport.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}
		}

		var kyvernoClient *versionedfake.Clientset
		if existingReport != nil {
			kyvernoClient = versionedfake.NewSimpleClientset(existingReport.DeepCopy())
		} else {
			initialReport := &reportsv1.EphemeralReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cmUID,
					Namespace:       maxNS,
					ResourceVersion: "1",
					Annotations: map[string]string{
						reportutils.AnnotationResourceNamespace: maxNS,
						reportutils.AnnotationResourceName:      cmName,
					},
				},
			}
			kyvernoClient = versionedfake.NewSimpleClientset(initialReport)
		}
		var createCalls, updateCalls int
		kyvernoClient.PrependReactor("create", "ephemeralreports", func(k8stesting.Action) (bool, runtime.Object, error) {
			createCalls++
			return false, nil, nil
		})
		kyvernoClient.PrependReactor("update", "ephemeralreports", func(k8stesting.Action) (bool, runtime.Object, error) {
			updateCalls++
			return false, nil, nil
		})

		queue := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-oversized-collisions"},
		)
		t.Cleanup(queue.ShutDown)

		scanner := &syntheticResultScanner{
			skipIdentities: map[string]bool{},
			failIdentities: map[string]error{},
		}
		ctrl := &controller{
			client:        fakeClient,
			kyvernoClient: kyvernoClient,
			vpolLister:    policiesv1beta1listers.NewValidatingPolicyLister(vpolIdx),
			nvpolLister:   &countingNamespacedValidatingPolicyLister{indexer: nvpolIdx},
			nsLister:      corev1listers.NewNamespaceLister(nsIdx),
			celpolexListener: celengine.NewPolicyExceptionLister(
				policiesv1beta1listers.NewPolicyExceptionLister(celpolexIdx), "*",
			),
			bgscanrLister: cache.NewGenericLister(
				reportIdx,
				schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
			),
			metadataCache: &fakeMetadataCache{
				resource: reportresource.Resource{Name: cmName, Namespace: maxNS, Hash: cmHash},
				gvk:      schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
				gvr:      schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				exists:   true,
			},
			queue:         queue,
			forceDelay:    forceDelay,
			config:        config.NewDefaultConfiguration(false),
			eventGen:      noopEventGen{},
			policyReports: true,
			scanner:       scanner,
		}
		return ctrl, kyvernoClient, vpolIdx, nvpolIdx, scanner, &createCalls, &updateCalls
	}

	refreshOversizedLister := func(t *testing.T, ctrl *controller, stored *reportsv1.EphemeralReport, useMeta bool) {
		t.Helper()
		idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		if useMeta {
			if err := idx.Add(&metav1.PartialObjectMetadata{ObjectMeta: *stored.ObjectMeta.DeepCopy()}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := idx.Add(stored.DeepCopy()); err != nil {
				t.Fatal(err)
			}
		}
		ctrl.bgscanrLister = cache.NewGenericLister(
			idx,
			schema.GroupVersionResource{Group: "reports.kyverno.io", Version: "v1", Resource: "ephemeralreports"}.GroupResource(),
		)
	}

	assertValidAnnotations := func(t *testing.T, annotations map[string]string) int {
		t.Helper()
		if err := apimachineryvalidation.ValidateAnnotationsSize(annotations); err != nil {
			t.Fatalf("annotations exceeded TotalAnnotationSizeLimitB (%d): %v", apimachineryvalidation.TotalAnnotationSizeLimitB, err)
		}
		if errs := apimachineryvalidation.ValidateAnnotations(annotations, fldPath); len(errs) != 0 {
			t.Fatalf("ValidateAnnotations failed: %v", errs)
		}
		total := 0
		for k, v := range annotations {
			total += len(k) + len(v)
		}
		return total
	}

	assertHashedPolicyLabel := func(t *testing.T, val string) {
		t.Helper()
		const prefix = "kyv-sha256-"
		if !strings.HasPrefix(val, prefix) || len(val) != len(prefix)+32 {
			t.Fatalf("expected 43-char kyv-sha256-<32-hex> label digest, got %q (len=%d)", val, len(val))
		}
		if errs := apimachineryutilvalidation.IsValidLabelValue(val); len(errs) != 0 {
			t.Fatalf("expected valid Kubernetes label value for %q, got: %v", val, errs)
		}
	}

	t.Run("oversized_1500_max_length_colliding_pairs_bounded_within_256KiB_and_quiescent", func(t *testing.T) {
		vpols, nvpols, generics := buildCollidingPairs(pairCount, "100", "200")
		rawFull, err := json.Marshal(ambiguousPolicyIdentities(generics...))
		if err != nil {
			t.Fatal(err)
		}
		if len(rawFull) <= apimachineryvalidation.TotalAnnotationSizeLimitB {
			t.Fatalf("fixture must exceed 256 KiB unbounded, got %d bytes", len(rawFull))
		}

		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				ctrl, kyvernoClient, _, _, scanner, createCalls, updateCalls := newOversizedHarness(t, nil, lv.useMeta, vpols, nvpols)
				key := maxNS + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				if *updateCalls != 1 {
					t.Fatalf("expected 1 write on turn1, got create=%d update=%d", *createCalls, *updateCalls)
				}
				stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 report: %v", err)
				}
				totalBytes := assertValidAnnotations(t, stored1.Annotations)
				if totalBytes > apimachineryvalidation.TotalAnnotationSizeLimitB {
					t.Fatalf("expected total annotation bytes <= %d, got %d", apimachineryvalidation.TotalAnnotationSizeLimitB, totalBytes)
				}
				parsed := map[string]string{}
				if err := json.Unmarshal([]byte(stored1.Annotations[annotationPolicyVersions]), &parsed); err != nil {
					t.Fatalf("unmarshal policy-versions: %v", err)
				}
				digest, hasOverflow := parsed["_overflow"]
				if !hasOverflow || len(digest) != 64 {
					t.Fatalf("expected 64-hex _overflow digest in truncated annotation, got %q (present=%v)", digest, hasOverflow)
				}
				if len(parsed) <= 1 || len(parsed) >= pairCount*2 {
					t.Fatalf("expected non-empty truncated prefix plus _overflow, got %d entries", len(parsed))
				}
				if len(stored1.Spec.Results) != pairCount*2 {
					t.Fatalf("expected %d results on turn1, got %d", pairCount*2, len(stored1.Spec.Results))
				}

				refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
				scanner.reset()
				*createCalls = 0
				*updateCalls = 0

				_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics...)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if want2 || full2 {
					t.Fatalf("expected steady-state quiescence (false,false) after truncation, got (%v,%v)", want2, full2)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn2 reconcile: %v", err)
				}
				if gotScanned := scanner.snapshot(); len(gotScanned) != 0 {
					t.Fatalf("expected 0 scans on quiescent turn2, got %d", len(gotScanned))
				}
				if *createCalls != 0 || *updateCalls != 0 {
					t.Fatalf("expected 0 writes on quiescent turn2, got create=%d update=%d", *createCalls, *updateCalls)
				}
			})
		}
	})

	t.Run("overflowed_tail_rv_change_with_unchanged_shared_label_triggers_rescan_without_duplicates", func(t *testing.T) {
		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				vpols, nvpols, generics1 := buildCollidingPairs(pairCount, "100", "200")
				ctrl, kyvernoClient, vpolIdx, _, scanner, _, updateCalls := newOversizedHarness(t, nil, lv.useMeta, vpols, nvpols)
				key := maxNS + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 report: %v", err)
				}
				assertValidAnnotations(t, stored1.Annotations)

				parsed1 := map[string]string{}
				if err := json.Unmarshal([]byte(stored1.Annotations[annotationPolicyVersions]), &parsed1); err != nil {
					t.Fatalf("unmarshal turn1 policy-versions: %v", err)
				}
				tailIdx := pairCount - 1
				tailName := make63CharPolicyName(tailIdx)
				tailClusterID := reportutils.LabelPrefixValidatingPolicy + tailName
				tailNamespacedID := reportutils.LabelPrefixValidatingPolicy + maxNS + "/" + tailName
				if _, recorded := parsed1[tailClusterID]; recorded {
					t.Fatalf("expected %s to fall in the unrecorded overflow tail", tailClusterID)
				}
				if _, nsRecorded := parsed1[tailNamespacedID]; !nsRecorded {
					t.Fatalf("expected %s to sit in the recorded sorted prefix", tailNamespacedID)
				}
				sharedTailLabel := reportutils.LabelPrefixValidatingPolicy + tailName
				assertHashedPolicyLabel(t, stored1.Labels[sharedTailLabel])

				// Advance tail cluster policy RV from "100" to "200" (matching the namespaced RV "200");
				// both the shared label digest and the _overflow digest update.
				updatedTailCluster := vpols[tailIdx].DeepCopy()
				updatedTailCluster.ResourceVersion = "200"
				if err := vpolIdx.Update(updatedTailCluster); err != nil {
					t.Fatal(err)
				}
				vpols2 := slices.Clone(vpols)
				vpols2[tailIdx] = updatedTailCluster
				generics2 := make([]engineapi.GenericPolicy, 0, pairCount*2)
				for i := range pairCount {
					generics2 = append(generics2, engineapi.NewValidatingPolicy(vpols2[i]), engineapi.NewNamespacedValidatingPolicy(nvpols[i]))
				}

				refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
				scanner.reset()
				*updateCalls = 0

				_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics2...)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if !want2 || full2 {
					t.Fatalf("expected overflow tail RV change to trigger partial reconcile (true,false), got (%v,%v)", want2, full2)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn2 reconcile: %v", err)
				}
				scanned2 := scanner.snapshot()
				if !slices.Equal(scanned2, []string{tailClusterID}) {
					t.Fatalf("expected only the changed overflowed policy [%s] to be rescanned, got %d scans: %v", tailClusterID, len(scanned2), scanned2)
				}

				stored2, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn2 report: %v", err)
				}
				assertValidAnnotations(t, stored2.Annotations)
				assertHashedPolicyLabel(t, stored2.Labels[sharedTailLabel])
				if stored2.Labels[sharedTailLabel] == stored1.Labels[sharedTailLabel] {
					t.Fatalf("expected shared tail label digest to change after cluster policy RV update, stayed %q", stored2.Labels[sharedTailLabel])
				}
				if len(stored2.Spec.Results) != pairCount*2 {
					t.Fatalf("expected %d results without duplicates after overflow rescan, got %d", pairCount*2, len(stored2.Spec.Results))
				}
				var tailDescs []string
				for _, r := range stored2.Spec.Results {
					if r.Policy == tailName {
						tailDescs = append(tailDescs, r.Description)
					}
				}
				if !slices.Equal(tailDescs, []string{"rv=200"}) {
					t.Fatalf("expected updated single tail cluster result rv=200, got %v", tailDescs)
				}
				parsed2 := map[string]string{}
				if err := json.Unmarshal([]byte(stored2.Annotations[annotationPolicyVersions]), &parsed2); err != nil {
					t.Fatalf("unmarshal turn2 policy-versions: %v", err)
				}
				if parsed2["_overflow"] == "" || parsed2["_overflow"] == parsed1["_overflow"] {
					t.Fatalf("expected _overflow digest to update after tail RV change, before=%q after=%q", parsed1["_overflow"], parsed2["_overflow"])
				}
				_ = generics1

				refreshOversizedLister(t, ctrl, stored2, lv.useMeta)
				scanner.reset()
				*updateCalls = 0
				_, want3, full3, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics2...)
				if err != nil {
					t.Fatalf("turn3 needsReconcile: %v", err)
				}
				if want3 || full3 {
					t.Fatalf("expected turn3 quiescence (false,false), got (%v,%v)", want3, full3)
				}
			})
		}
	})

	t.Run("overflowed_tail_equal_rv_deletion_with_zero_stored_results_rescans_survivor_without_touching_unchanged_vap", func(t *testing.T) {
		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				vpols, nvpols, _ := buildCollidingPairs(pairCount, "100", "100")
				tailIdx := pairCount - 1
				tailName := make63CharPolicyName(tailIdx)
				vpols[tailIdx].ResourceVersion = "99"
				tailClusterID := reportutils.LabelPrefixValidatingPolicy + tailName
				tailNamespacedID := reportutils.LabelPrefixValidatingPolicy + maxNS + "/" + tailName

				keptVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "kept-unchanged-vap",
						ResourceVersion: "1",
						Labels:          map[string]string{kyverno.LabelEnableVAPReporting: "true"},
					},
				}
				keptVAPBind := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "kept-unchanged-vap-bind", ResourceVersion: "1"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        keptVAP.Name,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				}
				vapID := reportutils.LabelPrefixValidatingAdmissionPolicy + keptVAP.Name

				ctrl, kyvernoClient, vpolIdx, nvpolIdx, scanner, _, _ := newOversizedHarness(t, nil, lv.useMeta, vpols, nvpols)
				vapIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				if err := vapIdx.Add(keptVAP); err != nil {
					t.Fatal(err)
				}
				vapBindIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				if err := vapBindIdx.Add(keptVAPBind); err != nil {
					t.Fatal(err)
				}
				ctrl.vapLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIdx)
				ctrl.vapBindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindIdx)
				// Tail namespaced policy emits zero stored results (e.g. matchCondition skip) while still writing RV "100" to the shared label.
				scanner.skipIdentities[tailNamespacedID] = true

				key := maxNS + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 report: %v", err)
				}
				assertValidAnnotations(t, stored1.Annotations)

				parsed1 := map[string]string{}
				if err := json.Unmarshal([]byte(stored1.Annotations[annotationPolicyVersions]), &parsed1); err != nil {
					t.Fatalf("unmarshal turn1 policy-versions: %v", err)
				}
				if _, recorded := parsed1[tailClusterID]; recorded {
					t.Fatalf("expected %s to be unrecorded in overflow tail", tailClusterID)
				}
				sharedTailLabel := reportutils.LabelPrefixValidatingPolicy + tailName
				assertHashedPolicyLabel(t, stored1.Labels[sharedTailLabel])

				// Delete the overflowed namespaced peer (which left zero stored results) and advance the
				// surviving cluster policy RV from "99" to "100" so the shared label stays "100".
				if err := nvpolIdx.Delete(nvpols[tailIdx]); err != nil {
					t.Fatal(err)
				}
				updatedTailCluster := vpols[tailIdx].DeepCopy()
				updatedTailCluster.ResourceVersion = "100"
				if err := vpolIdx.Update(updatedTailCluster); err != nil {
					t.Fatal(err)
				}
				generics2 := make([]engineapi.GenericPolicy, 0, pairCount*2)
				for i := range pairCount {
					if i == tailIdx {
						generics2 = append(generics2, engineapi.NewValidatingPolicy(updatedTailCluster))
						continue
					}
					generics2 = append(generics2, engineapi.NewValidatingPolicy(vpols[i]), engineapi.NewNamespacedValidatingPolicy(nvpols[i]))
				}
				generics2 = append(generics2, engineapi.NewValidatingAdmissionPolicy(keptVAP))

				refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
				scanner.reset()
				scanner.failIdentities[vapID] = errInjectedScan

				_, want2, full2, err := ctrl.needsReconcile(
					maxNS, cmUID, cmHash,
					[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*keptVAPBind},
					nil,
					generics2...,
				)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if !want2 || full2 {
					t.Fatalf("expected overflow tail deletion to trigger partial reconcile (true,false), got (%v,%v)", want2, full2)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn2 reconcile must not rescan unchanged VAP: %v", err)
				}
				scanned2 := scanner.snapshot()
				if !slices.Equal(scanned2, []string{tailClusterID}) {
					t.Fatalf("expected only surviving overflow tail cluster policy %s to be rescanned, got %d scans: %v", tailClusterID, len(scanned2), scanned2)
				}

				stored2, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn2 report: %v", err)
				}
				assertValidAnnotations(t, stored2.Annotations)
				if stored2.Labels[sharedTailLabel] != "100" {
					t.Fatalf("expected non-colliding survivor label to revert to plain RV 100, got %q", stored2.Labels[sharedTailLabel])
				}
				var tailDescs []string
				for _, r := range stored2.Spec.Results {
					if r.Policy == tailName {
						tailDescs = append(tailDescs, r.Description)
					}
				}
				if !slices.Equal(tailDescs, []string{"rv=100"}) {
					t.Fatalf("expected surviving tail cluster policy refreshed to rv=100 without duplicates, got %v", tailDescs)
				}
				parsed2 := map[string]string{}
				if err := json.Unmarshal([]byte(stored2.Annotations[annotationPolicyVersions]), &parsed2); err != nil {
					t.Fatalf("unmarshal turn2 policy-versions: %v", err)
				}
				if parsed2["_overflow"] == "" || parsed2["_overflow"] == parsed1["_overflow"] {
					t.Fatalf("expected _overflow digest to change when overflowed policy is deleted, before=%q after=%q", parsed1["_overflow"], parsed2["_overflow"])
				}

				refreshOversizedLister(t, ctrl, stored2, lv.useMeta)
				_, want3, full3, err := ctrl.needsReconcile(
					maxNS, cmUID, cmHash,
					[]admissionregistrationv1.ValidatingAdmissionPolicyBinding{*keptVAPBind},
					nil,
					generics2...,
				)
				if err != nil {
					t.Fatalf("turn3 needsReconcile: %v", err)
				}
				if want3 || full3 {
					t.Fatalf("expected turn3 quiescence (false,false), got (%v,%v)", want3, full3)
				}
			})
		}
	})

	t.Run("preexisting_user_annotations_exhausting_256KiB_budget_degrade_safely_and_quiesce", func(t *testing.T) {
		clusterPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "shared-budget-pol", ResourceVersion: "10"},
		}
		tenantPol := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "shared-budget-pol", Namespace: maxNS, ResourceVersion: "20"},
		}
		unchangedClusterPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "unchanged-budget-pair", ResourceVersion: "30"},
		}
		unchangedTenantPol := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "unchanged-budget-pair", Namespace: maxNS, ResourceVersion: "40"},
		}
		soloPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "unchanged-budget-solo", ResourceVersion: "50"},
		}
		generics := []engineapi.GenericPolicy{
			engineapi.NewValidatingPolicy(clusterPol),
			engineapi.NewValidatingPolicy(unchangedClusterPol),
			engineapi.NewValidatingPolicy(soloPol),
			engineapi.NewNamespacedValidatingPolicy(tenantPol),
			engineapi.NewNamespacedValidatingPolicy(unchangedTenantPol),
		}
		sharedLabel := reportutils.PolicyLabel(generics[0])
		unchangedPairLabel := reportutils.PolicyLabel(generics[1])
		soloLabel := reportutils.PolicyLabel(generics[2])
		clusterID := reportutils.LabelPrefixValidatingPolicy + clusterPol.Name
		tenantID := reportutils.LabelPrefixValidatingPolicy + maxNS + "/" + tenantPol.Name

		t.Run("already_at_or_above_256KiB_without_policy_versions_tracks_same_name_changes_via_label_digest_and_quiesces", func(t *testing.T) {
			for _, lv := range bothListers {
				t.Run(lv.name, func(t *testing.T) {
					nowStr := time.Now().Format(time.RFC3339)
					const userKey = "user.example.io/preexisting-payload"
					// Consume the entire 256 KiB budget before policy-versions is considered.
					payloadLen := apimachineryvalidation.TotalAnnotationSizeLimitB - len(annotationLastScanTime) - len(nowStr) - len(userKey)
					existingReport := &reportsv1.EphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            cmUID,
							Namespace:       maxNS,
							ResourceVersion: "10",
							Labels: map[string]string{
								reportutils.LabelResourceHash: cmHash,
								sharedLabel:                   "20",
								unchangedPairLabel:            "40",
								soloLabel:                     "50",
							},
							Annotations: map[string]string{
								annotationLastScanTime: nowStr,
								userKey:                strings.Repeat("x", payloadLen),
							},
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: []openreportsv1alpha1.ReportResult{
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      clusterPol.Name,
									Result:      openreports.StatusFail,
									Description: "rv=10",
								},
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      maxNS + "/" + tenantPol.Name,
									Result:      openreports.StatusFail,
									Description: "rv=20",
								},
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      unchangedClusterPol.Name,
									Result:      openreports.StatusFail,
									Description: "rv=30",
								},
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      maxNS + "/" + unchangedTenantPol.Name,
									Result:      openreports.StatusFail,
									Description: "rv=40",
								},
								{
									Source:      reportutils.SourceValidatingPolicy,
									Policy:      soloPol.Name,
									Result:      openreports.StatusFail,
									Description: "rv=50",
								},
							},
						},
					}
					assertValidAnnotations(t, existingReport.Annotations)

					ctrl, kyvernoClient, vpolIdx, nvpolIdx, scanner, _, updateCalls := newOversizedHarness(
						t,
						existingReport,
						lv.useMeta,
						[]*policiesv1beta1.ValidatingPolicy{clusterPol, unchangedClusterPol, soloPol},
						[]*policiesv1beta1.NamespacedValidatingPolicy{tenantPol, unchangedTenantPol},
					)
					// Tenant policy produces zero new stored results on rescan so later deletion also exercises 0-result peer removal.
					scanner.skipIdentities[tenantID] = true
					key := maxNS + "/" + cmUID

					// Turn 1: existing report carries plain RVs on shared labels without policy-versions; one partial
					// reconcile upgrades colliding shared labels to kyv-sha256- digests without adding policy-versions.
					_, want1, full1, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics...)
					if err != nil {
						t.Fatalf("turn1 needsReconcile: %v", err)
					}
					if !want1 || full1 {
						t.Fatalf("expected one partial reconcile (true,false) to upgrade unhashed shared labels under exhausted budget, got (%v,%v)", want1, full1)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
						t.Fatalf("turn1 reconcile: %v", err)
					}
					stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get turn1 report: %v", err)
					}
					assertValidAnnotations(t, stored1.Annotations)
					if _, present := stored1.Annotations[annotationPolicyVersions]; present {
						t.Fatalf("expected %s omitted when user annotations exhaust 256 KiB", annotationPolicyVersions)
					}
					assertHashedPolicyLabel(t, stored1.Labels[sharedLabel])
					assertHashedPolicyLabel(t, stored1.Labels[unchangedPairLabel])
					if stored1.Labels[soloLabel] != "50" {
						t.Fatalf("expected non-colliding label to keep plain RV 50, got %q", stored1.Labels[soloLabel])
					}

					// Turn 2: steady-state quiescence with 0 bytes left for policy-versions.
					refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
					scanner.reset()
					*updateCalls = 0
					_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics...)
					if err != nil {
						t.Fatalf("turn2 needsReconcile: %v", err)
					}
					if want2 || full2 {
						t.Fatalf("expected quiescence (false,false) once shared labels carry digests, got (%v,%v)", want2, full2)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
						t.Fatalf("turn2 reconcile: %v", err)
					}
					if *updateCalls != 0 || len(scanner.snapshot()) != 0 {
						t.Fatalf("expected 0 updates and 0 scans on quiescent turn2, got update=%d scans=%v", *updateCalls, scanner.snapshot())
					}

					// Turn 3: cluster policy RV advances from "10" to "20" (equal to tenantPol RV "20", where a plain
					// last-write-wins shared label would not have changed); digest change triggers partial reconcile
					// and rescans only shared-budget-pol while unchangedPair and solo have 0 scans.
					nextCluster := clusterPol.DeepCopy()
					nextCluster.ResourceVersion = "20"
					if err := vpolIdx.Update(nextCluster); err != nil {
						t.Fatal(err)
					}
					generics3 := []engineapi.GenericPolicy{
						engineapi.NewValidatingPolicy(nextCluster),
						engineapi.NewValidatingPolicy(unchangedClusterPol),
						engineapi.NewValidatingPolicy(soloPol),
						engineapi.NewNamespacedValidatingPolicy(tenantPol),
						engineapi.NewNamespacedValidatingPolicy(unchangedTenantPol),
					}
					_, want3, full3, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics3...)
					if err != nil {
						t.Fatalf("turn3 needsReconcile: %v", err)
					}
					if !want3 || full3 {
						t.Fatalf("expected cluster policy RV change under exhausted annotation budget to trigger partial reconcile (true,false), got (%v,%v)", want3, full3)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
						t.Fatalf("turn3 reconcile: %v", err)
					}
					wantScanned3 := []string{tenantID, clusterID}
					slices.Sort(wantScanned3)
					if gotScanned3 := scanner.snapshot(); !slices.Equal(gotScanned3, wantScanned3) {
						t.Fatalf("expected only changed colliding pair %v rescanned, got %v", wantScanned3, gotScanned3)
					}
					stored3, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get turn3 report: %v", err)
					}
					assertValidAnnotations(t, stored3.Annotations)
					if _, present := stored3.Annotations[annotationPolicyVersions]; present {
						t.Fatalf("expected %s omitted when user annotations exhaust 256 KiB", annotationPolicyVersions)
					}
					assertHashedPolicyLabel(t, stored3.Labels[sharedLabel])
					if stored3.Labels[sharedLabel] == stored1.Labels[sharedLabel] {
						t.Fatalf("expected shared label digest to change on cluster RV advance, stayed %q", stored3.Labels[sharedLabel])
					}
					var clusterDescs []string
					for _, r := range stored3.Spec.Results {
						if r.Policy == clusterPol.Name {
							clusterDescs = append(clusterDescs, r.Description)
						}
					}
					if !slices.Equal(clusterDescs, []string{"rv=20"}) {
						t.Fatalf("expected cluster result updated to rv=20 without duplicates, got %v", clusterDescs)
					}

					// Turn 4: quiescence after cluster RV change under exhausted budget.
					refreshOversizedLister(t, ctrl, stored3, lv.useMeta)
					scanner.reset()
					*updateCalls = 0
					_, want4, full4, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics3...)
					if err != nil {
						t.Fatalf("turn4 needsReconcile: %v", err)
					}
					if want4 || full4 {
						t.Fatalf("expected turn4 quiescence (false,false), got (%v,%v)", want4, full4)
					}

					// Turn 5: delete 0-result namespaced peer under exhausted budget; shared label reverts to plain RV "20"
					// and surviving cluster policy is rescanned once without touching unchangedPair or solo.
					if err := nvpolIdx.Delete(tenantPol); err != nil {
						t.Fatal(err)
					}
					generics5 := []engineapi.GenericPolicy{
						engineapi.NewValidatingPolicy(nextCluster),
						engineapi.NewValidatingPolicy(unchangedClusterPol),
						engineapi.NewValidatingPolicy(soloPol),
						engineapi.NewNamespacedValidatingPolicy(unchangedTenantPol),
					}
					_, want5, full5, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics5...)
					if err != nil {
						t.Fatalf("turn5 needsReconcile: %v", err)
					}
					if !want5 || full5 {
						t.Fatalf("expected peer deletion under exhausted budget to trigger partial reconcile (true,false), got (%v,%v)", want5, full5)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
						t.Fatalf("turn5 reconcile: %v", err)
					}
					if gotScanned5 := scanner.snapshot(); !slices.Equal(gotScanned5, []string{clusterID}) {
						t.Fatalf("expected only surviving cluster policy %s rescanned on peer deletion, got %v", clusterID, gotScanned5)
					}
					stored5, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get turn5 report: %v", err)
					}
					assertValidAnnotations(t, stored5.Annotations)
					if stored5.Labels[sharedLabel] != "20" {
						t.Fatalf("expected non-colliding survivor label to revert to plain RV 20, got %q", stored5.Labels[sharedLabel])
					}
					refreshOversizedLister(t, ctrl, stored5, lv.useMeta)
					_, want6, full6, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics5...)
					if err != nil {
						t.Fatalf("turn6 needsReconcile: %v", err)
					}
					if want6 || full6 {
						t.Fatalf("expected turn6 quiescence (false,false), got (%v,%v)", want6, full6)
					}
				})
			}
		})

		t.Run("insufficient_budget_for_overflow_digest_strips_stale_policy_versions_once_then_quiesces", func(t *testing.T) {
			genericsPair := []engineapi.GenericPolicy{
				engineapi.NewValidatingPolicy(clusterPol),
				engineapi.NewNamespacedValidatingPolicy(tenantPol),
			}
			for _, lv := range bothListers {
				t.Run(lv.name, func(t *testing.T) {
					nowStr := time.Now().Format(time.RFC3339)
					const userKey = "user.example.io/near-limit-payload"
					// Leave 40 bytes for the policy-versions value: "{}" (2 B) fits, but neither the full colliding map nor _overflow (80 B) fits.
					payloadLen := apimachineryvalidation.TotalAnnotationSizeLimitB - len(annotationLastScanTime) - len(nowStr) - len(userKey) - len(annotationPolicyVersions) - 40
					existingReport := &reportsv1.EphemeralReport{
						ObjectMeta: metav1.ObjectMeta{
							Name:            cmUID,
							Namespace:       maxNS,
							ResourceVersion: "10",
							Labels: map[string]string{
								reportutils.LabelResourceHash: cmHash,
								sharedLabel:                   "20",
							},
							Annotations: map[string]string{
								annotationLastScanTime:   nowStr,
								userKey:                  strings.Repeat("y", payloadLen),
								annotationPolicyVersions: "{}",
							},
						},
						Spec: reportsv1.EphemeralReportSpec{
							Results: []openreportsv1alpha1.ReportResult{{
								Source:      reportutils.SourceValidatingPolicy,
								Policy:      clusterPol.Name,
								Result:      openreports.StatusFail,
								Description: "rv=10",
							}},
						},
					}
					assertValidAnnotations(t, existingReport.Annotations)

					ctrl, kyvernoClient, _, _, scanner, _, updateCalls := newOversizedHarness(
						t,
						existingReport,
						lv.useMeta,
						[]*policiesv1beta1.ValidatingPolicy{clusterPol},
						[]*policiesv1beta1.NamespacedValidatingPolicy{tenantPol},
					)
					key := maxNS + "/" + cmUID

					_, want1, full1, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, genericsPair...)
					if err != nil {
						t.Fatalf("turn1 needsReconcile: %v", err)
					}
					if !want1 || full1 {
						t.Fatalf("expected one partial reconcile (true,false) to strip stale policy-versions under 40B budget, got (%v,%v)", want1, full1)
					}
					if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
						t.Fatalf("turn1 reconcile: %v", err)
					}
					stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
					if err != nil {
						t.Fatalf("get turn1 report: %v", err)
					}
					assertValidAnnotations(t, stored1.Annotations)
					if _, present := stored1.Annotations[annotationPolicyVersions]; present {
						t.Fatalf("expected %s stripped when colliding state cannot fit 40B value budget", annotationPolicyVersions)
					}
					assertHashedPolicyLabel(t, stored1.Labels[sharedLabel])

					refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
					scanner.reset()
					*updateCalls = 0
					_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, genericsPair...)
					if err != nil {
						t.Fatalf("turn2 needsReconcile: %v", err)
					}
					if want2 || full2 {
						t.Fatalf("expected turn2 quiescence (false,false) after stripping policy-versions, got (%v,%v)", want2, full2)
					}
				})
			}
		})
	})

	t.Run("full_reconcile_stamps_last_scan_time_before_computing_remaining_annotation_budget", func(t *testing.T) {
		clusterPol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "stamp-order-pol", ResourceVersion: "1"},
		}
		tenantPol := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "stamp-order-pol", Namespace: maxNS, ResourceVersion: "2"},
		}
		generics := []engineapi.GenericPolicy{
			engineapi.NewValidatingPolicy(clusterPol),
			engineapi.NewNamespacedValidatingPolicy(tenantPol),
		}
		const sentinelValueBytes = 80 // len(`{"_overflow":"<64-hex>"}`)
		const userKey = "user.example.io/tight-budget"
		// Leave 80 bytes for policy-versions ONLY if last-scan-time were forgotten; once last-scan-time is stamped,
		// not even the 80-byte _overflow sentinel fits, so policy-versions must be omitted while the shared label
		// receives a kyv-sha256- digest and the next tick stays quiescent.
		payloadLen := apimachineryvalidation.TotalAnnotationSizeLimitB - len(userKey) - len(annotationPolicyVersions) - sentinelValueBytes
		existingWithoutScanTime := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cmUID,
				Namespace:       maxNS,
				ResourceVersion: "10",
				Labels:          map[string]string{reportutils.LabelResourceHash: cmHash},
				Annotations: map[string]string{
					userKey: strings.Repeat("z", payloadLen),
				},
			},
		}

		ctrl, kyvernoClient, _, _, scanner, _, updateCalls := newOversizedHarness(
			t,
			existingWithoutScanTime,
			false,
			[]*policiesv1beta1.ValidatingPolicy{clusterPol},
			[]*policiesv1beta1.NamespacedValidatingPolicy{tenantPol},
		)
		key := maxNS + "/" + cmUID
		if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
			t.Fatalf("full reconcile without last-scan-time: %v", err)
		}
		stored, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get stored report: %v", err)
		}
		assertValidAnnotations(t, stored.Annotations)
		if stored.Annotations[annotationLastScanTime] == "" {
			t.Fatalf("expected %s to be stamped", annotationLastScanTime)
		}
		if _, present := stored.Annotations[annotationPolicyVersions]; present {
			t.Fatalf("expected %s omitted once stamped last-scan-time consumes remaining budget", annotationPolicyVersions)
		}
		assertHashedPolicyLabel(t, stored.Labels[reportutils.PolicyLabel(generics[0])])

		// Immediately check steady-state quiescence so there is zero oscillation at the exact 256 KiB boundary.
		refreshOversizedLister(t, ctrl, stored, false)
		scanner.reset()
		*updateCalls = 0
		_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics...)
		if err != nil {
			t.Fatalf("turn2 needsReconcile at exact 256 KiB boundary: %v", err)
		}
		if want2 || full2 {
			t.Fatalf("expected immediate quiescence (false,false) at exact 256 KiB boundary, got (%v,%v)", want2, full2)
		}
		if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
			t.Fatalf("turn2 reconcile: %v", err)
		}
		if *updateCalls != 0 || len(scanner.snapshot()) != 0 {
			t.Fatalf("expected 0 writes and 0 scans on turn2, got updates=%d scans=%v", *updateCalls, scanner.snapshot())
		}
	})

	t.Run("oversized_json_is_byte_identical_across_repeated_reconciles_with_reordered_policies", func(t *testing.T) {
		vpolsFwd, nvpolsFwd, _ := buildCollidingPairs(pairCount, "100", "200")
		vpolsRev := slices.Clone(vpolsFwd)
		slices.Reverse(vpolsRev)
		nvpolsRev := slices.Clone(nvpolsFwd)
		slices.Reverse(nvpolsRev)

		ctrlA, clientA, _, _, _, _, _ := newOversizedHarness(t, nil, true, vpolsFwd, nvpolsFwd)
		key := maxNS + "/" + cmUID
		if err := ctrlA.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
			t.Fatalf("forward reconcile: %v", err)
		}
		storedA, err := clientA.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get forward report: %v", err)
		}
		assertValidAnnotations(t, storedA.Annotations)

		ctrlB, clientB, _, _, _, _, _ := newOversizedHarness(t, nil, true, vpolsRev, nvpolsRev)
		if err := ctrlB.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
			t.Fatalf("reverse reconcile: %v", err)
		}
		storedB, err := clientB.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get reverse report: %v", err)
		}
		assertValidAnnotations(t, storedB.Annotations)

		rawA := storedA.Annotations[annotationPolicyVersions]
		rawB := storedB.Annotations[annotationPolicyVersions]
		if rawA != rawB {
			t.Fatalf("expected byte-identical policy-versions JSON across calls with same set, lenA=%d lenB=%d", len(rawA), len(rawB))
		}
		parsedA := map[string]string{}
		if err := json.Unmarshal([]byte(rawA), &parsedA); err != nil {
			t.Fatalf("unmarshal forward policy-versions: %v", err)
		}
		if len(parsedA["_overflow"]) != 64 || len(parsedA) <= 1 || len(parsedA) >= pairCount*2 {
			t.Fatalf("expected truncated prefix with 64-hex _overflow digest, got entries=%d overflow=%q", len(parsedA), parsedA["_overflow"])
		}

		// Repeat across 6 independent reconciles (each builds a fresh Go map with a new hash seed)
		// and verify malformed _overflow triggers reconciliation rather than matching as a policy key.
		for trial := range 6 {
			vpolsTrial := slices.Clone(vpolsFwd)
			nvpolsTrial := slices.Clone(nvpolsFwd)
			if trial%2 == 1 {
				slices.Reverse(vpolsTrial)
				slices.Reverse(nvpolsTrial)
			}
			ctrlT, clientT, _, _, _, _, _ := newOversizedHarness(t, nil, true, vpolsTrial, nvpolsTrial)
			if err := ctrlT.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
				t.Fatalf("trial %d reconcile: %v", trial, err)
			}
			storedT, err := clientT.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("trial %d get report: %v", trial, err)
			}
			if got := storedT.Annotations[annotationPolicyVersions]; got != rawA {
				t.Fatalf("trial %d produced different policy-versions JSON", trial)
			}
			if !maps.Equal(storedT.Labels, storedA.Labels) {
				t.Fatalf("trial %d produced different policy labels across map seeds", trial)
			}
		}

		corruptOverflow := storedA.DeepCopy()
		corruptOverflow.Annotations[annotationPolicyVersions] = `{"_overflow":"not-valid-hex"}`
		refreshOversizedLister(t, ctrlA, corruptOverflow, false)
		_, _, genericsAll := buildCollidingPairs(pairCount, "100", "200")
		_, wantCorrupt, fullCorrupt, err := ctrlA.needsReconcile(maxNS, cmUID, cmHash, nil, nil, genericsAll...)
		if err != nil {
			t.Fatalf("corrupt _overflow needsReconcile: %v", err)
		}
		if !wantCorrupt || fullCorrupt {
			t.Fatalf("expected malformed _overflow to trigger partial reconcile (true,false), got (%v,%v)", wantCorrupt, fullCorrupt)
		}
	})

	t.Run("overflow_active_new_policy_sorting_before_recorded_prefix_at_matching_shared_label_rv_rescans_without_touching_recorded_prefix", func(t *testing.T) {
		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				vpols, nvpols, _ := buildCollidingPairs(pairCount, "100", "200")
				earlyName := "aaa-0000-" + strings.Repeat("a", 54)
				if len(earlyName) != 63 {
					t.Fatalf("expected 63-char early policy name, got %d", len(earlyName))
				}
				earlyNamespaced := &policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: earlyName, Namespace: maxNS, ResourceVersion: "200"},
				}
				earlyClusterID := reportutils.LabelPrefixValidatingPolicy + earlyName
				earlyNamespacedID := reportutils.LabelPrefixValidatingPolicy + maxNS + "/" + earlyName

				nvpolsTurn1 := append(slices.Clone(nvpols), earlyNamespaced)
				ctrl, kyvernoClient, vpolIdx, _, scanner, _, _ := newOversizedHarness(t, nil, lv.useMeta, vpols, nvpolsTurn1)
				// Early namespaced policy emits zero stored results while writing RV "200" to the shared label.
				scanner.skipIdentities[earlyNamespacedID] = true

				key := maxNS + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 report: %v", err)
				}
				assertValidAnnotations(t, stored1.Annotations)

				parsed1 := map[string]string{}
				if err := json.Unmarshal([]byte(stored1.Annotations[annotationPolicyVersions]), &parsed1); err != nil {
					t.Fatalf("unmarshal turn1 policy-versions: %v", err)
				}
				var maxRecorded string
				for id := range parsed1 {
					if id != "_overflow" && id > maxRecorded {
						maxRecorded = id
					}
				}
				if !(earlyClusterID < maxRecorded) {
					t.Fatalf("expected %s to sort lexicographically before maxRecorded %s", earlyClusterID, maxRecorded)
				}
				if _, recorded := parsed1[earlyClusterID]; recorded {
					t.Fatalf("expected %s not to be recorded on turn1", earlyClusterID)
				}

				// Add colliding earlyCluster alongside earlyNamespaced at the same RV "200" so the shared
				// label remains "200" while earlyClusterID < maxRecorded pushes one prefix pair into _overflow.
				earlyCluster := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: earlyName, ResourceVersion: "200"},
				}
				if err := vpolIdx.Add(earlyCluster); err != nil {
					t.Fatal(err)
				}

				generics2 := make([]engineapi.GenericPolicy, 0, pairCount*2+2)
				generics2 = append(generics2, engineapi.NewValidatingPolicy(earlyCluster))
				for i := range pairCount {
					generics2 = append(generics2, engineapi.NewValidatingPolicy(vpols[i]), engineapi.NewNamespacedValidatingPolicy(nvpols[i]))
				}
				generics2 = append(generics2, engineapi.NewNamespacedValidatingPolicy(earlyNamespaced))

				refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
				scanner.reset()

				_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics2...)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if !want2 || full2 {
					t.Fatalf("expected partial reconcile (true,false), got (%v,%v)", want2, full2)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn2 reconcile: %v", err)
				}
				scanned2 := scanner.snapshot()
				wantScanned2 := []string{earlyNamespacedID, earlyClusterID}
				slices.Sort(wantScanned2)
				if !slices.Equal(scanned2, wantScanned2) {
					t.Fatalf("expected only newly colliding early pair %v (< maxRecorded %s) scanned, got %d scans: %v", wantScanned2, maxRecorded, len(scanned2), scanned2)
				}

				stored2, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn2 report: %v", err)
				}
				assertValidAnnotations(t, stored2.Annotations)
				var earlyDescs []string
				for _, r := range stored2.Spec.Results {
					if r.Policy == earlyName {
						earlyDescs = append(earlyDescs, r.Description)
					}
				}
				if !slices.Equal(earlyDescs, []string{"rv=200"}) {
					t.Fatalf("expected fresh result rv=200 for %s, got %v", earlyName, earlyDescs)
				}

				refreshOversizedLister(t, ctrl, stored2, lv.useMeta)
				_, want3, full3, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics2...)
				if err != nil {
					t.Fatalf("turn3 needsReconcile: %v", err)
				}
				if want3 || full3 {
					t.Fatalf("expected turn3 quiescence (false,false), got (%v,%v)", want3, full3)
				}

				// Delete earlyCluster so the displaced boundary pair shifts back up from _overflow into the
				// recorded prefix with 0 rescans (its stored kyv-sha256- label digest still matches).
				if err := vpolIdx.Delete(earlyCluster); err != nil {
					t.Fatal(err)
				}
				generics4 := make([]engineapi.GenericPolicy, 0, pairCount*2+1)
				for i := range pairCount {
					generics4 = append(generics4, engineapi.NewValidatingPolicy(vpols[i]), engineapi.NewNamespacedValidatingPolicy(nvpols[i]))
				}
				generics4 = append(generics4, engineapi.NewNamespacedValidatingPolicy(earlyNamespaced))
				scanner.reset()
				_, want4, full4, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics4...)
				if err != nil {
					t.Fatalf("turn4 needsReconcile: %v", err)
				}
				if !want4 || full4 {
					t.Fatalf("expected earlyCluster deletion to trigger partial reconcile (true,false), got (%v,%v)", want4, full4)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn4 reconcile: %v", err)
				}
				if gotScanned4 := scanner.snapshot(); len(gotScanned4) != 0 {
					t.Fatalf("expected 0 rescans when displaced pair shifts back from _overflow into prefix, got %v", gotScanned4)
				}
				stored4, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn4 report: %v", err)
				}
				assertValidAnnotations(t, stored4.Annotations)
				refreshOversizedLister(t, ctrl, stored4, lv.useMeta)
				_, want5, full5, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics4...)
				if err != nil {
					t.Fatalf("turn5 needsReconcile: %v", err)
				}
				if want5 || full5 {
					t.Fatalf("expected turn5 quiescence (false,false), got (%v,%v)", want5, full5)
				}
			})
		}
	})

	t.Run("tight_budget_fitting_only_overflow_sentinel_with_zero_explicit_keys_quiesces_and_rescans_on_change", func(t *testing.T) {
		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				pName := make63CharPolicyName(0)
				clusterPol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: pName, ResourceVersion: "100"},
				}
				tenantPol := &policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: pName, Namespace: maxNS, ResourceVersion: "200"},
				}
				generics1 := []engineapi.GenericPolicy{
					engineapi.NewValidatingPolicy(clusterPol),
					engineapi.NewNamespacedValidatingPolicy(tenantPol),
				}
				sharedLabel := reportutils.PolicyLabel(generics1[0])

				nowStr := time.Now().Format(time.RFC3339)
				const userKey = "user.example.io/sentinel-only-budget"
				// Leave 100 bytes for the policy-versions value: {"_overflow":"<64-hex>"} (80 B) fits,
				// while adding even one 63-char colliding identity (>85 B extra) does not fit.
				payloadLen := apimachineryvalidation.TotalAnnotationSizeLimitB - len(annotationLastScanTime) - len(nowStr) - len(userKey) - len(annotationPolicyVersions) - 100
				existingReport := &reportsv1.EphemeralReport{
					ObjectMeta: metav1.ObjectMeta{
						Name:            cmUID,
						Namespace:       maxNS,
						ResourceVersion: "10",
						Labels: map[string]string{
							reportutils.LabelResourceHash: cmHash,
							sharedLabel:                   "200",
						},
						Annotations: map[string]string{
							annotationLastScanTime: nowStr,
							userKey:                strings.Repeat("s", payloadLen),
						},
					},
				}

				ctrl, kyvernoClient, vpolIdx, _, scanner, _, updateCalls := newOversizedHarness(
					t,
					existingReport,
					lv.useMeta,
					[]*policiesv1beta1.ValidatingPolicy{clusterPol},
					[]*policiesv1beta1.NamespacedValidatingPolicy{tenantPol},
				)
				key := maxNS + "/" + cmUID

				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 report: %v", err)
				}
				assertValidAnnotations(t, stored1.Annotations)

				parsed1 := map[string]string{}
				if err := json.Unmarshal([]byte(stored1.Annotations[annotationPolicyVersions]), &parsed1); err != nil {
					t.Fatalf("unmarshal turn1 policy-versions: %v", err)
				}
				if len(parsed1) != 1 || len(parsed1["_overflow"]) != 64 {
					t.Fatalf("expected sentinel-only JSON with 0 explicit keys and 64-hex _overflow, got %v", parsed1)
				}

				// Turn 2: steady-state quiescence with 0 explicit keys.
				refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
				scanner.reset()
				*updateCalls = 0
				_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics1...)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if want2 || full2 {
					t.Fatalf("expected turn2 quiescence (false,false) for sentinel-only annotation, got (%v,%v)", want2, full2)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn2 reconcile: %v", err)
				}
				if len(scanner.snapshot()) != 0 || *updateCalls != 0 {
					t.Fatalf("expected 0 scans and 0 updates on quiescent turn2, got scans=%v updates=%d", scanner.snapshot(), *updateCalls)
				}

				// Turn 3: cluster policy advances "100" -> "200" (shared label stays "200"); digest change triggers rescan.
				nextCluster := clusterPol.DeepCopy()
				nextCluster.ResourceVersion = "200"
				if err := vpolIdx.Update(nextCluster); err != nil {
					t.Fatal(err)
				}
				generics3 := []engineapi.GenericPolicy{
					engineapi.NewValidatingPolicy(nextCluster),
					engineapi.NewNamespacedValidatingPolicy(tenantPol),
				}
				_, want3, full3, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics3...)
				if err != nil {
					t.Fatalf("turn3 needsReconcile: %v", err)
				}
				if !want3 || full3 {
					t.Fatalf("expected sentinel-only digest change to trigger partial reconcile (true,false), got (%v,%v)", want3, full3)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn3 reconcile: %v", err)
				}
				stored3, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn3 report: %v", err)
				}
				assertValidAnnotations(t, stored3.Annotations)
				if len(stored3.Spec.Results) != 2 {
					t.Fatalf("expected 2 results without duplicates after sentinel-only rescan, got %d", len(stored3.Spec.Results))
				}

				refreshOversizedLister(t, ctrl, stored3, lv.useMeta)
				_, want4, full4, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics3...)
				if err != nil {
					t.Fatalf("turn4 needsReconcile: %v", err)
				}
				if want4 || full4 {
					t.Fatalf("expected turn4 quiescence (false,false), got (%v,%v)", want4, full4)
				}
			})
		}
	})

	t.Run("overflow_active_partial_reconcile_does_not_rescan_unchanged_non_colliding_cel_or_unchanged_overflowed_pairs", func(t *testing.T) {
		for _, lv := range bothListers {
			t.Run(lv.name, func(t *testing.T) {
				vpols, nvpols, _ := buildCollidingPairs(pairCount, "100", "200")
				stayPol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "zzz-unique-cel-stay", ResourceVersion: "1"},
				}
				bumpPol := &policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "zzz-unique-cel-bump", ResourceVersion: "1"},
				}
				stayID := reportutils.LabelPrefixValidatingPolicy + stayPol.Name
				bumpID := reportutils.LabelPrefixValidatingPolicy + bumpPol.Name

				vpolsAll := append(slices.Clone(vpols), stayPol, bumpPol)
				buildGenerics := func(curVPols []*policiesv1beta1.ValidatingPolicy) []engineapi.GenericPolicy {
					out := make([]engineapi.GenericPolicy, 0, len(curVPols)+len(nvpols))
					for _, vp := range curVPols {
						out = append(out, engineapi.NewValidatingPolicy(vp))
					}
					for _, nvp := range nvpols {
						out = append(out, engineapi.NewNamespacedValidatingPolicy(nvp))
					}
					return out
				}
				generics1 := buildGenerics(vpolsAll)

				ctrl, kyvernoClient, vpolIdx, _, scanner, _, updateCalls := newOversizedHarness(t, nil, lv.useMeta, vpolsAll, nvpols)
				key := maxNS + "/" + cmUID
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn1 reconcile: %v", err)
				}
				stored1, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn1 report: %v", err)
				}
				assertValidAnnotations(t, stored1.Annotations)

				// Turn 2: steady-state quiescence.
				refreshOversizedLister(t, ctrl, stored1, lv.useMeta)
				scanner.reset()
				*updateCalls = 0
				_, want2, full2, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics1...)
				if err != nil {
					t.Fatalf("turn2 needsReconcile: %v", err)
				}
				if want2 || full2 {
					t.Fatalf("expected turn2 quiescence (false,false), got (%v,%v)", want2, full2)
				}

				// Turn 3: advance only non-colliding bumpPol "1" -> "2" while _overflow is unchanged;
				// unchanged non-colliding stayPol and all 1,500 colliding pairs must have 0 rescans.
				bumpPol2 := bumpPol.DeepCopy()
				bumpPol2.ResourceVersion = "2"
				if err := vpolIdx.Update(bumpPol2); err != nil {
					t.Fatal(err)
				}
				vpols3 := slices.Clone(vpolsAll)
				vpols3[len(vpols3)-1] = bumpPol2
				generics3 := buildGenerics(vpols3)

				scanner.reset()
				scanner.failIdentities[stayID] = errInjectedScan
				_, want3, full3, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics3...)
				if err != nil {
					t.Fatalf("turn3 needsReconcile: %v", err)
				}
				if !want3 || full3 {
					t.Fatalf("expected non-colliding RV advance to trigger partial reconcile (true,false), got (%v,%v)", want3, full3)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn3 reconcile must not rescan unchanged non-colliding CEL policy: %v", err)
				}
				if gotScanned3 := scanner.snapshot(); !slices.Equal(gotScanned3, []string{bumpID}) {
					t.Fatalf("expected exclusively [%s] scanned when overflow state is unchanged, got %d scans: %v", bumpID, len(gotScanned3), gotScanned3)
				}
				stored3, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn3 report: %v", err)
				}
				assertValidAnnotations(t, stored3.Annotations)

				// Turn 4: quiescence after non-colliding update.
				refreshOversizedLister(t, ctrl, stored3, lv.useMeta)
				scanner.reset()
				_, want4, full4, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics3...)
				if err != nil {
					t.Fatalf("turn4 needsReconcile: %v", err)
				}
				if want4 || full4 {
					t.Fatalf("expected turn4 quiescence (false,false), got (%v,%v)", want4, full4)
				}

				// Turn 5: simultaneously advance bumpPol "2" -> "3" AND one overflowed colliding policy pol-1499
				// "100" -> "200" (so _overflow changes too); unchanged non-colliding stayPol and the other 1,499
				// colliding pairs still have 0 rescans.
				bumpPol5 := bumpPol2.DeepCopy()
				bumpPol5.ResourceVersion = "3"
				if err := vpolIdx.Update(bumpPol5); err != nil {
					t.Fatal(err)
				}
				tailIdx := pairCount - 1
				tailName := make63CharPolicyName(tailIdx)
				tailCluster5 := vpols[tailIdx].DeepCopy()
				tailCluster5.ResourceVersion = "200"
				if err := vpolIdx.Update(tailCluster5); err != nil {
					t.Fatal(err)
				}
				vpols5 := slices.Clone(vpols3)
				vpols5[tailIdx] = tailCluster5
				vpols5[len(vpols5)-1] = bumpPol5
				generics5 := buildGenerics(vpols5)

				scanner.reset()
				_, want5, full5, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics5...)
				if err != nil {
					t.Fatalf("turn5 needsReconcile: %v", err)
				}
				if !want5 || full5 {
					t.Fatalf("expected combined non-colliding and overflowed update to trigger partial reconcile (true,false), got (%v,%v)", want5, full5)
				}
				if err := ctrl.reconcile(context.Background(), logr.Discard(), key, maxNS, cmUID); err != nil {
					t.Fatalf("turn5 reconcile must still skip unchanged non-colliding CEL policy: %v", err)
				}
				tailClusterID := reportutils.LabelPrefixValidatingPolicy + tailName
				wantScanned5 := []string{bumpID, tailClusterID}
				slices.Sort(wantScanned5)
				if gotScanned5 := scanner.snapshot(); !slices.Equal(gotScanned5, wantScanned5) {
					t.Fatalf("expected only %v scanned on combined update, got %d scans: %v", wantScanned5, len(gotScanned5), gotScanned5)
				}
				stored5, err := kyvernoClient.ReportsV1().EphemeralReports(maxNS).Get(context.Background(), cmUID, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get turn5 report: %v", err)
				}
				assertValidAnnotations(t, stored5.Annotations)
				refreshOversizedLister(t, ctrl, stored5, lv.useMeta)
				_, want6, full6, err := ctrl.needsReconcile(maxNS, cmUID, cmHash, nil, nil, generics5...)
				if err != nil {
					t.Fatalf("turn6 needsReconcile: %v", err)
				}
				if want6 || full6 {
					t.Fatalf("expected turn6 quiescence (false,false), got (%v,%v)", want6, full6)
				}
			})
		}
	})
}
