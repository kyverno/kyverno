package gpol

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/background/common"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	gpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	gpolengine "github.com/kyverno/kyverno/pkg/cel/policies/gpol/engine"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/logging"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
)

type testEngine struct {
	generated []*unstructured.Unstructured
}

func (e *testEngine) Handle(_ context.Context, _ celengine.EngineRequest, p gpolengine.Policy, cacheRestore bool) (gpolengine.EngineResponse, error) {
	rule := engineapi.RulePass("rule", engineapi.Generation, "ok", nil)
	if !cacheRestore {
		rule = rule.WithGeneratedResources(e.generated)
	}
	return gpolengine.EngineResponse{
		Trigger: &unstructured.Unstructured{},
		Policies: []gpolengine.GeneratingPolicyResponse{{
			Policy: p.Policy,
			Result: rule,
		}},
	}, nil
}

type countingEngine struct {
	calls int
}

func (e *countingEngine) Handle(_ context.Context, _ celengine.EngineRequest, p gpolengine.Policy, _ bool) (gpolengine.EngineResponse, error) {
	e.calls++
	return gpolengine.EngineResponse{
		Trigger: &unstructured.Unstructured{},
		Policies: []gpolengine.GeneratingPolicyResponse{{
			Policy: p.Policy,
			Result: engineapi.RulePass("rule", engineapi.Generation, "ok", nil),
		}},
	}, nil
}

type testProvider struct {
	policy gpolengine.Policy
}

func (p *testProvider) Get(context.Context, string) (gpolengine.Policy, error) {
	return p.policy, nil
}

type testStatusControl struct{}

func (testStatusControl) Failed(string, string, []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return nil, nil
}
func (testStatusControl) Success(string, []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return nil, nil
}
func (testStatusControl) Skip(string, []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return nil, nil
}

type testEventGen struct{}

func (testEventGen) Add(...event.Info) {}

type errorEngine struct{}

func (e *errorEngine) Handle(_ context.Context, _ celengine.EngineRequest, p gpolengine.Policy, _ bool) (gpolengine.EngineResponse, error) {
	return gpolengine.EngineResponse{
		Trigger: &unstructured.Unstructured{},
		Policies: []gpolengine.GeneratingPolicyResponse{{
			Policy: p.Policy,
			Result: engineapi.RuleError("rule", engineapi.Generation, "failed to evaluate policy", assert.AnError, nil),
		}},
	}, nil
}

// skippedEngine returns a rule skipped by an exception, mirroring what a CEL
// GeneratingPolicy's exception match produces (gpol/engine/engine.go:238).
type skippedEngine struct{}

func (e *skippedEngine) Handle(_ context.Context, _ celengine.EngineRequest, p gpolengine.Policy, _ bool) (gpolengine.EngineResponse, error) {
	polex := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "skip-trigger", Namespace: "tenant-a"},
	}
	return gpolengine.EngineResponse{
		// A real trigger, not an empty Unstructured{}, so the event's resource key is exercised.
		Trigger: makeUnstructured("", "", "v1", "ConfigMap", "trigger-cm", "tenant-a", "trigger-uid", nil),
		Policies: []gpolengine.GeneratingPolicyResponse{{
			Policy: p.Policy,
			Result: engineapi.RuleSkip("rule", engineapi.Generation, "excluded by policy exception", nil).
				WithExceptions([]engineapi.GenericException{engineapi.NewCELPolicyException(polex)}),
		}},
	}, nil
}

type recordingEventGen struct {
	events []event.Info
}

func (r *recordingEventGen) Add(infos ...event.Info) {
	r.events = append(r.events, infos...)
}

type recordingStatusControl struct {
	mu      sync.Mutex
	failed  bool
	success bool
	message string
}

func (r *recordingStatusControl) Failed(_ string, message string, _ []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed = true
	r.message = message
	return nil, nil
}

func (r *recordingStatusControl) Success(string, []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.success = true
	return nil, nil
}

func (r *recordingStatusControl) isFailed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

func (r *recordingStatusControl) Skip(string, []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	return nil, nil
}

type triggerClient struct {
	*MockClient
	trigger *unstructured.Unstructured
}

func (c *triggerClient) GetResource(_ context.Context, apiVersion string, kind string, namespace, name string, _ ...string) (*unstructured.Unstructured, error) {
	if c.trigger.GetAPIVersion() == apiVersion &&
		c.trigger.GetKind() == kind &&
		c.trigger.GetNamespace() == namespace &&
		c.trigger.GetName() == name {
		return c.trigger.DeepCopy(), nil
	}
	return nil, nil
}

func TestProcessUR_FilteredTriggerSkipsEngine(t *testing.T) {
	policyName := "test-gpol"
	trigger := makeUnstructured("", "", "v1", "ConfigMap", "trigger-cm", "tenant-a", "trigger-uid", nil)
	cfg := config.NewDefaultConfiguration(false)
	cfg.Load(&corev1.ConfigMap{
		Data: map[string]string{
			"resourceFilters": "[ConfigMap,tenant-a,*]",
		},
	})

	engine := &countingEngine{}
	controller := &CELGenerateController{
		client: &triggerClient{
			MockClient: &MockClient{},
			trigger:    trigger,
		},
		context:       libs.NewFakeContextProvider(),
		engine:        engine,
		provider:      &testProvider{policy: gpolengine.Policy{Policy: &policiesv1beta1.GeneratingPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName}}}},
		watchManager:  &WatchManager{},
		statusControl: testStatusControl{},
		eventGen:      testEventGen{},
		log:           logging.WithName("test-gpol-controller"),
		configuration: cfg,
	}

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-filtered-trigger"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELGenerate,
			Policy: policyName,
			RuleContext: []kyvernov2.RuleContext{{
				Rule: "rule",
				Trigger: kyverno.ResourceSpec{
					APIVersion: trigger.GetAPIVersion(),
					Kind:       trigger.GetKind(),
					Namespace:  trigger.GetNamespace(),
					Name:       trigger.GetName(),
					UID:        trigger.GetUID(),
				},
			}},
		},
	}

	require.NoError(t, controller.ProcessUR(ur))
	assert.Zero(t, engine.calls)
}

