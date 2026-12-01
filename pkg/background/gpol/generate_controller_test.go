package gpol

import (
	"context"
	"fmt"
	"strconv"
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
	failed  bool
	success bool
	message string
}

func (r *recordingStatusControl) Failed(_ string, message string, _ []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	r.failed = true
	r.message = message
	return nil, nil
}

func (r *recordingStatusControl) Success(string, []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	r.success = true
	return nil, nil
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

func mirrorObjectAndRequestSpec(namespaced bool) policiesv1beta1.GeneratingPolicySpec {
	variables := []admissionregistrationv1.Variable{{
		Name: "configmap",
		Expression: `[
			{
				"kind": dyn("ConfigMap"),
				"apiVersion": dyn("v1"),
				"metadata": dyn({"name": "tenant-settings-mirror"}),
				"data": dyn({
					"QUOTA": string(object.data.quota),
					"REQ_QUOTA": string(request.object.data.quota)
				})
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

// Regression test for kyverno/kyverno#10788: when rapid updates to a trigger
// cause an older UpdateRequest (or one retrying after a 409 conflict) to run
// after a newer UpdateRequest has already updated the downstream resource,
// ProcessUR must evaluate both `object` and `request.object` from the live
// persisted trigger rather than the frozen AdmissionRequest snapshot, so the
// downstream and WatchManager cache are never overwritten with stale data.
func TestProcessUR_StaleAdmissionRequestUsesLiveTrigger(t *testing.T) {
	cases := []struct {
		name   string
		policy policiesv1beta1.GeneratingPolicyLike
		key    string
	}{
		{
			name: "GeneratingPolicy",
			policy: &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: mirrorPolicyName},
				Spec:       mirrorObjectAndRequestSpec(false),
			},
			key: mirrorPolicyName,
		},
		{
			name: "NamespacedGeneratingPolicy",
			policy: &policiesv1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: mirrorPolicyName, Namespace: mirrorNamespace},
				Spec:       mirrorObjectAndRequestSpec(true),
			},
			key: mirrorNamespace + "/" + mirrorPolicyName,
		},
	}

	for _, tc := range cases {
		for _, op := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, op), func(t *testing.T) {
				f := newMirrorFixture(t, tc.policy, tc.key)

				// Advance the live trigger and downstream to "100" (simulating ur-10 having already succeeded).
				liveTrigger, err := f.client.GetResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, "tenant-settings")
				require.NoError(t, err)
				require.NoError(t, unstructured.SetNestedField(liveTrigger.Object, "100", "data", "quota"))
				_, err = f.client.Interface.UpdateResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, liveTrigger, false)
				require.NoError(t, err)

				staleTrigger := liveTrigger.DeepCopy()
				require.NoError(t, unstructured.SetNestedField(staleTrigger.Object, "4", "data", "quota"))
				staleRaw, err := staleTrigger.MarshalJSON()
				require.NoError(t, err)

				staleUR := f.ur.DeepCopy()
				staleUR.Name = "ur-stale-4"
				staleUR.Spec.Context.AdmissionRequestInfo = kyvernov2.AdmissionRequestInfoObject{
					Operation: op,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: op,
						Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
						Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
						Name:      "tenant-settings",
						Namespace: mirrorNamespace,
						Object:    runtime.RawExtension{Raw: staleRaw},
					},
				}

				require.NoError(t, f.controller.ProcessUR(staleUR))
				require.False(t, f.statusControl.failed, "UR must not fail: %s", f.statusControl.message)

				downstream, err := f.client.GetResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, "tenant-settings-mirror")
				require.NoError(t, err)
				gotObjQuota, _, err := unstructured.NestedString(downstream.Object, "data", "QUOTA")
				require.NoError(t, err)
				gotReqQuota, _, err := unstructured.NestedString(downstream.Object, "data", "REQ_QUOTA")
				require.NoError(t, err)
				assert.Equal(t, "100", gotObjQuota, "object must reflect the live trigger, not the stale admission payload")
				assert.Equal(t, "100", gotReqQuota, "request.object must reflect the live trigger, not the stale admission payload")
				assert.Equal(t, reportutils.CalculateResourceHash(*downstream), f.cachedHash(), "watcher cache must match the latest downstream")
			})
		}
	}
}

type concurrencyTrackingEngine struct {
	inner         gpolengine.Engine
	inFlight      atomic.Int32
	maxConcurrent atomic.Int32
}

func (e *concurrencyTrackingEngine) Handle(ctx context.Context, request celengine.EngineRequest, policy gpolengine.Policy, cacheRestore bool) (gpolengine.EngineResponse, error) {
	cur := e.inFlight.Add(1)
	defer e.inFlight.Add(-1)
	for {
		prev := e.maxConcurrent.Load()
		if cur <= prev || e.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	return e.inner.Handle(ctx, request, policy, cacheRestore)
}

type synchronizedFakeClient struct {
	dclient.Interface
	mu      sync.Mutex
	onWrite func(written *unstructured.Unstructured)
}

func (c *synchronizedFakeClient) GetResource(ctx context.Context, apiVersion, kind, namespace, name string, subresources ...string) (*unstructured.Unstructured, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res, err := c.Interface.GetResource(ctx, apiVersion, kind, namespace, name, subresources...)
	if err != nil || res == nil {
		return res, err
	}
	return res.DeepCopy(), nil
}

func (c *synchronizedFakeClient) ListResource(ctx context.Context, apiVersion, kind, namespace string, lselector *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Interface.ListResource(ctx, apiVersion, kind, namespace, lselector)
}

func (c *synchronizedFakeClient) CreateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool) (*unstructured.Unstructured, error) {
	c.mu.Lock()
	res, err := c.Interface.CreateResource(ctx, apiVersion, kind, namespace, obj, dryRun)
	var written *unstructured.Unstructured
	if err == nil && res != nil {
		written = res.DeepCopy()
	}
	c.mu.Unlock()
	if written != nil && c.onWrite != nil {
		c.onWrite(written)
	}
	return written, err
}

func (c *synchronizedFakeClient) UpdateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error) {
	c.mu.Lock()
	res, err := c.Interface.UpdateResource(ctx, apiVersion, kind, namespace, obj, dryRun, subresources...)
	var written *unstructured.Unstructured
	if err == nil && res != nil {
		written = res.DeepCopy()
	}
	c.mu.Unlock()
	if written != nil && c.onWrite != nil {
		c.onWrite(written)
	}
	return written, err
}

func (c *synchronizedFakeClient) setTriggerQuota(t *testing.T, quota string) []byte {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	live, err := c.Interface.GetResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, "tenant-settings")
	require.NoError(t, err)
	updated := live.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(updated.Object, quota, "data", "quota"))
	saved, err := c.Interface.UpdateResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, updated, false)
	require.NoError(t, err)
	raw, err := saved.MarshalJSON()
	require.NoError(t, err)
	return raw
}

// Regression test for kyverno/kyverno#10788: simulate rapid trigger updates
// processed concurrently by multiple background-controller workers (each
// instantiating its own CELGenerateController sharing one WatchManager) while
// downstream watch events arrive synchronously on write. Workers for the same
// policy/trigger must serialize, never revert a newer write, and converge on
// the final live trigger state with zero leaked trigger locks.
func TestProcessUR_ConcurrentRapidTriggerUpdatesSerializeAndConverge(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })
	prevLibsCtx := libs.LibraryContext
	t.Cleanup(func() { libs.LibraryContext = prevLibsCtx })

	policy := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mirrorPolicyName},
		Spec:       mirrorObjectAndRequestSpec(false),
	}
	compiled, errs := gpolcompiler.NewCompiler().Compile(policy, nil)
	require.Empty(t, errs)

	trigger := makeUnstructured("1", "", "v1", "ConfigMap", "tenant-settings", mirrorNamespace, mirrorTriggerUID, nil)
	require.NoError(t, unstructured.SetNestedField(trigger.Object, "0", "data", "quota"))
	downstream := makeUnstructured("1", "", "v1", "ConfigMap", "tenant-settings-mirror", mirrorNamespace, mirrorDownstreamU, map[string]string{
		kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
		common.GeneratePolicyLabel:      mirrorPolicyName,
		common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
		common.GenerateTriggerNSLabel:   mirrorNamespace,
		common.GenerateTriggerNameLabel: "tenant-settings",
		common.GenerateTriggerUIDLabel:  mirrorTriggerUID,
	})
	require.NoError(t, unstructured.SetNestedField(downstream.Object, "0", "data", "QUOTA"))
	require.NoError(t, unstructured.SetNestedField(downstream.Object, "0", "data", "REQ_QUOTA"))

	fake, err := dclient.NewFakeClient(runtime.NewScheme(), nil, trigger, downstream)
	require.NoError(t, err)
	fake.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	client := &synchronizedFakeClient{Interface: fake}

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
						PolicyKey: mirrorPolicyName,
					},
				},
			},
		},
		policyRefs: map[string][]schema.GroupVersionResource{mirrorPolicyName: {configMapGVR}},
		refCount:   map[schema.GroupVersionResource]int{configMapGVR: 1},
	}
	client.onWrite = func(written *unstructured.Unstructured) {
		if written.GetName() == "tenant-settings-mirror" {
			wm.handleUpdate(written, configMapGVR)
		}
	}

	nsResolver := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	trackedEngine := &concurrencyTrackingEngine{inner: gpolengine.NewEngine(nsResolver, nil)}
	provider := &testProvider{policy: gpolengine.Policy{Policy: policy, CompiledPolicy: compiled}}

	const totalUpdates = 25
	snapshots := make([][]byte, totalUpdates)
	for i := 0; i < totalUpdates; i++ {
		snapshots[i] = client.setTriggerQuota(t, strconv.Itoa(i+1))
	}

	// Launch all 25 UpdateRequests concurrently in reverse/out-of-order sequence
	// across distinct CELGenerateController instances (mirroring processUR in
	// pkg/background/update_request_controller.go).
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := totalUpdates - 1; i >= 0; i-- {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			statusCtrl := &recordingStatusControl{}
			ctrl := &CELGenerateController{
				client:        client,
				restMapper:    mapper,
				context:       libsCtx,
				engine:        trackedEngine,
				provider:      provider,
				watchManager:  wm,
				statusControl: statusCtrl,
				eventGen:      testEventGen{},
				log:           logging.WithName("test-gpol-controller"),
			}
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("ur-%d", idx+1)},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: mirrorPolicyName,
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							Operation: admissionv1.Update,
							AdmissionRequest: &admissionv1.AdmissionRequest{
								Operation: admissionv1.Update,
								Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
								Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
								Name:      "tenant-settings",
								Namespace: mirrorNamespace,
								Object:    runtime.RawExtension{Raw: snapshots[idx]},
							},
						},
					},
					RuleContext: []kyvernov2.RuleContext{{
						Rule:        "rule",
						Synchronize: true,
						Trigger: kyverno.ResourceSpec{
							APIVersion: "v1",
							Kind:       "ConfigMap",
							Namespace:  mirrorNamespace,
							Name:       "tenant-settings",
							UID:        mirrorTriggerUID,
						},
					}},
				},
			}
			require.NoError(t, ctrl.ProcessUR(ur))
			assert.False(t, statusCtrl.failed, "UR %d failed: %s", idx+1, statusCtrl.message)
		}(i)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int32(1), trackedEngine.maxConcurrent.Load(), "concurrent UpdateRequests for the same policy/trigger must be serialized")

	finalDownstream, err := client.GetResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, "tenant-settings-mirror")
	require.NoError(t, err)
	gotObjQuota, _, err := unstructured.NestedString(finalDownstream.Object, "data", "QUOTA")
	require.NoError(t, err)
	gotReqQuota, _, err := unstructured.NestedString(finalDownstream.Object, "data", "REQ_QUOTA")
	require.NoError(t, err)
	assert.Equal(t, "25", gotObjQuota)
	assert.Equal(t, "25", gotReqQuota)

	wm.lock.Lock()
	cachedHash := wm.dynamicWatchers[configMapGVR].metadataCache[downstream.GetUID()].Hash
	remainingLocks := len(wm.triggerLocks)
	wm.lock.Unlock()
	assert.Equal(t, reportutils.CalculateResourceHash(*finalDownstream), cachedHash)
	assert.Zero(t, remainingLocks, "all per-trigger locks must be released after concurrent workers finish")
}

// Guard that DELETE-triggered generation keeps `object` null and `oldObject`
// intact rather than overwriting `admReq.Object` with the deleted trigger.
func TestProcessUR_DeleteOperationPreservesOldObjectAndNullObject(t *testing.T) {
	prevReportingCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prevReportingCfg })
	prevLibsCtx := libs.LibraryContext
	t.Cleanup(func() { libs.LibraryContext = prevLibsCtx })

	policy := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "backup-on-delete"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "deleted-object-is-empty",
				Expression: "size(object) == 0 && request.object == null && oldObject.data.quota == '50'",
			}},
			Variables: []admissionregistrationv1.Variable{{
				Name: "backup",
				Expression: `[
					{
						"kind": dyn("ConfigMap"),
						"apiVersion": dyn("v1"),
						"metadata": dyn({"name": "deleted-backup"}),
						"data": dyn({
							"LAST_QUOTA": string(oldObject.data.quota),
							"REQ_LAST_QUOTA": string(request.oldObject.data.quota)
						})
					}
				]`,
			}},
			Generation: []policiesv1beta1.Generation{{
				Expression: `generator.apply(oldObject.metadata.namespace, variables.backup)`,
			}},
		},
	}
	compiled, errs := gpolcompiler.NewCompiler().Compile(policy, nil)
	require.Empty(t, errs)

	// Empty cluster: trigger has already been deleted.
	fake, err := dclient.NewFakeClient(runtime.NewScheme(), nil)
	require.NoError(t, err)
	fake.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	libsCtx, err := libs.NewContextProvider(fake, nil, nil, mapper, false)
	require.NoError(t, err)

	deletedTrigger := makeUnstructured("9", "", "v1", "ConfigMap", "tenant-settings", mirrorNamespace, mirrorTriggerUID, nil)
	require.NoError(t, unstructured.SetNestedField(deletedTrigger.Object, "50", "data", "quota"))
	oldRaw, err := deletedTrigger.MarshalJSON()
	require.NoError(t, err)

	statusCtrl := &recordingStatusControl{}
	controller := &CELGenerateController{
		client:     fake,
		restMapper: mapper,
		context:    libsCtx,
		engine: gpolengine.NewEngine(func(name string) *corev1.Namespace {
			return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		}, nil),
		provider:      &testProvider{policy: gpolengine.Policy{Policy: policy, CompiledPolicy: compiled}},
		watchManager:  &WatchManager{log: logging.WithName("test-wm"), client: fake, restMapper: mapper},
		statusControl: statusCtrl,
		eventGen:      testEventGen{},
		log:           logging.WithName("test-gpol-controller"),
	}

	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-delete-trigger"},
		Spec: kyvernov2.UpdateRequestSpec{
			Type:   kyvernov2.CELGenerate,
			Policy: "backup-on-delete",
			Context: kyvernov2.UpdateRequestSpecContext{
				AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
					Operation: admissionv1.Delete,
					AdmissionRequest: &admissionv1.AdmissionRequest{
						Operation: admissionv1.Delete,
						Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
						Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
						Name:      "tenant-settings",
						Namespace: mirrorNamespace,
						OldObject: runtime.RawExtension{Raw: oldRaw},
					},
				},
			},
			RuleContext: []kyvernov2.RuleContext{{
				Rule: "backup-on-delete",
				Trigger: kyverno.ResourceSpec{
					APIVersion: "v1",
					Kind:       "ConfigMap",
					Namespace:  mirrorNamespace,
					Name:       "tenant-settings",
					UID:        mirrorTriggerUID,
				},
			}},
		},
	}

	require.NoError(t, controller.ProcessUR(ur))
	require.False(t, statusCtrl.failed, "DELETE UR must succeed: %s", statusCtrl.message)

	backup, err := fake.GetResource(t.Context(), "v1", "ConfigMap", mirrorNamespace, "deleted-backup")
	require.NoError(t, err)
	lastQuota, _, err := unstructured.NestedString(backup.Object, "data", "LAST_QUOTA")
	require.NoError(t, err)
	reqLastQuota, _, err := unstructured.NestedString(backup.Object, "data", "REQ_LAST_QUOTA")
	require.NoError(t, err)
	assert.Equal(t, "50", lastQuota)
	assert.Equal(t, "50", reqLastQuota)
}
