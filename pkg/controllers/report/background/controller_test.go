package background

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policyreportv1alpha2 "github.com/kyverno/kyverno/api/policyreport/v1alpha2"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	"github.com/kyverno/kyverno/pkg/breaker"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	reportresource "github.com/kyverno/kyverno/pkg/controllers/report/resource"
	"github.com/kyverno/kyverno/pkg/controllers/report/utils"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	orfake "github.com/openreports/reports-api/pkg/client/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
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
	corev1listers "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

type failingValidatingPolicyLister struct {
	policiesv1beta1listers.ValidatingPolicyLister
}

func (f *failingValidatingPolicyLister) List(labels.Selector) ([]*policiesv1beta1.ValidatingPolicy, error) {
	return nil, errors.New("transient validating policy lister error")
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

	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})

	baseQ := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-background-scan"},
	)
	cq := &captureQueue{TypedRateLimitingInterface: baseQ}

	ctrl := &controller{
		celpolexListener: celengine.NewPolicyExceptionLister(policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer), "*"),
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

type fakeScanner struct {
	scan func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult
}

func (f *fakeScanner) ScanResource(
	_ context.Context,
	_ unstructured.Unstructured,
	_ schema.GroupVersionResource,
	_ string,
	_ *corev1.Namespace,
	_ []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	_ []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	_ []*policiesv1beta1.PolicyException,
	policies ...engineapi.GenericPolicy,
) map[*engineapi.GenericPolicy]utils.ScanResult {
	return f.scan(policies...)
}

func setupReportTestGlobals(t *testing.T, allowedStatuses []string) {
	t.Helper()
	prevCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.ReportingCfg = reportutils.NewReportingConfig(allowedStatuses)
	prevBreaker := breaker.GetReportsBreaker()
	breaker.SetReportsBreaker(breaker.NewBreaker("test-reports", nil))
	t.Cleanup(func() {
		reportutils.ReportingCfg = prevCfg
		if prevBreaker != nil {
			breaker.SetReportsBreaker(prevBreaker)
		}
	})
}

func newTestBackgroundController(
	t *testing.T,
	kyvernoClient *versionedfake.Clientset,
	orClient *orfake.Clientset,
	scanner utils.Scanner,
	resource *corev1.ConfigMap,
	ns *corev1.Namespace,
) *controller {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, kubescheme.AddToScheme(scheme))
	dClient, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{}, resource)
	require.NoError(t, err)
	dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	nsIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if ns != nil {
		require.NoError(t, nsIndexer.Add(ns))
	}

	ctrl := &controller{
		client:        dClient,
		kyvernoClient: kyvernoClient,
		nsLister:      corev1listers.NewNamespaceLister(nsIndexer),
		config:        config.NewDefaultConfiguration(false),
		eventGen:      event.NewFake(),
		policyReports: true,
		scanner:       scanner,
	}
	if orClient != nil {
		ctrl.orClient = orClient.OpenreportsV1alpha1()
	}
	return ctrl
}

func newTestMAP(name, rv string) engineapi.GenericPolicy {
	return engineapi.NewMutatingAdmissionPolicy(&admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: rv},
	})
}

func newTestVPol(name, rv string) engineapi.GenericPolicy {
	return engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: rv},
	})
}