func TestProcessUR_ConcurrentCacheRestoreAndGenerateExistingDoesNotDeleteDownstream(t *testing.T) {
	policyName := "test-gpol"
	// The trigger is now resolved by name through triggerClient.GetResource, so
	// ProcessUR runs the engine and reaches needsReports, which dereferences the
	// global reporting configuration. Set it for this test and restore it after.
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })
	trigger := makeUnstructured("", "example.io", "v1", "TestTrigger", "existing-trigger", "tenant-a", "trigger-uid", nil)
	downstream := makeUnstructured("", "", "v1", "ConfigMap", "test-cm", "tenant-a", "downstream-uid", map[string]string{
		common.GeneratePolicyLabel:     policyName,
		common.GenerateTriggerUIDLabel: string(trigger.GetUID()),
	})
	configMapGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

	client := &triggerClient{
		MockClient: &MockClient{},
		trigger:    trigger,
	}
	wm := &WatchManager{
		client: client,
		restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
			switch {
			case gk.Group == "" && gk.Kind == "ConfigMap" && version == "v1":
				return &meta.RESTMapping{Resource: configMapGVR}, nil
			case gk.Group == "example.io" && gk.Kind == "TestTrigger" && version == "v1":
				return &meta.RESTMapping{Resource: schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "testtriggers"}}, nil
			default:
				return nil, assert.AnError
			}
		}},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			configMapGVR: {
				watcher: watch.NewFake(),
				metadataCache: map[types.UID]Resource{
					downstream.GetUID(): {
						Name:      downstream.GetName(),
						Namespace: downstream.GetNamespace(),
						Labels:    downstream.GetLabels(),
						Data:      nil,
					},
				},
			},
		},
		policyRefs: map[string][]schema.GroupVersionResource{
			policyName: {configMapGVR},
		},
		refCount: map[schema.GroupVersionResource]int{
			configMapGVR: 1,
		},
		log: logging.WithName("test-watch-manager"),
	}

	policy := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
					Enabled: ptr.To(true),
				},
			},
		},
	}
	controller := &CELGenerateController{
		client:        client,
		restMapper:    wm.restMapper,
		context:       libs.NewFakeContextProvider(),
		engine:        &testEngine{generated: []*unstructured.Unstructured{downstream.DeepCopy()}},
		provider:      &testProvider{policy: gpolengine.Policy{Policy: policy}},
		watchManager:  wm,
		statusControl: testStatusControl{},
		eventGen:      testEventGen{},
		log:           logging.WithName("test-gpol-controller"),
	}

	newUR := func(cacheRestore bool) *kyvernov2.UpdateRequest {
		return &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ur-test",
			},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policyName,
				RuleContext: []kyvernov2.RuleContext{{
					Rule:         "rule",
					CacheRestore: cacheRestore,
					Trigger: kyverno.ResourceSpec{
						APIVersion: trigger.GetAPIVersion(),
						Kind:       trigger.GetKind(),
						Namespace:  trigger.GetNamespace(),
						Name:       trigger.GetName(),
						UID:        trigger.GetUID(),
					},
				}},
			},
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		require.NoError(t, controller.ProcessUR(newUR(true)))
	}()
	go func() {
		defer wg.Done()
		require.NoError(t, controller.ProcessUR(newUR(false)))
	}()
	wg.Wait()

	wm.lock.Lock()
	defer wm.lock.Unlock()
	assert.Len(t, client.deleted, 0)
	assert.Contains(t, wm.dynamicWatchers[configMapGVR].metadataCache, downstream.GetUID())
}

// TestDynamicWatcher_HandleUpdateRevertsOwnWriteDuringStaleCacheWindow shows why the
// watcher cache must be refreshed before Kyverno's own generate write is visible. With
// no generate write in flight, handleUpdate treats any hash mismatch against the cache as
// a user edit and reverts it (revertDownstream), so a stale cache would undo Kyverno's
// own write. TestProcessUR_SyncWatchersMustCompleteBeforeReturn guards the other half:
// ProcessUR refreshes the cache before it returns.
func TestDynamicWatcher_HandleUpdateRevertsOwnWriteDuringStaleCacheWindow(t *testing.T) {
	secretGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	downstreamOld := makeUnstructured("", "", "v1", "Secret", "sync-modify-trigger", "sync-modify-trigger", "downstream-uid", map[string]string{
		common.GeneratePolicyLabel:     "test-gpol-sync-race",
		common.GenerateTriggerUIDLabel: "trigger-uid",
	})
	require.NoError(t, unstructured.SetNestedField(downstreamOld.Object, "YmFy", "data", "foo")) // base64("bar")
	downstreamNew := downstreamOld.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(downstreamNew.Object, "Z2l0bGFi", "data", "foo")) // base64("gitlab")

	client := &MockClient{}
	wm := &WatchManager{
		client: client,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			secretGVR: {
				watcher: watch.NewFake(),
				metadataCache: map[types.UID]Resource{
					// The cache still holds the OLD hash: this is the exact
					// state that exists between engine.Handle's write and
					// SyncWatchers refreshing the cache for it.
					downstreamOld.GetUID(): {
						Name:      downstreamOld.GetName(),
						Namespace: downstreamOld.GetNamespace(),
						Labels:    downstreamOld.GetLabels(),
						Hash:      reportutils.CalculateResourceHash(*downstreamOld),
						Data:      downstreamOld,
					},
				},
			},
		},
		log: logging.WithName("test-watch-manager"),
	}

	// The watch event for Kyverno's own write (the new content) arrives while
	// the cache is still stale.
	wm.handleUpdate(downstreamNew.DeepCopy(), secretGVR)

	assert.NotEmpty(t, client.updated, "with no generate write in flight, handleUpdate reverts any hash mismatch, so a stale cache would undo Kyverno's own write")
}

// TestProcessUR_SyncWatchersMustCompleteBeforeReturn guards that ProcessUR refreshes the
// watcher cache (SyncWatchers) before it returns, so the watch event for its own write
// never meets a stale cache (see the test above).
//
// It checks an ordering, not a timing window: the mocked RESTMapper blocks on a channel
// that only the test controls, and it is released only after the test has seen whether
// ProcessUR returned. If ProcessUR returns while SyncWatchers is still blocked, it does
// not wait for the refresh, whatever the CPU load. handleUpdate must not be called while
// SyncWatchers is blocked: both take wm.lock.
func TestProcessUR_SyncWatchersMustCompleteBeforeReturn(t *testing.T) {
	// needsReports (called at the end of ProcessUR) dereferences the global
	// reporting configuration; set it explicitly for this test and restore the
	// previous value afterwards, mirroring TestProcessUR_ErrorResultMarksURFailed
	// below.
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })

	policyName := "test-gpol-sync-race"
	secretGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}

	trigger := makeUnstructured("1", "", "v1", "Secret", "sync-modify-trigger", "default", "trigger-uid", map[string]string{
		"argocd.argoproj.io/secret-type": "repository",
	})

	downstreamOld := makeUnstructured("", "", "v1", "Secret", "sync-modify-trigger", "sync-modify-trigger", "downstream-uid", map[string]string{
		common.GeneratePolicyLabel:     policyName,
		common.GenerateTriggerUIDLabel: string(trigger.GetUID()),
	})
	require.NoError(t, unstructured.SetNestedField(downstreamOld.Object, "YmFy", "data", "foo")) // base64("bar")
	downstreamNew := downstreamOld.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(downstreamNew.Object, "Z2l0bGFi", "data", "foo")) // base64("gitlab")

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblockMock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblockMock) // never leak the blocked goroutine past this test, on any exit path

	mapper := &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
		if gk.Group != "" || gk.Kind != "Secret" {
			return nil, assert.AnError
		}
		<-release
		return &meta.RESTMapping{Resource: secretGVR}, nil
	}}

	client := &triggerClient{MockClient: &MockClient{}, trigger: trigger}
	wm := &WatchManager{
		client:     client,
		restMapper: mapper,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			secretGVR: {
				watcher: watch.NewFake(),
				metadataCache: map[types.UID]Resource{
					downstreamOld.GetUID(): {
						Name:      downstreamOld.GetName(),
						Namespace: downstreamOld.GetNamespace(),
						Labels:    downstreamOld.GetLabels(),
						Hash:      reportutils.CalculateResourceHash(*downstreamOld),
						Data:      downstreamOld,
					},
				},
			},
		},
		policyRefs: map[string][]schema.GroupVersionResource{policyName: {secretGVR}},
		refCount:   map[schema.GroupVersionResource]int{secretGVR: 1},
		log:        logging.WithName("test-watch-manager"),
	}

	policy := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
			},
		},
	}
	statusRecorder := &recordingStatusControl{}
	controller := &CELGenerateController{
		client:        client,
		restMapper:    mapper,
		context:       libs.NewFakeContextProvider(),
		engine:        &testEngine{generated: []*unstructured.Unstructured{downstreamNew}},
		provider:      &testProvider{policy: gpolengine.Policy{Policy: policy}},
		watchManager:  wm,
		statusControl: statusRecorder,
		eventGen:      testEventGen{},
		log:           logging.WithName("test-gpol-controller"),
	}

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-sync-race"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELGenerate,
			Policy: policyName,
			Context: kyvernov2.UpdateRequestSpecContext{
				// Mirrors the real "modify the trigger" step of the chainsaw
				// scenario (an UPDATE admission request drives the UR): without
				// this, ProcessUR resolves the trigger's own GVR via
				// c.restMapper.RESTMapping(...) synchronously on the main path
				// (generate_controller.go, before the engine even runs), and
				// since the trigger here is also a Secret, that call would hit
				// the SAME mocked RESTMapper as SyncWatchers' call below and
				// confound the two -- this test's mock must only ever see the
				// ONE RESTMapping call that matters (SyncWatchers', for the
				// generated downstream), not an unrelated one for the trigger.
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					AdmissionRequest: &admissionv1.AdmissionRequest{Operation: admissionv1.Update},
					Operation:        admissionv1.Update,
				},
			},
			RuleContext: []kyvernov2.RuleContext{{
				Rule:        "rule",
				Synchronize: true,
				// Deliberately no UID: with one set, common.GetTrigger routes
				// through common.GetResource's ListResource-by-UID branch, and
				// triggerClient (like the real production dclient wiring, and
				// like TestProcessUR_ErrorResultMarksURFailed below) only
				// overrides GetResource, not ListResource -- matches the same
				// UID-less pattern that test already uses for the same reason.
				Trigger: kyverno.ResourceSpec{
					APIVersion: trigger.GetAPIVersion(),
					Kind:       trigger.GetKind(),
					Namespace:  trigger.GetNamespace(),
					Name:       trigger.GetName(),
				},
			}},
		},
	}

	// Run ProcessUR on its own goroutine so its return can be observed via
	// select instead of being awaited directly -- the point of this test is
	// precisely whether it returns before or only after SyncWatchers'
	// (mocked) RESTMapping call is released.
	done := make(chan error, 1)
	go func() {
		done <- controller.ProcessUR(ur)
	}()

	select {
	case err := <-done:
		// ProcessUR returned WITHOUT us ever releasing the mocked RESTMapping
		// call inside SyncWatchers. It cannot have waited for SyncWatchers to
		// finish, so the watcher cache is not guaranteed to reflect this write
		// by the time callers (e.g. the webhook handler) see ProcessUR return.
		// This is deterministic regardless of CPU contention: it is not a
		// timing race, it is proof that the return value does not depend on
		// release at all.
		unblockMock()
		require.NoError(t, err)
		t.Fatal("ProcessUR returned before SyncWatchers (blocked on the mocked RESTMapping call) completed, so the watcher cache can still be stale when the watch event for this write arrives and the write is reverted as a user edit (see TestDynamicWatcher_HandleUpdateRevertsOwnWriteDuringStaleCacheWindow)")
	case <-time.After(3 * time.Second):
		// ProcessUR has not returned: SyncWatchers must be running inline and
		// blocked on the mocked RESTMapping call. Release it and confirm
		// ProcessUR then completes, with the cache already synchronized.
		unblockMock()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("ProcessUR did not return even after releasing the mocked RESTMapping call")
		}
	}

	require.False(t, statusRecorder.failed, "UR must not be marked Failed: %s", statusRecorder.message)
	wm.lock.Lock()
	hash := wm.dynamicWatchers[secretGVR].metadataCache[downstreamOld.GetUID()].Hash
	wm.lock.Unlock()
	assert.Equal(t, reportutils.CalculateResourceHash(*downstreamNew), hash,
		"the watcher cache must reflect the new content once ProcessUR has returned (SyncWatchers included)")
}