func TestStoreReport_AnnotationOnlyPersistence(t *testing.T) {
	setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
	const (
		namespace = "default"
		uid       = "cm-uid-store"
	)
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	scannedAt := time.Unix(500, 0).UTC()

	t.Run("creates annotation-only report when marker is set", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		ctrl := &controller{kyvernoClient: client}

		observed := reportutils.NewBackgroundScanReport(namespace, uid, gvk, "cm", uid)
		desired := reportutils.DeepCopy(observed)
		desired.SetName(uid)
		require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicies(desired, []string{"map-a"}, scannedAt))

		require.NoError(t, ctrl.storeReport(context.Background(), observed, desired))
		created, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), uid, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, created.Spec.Results)
		policies, _ := reportutils.UnmatchedMutatingAdmissionPolicies(created)
		assert.Equal(t, []string{"map-a"}, policies)
	})

	t.Run("does not create report without results or marker", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		ctrl := &controller{kyvernoClient: client}

		observed := reportutils.NewBackgroundScanReport(namespace, uid, gvk, "cm", uid)
		desired := reportutils.DeepCopy(observed)
		desired.SetName(uid)

		require.NoError(t, ctrl.storeReport(context.Background(), observed, desired))
		assert.Empty(t, client.Fake.Actions())
	})

	t.Run("updates existing report to annotation-only instead of deleting", func(t *testing.T) {
		existing := reportutils.NewBackgroundScanReport(namespace, uid, gvk, "cm", uid).(*reportsv1.EphemeralReport)
		existing.Name = uid
		existing.ResourceVersion = "1"
		reportutils.SetResults(existing, openreportsv1alpha1.ReportResult{
			Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a", Result: "fail",
		})
		client := versionedfake.NewSimpleClientset(existing)
		ctrl := &controller{kyvernoClient: client}

		desired := reportutils.DeepCopy(existing)
		reportutils.SetResults(desired)
		require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicies(desired, []string{"map-a"}, scannedAt))

		require.NoError(t, ctrl.storeReport(context.Background(), existing, desired))
		updated, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), uid, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, updated.Spec.Results)
		policies, _ := reportutils.UnmatchedMutatingAdmissionPolicies(updated)
		assert.Equal(t, []string{"map-a"}, policies)
	})

	t.Run("deletes existing annotation-only report once marker is cleared", func(t *testing.T) {
		existing := reportutils.NewBackgroundScanReport(namespace, uid, gvk, "cm", uid).(*reportsv1.EphemeralReport)
		existing.Name = uid
		existing.ResourceVersion = "1"
		require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicies(existing, []string{"map-a"}, scannedAt))
		client := versionedfake.NewSimpleClientset(existing)
		ctrl := &controller{kyvernoClient: client}

		desired := reportutils.DeepCopy(existing)
		require.NoError(t, reportutils.SetUnmatchedMutatingAdmissionPolicies(desired, nil, scannedAt))

		require.NoError(t, ctrl.storeReport(context.Background(), existing, desired))
		_, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), uid, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err))
	})
}