// Regression test for kyverno/kyverno#16983: when the engine evaluation
// returns an error result (e.g. a CEL evaluation error or a failure while
// creating the downstream resource), ProcessUR must mark the UpdateRequest
// as Failed with the error message instead of silently reporting it as
// Completed with nothing generated.
func TestProcessUR_ErrorResultMarksURFailed(t *testing.T) {
	policyName := "test-gpol"
	trigger := makeUnstructured("", "", "v1", "ConfigMap", "trigger-cm", "tenant-a", "trigger-uid", nil)
	// needsReports dereferences the global reporting configuration; set it
	// explicitly for this test and restore the previous value afterwards to
	// avoid order-dependent behavior across tests in this package.
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })
	statusControl := &recordingStatusControl{}
	controller := &CELGenerateController{
		client: &triggerClient{
			MockClient: &MockClient{},
			trigger:    trigger,
		},
		restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
			return &meta.RESTMapping{Resource: schema.GroupVersionResource{Group: gk.Group, Version: version, Resource: "configmaps"}}, nil
		}},
		context:       libs.NewFakeContextProvider(),
		engine:        &errorEngine{},
		provider:      &testProvider{policy: gpolengine.Policy{Policy: &policiesv1beta1.GeneratingPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName}}}},
		watchManager:  &WatchManager{},
		statusControl: statusControl,
		eventGen:      testEventGen{},
		log:           logging.WithName("test-gpol-controller"),
	}

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-error-result"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELGenerate,
			Policy: policyName,
			RuleContext: []kyvernov2.RuleContext{{
				Rule: "rule",
				Trigger: kyverno.ResourceSpec{
					APIVersion: trigger.GetAPIVersion(),
					Kind:       trigger.GetKind(),
					Namespace:  trigger.GetNamespace(),
					Name:       trigger.GetName(),
				},
			}},
		},
	}

	require.NoError(t, controller.ProcessUR(ur))
	assert.True(t, statusControl.failed, "UR should be marked as Failed")
	assert.False(t, statusControl.success, "UR should not be marked as Completed")
	assert.Contains(t, statusControl.message, "failed to evaluate policy")
}

// A gpol rule skipped by a CEL exception must emit a PolicySkipped event; deleting
// generate_controller.go's RuleStatusSkip arm leaves this green by accident otherwise.
func TestProcessUR_SkippedByExceptionEmitsEvent(t *testing.T) {
	policyName := "test-gpol"
	trigger := makeUnstructured("", "", "v1", "ConfigMap", "trigger-cm", "tenant-a", "trigger-uid", nil)
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })
	statusControl := &recordingStatusControl{}
	eventGen := &recordingEventGen{}
	controller := &CELGenerateController{
		client: &triggerClient{
			MockClient: &MockClient{},
			trigger:    trigger,
		},
		restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
			return &meta.RESTMapping{Resource: schema.GroupVersionResource{Group: gk.Group, Version: version, Resource: "configmaps"}}, nil
		}},
		context:       libs.NewFakeContextProvider(),
		engine:        &skippedEngine{},
		provider:      &testProvider{policy: gpolengine.Policy{Policy: &policiesv1beta1.GeneratingPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyName}}}},
		watchManager:  &WatchManager{},
		statusControl: statusControl,
		eventGen:      eventGen,
		log:           logging.WithName("test-gpol-controller"),
	}

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-skipped-result"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELGenerate,
			Policy: policyName,
			RuleContext: []kyvernov2.RuleContext{{
				Rule: "rule",
				Trigger: kyverno.ResourceSpec{
					APIVersion: trigger.GetAPIVersion(),
					Kind:       trigger.GetKind(),
					Namespace:  trigger.GetNamespace(),
					Name:       trigger.GetName(),
				},
			}},
		},
	}

	require.NoError(t, controller.ProcessUR(ur))
	assert.False(t, statusControl.failed, "UR should not be marked as Failed")

	var sawException bool
	for _, e := range eventGen.events {
		if e.Reason == event.PolicySkipped && e.Regarding.Kind == "CELPolicyException" {
			sawException = true
			// The resource key must name the real trigger, not fall back to an empty "/".
			assert.Contains(t, e.Message, "ConfigMap/tenant-a/trigger-cm", "event message should identify the trigger resource")
			require.NotNil(t, e.Related, "event should carry the trigger as a related object")
			assert.Equal(t, "ConfigMap", e.Related.Kind)
			assert.Equal(t, "tenant-a", e.Related.Namespace)
			assert.Equal(t, "trigger-cm", e.Related.Name)
		}
	}
	assert.True(t, sawException, "skipped gpol rule with an exception should emit a PolicySkipped event")
}

const (
	mirrorPolicyName  = "tenant-settings-mirror"
	mirrorNamespace   = "tenant-a"
	mirrorTriggerUID  = "trigger-uid"
	mirrorDownstreamU = "downstream-uid"
)

// writeHookClient runs onWrite right after each successful UpdateResource. It
// stands in for the watch event of that write reaching handleUpdate before
// ProcessUR has refreshed the watcher cache.
type writeHookClient struct {
	dclient.Interface
	updates []*unstructured.Unstructured
	onWrite func(written *unstructured.Unstructured)
}

func (c *writeHookClient) UpdateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error) {
	res, err := c.Interface.UpdateResource(ctx, apiVersion, kind, namespace, obj, dryRun, subresources...)
	if err == nil {
		c.updates = append(c.updates, res.DeepCopy())
		if c.onWrite != nil {
			c.onWrite(res.DeepCopy())
		}
	}
	return res, err
}

func mirrorSpec(namespaced bool) policiesv1beta1.GeneratingPolicySpec {
	variables := []admissionregistrationv1.Variable{{
		Name: "configmap",
		Expression: `[
			{
				"kind": dyn("ConfigMap"),
				"apiVersion": dyn("v1"),
				"metadata": dyn({"name": "tenant-settings-mirror"}),
				"data": dyn({"QUOTA": string(object.data.quota)})
			}
		]`,
	}}
	apply := `generator.apply(variables.configmap)`
	if !namespaced {
		variables = append(variables, admissionregistrationv1.Variable{Name: "nsName", Expression: "object.metadata.namespace"})
		apply = `generator.apply(variables.nsName, variables.configmap)`
	}
	return policiesv1beta1.GeneratingPolicySpec{
		EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
			SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
		},
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"configmaps"},
					},
				},
			}},
		},
		Variables:  variables,
		Generation: []policiesv1beta1.Generation{{Expression: apply}},
	}
}