func TestReconcileReport_MAPTransitionsAndFailures(t *testing.T) {
	const (
		namespace = "default"
		uid       = types.UID("cm-uid-1")
	)
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "target-cm", Namespace: namespace, UID: uid},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	res := reportresource.Resource{Name: cm.Name, Namespace: namespace, Hash: "h1"}

	matchResp := func(pol engineapi.GenericPolicy) utils.ScanResult {
		er := engineapi.NewEngineResponse(unstructured.Unstructured{}, pol, nil)
		pr := engineapi.NewPolicyResponse()
		pr.Add(engineapi.ExecutionStats{}, *engineapi.RuleFail(pol.GetName(), engineapi.Mutation, "not mutated", nil))
		er = er.WithPolicyResponse(pr)
		return utils.ScanResult{EngineResponse: &er}
	}
	vpolMatchResp := func(pol engineapi.GenericPolicy) utils.ScanResult {
		er := engineapi.NewEngineResponse(unstructured.Unstructured{}, pol, nil)
		pr := engineapi.NewPolicyResponse()
		pr.Add(engineapi.ExecutionStats{}, *engineapi.RulePass("rule-1", engineapi.Validation, "ok", nil))
		er = er.WithPolicyResponse(pr)
		return utils.ScanResult{EngineResponse: &er}
	}
	unmatchedResp := func(pol engineapi.GenericPolicy) utils.ScanResult {
		er := engineapi.NewEngineResponse(unstructured.Unstructured{}, pol, nil)
		return utils.ScanResult{EngineResponse: &er}
	}
	ruleErrorResp := func(pol engineapi.GenericPolicy) utils.ScanResult {
		er := engineapi.NewEngineResponse(unstructured.Unstructured{}, pol, nil)
		pr := engineapi.NewPolicyResponse()
		pr.Add(engineapi.ExecutionStats{}, *engineapi.RuleError(pol.GetName(), engineapi.Mutation, "failed to apply patch", errors.New("patch error"), nil))
		er = er.WithPolicyResponse(pr)
		return utils.ScanResult{EngineResponse: &er}
	}

	t.Run("never matched MAP emits no marker and creates no report", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*reportsv1.EphemeralReport)
			obj.Name = string(uid)
			return false, nil, nil
		})
		polrIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: unmatchedResp(policies[0])}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)
		ctrl.polrLister = cache.NewGenericLister(polrIndexer, policyreportv1alpha2.SchemeGroupVersion.WithResource("policyreports").GroupResource())
		ctrl.polrSynced = func() bool { return true }

		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil, newTestMAP("never-matched", "1")))

		list, err := client.ReportsV1().EphemeralReports(namespace).List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, list.Items)
		for _, act := range client.Fake.Actions() {
			if act.GetVerb() == "get" && act.GetResource().Resource == "policyreports" {
				t.Fatal("expected synced polrLister miss to skip policyreport GET")
			}
		}
	})

	t.Run("full matched-to-unmatched transition from permanent report persists annotation-only report", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		polr := &policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: namespace},
			Results: []policyreportv1alpha2.PolicyReportResult{{
				Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a",
			}},
		}
		client := versionedfake.NewSimpleClientset(polr)
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*reportsv1.EphemeralReport)
			if obj.Name == "" {
				obj.Name = string(uid)
			}
			obj.ResourceVersion = "1"
			return false, nil, nil
		})
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: unmatchedResp(policies[0])}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)

		// Excluded policy map-never has no prior result and must not be added to the marker.
		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil,
			newTestMAP("map-a", "2"), newTestMAP("map-never", "1")))

		ephr, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, ephr.Spec.Results)
		unmatched, scannedAt := reportutils.UnmatchedMutatingAdmissionPolicies(ephr)
		assert.Equal(t, []string{"map-a"}, unmatched)
		assert.False(t, scannedAt.IsZero())

		// Re-scanning while the stale result is still in PolicyReport persists the annotation-only report.
		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil,
			newTestMAP("map-a", "2"), newTestMAP("map-never", "1")))
		persisted, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		unmatched, _ = reportutils.UnmatchedMutatingAdmissionPolicies(persisted)
		assert.Equal(t, []string{"map-a"}, unmatched)

		// Once PolicyReport no longer holds map-a, the annotation-only report is deleted.
		require.NoError(t, client.Wgpolicyk8sV1alpha2().PolicyReports(namespace).Delete(context.Background(), string(uid), metav1.DeleteOptions{}))
		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil,
			newTestMAP("map-a", "2"), newTestMAP("map-never", "1")))
		_, err = client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err))
	})

	t.Run("pending ephemeral report in lister triggers unmatched marker before aggregation", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		pending := reportutils.NewBackgroundScanReport(namespace, string(uid), gvk, cm.Name, uid).(*reportsv1.EphemeralReport)
		pending.Name = string(uid) + "-pending"
		pending.ResourceVersion = "1"
		reportutils.SetResults(pending, openreportsv1alpha1.ReportResult{
			Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a", Result: "fail",
		})
		ephrIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		require.NoError(t, ephrIndexer.Add(&metav1.PartialObjectMetadata{ObjectMeta: pending.ObjectMeta}))

		client := versionedfake.NewSimpleClientset(pending)
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*reportsv1.EphemeralReport)
			obj.Name = string(uid)
			obj.ResourceVersion = "1"
			return false, nil, nil
		})
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: unmatchedResp(policies[0])}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)
		ctrl.bgscanrLister = cache.NewGenericLister(ephrIndexer, reportsv1.SchemeGroupVersion.WithResource("ephemeralreports").GroupResource())

		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil, newTestMAP("map-a", "2")))

		ephr, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		unmatched, _ := reportutils.UnmatchedMutatingAdmissionPolicies(ephr)
		assert.Equal(t, []string{"map-a"}, unmatched)
	})

	t.Run("partial matched-to-unmatched transition and clearing marker on rematch", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		existing := reportutils.NewBackgroundScanReport(namespace, string(uid), gvk, cm.Name, uid).(*reportsv1.EphemeralReport)
		existing.Name = string(uid)
		existing.ResourceVersion = "1"
		reportutils.SetPolicyLabel(existing, newTestVPol("vpol-1", "1"))
		reportutils.SetPolicyLabel(existing, newTestMAP("map-a", "1"))
		reportutils.SetPolicyLabel(existing, newTestMAP("map-b", "1"))
		reportutils.SetResults(existing,
			openreportsv1alpha1.ReportResult{Source: reportutils.SourceValidatingPolicy, Policy: "vpol-1", Result: "pass"},
			openreportsv1alpha1.ReportResult{Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a", Result: "fail"},
			openreportsv1alpha1.ReportResult{Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-b", Result: "fail"},
		)
		polr := &policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: namespace},
			Results: []policyreportv1alpha2.PolicyReportResult{
				{Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a"},
				{Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-b"},
			},
		}
		client := versionedfake.NewSimpleClientset(existing, polr)

		mapAMatches := false
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			pol := policies[0]
			switch pol.GetName() {
			case "vpol-1":
				return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: vpolMatchResp(pol)}
			case "map-a":
				if mapAMatches {
					return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: matchResp(pol)}
				}
				return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: unmatchedResp(pol)}
			case "map-b":
				return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: matchResp(pol)}
			default:
				return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: unmatchedResp(pol)}
			}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)

		// Partial reconcile: map-a transitions to unmatched while vpol-1 and map-b remain reported.
		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), false, uid, gvk, gvr, res, nil, nil, nil,
			newTestVPol("vpol-1", "1"), newTestMAP("map-a", "2"), newTestMAP("map-b", "1"), newTestMAP("map-never", "1")))

		updated, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		assert.Len(t, updated.Spec.Results, 2)
		unmatched, _ := reportutils.UnmatchedMutatingAdmissionPolicies(updated)
		assert.Equal(t, []string{"map-a"}, unmatched)

		// Rematch: map-a matches again, clearing the unmatched marker.
		mapAMatches = true
		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), false, uid, gvk, gvr, res, nil, nil, nil,
			newTestVPol("vpol-1", "1"), newTestMAP("map-a", "3"), newTestMAP("map-b", "1"), newTestMAP("map-never", "1")))

		rematched, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		assert.Len(t, rematched.Spec.Results, 3)
		assert.NotContains(t, rematched.GetAnnotations(), reportutils.AnnotationUnmatchedMutatingAdmissionPolicies)
	})

	t.Run("scan failure neither emits marker nor erases prior results", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		existing := reportutils.NewBackgroundScanReport(namespace, string(uid), gvk, cm.Name, uid).(*reportsv1.EphemeralReport)
		existing.Name = string(uid)
		existing.ResourceVersion = "1"
		reportutils.SetResults(existing, openreportsv1alpha1.ReportResult{
			Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a", Result: "fail",
		})
		polr := &policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: namespace},
			Results: []policyreportv1alpha2.PolicyReportResult{{
				Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a", Result: "fail",
			}},
		}
		client := versionedfake.NewSimpleClientset(existing, polr)
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: {Error: errors.New("namespace lookup failed")}}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)

		err := ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil, newTestMAP("map-a", "2"))
		require.Error(t, err)

		got, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		assert.Len(t, got.Spec.Results, 1)
		assert.NotContains(t, got.GetAnnotations(), reportutils.AnnotationUnmatchedMutatingAdmissionPolicies)
	})

	t.Run("RuleError reports error when allowed and neither marks unmatched nor blocks other policies", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		polr := &policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: namespace},
			Results: []policyreportv1alpha2.PolicyReportResult{{
				Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-err", Result: "fail",
			}},
		}
		client := versionedfake.NewSimpleClientset(polr)
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*reportsv1.EphemeralReport)
			obj.Name = string(uid)
			obj.ResourceVersion = "1"
			return false, nil, nil
		})
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			pol := policies[0]
			if pol.GetName() == "map-err" {
				return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: ruleErrorResp(pol)}
			}
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: matchResp(pol)}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)

		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil,
			newTestMAP("map-err", "1"), newTestMAP("map-ok", "1")))

		got, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		require.Len(t, got.Spec.Results, 2)
		assert.Equal(t, map[string]openreportsv1alpha1.Result{
			"map-err": "error",
			"map-ok":  "fail",
		}, map[string]openreportsv1alpha1.Result{
			got.Spec.Results[0].Policy: got.Spec.Results[0].Result,
			got.Spec.Results[1].Policy: got.Spec.Results[1].Result,
		})
		assert.NotContains(t, got.GetAnnotations(), reportutils.AnnotationUnmatchedMutatingAdmissionPolicies)
	})

	t.Run("RuleError neither marks policy unmatched nor blocks other policies", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "warn", "skip"}) // error status suppressed
		existing := reportutils.NewBackgroundScanReport(namespace, string(uid), gvk, cm.Name, uid).(*reportsv1.EphemeralReport)
		existing.Name = string(uid)
		existing.ResourceVersion = "1"
		reportutils.SetResults(existing, openreportsv1alpha1.ReportResult{
			Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-err", Result: "fail",
		})
		polr := &policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: namespace},
			Results: []policyreportv1alpha2.PolicyReportResult{{
				Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-err", Result: "fail",
			}},
		}
		client := versionedfake.NewSimpleClientset(existing, polr)
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			pol := policies[0]
			if pol.GetName() == "map-err" {
				return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: ruleErrorResp(pol)}
			}
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: matchResp(pol)}
		}}
		ctrl := newTestBackgroundController(t, client, nil, scanner, cm, ns)

		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil,
			newTestMAP("map-err", "1"), newTestMAP("map-ok", "1")))

		got, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		assert.Len(t, got.Spec.Results, 2)
		assert.NotContains(t, got.GetAnnotations(), reportutils.AnnotationUnmatchedMutatingAdmissionPolicies)
	})

	t.Run("openreports permanent report triggers unmatched marker", func(t *testing.T) {
		setupReportTestGlobals(t, []string{"pass", "fail", "error", "warn", "skip"})
		orClient := orfake.NewSimpleClientset(&openreportsv1alpha1.Report{
			ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: namespace},
			Results: []openreportsv1alpha1.ReportResult{{
				Source: reportutils.SourceMutatingAdmissionPolicy, Policy: "map-a",
			}},
		})
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*reportsv1.EphemeralReport)
			obj.Name = string(uid)
			obj.ResourceVersion = "1"
			return false, nil, nil
		})
		scanner := &fakeScanner{scan: func(policies ...engineapi.GenericPolicy) map[*engineapi.GenericPolicy]utils.ScanResult {
			return map[*engineapi.GenericPolicy]utils.ScanResult{&policies[0]: unmatchedResp(policies[0])}
		}}
		ctrl := newTestBackgroundController(t, client, orClient, scanner, cm, ns)

		require.NoError(t, ctrl.reconcileReport(context.Background(), namespace, string(uid), true, uid, gvk, gvr, res, nil, nil, nil, newTestMAP("map-a", "1")))

		ephr, err := client.ReportsV1().EphemeralReports(namespace).Get(context.Background(), string(uid), metav1.GetOptions{})
		require.NoError(t, err)
		unmatched, _ := reportutils.UnmatchedMutatingAdmissionPolicies(ephr)
		assert.Equal(t, []string{"map-a"}, unmatched)
	})
}