// mirrorFixture is a synchronized GeneratingPolicy or NamespacedGeneratingPolicy
// that mirrors a tenant ConfigMap, run through the real gpol engine and the
// real CEL context provider, so the labels on the downstream are the ones
// production stamps. The downstream already exists with the old quota and the
// watcher cache holds its hash.
type mirrorFixture struct {
	controller    *CELGenerateController
	wm            *WatchManager
	client        *writeHookClient
	statusControl *recordingStatusControl
	ur            *kyvernov2.UpdateRequest
	written       func() *unstructured.Unstructured
	cachedHash    func() string
}

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func newMirrorFixture(t *testing.T, policy policiesv1beta1.GeneratingPolicyLike, policyKey string) *mirrorFixture {
	t.Helper()
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })
	// NewContextProvider also publishes itself as the process-wide libs context.
	prevLibsCtx := libs.LibraryContext
	t.Cleanup(func() { libs.LibraryContext = prevLibsCtx })

	compiled, errs := gpolcompiler.NewCompiler().Compile(policy, nil)
	require.Empty(t, errs)

	trigger := makeUnstructured("", "", "v1", "ConfigMap", "tenant-settings", mirrorNamespace, mirrorTriggerUID, nil)
	require.NoError(t, unstructured.SetNestedField(trigger.Object, "50", "data", "quota"))
	scope := common.GeneratePolicyScopeCluster
	if policyKey != mirrorPolicyName {
		scope = common.GeneratePolicyScopeNamespaced
	}
	downstream := makeUnstructured("", "", "v1", "ConfigMap", "tenant-settings-mirror", mirrorNamespace, mirrorDownstreamU, map[string]string{
		kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
		common.GeneratePolicyLabel:      mirrorPolicyName,
		common.GeneratePolicyScopeLabel: scope,
		common.GenerateTriggerNSLabel:   mirrorNamespace,
		common.GenerateTriggerUIDLabel:  mirrorTriggerUID,
	})
	require.NoError(t, unstructured.SetNestedField(downstream.Object, "10", "data", "QUOTA"))

	fake, err := dclient.NewFakeClient(runtime.NewScheme(), nil, trigger, downstream)
	require.NoError(t, err)
	fake.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	client := &writeHookClient{Interface: fake}

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	libsCtx, err := libs.NewContextProvider(client, nil, nil, mapper, false)
	require.NoError(t, err)

	wm := &WatchManager{
		log:        logging.WithName("test-watch-manager"),
		client:     client,
		restMapper: mapper,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			configMapGVR: {
				watcher: watch.NewFake(),
				metadataCache: map[types.UID]Resource{
					downstream.GetUID(): {
						Name:      downstream.GetName(),
						Namespace: downstream.GetNamespace(),
						Labels:    downstream.GetLabels(),
						Hash:      reportutils.CalculateResourceHash(*downstream),
						Data:      downstream,
						PolicyKey: policyKey,
					},
				},
			},
		},
		policyRefs: map[string][]schema.GroupVersionResource{policyKey: {configMapGVR}},
		refCount:   map[schema.GroupVersionResource]int{configMapGVR: 1},
	}
	nsResolver := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	statusControl := &recordingStatusControl{}
	controller := &CELGenerateController{
		client:        client,
		restMapper:    mapper,
		context:       libsCtx,
		engine:        gpolengine.NewEngine(nsResolver, nil),
		provider:      &testProvider{policy: gpolengine.Policy{Policy: policy, CompiledPolicy: compiled}},
		watchManager:  wm,
		statusControl: statusControl,
		eventGen:      testEventGen{},
		log:           logging.WithName("test-gpol-controller"),
	}
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-mirror"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELGenerate,
			Policy: policyKey,
			RuleContext: []kyvernov2.RuleContext{{
				Rule:        "rule",
				Synchronize: true,
				Trigger: kyverno.ResourceSpec{
					APIVersion: trigger.GetAPIVersion(),
					Kind:       trigger.GetKind(),
					Namespace:  trigger.GetNamespace(),
					Name:       trigger.GetName(),
					UID:        trigger.GetUID(),
				},
			}},
		},
	}
	return &mirrorFixture{
		controller:    controller,
		wm:            wm,
		client:        client,
		statusControl: statusControl,
		ur:            ur,
		written: func() *unstructured.Unstructured {
			if len(client.updates) == 0 {
				return nil
			}
			return client.updates[0]
		},
		cachedHash: func() string {
			wm.lock.Lock()
			defer wm.lock.Unlock()
			return wm.dynamicWatchers[configMapGVR].metadataCache[downstream.GetUID()].Hash
		},
	}
}

func mirrorPolicies() []struct {
	name   string
	policy policiesv1beta1.GeneratingPolicyLike
	key    string
} {
	return []struct {
		name   string
		policy policiesv1beta1.GeneratingPolicyLike
		key    string
	}{
		{
			name: "GeneratingPolicy",
			policy: &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: mirrorPolicyName},
				Spec:       mirrorSpec(false),
			},
			key: mirrorPolicyName,
		},
		{
			name: "NamespacedGeneratingPolicy",
			policy: &policiesv1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: mirrorPolicyName, Namespace: mirrorNamespace},
				Spec:       mirrorSpec(true),
			},
			key: mirrorNamespace + "/" + mirrorPolicyName,
		},
	}
}

func quotaOf(t *testing.T, obj *unstructured.Unstructured) string {
	t.Helper()
	quota, _, err := unstructured.NestedString(obj.Object, "data", "QUOTA")
	require.NoError(t, err)
	return quota
}

// The watch event for the downstream write ProcessUR itself makes can reach
// handleUpdate before SyncWatchers has recorded that write's hash. That event
// must not be reverted to the previous content, for a cluster policy and for a
// namespaced one (whose UpdateRequest key is namespace/name while the label on
// the downstream carries the bare name).
func TestProcessUR_SyncDoesNotRevertOwnWriteBeforeCacheRefresh(t *testing.T) {
	for _, tc := range mirrorPolicies() {
		t.Run(tc.name, func(t *testing.T) {
			f := newMirrorFixture(t, tc.policy, tc.key)
			fired := false
			f.client.onWrite = func(written *unstructured.Unstructured) {
				if fired {
					return
				}
				fired = true
				f.wm.handleUpdate(written, configMapGVR)
			}

			require.NoError(t, f.controller.ProcessUR(f.ur))
			require.False(t, f.statusControl.failed, "UR must not be marked Failed: %s", f.statusControl.message)

			require.True(t, fired, "the generate call never wrote the downstream")
			require.Len(t, f.client.updates, 1, "only the generate write may reach the API server, a second update is a revert")
			assert.Equal(t, "50", quotaOf(t, f.client.updates[0]))
			assert.Equal(t, reportutils.CalculateResourceHash(*f.written()), f.cachedHash())
		})
	}
}

// A tenant edit that lands after ProcessUR's own write but before the watcher
// cache is refreshed is not reverted when its event arrives, so it has to be
// reverted once the generate window closes instead of being lost.
func TestProcessUR_SyncRevertsEditMadeBeforeCacheRefresh(t *testing.T) {
	for _, tc := range mirrorPolicies() {
		t.Run(tc.name, func(t *testing.T) {
			f := newMirrorFixture(t, tc.policy, tc.key)
			fired := false
			f.client.onWrite = func(written *unstructured.Unstructured) {
				if fired {
					return
				}
				fired = true
				edited := written.DeepCopy()
				require.NoError(t, unstructured.SetNestedField(edited.Object, "999", "data", "QUOTA"))
				f.wm.handleUpdate(written, configMapGVR)
				f.wm.handleUpdate(edited, configMapGVR)
			}

			require.NoError(t, f.controller.ProcessUR(f.ur))
			require.False(t, f.statusControl.failed, "UR must not be marked Failed: %s", f.statusControl.message)

			require.Len(t, f.client.updates, 2, "the generate write plus one revert of the edit")
			assert.Equal(t, "50", quotaOf(t, f.client.updates[0]))
			assert.Equal(t, "50", quotaOf(t, f.client.updates[1]))
			assert.Equal(t, reportutils.CalculateResourceHash(*f.written()), f.cachedHash())
		})
	}
}

type uidAssigningClient struct {
	dclient.Interface
	seq atomic.Int64
}

func (c *uidAssigningClient) CreateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool) (*unstructured.Unstructured, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		cp := u.DeepCopy()
		n := c.seq.Add(1)
		if cp.GetUID() == "" {
			cp.SetUID(types.UID(fmt.Sprintf("gen-uid-%d", n)))
		}
		if cp.GetResourceVersion() == "" {
			cp.SetResourceVersion(fmt.Sprintf("%d", n))
		}
		obj = cp
	}
	return c.Interface.CreateResource(ctx, apiVersion, kind, namespace, obj, dryRun)
}

// TestProcessUR_CloneSourceCreatedAfterPolicyAndRecreated is an end-to-end regression test
// for issue #10715 on CEL GeneratingPolicy:
//  1. A clone policy (resource.get) created BEFORE its source Secret exists registers a source
//     watch and immediately clones into all target namespaces when the source Secret is created,
//     and also re-clones when the source Secret is deleted and recreated with a new UID.
//  2. A cloneList policy (resource.list with label selector) created BEFORE any matching Secret
//     exists clones newly created or newly labeled Secrets, and cleans up clones when the label
//     is removed.
func TestProcessUR_CloneSourceCreatedAfterPolicyAndRecreated(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })

	prevLibsCtx := libs.LibraryContext
	t.Cleanup(func() { libs.LibraryContext = prevLibsCtx })

	newHarness := func(t *testing.T, policy *policiesv1beta1.GeneratingPolicy, initialObjs ...runtime.Object) (*CELGenerateController, *WatchManager, *uidAssigningClient, *recordingStatusControl) {
		t.Helper()
		compiled, errs := gpolcompiler.NewCompiler().Compile(policy, nil)
		require.Empty(t, errs)

		fake, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "secrets"}:    "SecretList",
			{Version: "v1", Resource: "namespaces"}: "NamespaceList",
		}, initialObjs...)
		require.NoError(t, err)
		fake.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{
			{Version: "v1", Resource: "secrets"},
			{Version: "v1", Resource: "namespaces"},
		}))
		client := &uidAssigningClient{Interface: fake}

		mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
		mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
		mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)

		libsCtx, err := libs.NewContextProvider(client, nil, nil, mapper, false)
		require.NoError(t, err)

		wm := NewWatchManager(logging.WithName("test-watch-manager"), client)
		t.Cleanup(wm.StopWatchers)

		statusControl := &recordingStatusControl{}
		ctrl := &CELGenerateController{
			client:     client,
			restMapper: mapper,
			context:    libsCtx,
			engine: gpolengine.NewEngine(func(name string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
			}, nil),
			provider:      &testProvider{policy: gpolengine.Policy{Policy: policy, CompiledPolicy: compiled}},
			watchManager:  wm,
			statusControl: statusControl,
			eventGen:      testEventGen{},
			log:           logging.WithName("test-gpol-controller"),
		}
		wm.SetRequeueTriggerFunc(func(_ context.Context, policyKey string, triggers []kyverno.ResourceSpec) error {
			rc := make([]kyvernov2.RuleContext, 0, len(triggers))
			for _, tr := range triggers {
				rc = append(rc, kyvernov2.RuleContext{
					Rule:        policyKey,
					Trigger:     tr,
					Synchronize: true,
				})
			}
			return ctrl.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-requeued"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:        kyvernov2.CELGenerate,
					Policy:      policyKey,
					RuleContext: rc,
				},
			})
		})
		return ctrl, wm, client, statusControl
	}

	t.Run("resource.get clone policy created before source and across source delete+recreate", func(t *testing.T) {
		ns1 := makeUnstructured("1", "", "v1", "Namespace", "target-namespace-1", "", "uid-ns-1", nil)
		ns2 := makeUnstructured("1", "", "v1", "Namespace", "target-namespace-2", "", "uid-ns-2", nil)
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "clone-secret-1-policy"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
					GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "source-namespace", "source-secret-1")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}

		ctrl, wm, client, statusCtrl := newHarness(t, policy, ns1, ns2)

		initialUR := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-initial"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns1)},
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns2)},
				},
			},
		}

		// Step 1: Policy evaluated BEFORE source-secret-1 exists -> UR fails diagnostically,
		// AND WatchManager registers the source watch on v1/secrets.
		require.NoError(t, ctrl.ProcessUR(initialUR))
		assert.True(t, statusCtrl.isFailed(), "missing source.Get should still surface failure on the initial UR")

		secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
		wm.lock.Lock()
		assert.GreaterOrEqual(t, wm.refCount[secretGVR], 1, "source watch must be registered despite initial NotFound")
		wm.lock.Unlock()

		// Step 2: Create source-secret-1 in source-namespace -> live watch delivers Added -> clones into both target namespaces!
		sourceV1 := makeUnstructured("10", "", "v1", "Secret", "source-secret-1", "source-namespace", "uid-source-v1", nil)
		require.NoError(t, unstructured.SetNestedField(sourceV1.Object, "dmFsdWUx", "data", "key1"))
		_, err := client.GetDynamicInterface().Resource(secretGVR).Namespace("source-namespace").Create(context.Background(), sourceV1, metav1.CreateOptions{})
		require.NoError(t, err)

		for _, targetNS := range []string{"target-namespace-1", "target-namespace-2"} {
			require.Eventually(t, func() bool {
				cloned, getErr := client.GetResource(context.Background(), "v1", "Secret", targetNS, "source-secret-1")
				if getErr != nil || cloned == nil {
					return false
				}
				val, _, _ := unstructured.NestedString(cloned.Object, "data", "key1")
				return val == "dmFsdWUx" && cloned.GetLabels()[common.GenerateSourceUIDLabel] == "uid-source-v1"
			}, 3*time.Second, 20*time.Millisecond, "expected secret cloned into %s after source creation", targetNS)
		}

		// Step 3: Delete source-secret-1 -> clones are deleted from both target namespaces, while source watch stays active.
		require.NoError(t, client.GetDynamicInterface().Resource(secretGVR).Namespace("source-namespace").Delete(context.Background(), "source-secret-1", metav1.DeleteOptions{}))
		for _, targetNS := range []string{"target-namespace-1", "target-namespace-2"} {
			require.Eventually(t, func() bool {
				_, getErr := client.GetResource(context.Background(), "v1", "Secret", targetNS, "source-secret-1")
				return getErr != nil
			}, 3*time.Second, 20*time.Millisecond, "expected clone in %s deleted when source deleted", targetNS)
		}

		// Step 4: Recreate source-secret-1 with a brand-new UID and new data -> clones are immediately recreated!
		sourceV2 := makeUnstructured("20", "", "v1", "Secret", "source-secret-1", "source-namespace", "uid-source-v2", nil)
		require.NoError(t, unstructured.SetNestedField(sourceV2.Object, "cm90YXRlZA==", "data", "key1"))
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("source-namespace").Create(context.Background(), sourceV2, metav1.CreateOptions{})
		require.NoError(t, err)

		for _, targetNS := range []string{"target-namespace-1", "target-namespace-2"} {
			require.Eventually(t, func() bool {
				cloned, getErr := client.GetResource(context.Background(), "v1", "Secret", targetNS, "source-secret-1")
				if getErr != nil || cloned == nil {
					return false
				}
				val, _, _ := unstructured.NestedString(cloned.Object, "data", "key1")
				return val == "cm90YXRlZA==" && cloned.GetLabels()[common.GenerateSourceUIDLabel] == "uid-source-v2"
			}, 3*time.Second, 20*time.Millisecond, "expected secret re-cloned into %s after source recreation", targetNS)
		}
	})

	t.Run("resource.list cloneList policy created before labeled sources and across label updates", func(t *testing.T) {
		ns1 := makeUnstructured("1", "", "v1", "Namespace", "target-ns", "", "uid-target-ns", nil)
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "sync-labeled-secrets"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
					GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "sources", Expression: `resource.List("v1", "secrets", "source-ns", {"kyverno.example.com/sync": "true"}).items`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, variables.sources)`},
				},
			},
		}

		ctrl, _, client, statusCtrl := newHarness(t, policy, ns1)
		secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

		initialUR := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-list-initial"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns1)},
				},
			},
		}

		// Step 1: Evaluated when 0 matching secrets exist -> UR succeeds with 0 resources and registers source watch.
		require.NoError(t, ctrl.ProcessUR(initialUR))
		assert.False(t, statusCtrl.isFailed())

		// Step 2: Create a matching labeled Secret -> immediately cloned into target-ns!
		labeledSec := makeUnstructured("10", "", "v1", "Secret", "sec-a", "source-ns", "uid-sec-a", map[string]string{
			"kyverno.example.com/sync": "true",
		})
		require.NoError(t, unstructured.SetNestedField(labeledSec.Object, "YWFh", "data", "k"))
		_, err := client.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Create(context.Background(), labeledSec, metav1.CreateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			cloned, getErr := client.GetResource(context.Background(), "v1", "Secret", "target-ns", "sec-a")
			return getErr == nil && cloned != nil
		}, 3*time.Second, 20*time.Millisecond)

		// Step 3: Remove the matching label from sec-a -> clone in target-ns is cleaned up!
		unlabeledSec := labeledSec.DeepCopy()
		unlabeledSec.SetResourceVersion("11")
		unlabeledSec.SetLabels(map[string]string{})
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Update(context.Background(), unlabeledSec, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			_, getErr := client.GetResource(context.Background(), "v1", "Secret", "target-ns", "sec-a")
			return getErr != nil
		}, 3*time.Second, 20*time.Millisecond, "deselected secret clone must be cleaned up")
	})
}
