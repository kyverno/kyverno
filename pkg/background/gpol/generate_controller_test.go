package gpol

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	"github.com/kyverno/kyverno/pkg/cel/matching"
	gpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	gpolengine "github.com/kyverno/kyverno/pkg/cel/policies/gpol/engine"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/logging"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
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

type capturingEngine struct {
	requests []celengine.EngineRequest
}

func (e *capturingEngine) Handle(_ context.Context, req celengine.EngineRequest, p gpolengine.Policy, _ bool) (gpolengine.EngineResponse, error) {
	e.requests = append(e.requests, req)
	return gpolengine.EngineResponse{
		Trigger: &unstructured.Unstructured{},
		Policies: []gpolengine.GeneratingPolicyResponse{{
			Policy: p.Policy,
			Result: engineapi.RulePass("rule", engineapi.Generation, "ok", nil),
		}},
	}, nil
}

type testProvider struct {
	mu       sync.Mutex
	policy   gpolengine.Policy
	getCalls int
}

func (p *testProvider) Get(context.Context, string) (gpolengine.Policy, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.getCalls++
	return p.policy, nil
}

func (p *testProvider) HasExceptions(string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return hasActivePolicyExceptions(p.policy.Exceptions), nil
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
	mu           sync.Mutex
	failed       bool
	success      bool
	message      string
	genResources []kyverno.ResourceSpec
}

func (r *recordingStatusControl) Failed(_ string, message string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed = true
	r.message = message
	r.genResources = append([]kyverno.ResourceSpec(nil), genResources...)
	return nil, nil
}

func (r *recordingStatusControl) Success(_ string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.success = true
	r.genResources = append([]kyverno.ResourceSpec(nil), genResources...)
	return nil, nil
}

func (r *recordingStatusControl) lastGeneratedResources() []kyverno.ResourceSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]kyverno.ResourceSpec(nil), r.genResources...)
}

func (r *recordingStatusControl) isSuccess() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.success
}

func (r *recordingStatusControl) getMessage() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.message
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
	seq         atomic.Int64
	writeMu     sync.Mutex
	onWrite     func(namespace string, obj *unstructured.Unstructured)
	watchMu     sync.Mutex
	watchCounts map[string]int
}

func (c *uidAssigningClient) recordWatch(resource, namespace string) {
	key := resource + "/" + namespace
	c.watchMu.Lock()
	if c.watchCounts == nil {
		c.watchCounts = map[string]int{}
	}
	c.watchCounts[key]++
	c.watchMu.Unlock()
}

func (c *uidAssigningClient) waitForWatch(t *testing.T, resource, namespace string, minCount int) {
	t.Helper()
	key := resource + "/" + namespace
	require.Eventually(t, func() bool {
		c.watchMu.Lock()
		defer c.watchMu.Unlock()
		return c.watchCounts[key] >= minCount
	}, 5*time.Second, 5*time.Millisecond, "timed out waiting for %d watch(es) on %s in namespace %q", minCount, resource, namespace)
}

func (c *uidAssigningClient) recordWrite(namespace string, obj interface{}) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return
	}
	c.writeMu.Lock()
	fn := c.onWrite
	c.writeMu.Unlock()
	if fn != nil {
		fn(namespace, u.DeepCopy())
	}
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
	c.recordWrite(namespace, obj)
	return c.Interface.CreateResource(ctx, apiVersion, kind, namespace, obj, dryRun)
}

func (c *uidAssigningClient) UpdateResource(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool, subresources ...string) (*unstructured.Unstructured, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok && u.GetUID() == "" {
		if existing, err := c.Interface.GetResource(ctx, apiVersion, kind, namespace, u.GetName()); err == nil && existing != nil && existing.GetUID() != "" {
			cp := u.DeepCopy()
			cp.SetUID(existing.GetUID())
			obj = cp
		}
	}
	c.recordWrite(namespace, obj)
	return c.Interface.UpdateResource(ctx, apiVersion, kind, namespace, obj, dryRun, subresources...)
}

func (c *uidAssigningClient) ApplyResource(ctx context.Context, apiVersion, kind, namespace, name string, obj interface{}, dryRun bool, fieldManager string, subresources ...string) (*unstructured.Unstructured, error) {
	c.recordWrite(namespace, obj)
	return c.Interface.ApplyResource(ctx, apiVersion, kind, namespace, name, obj, dryRun, fieldManager, subresources...)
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

	newHarness := func(t *testing.T, policy policiesv1beta1.GeneratingPolicyLike, initialObjs ...runtime.Object) (*CELGenerateController, *WatchManager, *uidAssigningClient, *recordingStatusControl) {
		t.Helper()
		compiled, errs := gpolcompiler.NewCompiler().Compile(policy, nil)
		require.Empty(t, errs)

		fake, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "secrets"}:    "SecretList",
			{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
			{Version: "v1", Resource: "namespaces"}: "NamespaceList",
		}, initialObjs...)
		require.NoError(t, err)
		fake.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{
			{Version: "v1", Resource: "secrets"},
			{Version: "v1", Resource: "configmaps"},
			{Version: "v1", Resource: "namespaces"},
		}))
		client := &uidAssigningClient{Interface: fake}
		dynFake := fake.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		origWatchChain := slices.Clone(dynFake.WatchReactionChain)
		dynFake.PrependWatchReactor("*", func(action ktesting.Action) (bool, watch.Interface, error) {
			for _, reactor := range origWatchChain {
				if !reactor.Handles(action) {
					continue
				}
				handled, ret, reactErr := reactor.React(action)
				if !handled {
					continue
				}
				if reactErr == nil {
					client.recordWatch(action.GetResource().Resource, action.GetNamespace())
				}
				return true, ret, reactErr
			}
			return false, nil, nil
		})

		mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
		mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
		mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
		mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)

		libsCtx, err := libs.NewContextProvider(client, nil, nil, mapper, false)
		require.NoError(t, err)

		wm := NewWatchManager(logging.WithName("test-watch-manager"), client)
		wm.sourceRetryInterval = 10 * time.Millisecond
		t.Cleanup(wm.Shutdown)

		statusControl := &recordingStatusControl{}
		ctrl := &CELGenerateController{
			client:     client,
			restMapper: mapper,
			context:    libsCtx,
			engine: gpolengine.NewEngine(func(name string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
			}, matching.NewMatcher()),
			provider:      &testProvider{policy: gpolengine.Policy{Policy: policy, CompiledPolicy: compiled}},
			watchManager:  wm,
			statusControl: statusControl,
			eventGen:      testEventGen{},
			log:           logging.WithName("test-gpol-controller"),
		}
		wm.SetRequeueTriggerFunc(func(reqCtx context.Context, policyKey string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			rc := make([]kyvernov2.RuleContext, 0, len(triggers))
			for _, tr := range triggers {
				rc = append(rc, kyvernov2.RuleContext{
					Rule:        policyKey,
					Trigger:     tr,
					Synchronize: true,
				})
			}
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-requeued"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:        kyvernov2.CELGenerate,
					Policy:      policyKey,
					RuleContext: rc,
				},
			}
			if op := SourceEventOperationFromContext(reqCtx); op != "" {
				ur.Spec.Context.AdmissionRequestInfo.Operation = op
			}
			err := ctrl.ProcessUR(ur)
			return nil, err
		})
		return ctrl, wm, client, statusControl
	}

	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

	t.Run("resource.get clone policy created before source and across source delete+recreate", func(t *testing.T) {
		cases := []struct {
			name       string
			policyKey  string
			sourceNS   string
			sourceName string
			clonedName string
			targetNSs  []string
			build      func() (policiesv1beta1.GeneratingPolicyLike, []*unstructured.Unstructured)
		}{
			{
				name:       "cluster GeneratingPolicy",
				policyKey:  "clone-secret-1-policy",
				sourceNS:   "source-namespace",
				sourceName: "source-secret-1",
				clonedName: "source-secret-1",
				targetNSs:  []string{"target-namespace-1", "target-namespace-2"},
				build: func() (policiesv1beta1.GeneratingPolicyLike, []*unstructured.Unstructured) {
					ns1 := makeUnstructured("1", "", "v1", "Namespace", "target-namespace-1", "", "uid-ns-1", nil)
					ns2 := makeUnstructured("1", "", "v1", "Namespace", "target-namespace-2", "", "uid-ns-2", nil)
					pol := &policiesv1beta1.GeneratingPolicy{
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
					return pol, []*unstructured.Unstructured{ns1, ns2}
				},
			},
			{
				name:       "UPDATE-only cluster GeneratingPolicy",
				policyKey:  "clone-secret-update-only",
				sourceNS:   "source-namespace",
				sourceName: "source-secret-1",
				clonedName: "source-secret-1",
				targetNSs:  []string{"target-namespace-1"},
				build: func() (policiesv1beta1.GeneratingPolicyLike, []*unstructured.Unstructured) {
					ns1 := makeUnstructured("1", "", "v1", "Namespace", "target-namespace-1", "", "uid-ns-1", nil)
					pol := &policiesv1beta1.GeneratingPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "clone-secret-update-only"},
						Spec: policiesv1beta1.GeneratingPolicySpec{
							EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
								SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
								GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
							},
							MatchConstraints: &admissionregistrationv1.MatchResources{
								ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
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
					return pol, []*unstructured.Unstructured{ns1}
				},
			},
			{
				name:       "NamespacedGeneratingPolicy",
				policyKey:  "tenant-ns/clone-secret-ngpol",
				sourceNS:   "tenant-ns",
				sourceName: "template-secret",
				clonedName: "app-cfg-clone",
				targetNSs:  []string{"tenant-ns"},
				build: func() (policiesv1beta1.GeneratingPolicyLike, []*unstructured.Unstructured) {
					cm := makeUnstructured("1", "", "v1", "ConfigMap", "app-cfg", "tenant-ns", "uid-cm-1", nil)
					pol := &policiesv1beta1.NamespacedGeneratingPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "clone-secret-ngpol", Namespace: "tenant-ns"},
						Spec: policiesv1beta1.GeneratingPolicySpec{
							EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
								SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
								GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
							},
							MatchConstraints: &admissionregistrationv1.MatchResources{
								ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
									RuleWithOperations: admissionregistrationv1.RuleWithOperations{
										Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
										Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
									},
								}},
							},
							Variables: []admissionregistrationv1.Variable{
								{Name: "source", Expression: `resource.Get("v1", "secrets", "template-secret")`},
								{
									Name: "cloned",
									Expression: `[{
										"apiVersion": dyn("v1"),
										"kind": dyn("Secret"),
										"metadata": dyn({
											"name": object.metadata.name + "-clone",
											"uid": variables.source.metadata.uid,
											"resourceVersion": variables.source.metadata.resourceVersion
										}),
										"data": variables.source.data
									}]`,
								},
							},
							Generation: []policiesv1beta1.Generation{
								{Expression: `generator.Apply(variables.cloned)`},
							},
						},
					}
					return pol, []*unstructured.Unstructured{cm}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				policy, triggers := tc.build()
				initialObjs := make([]runtime.Object, len(triggers))
				rc := make([]kyvernov2.RuleContext, len(triggers))
				for i, tr := range triggers {
					initialObjs[i] = tr
					rc[i] = kyvernov2.RuleContext{
						Rule:        tc.policyKey,
						Synchronize: true,
						Trigger:     common.ResourceSpecFromUnstructured(*tr),
					}
				}
				ctrl, wm, client, statusCtrl := newHarness(t, policy, initialObjs...)

				initialUR := &kyvernov2.UpdateRequest{
					ObjectMeta: metav1.ObjectMeta{Name: "ur-initial"},
					Spec: kyvernov2.UpdateRequestSpec{
						Type:        kyvernov2.CELGenerate,
						Policy:      tc.policyKey,
						RuleContext: rc,
					},
				}

				// Step 1: Evaluated BEFORE source exists -> UR fails diagnostically AND registers source watch.
				require.NoError(t, ctrl.ProcessUR(initialUR))
				assert.True(t, statusCtrl.isFailed(), "missing source.Get should still surface failure on the initial UR")

				srcKey := sourceWatchKey{GVR: secretGVR, Namespace: tc.sourceNS}
				wm.lock.Lock()
				assert.GreaterOrEqual(t, wm.sourceRefCount[srcKey], 1, "source watch must be registered despite initial NotFound")
				wm.lock.Unlock()

				// Step 2: Create source Secret -> live watch delivers Added -> clones into all target namespaces!
				sourceV1 := makeUnstructured("10", "", "v1", "Secret", tc.sourceName, tc.sourceNS, "uid-source-v1", nil)
				require.NoError(t, unstructured.SetNestedField(sourceV1.Object, "dmFsdWUx", "data", "key1"))
				_, err := client.GetDynamicInterface().Resource(secretGVR).Namespace(tc.sourceNS).Create(context.Background(), sourceV1, metav1.CreateOptions{})
				require.NoError(t, err)

				for _, targetNS := range tc.targetNSs {
					require.Eventually(t, func() bool {
						cloned, getErr := client.GetResource(context.Background(), "v1", "Secret", targetNS, tc.clonedName)
						if getErr != nil || cloned == nil {
							return false
						}
						val, _, _ := unstructured.NestedString(cloned.Object, "data", "key1")
						return val == "dmFsdWUx" && cloned.GetLabels()[common.GenerateSourceUIDLabel] == "uid-source-v1"
					}, 3*time.Second, 20*time.Millisecond, "expected secret cloned into %s after source creation", targetNS)
				}

				// Step 3: Delete source Secret -> clones are deleted while source watch stays active.
				require.NoError(t, client.GetDynamicInterface().Resource(secretGVR).Namespace(tc.sourceNS).Delete(context.Background(), tc.sourceName, metav1.DeleteOptions{}))
				for _, targetNS := range tc.targetNSs {
					require.Eventually(t, func() bool {
						_, getErr := client.GetResource(context.Background(), "v1", "Secret", targetNS, tc.clonedName)
						return getErr != nil
					}, 3*time.Second, 20*time.Millisecond, "expected clone in %s deleted when source deleted", targetNS)
				}

				// Step 4: Recreate source Secret with a brand-new UID and new data -> clones immediately recreated!
				sourceV2 := makeUnstructured("20", "", "v1", "Secret", tc.sourceName, tc.sourceNS, "uid-source-v2", nil)
				require.NoError(t, unstructured.SetNestedField(sourceV2.Object, "cm90YXRlZA==", "data", "key1"))
				_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace(tc.sourceNS).Create(context.Background(), sourceV2, metav1.CreateOptions{})
				require.NoError(t, err)

				for _, targetNS := range tc.targetNSs {
					require.Eventually(t, func() bool {
						cloned, getErr := client.GetResource(context.Background(), "v1", "Secret", targetNS, tc.clonedName)
						if getErr != nil || cloned == nil {
							return false
						}
						val, _, _ := unstructured.NestedString(cloned.Object, "data", "key1")
						return val == "cm90YXRlZA==" && cloned.GetLabels()[common.GenerateSourceUIDLabel] == "uid-source-v2"
					}, 3*time.Second, 20*time.Millisecond, "expected secret re-cloned into %s after source recreation", targetNS)
				}
			})
		}
	})

	t.Run("resource.list cloneList policy created before labeled sources and across selector entry and exit", func(t *testing.T) {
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

		// Step 2 (Selector ENTRY via Update): Create an UNLABELED Secret -> confirm not cloned -> add matching label -> cloned!
		initiallyUnlabeled := makeUnstructured("8", "", "v1", "Secret", "sec-entered", "source-ns", "uid-sec-entered", nil)
		require.NoError(t, unstructured.SetNestedField(initiallyUnlabeled.Object, "ZW50ZXI=", "data", "k"))
		_, err := client.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Create(context.Background(), initiallyUnlabeled, metav1.CreateOptions{})
		require.NoError(t, err)
		_, getErr := client.GetResource(context.Background(), "v1", "Secret", "target-ns", "sec-entered")
		require.Error(t, getErr, "unlabeled secret must not be cloned before entering selector")

		nowLabeled := initiallyUnlabeled.DeepCopy()
		nowLabeled.SetResourceVersion("9")
		nowLabeled.SetLabels(map[string]string{"kyverno.example.com/sync": "true"})
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Update(context.Background(), nowLabeled, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			cloned, err := client.GetResource(context.Background(), "v1", "Secret", "target-ns", "sec-entered")
			return err == nil && cloned != nil
		}, 3*time.Second, 20*time.Millisecond, "secret entering selector via update must be cloned")

		// Step 3 (Matching creation + Selector EXIT via Update): Create matching sec-a -> cloned -> remove label -> cleaned up!
		labeledSec := makeUnstructured("10", "", "v1", "Secret", "sec-a", "source-ns", "uid-sec-a", map[string]string{
			"kyverno.example.com/sync": "true",
		})
		require.NoError(t, unstructured.SetNestedField(labeledSec.Object, "YWFh", "data", "k"))
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Create(context.Background(), labeledSec, metav1.CreateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			cloned, err := client.GetResource(context.Background(), "v1", "Secret", "target-ns", "sec-a")
			return err == nil && cloned != nil
		}, 3*time.Second, 20*time.Millisecond)

		unlabeledSec := labeledSec.DeepCopy()
		unlabeledSec.SetResourceVersion("11")
		unlabeledSec.SetLabels(map[string]string{})
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Update(context.Background(), unlabeledSec, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			_, err := client.GetResource(context.Background(), "v1", "Secret", "target-ns", "sec-a")
			return err != nil
		}, 3*time.Second, 20*time.Millisecond, "deselected secret clone must be cleaned up")
	})

	t.Run("source-dependent matchConditions and partial failure retain source watches", func(t *testing.T) {
		ns1 := makeUnstructured("1", "", "v1", "Namespace", "target-ns", "", "uid-target-ns", nil)
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "gated-multi-source"},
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
					// Exclude CREATE on namespaces so background evaluation must select UPDATE (#14)!
					ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "gate-data-ready",
					Expression: `resource.Get("v1", "secrets", "gate-ns", "gate").data.ready == "dHJ1ZQ=="`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "secA", Expression: `resource.Get("v1", "secrets", "src-a", "secret-a")`},
					{Name: "secB", Expression: `resource.Get("v1", "secrets", "src-b", "secret-b")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.secA, variables.secB])`},
				},
			},
		}

		secA := makeUnstructured("2", "", "v1", "Secret", "secret-a", "src-a", "uid-sec-a", nil)
		secB := makeUnstructured("3", "", "v1", "Secret", "secret-b", "src-b", "uid-sec-b", nil)
		gateFalse := makeUnstructured("4", "", "v1", "Secret", "gate", "gate-ns", "uid-gate", nil)
		require.NoError(t, unstructured.SetNestedField(gateFalse.Object, "ZmFsc2U=", "data", "ready"))
		ctrl, wm, client, _ := newHarness(t, policy, ns1, secA, secB, gateFalse)

		initialUR := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-gated"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns1)},
				},
			},
		}

		// Step 1: gate exists with data.ready != "true" -> matchCondition evaluates to false (res.Result == nil),
		// gate-ns watch MUST stay registered!
		require.NoError(t, ctrl.ProcessUR(initialUR))
		wm.lock.Lock()
		gateRefs := wm.sourceRefCount[sourceWatchKey{GVR: secretGVR, Namespace: "gate-ns"}]
		wm.lock.Unlock()
		assert.Equal(t, 1, gateRefs, "matchCondition source read must stay watched when res.Result == nil")

		// Step 2: Update ONLY gate's data (same name, same labels, new RV) -> handleSourceUpdate requeues
		// trigger (and ExcludeResourceRules excludes CREATE so UPDATE is selected!) -> clones secret-a and secret-b!
		gateTrue := gateFalse.DeepCopy()
		gateTrue.SetResourceVersion("5")
		require.NoError(t, unstructured.SetNestedField(gateTrue.Object, "dHJ1ZQ==", "data", "ready"))
		_, err := client.GetDynamicInterface().Resource(secretGVR).Namespace("gate-ns").Update(context.Background(), gateTrue, metav1.UpdateOptions{})
		require.NoError(t, err)

		for _, name := range []string{"secret-a", "secret-b"} {
			require.Eventually(t, func() bool {
				got, getErr := client.GetResource(context.Background(), "v1", "Secret", "target-ns", name)
				return getErr == nil && got != nil
			}, 3*time.Second, 20*time.Millisecond, "expected %s cloned once gate Secret data changed to ready", name)
		}

		// Step 3: Delete secret-a and run a failing retry -> evaluation fails at secA before reaching secB,
		// yet AddSourceWatchersWithToken must retain src-b's watch registration!
		require.NoError(t, client.GetDynamicInterface().Resource(secretGVR).Namespace("src-a").Delete(context.Background(), "secret-a", metav1.DeleteOptions{}))
		require.NoError(t, ctrl.ProcessUR(initialUR))

		wm.lock.Lock()
		srcBRefs := wm.sourceRefCount[sourceWatchKey{GVR: secretGVR, Namespace: "src-b"}]
		wm.lock.Unlock()
		assert.Equal(t, 1, srcBRefs, "partial evaluation failure must preserve previously registered src-b watch")

		// Step 4: Replace trigger Namespace with a new UID -> ProcessUR with old trigger UID detects
		// ErrTriggerNotFound and releases all stale source watches for the old trigger UID (#12)!
		cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
		require.NoError(t, client.GetDynamicInterface().Resource(cmGVR).Delete(context.Background(), "target-ns", metav1.DeleteOptions{}))
		nsReplaced := makeUnstructured("20", "", "v1", "Namespace", "target-ns", "", "uid-target-ns-v2", nil)
		_, err = client.GetDynamicInterface().Resource(cmGVR).Create(context.Background(), nsReplaced, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, ctrl.ProcessUR(initialUR))

		wm.lock.Lock()
		remainingForOldTrigger := len(wm.watchedSources[policy.Name])
		wm.lock.Unlock()
		assert.Zero(t, remainingForOldTrigger, "UID-replaced trigger must release its old source watches")
	})

	t.Run("source event operation forwards CREATE and UPDATE without fallback and gates operation-specific matchCondition", func(t *testing.T) {
		ns1 := makeUnstructured("1", "", "v1", "Namespace", "op-target-ns", "", "uid-op-ns", nil)
		// MatchConstraints allows BOTH CREATE and UPDATE (no ExcludeResourceRules), so without
		// source event operation forwarding backgroundOperationForTrigger would always choose CREATE!
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "op-forwarding-policy"},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "op-src-ns", "src-sec")`},
					{
						Name: "derived",
						Expression: `[{
							"apiVersion": dyn("v1"),
							"kind": dyn("Secret"),
							"metadata": dyn({
								"name": "derived-sec",
								"annotations": {
									"observed-op": string(request.operation)
								}
							}),
							"data": variables.source.data
						}]`,
					},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, variables.derived)`},
				},
			},
		}

		ctrl, _, client, _ := newHarness(t, policy, ns1)
		initialUR := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-op-init"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns1)},
				},
			},
		}
		require.NoError(t, ctrl.ProcessUR(initialUR))

		// 1. Source Added forwards CREATE.
		src1 := makeUnstructured("2", "", "v1", "Secret", "src-sec", "op-src-ns", "uid-op-src", nil)
		require.NoError(t, unstructured.SetNestedField(src1.Object, "d29ybGQ=", "data", "k"))
		_, err := client.GetDynamicInterface().Resource(secretGVR).Namespace("op-src-ns").Create(context.Background(), src1, metav1.CreateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			got, getErr := client.GetResource(context.Background(), "v1", "Secret", "op-target-ns", "derived-sec")
			return getErr == nil && got != nil && got.GetAnnotations()["observed-op"] == string(admissionv1.Create)
		}, 3*time.Second, 20*time.Millisecond, "source Added must forward CREATE operation to CEL request")

		// 2. Source Modified forwards UPDATE even when CREATE is also allowed by MatchConstraints!
		src2 := src1.DeepCopy()
		src2.SetResourceVersion("3")
		require.NoError(t, unstructured.SetNestedField(src2.Object, "djI=", "data", "k"))
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("op-src-ns").Update(context.Background(), src2, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			got, getErr := client.GetResource(context.Background(), "v1", "Secret", "op-target-ns", "derived-sec")
			return getErr == nil && got != nil && got.GetAnnotations()["observed-op"] == string(admissionv1.Update)
		}, 3*time.Second, 20*time.Millisecond, "source Modified must forward UPDATE operation instead of falling back to CREATE")
	})

	t.Run("non-matching trigger update with zero tracked sources releases obsolete source watch", func(t *testing.T) {
		ns1 := makeUnstructured("1", "", "v1", "Namespace", "labeled-target-ns", "", "uid-labeled-ns", map[string]string{"sync-target": "true"})
		src := makeUnstructured("2", "", "v1", "Secret", "shared-sec", "obs-src-ns", "uid-obs-src", nil)
		require.NoError(t, unstructured.SetNestedField(src.Object, "YWFh", "data", "k"))
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "selector-release-policy"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
					GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ObjectSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"sync-target": "true"}},
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "obs-src-ns", "shared-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}

		ctrl, wm, client, _ := newHarness(t, policy, ns1, src)
		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-sel-rel"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns1)},
				},
			},
		}
		require.NoError(t, ctrl.ProcessUR(ur))

		wm.lock.Lock()
		initialRefs := wm.sourceRefCount[sourceWatchKey{GVR: secretGVR, Namespace: "obs-src-ns"}]
		wm.lock.Unlock()
		assert.Equal(t, 1, initialRefs)

		// Remove sync-target=true from trigger Namespace -> matchConstraints fails before any resource.Get runs!
		nsUnlabeled := ns1.DeepCopy()
		nsUnlabeled.SetResourceVersion("5")
		nsUnlabeled.SetLabels(map[string]string{})
		nsGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
		_, err := client.GetDynamicInterface().Resource(nsGVR).Update(context.Background(), nsUnlabeled, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.NoError(t, ctrl.ProcessUR(ur))

		wm.lock.Lock()
		afterRefs := wm.sourceRefCount[sourceWatchKey{GVR: secretGVR, Namespace: "obs-src-ns"}]
		_, stillTracked := wm.watchedSources[policy.Name]
		wm.lock.Unlock()
		assert.Zero(t, afterRefs, "source watcher must be released when trigger stops matching matchConstraints")
		assert.False(t, stillTracked, "watchedSources entry must be cleared when trigger stops matching with zero trackedSources")
	})

	t.Run("source-gated matchCondition re-evaluates and deletes clone when source stops matching", func(t *testing.T) {
		ns1 := makeUnstructured("1", "", "v1", "Namespace", "mc-target-ns", "", "uid-mc-ns", nil)
		src := makeUnstructured("2", "", "v1", "Secret", "gated-sec", "mc-src-ns", "uid-gated-src", nil)
		require.NoError(t, unstructured.SetNestedField(src.Object, "dHJ1ZQ==", "data", "allow"))
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "source-gated-clone-policy"},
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
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "source-must-allow",
					Expression: `resource.Get("v1", "secrets", "mc-src-ns", "gated-sec").data.allow == "dHJ1ZQ=="`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "gated-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		assert.False(t, isPureClonePolicySpec(&policy.Spec), "matchCondition reading resource must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "nsName", Expression: "object.metadata.name"},
				{Name: "sources", Expression: `resource.List("v1", "secrets", "mc-src-ns", {"sync": "true"}).items`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply(variables.nsName, (variables.sources).filter(s, s.data.allow == "dHJ1ZQ=="))`},
			},
		}), "parenthesized CEL filter on source variable must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "nsName", Expression: "object.metadata.name"},
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", request.operation == "CREATE" ? "s1" : "s2")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply(variables.nsName, [variables.source])`},
			},
		}), "operation-dependent resource.Get argument must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "nsName", Expression: `request.operation == "CREATE" ? "ns-a" : "ns-b"`},
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply(variables.nsName, [variables.source])`},
			},
		}), "operation-dependent target namespace variable must disable direct clone fast path")
		assert.True(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "nsName", Expression: "object.metadata.name"},
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply(variables.nsName, [variables.source])`},
			},
		}), "plain static clone policy must remain eligible for direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "var-mc", Expression: `variables.source.data.allow == "dHJ1ZQ=="`},
			},
			Variables: []admissionregistrationv1.Variable{
				{Name: "nsName", Expression: "object.metadata.name"},
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply(variables.nsName, [variables.source])`},
			},
		}), "matchCondition referencing source variable must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply(request.operation == "CREATE" ? "ns-a" : "ns-b", [variables.source])`},
			},
		}), "operation-dependent inline target namespace must disable direct clone fast path")
		assert.True(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply("ns-a", [variables.source])`},
			},
		}), "literal inline target namespace must remain eligible for direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "op-mc", Expression: `request.operation == "CREATE"`},
			},
			Variables: []admissionregistrationv1.Variable{
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply("ns-a", [variables.source])`},
			},
		}), "matchCondition referencing request must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "old-mc", Expression: `oldObject == null`},
			},
			Variables: []admissionregistrationv1.Variable{
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply("ns-a", [variables.source])`},
			},
		}), "matchCondition referencing oldObject must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
				{Key: "src-rev", ValueExpression: `variables.source.metadata.resourceVersion`},
			},
			Variables: []admissionregistrationv1.Variable{
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1")`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply("ns-a", [variables.source])`},
			},
		}), "auditAnnotations must disable direct clone fast path")
		assert.False(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "source", Expression: `resource.Get("v1", "secrets", "mc-src-ns", "s1").items`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply("ns-a", variables.source)`},
			},
		}), "resource.Get(...).items must disable direct clone fast path")
		assert.True(t, isPureClonePolicySpec(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{
				{Name: "sources", Expression: `resource.List("v1", "secrets", "mc-src-ns", {"sync": "true"}).items`},
			},
			Generation: []policiesv1beta1.Generation{
				{Expression: `generator.Apply("ns-a", variables.sources)`},
			},
		}), "resource.List(...).items must remain eligible for direct clone fast path")
		for _, tc := range []struct {
			name string
			expr string
			want bool
		}{
			{
				name: "request.oldObject field chain",
				expr: `request.operation == 'UPDATE' && request.oldObject.metadata.labels.phase == 'v1'`,
				want: true,
			},
			{
				name: "single parenthesized request receiver",
				expr: `(request).oldObject != null`,
				want: true,
			},
			{
				name: "nested parenthesized request receiver",
				expr: `((request)).oldObject != null`,
				want: true,
			},
			{
				name: "bracket indexed request receiver",
				expr: `request["oldObject"] != null`,
				want: true,
			},
			{
				name: "unrelated object field named oldObject",
				expr: `object.oldObject == "custom-field"`,
				want: false,
			},
			{
				name: "parenthesized unrelated object receiver",
				expr: `(object).oldObject != null`,
				want: false,
			},
		} {
			assert.Equal(t, tc.want, celExprReferencesOldObject(tc.expr), tc.name)
		}

		ctrl, _, client, _ := newHarness(t, policy, ns1, src)
		var (
			writesMu     sync.Mutex
			targetWrites []string
		)
		client.writeMu.Lock()
		client.onWrite = func(namespace string, obj *unstructured.Unstructured) {
			if namespace == "mc-target-ns" && obj.GetName() == "gated-sec" {
				val, _, _ := unstructured.NestedString(obj.Object, "data", "allow")
				writesMu.Lock()
				targetWrites = append(targetWrites, val)
				writesMu.Unlock()
			}
		}
		client.writeMu.Unlock()

		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-mc-gated"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*ns1)},
				},
			},
		}
		require.NoError(t, ctrl.ProcessUR(ur))

		gotInitial, err := client.GetResource(context.Background(), "v1", "Secret", "mc-target-ns", "gated-sec")
		require.NoError(t, err)
		require.NotNil(t, gotInitial)

		// Update gated-sec so matchConditions becomes false -> fast path must NOT copy excluded data or suppress ProcessUR!
		srcDenied := src.DeepCopy()
		srcDenied.SetResourceVersion("5")
		require.NoError(t, unstructured.SetNestedField(srcDenied.Object, "ZmFsc2U=", "data", "allow"))
		_, err = client.GetDynamicInterface().Resource(secretGVR).Namespace("mc-src-ns").Update(context.Background(), srcDenied, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			_, getErr := client.GetResource(context.Background(), "v1", "Secret", "mc-target-ns", "gated-sec")
			return apierrors.IsNotFound(getErr)
		}, 3*time.Second, 20*time.Millisecond, "clone must be deleted when source change makes matchConditions false")

		writesMu.Lock()
		assert.NotContains(t, targetWrites, "ZmFsc2U=", "denied source revision must never be copied to target Secret before deletion")
		writesMu.Unlock()

		// Also verify parenthesized CEL filter on a List source end-to-end!
		nsFilter := makeUnstructured("1", "", "v1", "Namespace", "filter-target-ns", "", "uid-filter-ns", nil)
		srcFilter := makeUnstructured("2", "", "v1", "Secret", "filter-sec", "filter-src-ns", "uid-filter-src", map[string]string{"sync": "true"})
		require.NoError(t, unstructured.SetNestedField(srcFilter.Object, "dHJ1ZQ==", "data", "allow"))
		filterPolicy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "parenthesized-filter-clone-policy"},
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
					{Name: "sources", Expression: `resource.List("v1", "secrets", "filter-src-ns", {"sync": "true"}).items`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, dyn(variables.sources).filter(s, s.data.allow == "dHJ1ZQ=="))`},
				},
			},
		}
		ctrlF, _, clientF, _ := newHarness(t, filterPolicy, nsFilter, srcFilter)
		var (
			filterWritesMu sync.Mutex
			filterWrites   []string
		)
		clientF.writeMu.Lock()
		clientF.onWrite = func(namespace string, obj *unstructured.Unstructured) {
			if namespace == "filter-target-ns" && obj.GetName() == "filter-sec" {
				val, _, _ := unstructured.NestedString(obj.Object, "data", "allow")
				filterWritesMu.Lock()
				filterWrites = append(filterWrites, val)
				filterWritesMu.Unlock()
			}
		}
		clientF.writeMu.Unlock()

		require.NoError(t, ctrlF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-filter"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: filterPolicy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: filterPolicy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*nsFilter)},
				},
			},
		}))
		_, err = clientF.GetResource(context.Background(), "v1", "Secret", "filter-target-ns", "filter-sec")
		require.NoError(t, err)

		srcFilterDenied := srcFilter.DeepCopy()
		srcFilterDenied.SetResourceVersion("6")
		require.NoError(t, unstructured.SetNestedField(srcFilterDenied.Object, "ZmFsc2U=", "data", "allow"))
		_, err = clientF.GetDynamicInterface().Resource(secretGVR).Namespace("filter-src-ns").Update(context.Background(), srcFilterDenied, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			_, getErr := clientF.GetResource(context.Background(), "v1", "Secret", "filter-target-ns", "filter-sec")
			return apierrors.IsNotFound(getErr)
		}, 3*time.Second, 20*time.Millisecond, "filtered-out clone must be deleted rather than overwritten via fast path")
		filterWritesMu.Lock()
		assert.NotContains(t, filterWrites, "ZmFsc2U=", "filtered-out source revision must never be copied to target Secret")
		filterWritesMu.Unlock()
	})

	t.Run("UPDATE-only policy with oldObject matchCondition preserves clone across synthetic requeue", func(t *testing.T) {
		nsOld := makeUnstructured("1", "", "v1", "Namespace", "oldobj-target-ns", "", "uid-oldobj-ns", map[string]string{"phase": "v1"})
		nsNew := makeUnstructured("2", "", "v1", "Namespace", "oldobj-target-ns", "", "uid-oldobj-ns", map[string]string{"phase": "v2"})
		src := makeUnstructured("3", "", "v1", "Secret", "oldobj-sec", "oldobj-src-ns", "uid-oldobj-src", nil)
		require.NoError(t, unstructured.SetNestedField(src.Object, "aGVsbG8=", "data", "k"))
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "oldobj-update-only-policy"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "needs-old-object",
					Expression: `oldObject != null && oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "oldobj-src-ns", "oldobj-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}

		ctrl, _, client, statusCtrl := newHarness(t, policy, nsNew, src)
		rawOld, err := nsOld.MarshalJSON()
		require.NoError(t, err)
		rawNew, err := nsNew.MarshalJSON()
		require.NoError(t, err)

		admittedUR := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-admitted-update"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      nsNew.GetName(),
							Object:    runtime.RawExtension{Raw: rawNew},
							OldObject: runtime.RawExtension{Raw: rawOld},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*nsNew)},
				},
			},
		}
		require.NoError(t, ctrl.ProcessUR(admittedUR))

		cloned, err := client.GetResource(context.Background(), "v1", "Secret", "oldobj-target-ns", "oldobj-sec")
		require.NoError(t, err)
		require.NotNil(t, cloned)

		// Synthetic background/source-requeued ProcessUR (AdmissionRequest == nil) must NOT delete the clone or mark UR failed!
		syntheticUR := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-synthetic-update"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: policy.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: policy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*nsNew)},
				},
			},
			Status: kyvernov2.UpdateRequestStatus{
				GeneratedResources: []kyverno.ResourceSpec{common.ResourceSpecFromUnstructured(*cloned)},
			},
		}
		require.NoError(t, ctrl.ProcessUR(syntheticUR))
		assert.False(t, statusCtrl.isFailed(), "synthetic UPDATE skip must not fail UR")

		preserved, err := client.GetResource(context.Background(), "v1", "Secret", "oldobj-target-ns", "oldobj-sec")
		require.NoError(t, err, "synthetic UPDATE without oldObject must preserve existing clone")
		require.NotNil(t, preserved)

		// Also verify CREATE+UPDATE policy with guarded oldObject matchCondition (`request.operation == 'UPDATE' || (request.operation == 'DELETE' && oldObject != null)`):
		// a synthetic UPDATE requeue must NOT rewrite UPDATE into CREATE and delete the clone!
		guardedPolicy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "guarded-oldobj-create-update-policy"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "update-or-delete-with-old",
					Expression: `request.operation == 'UPDATE' || (request.operation == 'DELETE' && oldObject != null)`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "oldobj-src-ns", "oldobj-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlG, _, clientG, statusCtrlG := newHarness(t, guardedPolicy, nsNew, src)
		admittedGuardedUR := admittedUR.DeepCopy()
		admittedGuardedUR.Spec.Policy = guardedPolicy.Name
		admittedGuardedUR.Spec.RuleContext[0].Rule = guardedPolicy.Name
		require.NoError(t, ctrlG.ProcessUR(admittedGuardedUR))

		guardedClone, err := clientG.GetResource(context.Background(), "v1", "Secret", "oldobj-target-ns", "oldobj-sec")
		require.NoError(t, err)
		require.NotNil(t, guardedClone)

		syntheticGuardedUR := syntheticUR.DeepCopy()
		syntheticGuardedUR.Spec.Policy = guardedPolicy.Name
		syntheticGuardedUR.Spec.RuleContext[0].Rule = guardedPolicy.Name
		syntheticGuardedUR.Status.GeneratedResources = []kyverno.ResourceSpec{common.ResourceSpecFromUnstructured(*guardedClone)}
		require.NoError(t, ctrlG.ProcessUR(syntheticGuardedUR))
		assert.False(t, statusCtrlG.isFailed())

		preservedGuarded, err := clientG.GetResource(context.Background(), "v1", "Secret", "oldobj-target-ns", "oldobj-sec")
		require.NoError(t, err, "synthetic UPDATE on CREATE+UPDATE policy must not turn into CREATE non-match and delete clone")
		require.NotNil(t, preservedGuarded)

		// Unknown-operation catch-up/reconnect requeue (Operation == "", Synchronize == true) must also preserve the clone instead of falling back to CREATE!
		unknownOpGuardedUR := syntheticGuardedUR.DeepCopy()
		unknownOpGuardedUR.Spec.Context.AdmissionRequestInfo.Operation = ""
		require.NoError(t, ctrlG.ProcessUR(unknownOpGuardedUR))
		assert.False(t, statusCtrlG.isFailed())
		preservedAfterUnknownOp, err := clientG.GetResource(context.Background(), "v1", "Secret", "oldobj-target-ns", "oldobj-sec")
		require.NoError(t, err, "empty-operation catch-up/reconnect requeue must not delete clone on oldObject-gated policy")
		require.NotNil(t, preservedAfterUnknownOp)

		// Also verify PolicyException added AFTER initial evaluation disables the direct-clone fast path and re-evaluates the exemption!
		polexTargetNS := makeUnstructured("1", "", "v1", "Namespace", "polex-target-ns", "", "uid-polex-ns", nil)
		polexSrc := makeUnstructured("2", "", "v1", "Secret", "polex-sec", "polex-src-ns", "uid-polex-src", nil)
		require.NoError(t, unstructured.SetNestedField(polexSrc.Object, "djE=", "data", "k"))
		purePolicy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "polex-clone-policy"},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "polex-src-ns", "polex-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlP, wmP, clientP, _ := newHarness(t, purePolicy, polexTargetNS, polexSrc)
		var (
			polexWritesMu sync.Mutex
			polexWrites   []string
		)
		clientP.writeMu.Lock()
		clientP.onWrite = func(namespace string, obj *unstructured.Unstructured) {
			if namespace == "polex-target-ns" && obj.GetName() == "polex-sec" {
				val, _, _ := unstructured.NestedString(obj.Object, "data", "k")
				polexWritesMu.Lock()
				polexWrites = append(polexWrites, val)
				polexWritesMu.Unlock()
			}
		}
		clientP.writeMu.Unlock()

		require.NoError(t, ctrlP.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-polex-init"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: purePolicy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: purePolicy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*polexTargetNS)},
				},
			},
		}))
		initialPolexClone, err := clientP.GetResource(context.Background(), "v1", "Secret", "polex-target-ns", "polex-sec")
		require.NoError(t, err)
		require.NotNil(t, initialPolexClone)
		clientP.waitForWatch(t, "secrets", "polex-src-ns", 1)
		clientP.waitForWatch(t, "secrets", "", 1)

		// Dynamically attach a matching PolicyException to the provider after initial evaluation!
		polex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "exempt-polex-target", Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				PolicyRefs: []policiesv1beta1.PolicyRef{{Name: purePolicy.Name, Kind: "GeneratingPolicy"}},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "exempt-ns",
					Expression: `object.metadata.name == "polex-target-ns"`,
				}},
			},
		}
		compiledWithPolex, errs := gpolcompiler.NewCompiler().Compile(purePolicy, []*policiesv1beta1.PolicyException{polex})
		require.Empty(t, errs)
		prov := ctrlP.provider.(*testProvider)
		prov.mu.Lock()
		prov.policy = gpolengine.Policy{
			Policy:         purePolicy,
			Exceptions:     []*policiesv1beta1.PolicyException{polex},
			CompiledPolicy: compiledWithPolex,
		}
		prov.mu.Unlock()

		// Source update must NOT bypass the newly active PolicyException via direct fast path; it must requeue ProcessUR (releasing source watch on RuleStatusSkip) and never propagate djI=!
		polexSrcV2 := polexSrc.DeepCopy()
		polexSrcV2.SetResourceVersion("9")
		require.NoError(t, unstructured.SetNestedField(polexSrcV2.Object, "djI=", "data", "k"))
		_, err = clientP.GetDynamicInterface().Resource(secretGVR).Namespace("polex-src-ns").Update(context.Background(), polexSrcV2, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			wmP.lock.Lock()
			_, stillWatchingSources := wmP.watchedSources[purePolicy.Name]
			wmP.lock.Unlock()
			return !stillWatchingSources
		}, 3*time.Second, 20*time.Millisecond, "newly active PolicyException must force ProcessUR re-evaluation instead of direct-clone fast path")

		// Send a SECOND source revision AFTER watchedSources removal and deterministically process its downstream watch event!
		polexSrcV3 := polexSrcV2.DeepCopy()
		polexSrcV3.SetResourceVersion("10")
		require.NoError(t, unstructured.SetNestedField(polexSrcV3.Object, "djM=", "data", "k"))
		_, err = clientP.GetDynamicInterface().Resource(secretGVR).Namespace("polex-src-ns").Update(context.Background(), polexSrcV3, metav1.UpdateOptions{})
		require.NoError(t, err)
		wmP.handleUpdate(polexSrcV3, secretGVR)

		polexWritesMu.Lock()
		assert.NotContains(t, polexWrites, "djI=", "first post-exception source revision must never write to target Secret")
		assert.NotContains(t, polexWrites, "djM=", "post-skip source revision after watchedSources removal must never write to target Secret")
		polexWritesMu.Unlock()

		afterPolexClone, err := clientP.GetResource(context.Background(), "v1", "Secret", "polex-target-ns", "polex-sec")
		require.NoError(t, err)
		gotVal, _, _ := unstructured.NestedString(afterPolexClone.Object, "data", "k")
		assert.Equal(t, "djE=", gotVal, "exempted trigger must not receive updated source data via fast path")

		// Removing the PolicyException and triggering RequeuePolicyTriggers must clear the skip marker,
		// catch the clone up to djM=, restore watchedSources, and propagate subsequent djQ= updates!
		compiledWithoutPolex, errs := gpolcompiler.NewCompiler().Compile(purePolicy, nil)
		require.Empty(t, errs)
		prov.mu.Lock()
		prov.policy = gpolengine.Policy{
			Policy:         purePolicy,
			CompiledPolicy: compiledWithoutPolex,
		}
		prov.mu.Unlock()
		assert.Equal(t, 1, wmP.RequeuePolicyTriggers(purePolicy.Name))
		clientP.waitForWatch(t, "secrets", "polex-src-ns", 2)
		require.Eventually(t, func() bool {
			c, getErr := clientP.GetResource(context.Background(), "v1", "Secret", "polex-target-ns", "polex-sec")
			if getErr != nil || c == nil {
				return false
			}
			v, _, _ := unstructured.NestedString(c.Object, "data", "k")
			return v == "djM="
		}, 3*time.Second, 20*time.Millisecond, "removing PolicyException must re-evaluate skipped trigger and catch clone up")

		prov.mu.Lock()
		getCallsBeforeFastUpdate := prov.getCalls
		prov.mu.Unlock()
		polexSrcV4 := polexSrcV3.DeepCopy()
		polexSrcV4.SetResourceVersion("11")
		require.NoError(t, unstructured.SetNestedField(polexSrcV4.Object, "djQ=", "data", "k"))
		_, err = clientP.GetDynamicInterface().Resource(secretGVR).Namespace("polex-src-ns").Update(context.Background(), polexSrcV4, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			resumedClone, getErr := clientP.GetResource(context.Background(), "v1", "Secret", "polex-target-ns", "polex-sec")
			if getErr != nil || resumedClone == nil {
				return false
			}
			resumedVal, _, _ := unstructured.NestedString(resumedClone.Object, "data", "k")
			if resumedVal != "djQ=" {
				return false
			}
			wmP.lock.Lock()
			sw := wmP.sourceWatchers[sourceWatchKey{GVR: secretGVR, Namespace: "polex-src-ns"}]
			wmP.lock.Unlock()
			if sw == nil {
				return false
			}
			sw.mu.Lock()
			observed := sw.lastObjects[polexSrc.GetUID()]
			sw.mu.Unlock()
			return observed.resourceVersion == "11"
		}, 5*time.Second, 20*time.Millisecond, "cleared skip marker must allow subsequent source updates to propagate again")
		prov.mu.Lock()
		getCallsAfterFastUpdate := prov.getCalls
		prov.mu.Unlock()
		assert.Equal(t, getCallsBeforeFastUpdate, getCallsAfterFastUpdate, "HasExceptions fast check must not invoke provider.Get CEL recompilation on watch events")

		// Also verify policyReferencesOldObject covers Variables and Generation expressions, and canAllowDirectCloneFastPath rejects cross-GVR clones!
		assert.True(t, policyReferencesOldObject(&policiesv1beta1.GeneratingPolicySpec{
			Variables: []admissionregistrationv1.Variable{{Name: "prev", Expression: "oldObject.metadata.name"}},
		}))
		assert.True(t, policyReferencesOldObject(&policiesv1beta1.GeneratingPolicySpec{
			Generation: []policiesv1beta1.Generation{{Expression: `generator.Apply(request.oldObject.metadata.name, [])`}},
		}))
		for _, tc := range []struct {
			name        string
			expr        string
			rejectFalse bool
			wantNeeds   bool
		}{
			{
				name:      "null-safe eq ternary variable",
				expr:      `oldObject == null ? object.metadata.name : oldObject.metadata.name`,
				wantNeeds: false,
			},
			{
				name:      "null-safe neq ternary variable",
				expr:      `request.oldObject != null ? request.oldObject.metadata.name : object.metadata.name`,
				wantNeeds: false,
			},
			{
				name:      "optional orValue fallback",
				expr:      `request.?oldObject.?metadata.?name.orValue(object.metadata.name)`,
				wantNeeds: false,
			},
			{
				name:        "matchCondition with false null fallback still needs history",
				expr:        `oldObject == null ? false : oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
				rejectFalse: true,
				wantNeeds:   true,
			},
			{
				name:      "null literal fallback still needs history",
				expr:      `oldObject == null ? null : oldObject.metadata.name`,
				wantNeeds: true,
			},
			{
				name:      "unguarded field access needs history",
				expr:      `oldObject.metadata.name`,
				wantNeeds: true,
			},
			{
				name:      "has(request.oldObject) is true even when oldObject is null in BuildRawRequestMap",
				expr:      `has(request.oldObject) ? request.oldObject.metadata.name : object.metadata.name`,
				wantNeeds: true,
			},
		} {
			assert.Equal(t, tc.wantNeeds, celExprNeedsOldObject(tc.expr, tc.rejectFalse), tc.name)
		}
		cmFromSec := makeUnstructured("1", "", "v1", "ConfigMap", "derived-cm", "polex-target-ns", "uid-cm-from-sec", map[string]string{
			common.GenerateSourceUIDLabel: "uid-polex-src",
		})
		assert.False(t, canAllowDirectCloneFastPath(
			&purePolicy.Spec,
			ctrlP.restMapper,
			polexTargetNS.GetUID(),
			[]libs.WatchedSource{{GVR: secretGVR, Namespace: "polex-src-ns", Name: "polex-sec", Found: true, UID: "uid-polex-src"}},
			[]*unstructured.Unstructured{cmFromSec},
		), "cross-GVR generated resource must disable direct-clone fast path")

		// Verify CREATE-only synchronized generateExisting policy with oldObject referenced ONLY in auditAnnotations
		// still generates the missing clone on an empty-operation synthetic UpdateRequest!
		auditNS := makeUnstructured("1", "", "v1", "Namespace", "audit-create-ns", "", "uid-audit-create-ns", nil)
		auditSrc := makeUnstructured("2", "", "v1", "Secret", "audit-create-sec", "audit-src-ns", "uid-audit-create-src", nil)
		require.NoError(t, unstructured.SetNestedField(auditSrc.Object, "Y3JlYXRlZA==", "data", "k"))
		createOnlyAuditPolicy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "create-only-audit-oldobj-policy"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
					GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				AuditAnnotations: []admissionregistrationv1.AuditAnnotation{{
					Key:             "prev-rv",
					ValueExpression: `request.operation == 'UPDATE' ? string(oldObject.metadata.resourceVersion) : 'created'`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "audit-src-ns", "audit-create-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlAudit, _, clientAudit, statusAudit := newHarness(t, createOnlyAuditPolicy, auditNS, auditSrc)
		require.NoError(t, ctrlAudit.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-create-only-audit-empty-op"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: createOnlyAuditPolicy.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: createOnlyAuditPolicy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*auditNS)},
				},
			},
		}))
		assert.False(t, statusAudit.isFailed())
		auditClone, err := clientAudit.GetResource(context.Background(), "v1", "Secret", "audit-create-ns", "audit-create-sec")
		require.NoError(t, err, "CREATE-only synchronized policy referencing oldObject only in auditAnnotations must generate clone on empty-op UR")
		require.NotNil(t, auditClone)

		// Verify UPDATE-only synchronized policy with explicit null-safe oldObject fallback variable
		// reaches source tracking for a not-yet-created source and clones it once created!
		nullSafeNS := makeUnstructured("1", "", "v1", "Namespace", "nullsafe-target-ns", "", "uid-nullsafe-ns", nil)
		nullSafeUpdatePolicy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "update-only-nullsafe-oldobj-policy"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "targetNS", Expression: `oldObject == null ? object.metadata.name : oldObject.metadata.name`},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "nullsafe-src-ns", "late-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.targetNS, [variables.source])`},
				},
			},
		}
		ctrlNSafe, _, clientNSafe, _ := newHarness(t, nullSafeUpdatePolicy, nullSafeNS)
		// Initial evaluation runs before "late-sec" exists; resource.Get errors, but null-safe oldObject variable must NOT be pre-skipped so source watcher is registered!
		require.NoError(t, ctrlNSafe.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-nullsafe-missing-src"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: nullSafeUpdatePolicy.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: nullSafeUpdatePolicy.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*nullSafeNS)},
				},
			},
		}))

		lateNullSafeSrc := makeUnstructured("3", "", "v1", "Secret", "late-sec", "nullsafe-src-ns", "uid-late-nullsafe-sec", nil)
		require.NoError(t, unstructured.SetNestedField(lateNullSafeSrc.Object, "bGF0ZQ==", "data", "k"))
		_, err = clientNSafe.GetDynamicInterface().Resource(secretGVR).Namespace("nullsafe-src-ns").Create(context.Background(), lateNullSafeSrc, metav1.CreateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			c, getErr := clientNSafe.GetResource(context.Background(), "v1", "Secret", "nullsafe-target-ns", "late-sec")
			return getErr == nil && c != nil
		}, 3*time.Second, 20*time.Millisecond, "UPDATE-only policy with null-safe oldObject fallback must watch missing source and clone it when created")

		// Verify zero-source failed synchronized re-evaluation invalidates complete/allowDirectClone while retaining live source watches!
		zeroFailNS := makeUnstructured("1", "", "v1", "Namespace", "zerofail-target-ns", "", "uid-zerofail-ns", nil)
		zeroFailSrc := makeUnstructured("2", "", "v1", "Secret", "zerofail-sec", "zerofail-src-ns", "uid-zerofail-src", nil)
		require.NoError(t, unstructured.SetNestedField(zeroFailSrc.Object, "djE=", "data", "k"))
		zeroFailPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "zerofail-clone-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "zerofail-src-ns", "zerofail-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlZF, wmZF, _, statusZF := newHarness(t, zeroFailPol, zeroFailNS, zeroFailSrc)
		provZF := ctrlZF.provider.(*testProvider)
		require.NoError(t, ctrlZF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-zf-1"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: zeroFailPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: zeroFailPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*zeroFailNS)},
				},
			},
		}))
		wmZF.lock.Lock()
		zfEntryBefore := wmZF.watchedSources[zeroFailPol.Name][zeroFailNS.GetUID()]
		wmZF.lock.Unlock()
		assert.True(t, zfEntryBefore.complete)
		assert.True(t, zfEntryBefore.allowDirectClone)
		assert.Len(t, zfEntryBefore.sources, 1)

		// Now update the policy so evaluation fails in a matchCondition BEFORE reading any source!
		brokenPol := zeroFailPol.DeepCopy()
		brokenPol.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
			Name:       "early-div-zero",
			Expression: `(1 / (object.metadata.name == "zerofail-target-ns" ? 0 : 1)) == 1`,
		}}
		compiledBroken, errsBroken := gpolcompiler.NewCompiler().Compile(brokenPol, nil)
		require.Empty(t, errsBroken)
		provZF.mu.Lock()
		provZF.policy = gpolengine.Policy{Policy: brokenPol, CompiledPolicy: compiledBroken}
		provZF.mu.Unlock()

		require.NoError(t, ctrlZF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-zf-2"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: zeroFailPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: zeroFailPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*zeroFailNS)},
				},
			},
		}))
		assert.True(t, statusZF.isFailed(), "early matchCondition runtime error must mark UR failed")
		wmZF.lock.Lock()
		zfEntryAfter := wmZF.watchedSources[zeroFailPol.Name][zeroFailNS.GetUID()]
		wmZF.lock.Unlock()
		assert.False(t, zfEntryAfter.complete, "zero-source failed evaluation must mark watchedSources incomplete")
		assert.False(t, zfEntryAfter.allowDirectClone, "zero-source failed evaluation must disable direct-clone fast path")
		assert.Len(t, zfEntryAfter.sources, 1, "previously watched source dependency must remain registered for recovery")

		// Verify full PolicyException with reportResult: pass preserves synchronized clones and blocks propagation!
		passPolexNS := makeUnstructured("1", "", "v1", "Namespace", "pass-polex-ns", "", "uid-pass-polex-ns", nil)
		passPolexSrc := makeUnstructured("2", "", "v1", "Secret", "pass-polex-sec", "pass-polex-src-ns", "uid-pass-polex-src", nil)
		require.NoError(t, unstructured.SetNestedField(passPolexSrc.Object, "djE=", "data", "k"))
		passPolexPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "pass-polex-clone-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "pass-polex-src-ns", "pass-polex-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlPassEx, wmPassEx, clientPassEx, _ := newHarness(t, passPolexPol, passPolexNS, passPolexSrc)
		ctrlPassEx.bindWatchManagerCallbacks()
		provPassEx := ctrlPassEx.provider.(*testProvider)
		require.NoError(t, ctrlPassEx.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-pass-polex-init"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: passPolexPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: passPolexPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*passPolexNS)},
				},
			},
		}))
		passCloneInit, err := clientPassEx.GetResource(context.Background(), "v1", "Secret", "pass-polex-ns", "pass-polex-sec")
		require.NoError(t, err)
		require.NotNil(t, passCloneInit)

		passPolex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "exempt-pass-result", Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				ReportResult: "pass",
				PolicyRefs:   []policiesv1beta1.PolicyRef{{Name: passPolexPol.Name, Kind: "GeneratingPolicy"}},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "match-ns",
					Expression: `object.metadata.name == "pass-polex-ns"`,
				}},
			},
		}
		compiledWithPassPolex, errsPassPolex := gpolcompiler.NewCompiler().Compile(passPolexPol, []*policiesv1beta1.PolicyException{passPolex})
		require.Empty(t, errsPassPolex)
		provPassEx.mu.Lock()
		provPassEx.policy = gpolengine.Policy{
			Policy:         passPolexPol,
			CompiledPolicy: compiledWithPassPolex,
			Exceptions:     []*policiesv1beta1.PolicyException{passPolex},
		}
		provPassEx.mu.Unlock()

		statusExempt := &recordingStatusControl{}
		ctrlPassEx.statusControl = statusExempt
		require.NoError(t, ctrlPassEx.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-pass-polex-exempt"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: passPolexPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: passPolexPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*passPolexNS)},
				},
			},
			Status: kyvernov2.UpdateRequestStatus{
				GeneratedResources: []kyverno.ResourceSpec{common.ResourceSpecFromUnstructured(*passCloneInit)},
			},
		}))
		assert.False(t, statusExempt.isFailed())
		assert.True(t, statusExempt.isSuccess(), "exemption request itself must write Success status")
		gotExemptResources := statusExempt.lastGeneratedResources()
		require.Len(t, gotExemptResources, 1, "exemption must carry forward verified Status.GeneratedResources in Success")
		assert.Equal(t, passCloneInit.GetUID(), gotExemptResources[0].UID)
		passCloneAfter, err := clientPassEx.GetResource(context.Background(), "v1", "Secret", "pass-polex-ns", "pass-polex-sec")
		require.NoError(t, err, "full PolicyException with reportResult: pass must preserve existing synchronized clone")
		require.NotNil(t, passCloneAfter)
		wmPassEx.lock.Lock()
		assert.True(t, wmPassEx.isTriggerSkippedLocked(passPolexPol.Name, passPolexNS.GetUID()), "reportResult: pass full exemption must record skippedTriggers marker")
		wmPassEx.lock.Unlock()

		// Verify UPDATE-only synchronized policy with computed-false null fallback (1 == 2) preserves clone on synthetic source UPDATE,
		// while still deleting the clone when a history-independent matchCondition authoritatively fails!
		compFalseOldNS := makeUnstructured("1", "", "v1", "Namespace", "compfalse-ns", "", "uid-compfalse-ns", map[string]string{"phase": "init", "enabled": "true"})
		compFalseNewNS := makeUnstructured("2", "", "v1", "Namespace", "compfalse-ns", "", "uid-compfalse-ns", map[string]string{"phase": "ready", "enabled": "true"})
		compFalseSrc := makeUnstructured("3", "", "v1", "Secret", "compfalse-sec", "compfalse-src-ns", "uid-compfalse-src", nil)
		require.NoError(t, unstructured.SetNestedField(compFalseSrc.Object, "djE=", "data", "k"))
		compFalsePol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "update-computed-false-fallback-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "enabled-guard",
						Expression: `object.metadata.labels["enabled"] == "true"`,
					},
					{
						Name:       "phase-changed-computed-null-fallback",
						Expression: `oldObject == null ? (1 == 2) : oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
					},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "compfalse-src-ns", "compfalse-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlCF, _, clientCF, _ := newHarness(t, compFalsePol, compFalseNewNS, compFalseSrc)
		rawCFOld, err := compFalseOldNS.MarshalJSON()
		require.NoError(t, err)
		rawCFNew, err := compFalseNewNS.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, ctrlCF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-cf-admission"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: compFalsePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      compFalseNewNS.GetName(),
							Object:    runtime.RawExtension{Raw: rawCFNew},
							OldObject: runtime.RawExtension{Raw: rawCFOld},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: compFalsePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*compFalseNewNS)},
				},
			},
		}))
		cfClone, err := clientCF.GetResource(context.Background(), "v1", "Secret", "compfalse-ns", "compfalse-sec")
		require.NoError(t, err)
		require.NotNil(t, cfClone)

		// Synthetic source-driven UPDATE has no oldObject -> (1 == 2) evaluates false -> non-authoritative -> clone MUST survive!
		require.NoError(t, ctrlCF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-cf-synth-update"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: compFalsePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: compFalsePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*compFalseNewNS)},
				},
			},
		}))
		cfCloneSurvived, err := clientCF.GetResource(context.Background(), "v1", "Secret", "compfalse-ns", "compfalse-sec")
		require.NoError(t, err, "clone must survive synthetic UPDATE when computed null fallback (1 == 2) evaluates false")
		require.NotNil(t, cfCloneSurvived)

		// Now flip history-independent label enabled="false" on the live trigger -> non-match IS authoritative -> clone is deleted!
		disabledCFNS := compFalseNewNS.DeepCopy()
		disabledCFNS.SetLabels(map[string]string{"phase": "ready", "enabled": "false"})
		_, err = clientCF.UpdateResource(context.Background(), "v1", "Namespace", "", disabledCFNS, false)
		require.NoError(t, err)
		require.NoError(t, ctrlCF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-cf-authoritative-nonmatch"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: compFalsePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: compFalsePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*disabledCFNS)},
				},
			},
		}))
		_, err = clientCF.GetResource(context.Background(), "v1", "Secret", "compfalse-ns", "compfalse-sec")
		assert.True(t, apierrors.IsNotFound(err), "authoritative history-independent non-match must delete synchronized clone")

		// Verify revising a pure clone policy to a non-authoritative oldObject non-match clears complete/allowDirectClone while keeping sources!
		revNS := makeUnstructured("1", "", "v1", "Namespace", "rev-target-ns", "", "uid-rev-ns", nil)
		revSrc := makeUnstructured("2", "", "v1", "Secret", "rev-sec", "rev-src-ns", "uid-rev-src", nil)
		require.NoError(t, unstructured.SetNestedField(revSrc.Object, "djE=", "data", "k"))
		revPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "rev-pure-to-oldobj-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "rev-src-ns", "rev-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlRev, wmRev, _, _ := newHarness(t, revPol, revNS, revSrc)
		provRev := ctrlRev.provider.(*testProvider)
		require.NoError(t, ctrlRev.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-rev-1"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: revPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: revPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*revNS)},
				},
			},
		}))
		wmRev.lock.Lock()
		assert.True(t, wmRev.watchedSources[revPol.Name][revNS.GetUID()].allowDirectClone)
		wmRev.lock.Unlock()

		revUpdatedPol := revPol.DeepCopy()
		revUpdatedPol.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
			Name:       "computed-false-without-oldobj",
			Expression: `oldObject == null ? (1 == 2) : oldObject.metadata.resourceVersion != object.metadata.resourceVersion`,
		}}
		compiledRevUpdated, errsRevUpdated := gpolcompiler.NewCompiler().Compile(revUpdatedPol, nil)
		require.Empty(t, errsRevUpdated)
		provRev.mu.Lock()
		provRev.policy = gpolengine.Policy{Policy: revUpdatedPol, CompiledPolicy: compiledRevUpdated}
		provRev.mu.Unlock()

		require.NoError(t, ctrlRev.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-rev-2"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: revPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: revPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*revNS)},
				},
			},
		}))
		wmRev.lock.Lock()
		revEntry := wmRev.watchedSources[revPol.Name][revNS.GetUID()]
		wmRev.lock.Unlock()
		assert.False(t, revEntry.complete, "non-authoritative synthetic non-match must clear complete")
		assert.False(t, revEntry.allowDirectClone, "non-authoritative synthetic non-match must clear allowDirectClone")
		assert.Len(t, revEntry.sources, 1, "existing source watches must remain registered")

		// Verify watch startup failure on non-authoritative synthetic non-match clears prior allowDirectClone BEFORE LIST fails,
		// marks UR Failed with watch-startup diagnostics, and preserves both old watchedSources and verified downstreams!
		seedPurePol := revPol.DeepCopy()
		seedPurePol.Name = "nonauth-watch-fail-pol"
		ctrlWF, wmWF, clientWF, _ := newHarness(t, seedPurePol, revNS, revSrc)
		provWF := ctrlWF.provider.(*testProvider)
		require.NoError(t, ctrlWF.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-wf-seed"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: seedPurePol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: seedPurePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*revNS)},
				},
			},
		}))
		wfClone, err := clientWF.GetResource(context.Background(), "v1", "Secret", "rev-target-ns", "rev-sec")
		require.NoError(t, err)
		require.NotNil(t, wfClone)
		wmWF.lock.Lock()
		assert.True(t, wmWF.watchedSources[seedPurePol.Name][revNS.GetUID()].allowDirectClone)
		wmWF.lock.Unlock()

		listFailPol := seedPurePol.DeepCopy()
		listFailPol.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
			Name:       "watch-source-then-false-without-oldobj",
			Expression: `size(resource.List("v1", "secrets", "unwatched-fail-ns").items) < 0 ? true : (oldObject == null ? (1 == 2) : true)`,
		}}
		compiledListFail, errsListFail := gpolcompiler.NewCompiler().Compile(listFailPol, nil)
		require.Empty(t, errsListFail)
		provWF.mu.Lock()
		provWF.policy = gpolengine.Policy{Policy: listFailPol, CompiledPolicy: compiledListFail}
		provWF.mu.Unlock()

		dynFakeWF := clientWF.Interface.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		// Allow CEL's own resource.List (hit 1), then pause and fail WatchManager's listSourceState LIST (hit 2)!
		var (
			listHits           atomic.Int32
			inStartupList      = make(chan struct{})
			releaseStartupList = make(chan struct{})
			markInStartupOnce  sync.Once
			releaseStartupOnce sync.Once
		)
		releaseStartup := func() {
			releaseStartupOnce.Do(func() { close(releaseStartupList) })
		}
		t.Cleanup(releaseStartup)
		dynFakeWF.PrependReactor("list", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
			if la, ok := action.(ktesting.ListAction); ok && la.GetNamespace() == "unwatched-fail-ns" && listHits.Add(1) >= 2 {
				markInStartupOnce.Do(func() { close(inStartupList) })
				<-releaseStartupList
				return true, nil, errors.New("simulated watch startup list failure")
			}
			return false, nil, nil
		})
		statusWF2 := &recordingStatusControl{}
		ctrlWF.statusControl = statusWF2
		wfDone := make(chan error, 1)
		go func() {
			wfDone <- ctrlWF.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-wf-nonauth"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: listFailPol.Name,
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
					},
					RuleContext: []kyvernov2.RuleContext{
						{Rule: listFailPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*revNS)},
					},
				},
				Status: kyvernov2.UpdateRequestStatus{
					GeneratedResources: []kyverno.ResourceSpec{common.ResourceSpecFromUnstructured(*wfClone)},
				},
			})
		}()
		select {
		case <-inStartupList:
		case <-time.After(5 * time.Second):
			releaseStartup()
			t.Fatal("timed out waiting for watch startup LIST")
		}
		snapCh := make(chan triggerWatchedSources, 1)
		go func() {
			wmWF.lock.Lock()
			entry := wmWF.watchedSources[listFailPol.Name][revNS.GetUID()]
			wmWF.lock.Unlock()
			snapCh <- entry
		}()
		var wfEntryDuringList triggerWatchedSources
		select {
		case wfEntryDuringList = <-snapCh:
		case <-time.After(5 * time.Second):
			releaseStartup()
			<-wfDone
			t.Fatal("timed out acquiring WatchManager.lock while watch startup LIST was paused")
		}
		assert.False(t, wfEntryDuringList.allowDirectClone, "allowDirectClone must already be false while watch startup LIST is paused")
		assert.Len(t, wfEntryDuringList.sources, 1, "prior watched source dependencies must remain registered during watch startup LIST")
		releaseStartup()
		select {
		case wfErr := <-wfDone:
			require.NoError(t, wfErr)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ProcessUR after releasing startup LIST")
		}
		assert.True(t, statusWF2.isFailed(), "source-watch setup failure on non-authoritative non-match must mark UR Failed for retry")
		assert.Contains(t, statusWF2.getMessage(), "failed to sync source watchers")
		assert.Contains(t, statusWF2.getMessage(), "simulated watch startup list failure")
		require.Len(t, statusWF2.lastGeneratedResources(), 1)
		assert.Equal(t, wfClone.GetUID(), statusWF2.lastGeneratedResources()[0].UID)
		wmWF.lock.Lock()
		wfEntryAfter := wmWF.watchedSources[listFailPol.Name][revNS.GetUID()]
		wmWF.lock.Unlock()
		assert.False(t, wfEntryAfter.allowDirectClone, "allowDirectClone must remain false after failed watch startup LIST")
		assert.Len(t, wfEntryAfter.sources, 1, "prior watched source dependencies must remain intact for recovery")

		// Verify scoped PolicyException allowedValues are preserved in isSyntheticNonMatchAuthoritative probe!
		scopedNSOld := makeUnstructured("1", "", "v1", "Namespace", "scoped-ex-ns", "", "uid-scoped-ex-ns", map[string]string{"phase": "a"})
		scopedNSNew := makeUnstructured("2", "", "v1", "Namespace", "scoped-ex-ns", "", "uid-scoped-ex-ns", map[string]string{"phase": "b"})
		scopedSrc := makeUnstructured("3", "", "v1", "Secret", "scoped-sec", "scoped-src-ns", "uid-scoped-src", nil)
		require.NoError(t, unstructured.SetNestedField(scopedSrc.Object, "djE=", "data", "k"))
		scopedPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "scoped-exception-probe-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "requires-scoped-exception-value",
						Expression: `'approved' in exceptions.allowedValues`,
					},
					{
						Name:       "phase-changed",
						Expression: `oldObject == null ? (1 == 2) : oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
					},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "scoped-src-ns", "scoped-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		scopedEx := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "scoped-approved-ex", Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				AllowedValues: []string{"approved"},
				PolicyRefs:    []policiesv1beta1.PolicyRef{{Name: scopedPol.Name, Kind: "GeneratingPolicy"}},
			},
		}
		ctrlSc, _, clientSc, _ := newHarness(t, scopedPol, scopedNSNew, scopedSrc)
		compiledScoped, errsScoped := gpolcompiler.NewCompiler().Compile(scopedPol, []*policiesv1beta1.PolicyException{scopedEx})
		require.Empty(t, errsScoped)
		provSc := ctrlSc.provider.(*testProvider)
		provSc.mu.Lock()
		provSc.policy = gpolengine.Policy{
			Policy:         scopedPol,
			CompiledPolicy: compiledScoped,
			Exceptions:     []*policiesv1beta1.PolicyException{scopedEx},
		}
		provSc.mu.Unlock()

		rawScOld, err := scopedNSOld.MarshalJSON()
		require.NoError(t, err)
		rawScNew, err := scopedNSNew.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, ctrlSc.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-sc-real"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: scopedPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      scopedNSNew.GetName(),
							Object:    runtime.RawExtension{Raw: rawScNew},
							OldObject: runtime.RawExtension{Raw: rawScOld},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: scopedPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*scopedNSNew)},
				},
			},
		}))
		scClone, err := clientSc.GetResource(context.Background(), "v1", "Secret", "scoped-ex-ns", "scoped-sec")
		require.NoError(t, err)
		require.NotNil(t, scClone)

		// Synthetic UPDATE: probe must keep scopedEx so 'approved' in exceptions.allowedValues stays true and clone is preserved!
		require.NoError(t, ctrlSc.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-sc-synth"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: scopedPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: scopedPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*scopedNSNew)},
				},
			},
		}))
		scCloneAfter, err := clientSc.GetResource(context.Background(), "v1", "Secret", "scoped-ex-ns", "scoped-sec")
		require.NoError(t, err, "cleanup probe must retain scoped PolicyException allowedValues and preserve clone")
		require.NotNil(t, scCloneAfter)

		// Verify CREATE+UPDATE policies with request.operation == 'UPDATE' (both with and without a separate oldObject condition)
		// preserve UPDATE-created clones on operation-less Synchronize requeues (such as PolicyException edits or catch-up),
		// and delete the clone once the UPDATE condition itself becomes false!
		for _, tc := range []struct {
			name        string
			policyName  string
			withOldCond bool
		}{
			{name: "split request.operation == UPDATE and oldObject condition", policyName: "split-op-oldobj-pol", withOldCond: true},
			{name: "operation-only request.operation == UPDATE without oldObject", policyName: "op-only-update-pol", withOldCond: false},
		} {
			opOldNS := makeUnstructured("1", "", "v1", "Namespace", tc.policyName+"-ns", "", types.UID("uid-"+tc.policyName), map[string]string{"phase": "init", "enabled": "true"})
			opNewNS := makeUnstructured("2", "", "v1", "Namespace", tc.policyName+"-ns", "", types.UID("uid-"+tc.policyName), map[string]string{"phase": "ready", "enabled": "true"})
			opSrc := makeUnstructured("3", "", "v1", "Secret", "op-sec", tc.policyName+"-src-ns", types.UID("uid-src-"+tc.policyName), nil)
			require.NoError(t, unstructured.SetNestedField(opSrc.Object, "djE=", "data", "k"))

			conds := []admissionregistrationv1.MatchCondition{{
				Name:       "update-and-enabled",
				Expression: `request.operation == 'UPDATE' && object.metadata.labels["enabled"] == "true"`,
			}}
			if tc.withOldCond {
				conds = append(conds, admissionregistrationv1.MatchCondition{
					Name:       "oldobj-phase-diff",
					Expression: `oldObject == null ? (1 == 2) : oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
				})
			}
			opPol := &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: tc.policyName},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
						SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
					},
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
								Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
							},
						}},
					},
					MatchConditions: conds,
					Variables: []admissionregistrationv1.Variable{
						{Name: "nsName", Expression: "object.metadata.name"},
						{Name: "source", Expression: fmt.Sprintf(`resource.Get("v1", "secrets", %q, "op-sec")`, tc.policyName+"-src-ns")},
					},
					Generation: []policiesv1beta1.Generation{
						{Expression: `generator.Apply(variables.nsName, [variables.source])`},
					},
				},
			}
			ctrlOp, _, clientOp, _ := newHarness(t, opPol, opNewNS, opSrc)
			rawOpOld, mErr := opOldNS.MarshalJSON()
			require.NoError(t, mErr)
			rawOpNew, mErr := opNewNS.MarshalJSON()
			require.NoError(t, mErr)

			// 1. Create the clone via a real UPDATE admission request.
			require.NoError(t, ctrlOp.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-" + tc.policyName + "-real"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: opPol.Name,
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							Operation: admissionv1.Update,
							AdmissionRequest: &admissionv1.AdmissionRequest{
								Operation: admissionv1.Update,
								Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
								Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
								Name:      opNewNS.GetName(),
								Object:    runtime.RawExtension{Raw: rawOpNew},
								OldObject: runtime.RawExtension{Raw: rawOpOld},
							},
						},
					},
					RuleContext: []kyvernov2.RuleContext{
						{Rule: opPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*opNewNS)},
					},
				},
			}))
			gotOpClone, getErr := clientOp.GetResource(context.Background(), "v1", "Secret", opNewNS.GetName(), "op-sec")
			require.NoError(t, getErr, tc.name)
			require.NotNil(t, gotOpClone, tc.name)

			// 2. Operation-less Synchronize request (as dispatched on PolicyException edit or catch-up) must preserve the clone!
			require.NoError(t, ctrlOp.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-" + tc.policyName + "-emptyop"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: opPol.Name,
					RuleContext: []kyvernov2.RuleContext{
						{Rule: opPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*opNewNS)},
					},
				},
			}))
			gotOpCloneAfter, getErr := clientOp.GetResource(context.Background(), "v1", "Secret", opNewNS.GetName(), "op-sec")
			require.NoError(t, getErr, "%s: empty-op Synchronize requeue must preserve UPDATE clone", tc.name)
			require.NotNil(t, gotOpCloneAfter, tc.name)

			// 3. Control: set enabled="false" so UPDATE also fails -> empty-op Synchronize request must delete the clone!
			disabledOpNS := opNewNS.DeepCopy()
			disabledOpNS.SetLabels(map[string]string{"phase": "ready", "enabled": "false"})
			_, uErr := clientOp.UpdateResource(context.Background(), "v1", "Namespace", "", disabledOpNS, false)
			require.NoError(t, uErr)
			require.NoError(t, ctrlOp.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-" + tc.policyName + "-control-delete"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: opPol.Name,
					RuleContext: []kyvernov2.RuleContext{
						{Rule: opPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*disabledOpNS)},
					},
				},
			}))
			_, getErr = clientOp.GetResource(context.Background(), "v1", "Secret", opNewNS.GetName(), "op-sec")
			assert.True(t, apierrors.IsNotFound(getErr), "%s: once UPDATE condition is false, empty-op Synchronize must delete clone", tc.name)
		}

		// Verify CREATE+UPDATE policy with request.operation == 'CREATE' preserves clone on source-event UPDATE requeue
		// (admissionRequest == nil, Operation == Update), while deleting clone on a real trigger UPDATE admission!
		coNS := makeUnstructured("1", "", "v1", "Namespace", "create-cond-ns", "", "uid-create-cond-ns", map[string]string{"enabled": "true"})
		coSrc := makeUnstructured("2", "", "v1", "Secret", "co-sec", "co-src-ns", "uid-co-src", nil)
		require.NoError(t, unstructured.SetNestedField(coSrc.Object, "djE=", "data", "k"))
		coPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "create-cond-sync-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "create-op-only",
					Expression: `request.operation == 'CREATE' && object.metadata.labels["enabled"] == "true"`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "co-src-ns", "co-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlCO, _, clientCO, _ := newHarness(t, coPol, coNS, coSrc)
		rawCONS, err := coNS.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, ctrlCO.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-co-real-create"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: coPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Create,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Create,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      coNS.GetName(),
							Object:    runtime.RawExtension{Raw: rawCONS},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: coPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*coNS)},
				},
			},
		}))
		coClone, err := clientCO.GetResource(context.Background(), "v1", "Secret", "create-cond-ns", "co-sec")
		require.NoError(t, err)
		require.NotNil(t, coClone)

		// Source-event requeue stamps Operation: Update with AdmissionRequest: nil -> must NOT delete the CREATE clone!
		require.NoError(t, ctrlCO.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-co-source-update"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: coPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: coPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*coNS)},
				},
			},
		}))
		coCloneSurvived, err := clientCO.GetResource(context.Background(), "v1", "Secret", "create-cond-ns", "co-sec")
		require.NoError(t, err, "source-event UPDATE requeue must preserve clone created under CREATE-only matchCondition")
		require.NotNil(t, coCloneSurvived)

		// Real trigger UPDATE admission (AdmissionRequest != nil) fails request.operation == 'CREATE' -> MUST delete the clone!
		require.NoError(t, ctrlCO.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-co-real-trigger-update"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: coPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      coNS.GetName(),
							Object:    runtime.RawExtension{Raw: rawCONS},
							OldObject: runtime.RawExtension{Raw: rawCONS},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: coPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*coNS)},
				},
			},
		}))
		_, err = clientCO.GetResource(context.Background(), "v1", "Secret", "create-cond-ns", "co-sec")
		assert.True(t, apierrors.IsNotFound(err), "real trigger UPDATE admission failing CREATE-only matchCondition must delete clone")

		// Verify cleanup probe does NOT repeat external/resource calls in matchConditions across candidate operations!
		extNS := makeUnstructured("1", "", "v1", "Namespace", "ext-probe-ns", "", "uid-ext-probe-ns", nil)
		extGateCM := makeUnstructured("1", "", "v1", "ConfigMap", "gate-cm", "ext-gate-ns", "uid-gate-cm", nil)
		require.NoError(t, unstructured.SetNestedField(extGateCM.Object, "no", "data", "approved"))
		extSrc := makeUnstructured("2", "", "v1", "Secret", "ext-sec", "ext-src-ns", "uid-ext-src", nil)
		require.NoError(t, unstructured.SetNestedField(extSrc.Object, "djE=", "data", "k"))
		extPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ext-call-probe-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{{
					Name:       "external-post-per-operation",
					Expression: `(request.operation == 'CREATE' && resource.Post("v1", "configmaps", "ext-gate-ns", {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "gate-post-create"}, "data": {"approved": "no"}}).data.approved == "yes") || (request.operation == 'UPDATE' && resource.Post("v1", "configmaps", "ext-gate-ns", {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "gate-post-update"}, "data": {"approved": "yes"}}).data.approved == "yes")`,
				}},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "ext-src-ns", "ext-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlExt, _, clientExt, statusExt := newHarness(t, extPol, extNS, extSrc)
		extSeededClone := makeUnstructured("5", "", "v1", "Secret", "ext-sec", "ext-probe-ns", "uid-ext-seeded-clone", map[string]string{
			kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
			common.GeneratePolicyLabel:      extPol.Name,
			common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
			common.GenerateTriggerUIDLabel:  string(extNS.GetUID()),
			common.GenerateSourceUIDLabel:   string(extSrc.GetUID()),
		})
		_, err = clientExt.GetDynamicInterface().Resource(secretGVR).Namespace("ext-probe-ns").Create(context.Background(), extSeededClone, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, ctrlExt.watchManager.SyncWatchers(extPol.Name, ptr.To(common.ResourceSpecFromUnstructured(*extNS)), []*unstructured.Unstructured{extSeededClone}, false))

		var postCalls atomic.Int32
		dynFakeExt := clientExt.Interface.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		dynFakeExt.PrependReactor("create", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
			if ca, ok := action.(ktesting.CreateAction); ok && ca.GetNamespace() == "ext-gate-ns" {
				postCalls.Add(1)
				return true, extGateCM.DeepCopy(), nil
			}
			return false, nil, nil
		})
		require.NoError(t, ctrlExt.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-ext-emptyop"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: extPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: extPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*extNS)},
				},
			},
		}))
		assert.True(t, statusExt.isSuccess(), "clean non-match must record Success status on UR")
		assert.False(t, statusExt.isFailed(), "clean non-match must not record Failed status on UR")
		assert.Equal(t, int32(1), postCalls.Load(), "cleanup probe must not repeat external POST matchCondition calls across candidate operations")
		extSurvived, err := clientExt.GetResource(context.Background(), "v1", "Secret", "ext-probe-ns", "ext-sec")
		require.NoError(t, err, "synchronized clone must be preserved when unchecked candidate operation requires external I/O")
		require.NotNil(t, extSurvived)

		// Verify root-identifier vs field-selector detection and cleanup when a label named like an external root
		// (e.g. object.metadata.labels.time) disqualifies a trigger alongside an oldObject condition!
		for _, tc := range []struct {
			name string
			expr string
			want bool
		}{
			{name: "field selector .time", expr: `object.metadata.labels.time == "nightly"`, want: false},
			{name: "optional field selector .?time", expr: `object.metadata.labels.?time.orValue("") == "nightly"`, want: false},
			{name: "parenthesized receiver .time", expr: `(object.metadata.labels).time == "nightly"`, want: false},
			{name: "index receiver .http", expr: `items[0].http == "ok"`, want: false},
			{name: "root time.now()", expr: `time.now() > timestamp("2020-01-01T00:00:00Z")`, want: true},
			{name: "root random()", expr: `random("[a-z]{4}") != ""`, want: true},
			{name: "root-qualified .http.Get", expr: `.http.Get("https://example.com") != null`, want: true},
			{name: "macro root-qualified .globalContext", expr: `[1].all(i, .globalContext.Get("a", "") != null)`, want: true},
		} {
			assert.Equal(t, tc.want, celExprHasUninterceptedExternalRoot(tc.expr), tc.name)
		}

		timeOldNS := makeUnstructured("1", "", "v1", "Namespace", "time-label-ns", "", "uid-time-label-ns", map[string]string{"phase": "init", "time": "nightly"})
		timeNewNS := makeUnstructured("2", "", "v1", "Namespace", "time-label-ns", "", "uid-time-label-ns", map[string]string{"phase": "ready", "time": "nightly"})
		timeSrc := makeUnstructured("3", "", "v1", "Secret", "time-sec", "time-src-ns", "uid-time-src", nil)
		require.NoError(t, unstructured.SetNestedField(timeSrc.Object, "djE=", "data", "k"))
		timePol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "field-selector-time-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "phase-changed-with-oldobj",
						Expression: `oldObject == null ? (1 == 2) : oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
					},
					{
						Name:       "field-selector-named-time",
						Expression: `object.metadata.labels.time == "nightly"`,
					},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "time-src-ns", "time-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlTime, _, clientTime, _ := newHarness(t, timePol, timeNewNS, timeSrc)
		rawTimeOld, err := timeOldNS.MarshalJSON()
		require.NoError(t, err)
		rawTimeNew, err := timeNewNS.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, ctrlTime.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-time-real"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: timePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      timeNewNS.GetName(),
							Object:    runtime.RawExtension{Raw: rawTimeNew},
							OldObject: runtime.RawExtension{Raw: rawTimeOld},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: timePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*timeNewNS)},
				},
			},
		}))
		timeClone, err := clientTime.GetResource(context.Background(), "v1", "Secret", "time-label-ns", "time-sec")
		require.NoError(t, err)
		require.NotNil(t, timeClone)

		// Change labels.time from "nightly" to "daily": synthetic UPDATE must retain .time field selector in probe and delete clone!
		dailyTimeNS := timeNewNS.DeepCopy()
		dailyTimeNS.SetLabels(map[string]string{"phase": "ready", "time": "daily"})
		_, err = clientTime.UpdateResource(context.Background(), "v1", "Namespace", "", dailyTimeNS, false)
		require.NoError(t, err)
		require.NoError(t, ctrlTime.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-time-synth-disqualified"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: timePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: timePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*dailyTimeNS)},
				},
			},
		}))
		_, err = clientTime.GetResource(context.Background(), "v1", "Secret", "time-label-ns", "time-sec")
		assert.True(t, apierrors.IsNotFound(err), "field selector object.metadata.labels.time must remain in probe and delete disqualified clone")

		// Verify revoked watched approval ConfigMap removes synchronized clones on synthetic UPDATE without rerunning external lookups,
		// while never reusing a stale denial for a different candidate operation whose approval gate was not checked!
		for _, tc := range []struct {
			name        string
			policyName  string
			conds       func(gateNS string) []admissionregistrationv1.MatchCondition
			seedViaOp   admissionv1.Operation
			wantDeleted bool
		}{
			{
				name:       "separate operation and watched approval conditions",
				policyName: "revoke-separate-approval-pol",
				conds: func(gateNS string) []admissionregistrationv1.MatchCondition {
					return []admissionregistrationv1.MatchCondition{
						{Name: "op-gate", Expression: `request.operation == 'UPDATE'`},
						{Name: "approval-cm", Expression: fmt.Sprintf(`resource.Get("v1", "configmaps", %q, "gate-cm").data.approved == "yes"`, gateNS)},
					}
				},
				seedViaOp:   admissionv1.Update,
				wantDeleted: true,
			},
			{
				name:       "combined operation and watched approval condition",
				policyName: "revoke-combined-approval-pol",
				conds: func(gateNS string) []admissionregistrationv1.MatchCondition {
					return []admissionregistrationv1.MatchCondition{{
						Name:       "combined-op-and-approval",
						Expression: fmt.Sprintf(`request.operation == 'UPDATE' && resource.Get("v1", "configmaps", %q, "gate-cm").data.approved == "yes"`, gateNS),
					}}
				},
				seedViaOp:   admissionv1.Update,
				wantDeleted: true,
			},
			{
				name:       "distinct CREATE approval remains authoritative when only UPDATE approval is denied",
				policyName: "distinct-create-vs-update-approval-pol",
				conds: func(gateNS string) []admissionregistrationv1.MatchCondition {
					return []admissionregistrationv1.MatchCondition{{
						Name:       "per-op-approval-gates",
						Expression: fmt.Sprintf(`(request.operation == 'CREATE' && resource.Get("v1", "configmaps", %q, "create-gate-cm").data.approved == "yes") || (request.operation == 'UPDATE' && resource.Get("v1", "configmaps", %q, "gate-cm").data.approved == "yes")`, gateNS, gateNS),
					}}
				},
				seedViaOp:   admissionv1.Create,
				wantDeleted: false,
			},
		} {
			gateNS := tc.policyName + "-gate-ns"
			targetNSName := tc.policyName + "-ns"
			srcNSName := tc.policyName + "-src-ns"
			revTrigOld := makeUnstructured("1", "", "v1", "Namespace", targetNSName, "", types.UID("uid-"+targetNSName), map[string]string{"rev": "1"})
			revTrigNew := makeUnstructured("2", "", "v1", "Namespace", targetNSName, "", types.UID("uid-"+targetNSName), map[string]string{"rev": "2"})
			gateCM := makeUnstructured("1", "", "v1", "ConfigMap", "gate-cm", gateNS, types.UID("uid-gate-"+tc.policyName), nil)
			require.NoError(t, unstructured.SetNestedField(gateCM.Object, "yes", "data", "approved"))
			createGateCM := makeUnstructured("1", "", "v1", "ConfigMap", "create-gate-cm", gateNS, types.UID("uid-cgate-"+tc.policyName), nil)
			require.NoError(t, unstructured.SetNestedField(createGateCM.Object, "yes", "data", "approved"))
			revApprovalSrc := makeUnstructured("3", "", "v1", "Secret", "approved-sec", srcNSName, types.UID("uid-src-"+tc.policyName), nil)
			require.NoError(t, unstructured.SetNestedField(revApprovalSrc.Object, "djE=", "data", "k"))

			approvalPol := &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: tc.policyName},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
						SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
					},
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
								Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
							},
						}},
					},
					MatchConditions: tc.conds(gateNS),
					Variables: []admissionregistrationv1.Variable{
						{Name: "nsName", Expression: "object.metadata.name"},
						{Name: "source", Expression: fmt.Sprintf(`resource.Get("v1", "secrets", %q, "approved-sec")`, srcNSName)},
					},
					Generation: []policiesv1beta1.Generation{
						{Expression: `generator.Apply(variables.nsName, [variables.source])`},
					},
				},
			}
			ctrlApp, wmApp, clientApp, _ := newHarness(t, approvalPol, revTrigNew, gateCM, createGateCM, revApprovalSrc)
			rawAppOld, mErr := revTrigOld.MarshalJSON()
			require.NoError(t, mErr)
			rawAppNew, mErr := revTrigNew.MarshalJSON()
			require.NoError(t, mErr)
			admReq := &admissionv1.AdmissionRequest{
				Operation: tc.seedViaOp,
				Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
				Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
				Name:      revTrigNew.GetName(),
				Object:    runtime.RawExtension{Raw: rawAppNew},
			}
			if tc.seedViaOp == admissionv1.Update {
				admReq.OldObject = runtime.RawExtension{Raw: rawAppOld}
			}
			require.NoError(t, ctrlApp.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-" + tc.policyName + "-seed"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: approvalPol.Name,
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							Operation:        tc.seedViaOp,
							AdmissionRequest: admReq,
						},
					},
					RuleContext: []kyvernov2.RuleContext{
						{Rule: approvalPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*revTrigNew)},
					},
				},
			}))
			seededClone, getErr := clientApp.GetResource(context.Background(), "v1", "Secret", targetNSName, "approved-sec")
			require.NoError(t, getErr, tc.name)
			require.NotNil(t, seededClone, tc.name)

			// Disable automatic background watch-event requeue here so only our explicit synthetic UPDATE UR runs,
			// and count CEL resource.Get lookups against gateNS directly.
			wmApp.SetRequeueTriggerFunc(nil)
			revokedGate := gateCM.DeepCopy()
			revokedGate.SetResourceVersion("2")
			require.NoError(t, unstructured.SetNestedField(revokedGate.Object, "no", "data", "approved"))
			_, uErr := clientApp.UpdateResource(context.Background(), "v1", "ConfigMap", gateNS, revokedGate, false)
			require.NoError(t, uErr)

			var approvalGets atomic.Int32
			ctrlApp.context = &countingGetContext{
				Context:  ctrlApp.context,
				targetNS: gateNS,
				gets:     &approvalGets,
			}
			statusRevoke := &recordingStatusControl{}
			ctrlApp.statusControl = statusRevoke
			require.NoError(t, ctrlApp.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-" + tc.policyName + "-revoke"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: approvalPol.Name,
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
					},
					RuleContext: []kyvernov2.RuleContext{
						{Rule: approvalPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*revTrigNew)},
					},
				},
			}))
			assert.True(t, statusRevoke.isSuccess(), tc.name)
			assert.False(t, statusRevoke.isFailed(), tc.name)
			assert.Equal(t, int32(1), approvalGets.Load(), "%s: cleanup probe must not rerun external ConfigMap GET lookups", tc.name)
			_, getErr = clientApp.GetResource(context.Background(), "v1", "Secret", targetNSName, "approved-sec")
			if tc.wantDeleted {
				assert.True(t, apierrors.IsNotFound(getErr), "%s: revoked approval must remove synchronized clone on synthetic UPDATE", tc.name)
			} else {
				assert.NoError(t, getErr, "%s: unchecked CREATE approval gate must preserve synchronized clone", tc.name)
			}
		}

		// Verify rules that omit Operations (Operations: nil) are selected and evaluated end-to-end on synthetic background URs,
		// while honoring rule.Scope (Cluster vs Namespaced) on ExcludeResourceRules and rejecting DELETE-only rules!
		nsGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
		cmTestGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		mixedScopeMatch := &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"*"}},
				},
			}},
			ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"*"},
						Scope:       ptr.To(admissionregistrationv1.ClusterScope),
					},
				},
			}},
		}
		for _, tc := range []struct {
			name      string
			match     *admissionregistrationv1.MatchResources
			gvr       schema.GroupVersionResource
			resNS     string
			resName   string
			preferred admissionv1.Operation
			wantOp    admissionv1.Operation
			wantAllow bool
		}{
			{
				name: "omitted Operations in ResourceRules defaults to supported operation",
				match: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				gvr:       nsGVR,
				resNS:     "",
				resName:   "included-ns",
				preferred: "",
				wantOp:    admissionv1.Create,
				wantAllow: true,
			},
			{
				name: "omitted Operations in ExcludeResourceRules excludes matching resource",
				match: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
					ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
						ResourceNames: []string{"excluded-ns"},
					}},
				},
				gvr:       nsGVR,
				resNS:     "",
				resName:   "excluded-ns",
				preferred: admissionv1.Update,
				wantOp:    "",
				wantAllow: false,
			},
			{
				name:      "Cluster-scoped ExcludeResourceRule with omitted Operations excludes cluster resource",
				match:     mixedScopeMatch,
				gvr:       nsGVR,
				resNS:     "",
				resName:   "cluster-ns",
				preferred: "",
				wantOp:    "",
				wantAllow: false,
			},
			{
				name:      "Cluster-scoped ExcludeResourceRule with omitted Operations does NOT exclude namespaced ConfigMap",
				match:     mixedScopeMatch,
				gvr:       cmTestGVR,
				resNS:     "tenant-a",
				resName:   "app-cm",
				preferred: "",
				wantOp:    admissionv1.Create,
				wantAllow: true,
			},
			{
				name: "DELETE-only Operations remains disallowed for synthetic background evaluation",
				match: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				gvr:       nsGVR,
				resNS:     "",
				resName:   "included-ns",
				preferred: "",
				wantOp:    "",
				wantAllow: false,
			},
		} {
			gotOp, gotAllow := selectBackgroundOperation(tc.match, tc.gvr, tc.resNS, tc.resName, tc.preferred)
			assert.Equal(t, tc.wantAllow, gotAllow, tc.name)
			assert.Equal(t, tc.wantOp, gotOp, tc.name)
		}

		noOpsIncNS := makeUnstructured("1", "", "v1", "Namespace", "no-ops-inc-ns", "", "uid-no-ops-inc", nil)
		noOpsExcNS := makeUnstructured("1", "", "v1", "Namespace", "no-ops-exc-ns", "", "uid-no-ops-exc", nil)
		noOpsSrc := makeUnstructured("2", "", "v1", "Secret", "no-ops-sec", "no-ops-src-ns", "uid-no-ops-src", nil)
		require.NoError(t, unstructured.SetNestedField(noOpsSrc.Object, "djE=", "data", "k"))
		noOpsPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "omitted-operations-sync-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					GenerateExistingConfiguration: &policiesv1beta1.GenerateExistingConfiguration{Enabled: ptr.To(true)},
					SynchronizationConfiguration:  &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
					ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
						ResourceNames: []string{"no-ops-exc-ns"},
					}},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "no-ops-src-ns", "no-ops-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlNoOps, _, clientNoOps, statusNoOps := newHarness(t, noOpsPol, noOpsIncNS, noOpsExcNS, noOpsSrc)
		require.NoError(t, ctrlNoOps.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-no-ops-generate-existing"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: noOpsPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: noOpsPol.Name, Trigger: common.ResourceSpecFromUnstructured(*noOpsIncNS)},
					{Rule: noOpsPol.Name, Trigger: common.ResourceSpecFromUnstructured(*noOpsExcNS)},
				},
			},
		}))
		assert.True(t, statusNoOps.isSuccess(), "synthetic UR for rule omitting operations must succeed")
		assert.False(t, statusNoOps.isFailed())
		incClone, err := clientNoOps.GetResource(context.Background(), "v1", "Secret", "no-ops-inc-ns", "no-ops-sec")
		require.NoError(t, err, "policy omitting operations must generate clone for included trigger on synthetic evaluation")
		require.NotNil(t, incClone)
		_, err = clientNoOps.GetResource(context.Background(), "v1", "Secret", "no-ops-exc-ns", "no-ops-sec")
		assert.True(t, apierrors.IsNotFound(err), "ExcludeResourceRules omitting operations must exclude trigger on synthetic evaluation")

		// Verify a clone created by an identified UPDATE (request.userInfo.username == "alice") survives a source requeue
		// (which carries no admission UserInfo) while its approval remains valid, and is deleted once approval is revoked!
		aliceOldNS := makeUnstructured("1", "", "v1", "Namespace", "alice-id-ns", "", "uid-alice-id-ns", map[string]string{"rev": "1"})
		aliceNewNS := makeUnstructured("2", "", "v1", "Namespace", "alice-id-ns", "", "uid-alice-id-ns", map[string]string{"rev": "2"})
		aliceGateCM := makeUnstructured("1", "", "v1", "ConfigMap", "alice-gate-cm", "alice-gate-ns", "uid-alice-gate-cm", nil)
		require.NoError(t, unstructured.SetNestedField(aliceGateCM.Object, "yes", "data", "approved"))
		aliceSrc := makeUnstructured("3", "", "v1", "Secret", "alice-sec", "alice-src-ns", "uid-alice-src", nil)
		require.NoError(t, unstructured.SetNestedField(aliceSrc.Object, "djE=", "data", "k"))
		alicePol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "userinfo-identity-sync-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "approval-gate",
						Expression: `resource.Get("v1", "configmaps", "alice-gate-ns", "alice-gate-cm").data.approved == "yes"`,
					},
					{
						Name:       "identified-updater",
						Expression: `request.operation == 'UPDATE' && has(request.userInfo.username) && request.userInfo.username == "alice"`,
					},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "source", Expression: `resource.Get("v1", "secrets", "alice-src-ns", "alice-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlAlice, wmAlice, clientAlice, _ := newHarness(t, alicePol, aliceNewNS, aliceGateCM, aliceSrc)
		rawAliceOld, err := aliceOldNS.MarshalJSON()
		require.NoError(t, err)
		rawAliceNew, err := aliceNewNS.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, ctrlAlice.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-alice-real-update"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: alicePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      aliceNewNS.GetName(),
							UserInfo:  authenticationv1.UserInfo{Username: "alice"},
							Object:    runtime.RawExtension{Raw: rawAliceNew},
							OldObject: runtime.RawExtension{Raw: rawAliceOld},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: alicePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*aliceNewNS)},
				},
			},
		}))
		aliceClone, err := clientAlice.GetResource(context.Background(), "v1", "Secret", "alice-id-ns", "alice-sec")
		require.NoError(t, err)
		require.NotNil(t, aliceClone)

		// Source-event synthetic UPDATE has empty UserInfo, while approval ConfigMap remains "yes" -> clone MUST survive!
		wmAlice.SetRequeueTriggerFunc(nil)
		statusAliceRequeue := &recordingStatusControl{}
		ctrlAlice.statusControl = statusAliceRequeue
		require.NoError(t, ctrlAlice.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-alice-source-requeue"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: alicePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: alicePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*aliceNewNS)},
				},
			},
		}))
		assert.True(t, statusAliceRequeue.isSuccess())
		assert.False(t, statusAliceRequeue.isFailed())
		aliceSurvived, err := clientAlice.GetResource(context.Background(), "v1", "Secret", "alice-id-ns", "alice-sec")
		require.NoError(t, err, "clone created by identified UPDATE must survive source requeue while approval remains valid")
		require.NotNil(t, aliceSurvived)

		// Revoke approval ConfigMap -> identity-independent approval denial MUST remove the clone on synthetic UPDATE!
		revokedAliceGate := aliceGateCM.DeepCopy()
		revokedAliceGate.SetResourceVersion("2")
		require.NoError(t, unstructured.SetNestedField(revokedAliceGate.Object, "no", "data", "approved"))
		_, err = clientAlice.UpdateResource(context.Background(), "v1", "ConfigMap", "alice-gate-ns", revokedAliceGate, false)
		require.NoError(t, err)
		require.NoError(t, ctrlAlice.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-alice-revoked"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: alicePol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: alicePol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*aliceNewNS)},
				},
			},
		}))
		_, err = clientAlice.GetResource(context.Background(), "v1", "Secret", "alice-id-ns", "alice-sec")
		assert.True(t, apierrors.IsNotFound(err), "revoked identity-independent approval must still delete clone")

		// Verify a source watch.Added event (which queues a synthetic CREATE UR) does NOT use missing UPDATE history
		// to delete a clone created by a real UPDATE, while still allowing a history-independent condition to clean up!
		addHistOldNS := makeUnstructured("1", "", "v1", "Namespace", "add-hist-ns", "", "uid-add-hist-ns", map[string]string{"phase": "init", "enabled": "true"})
		addHistNewNS := makeUnstructured("2", "", "v1", "Namespace", "add-hist-ns", "", "uid-add-hist-ns", map[string]string{"phase": "ready", "enabled": "true"})
		addHistSrc1 := makeUnstructured("3", "", "v1", "Secret", "hist-sec-1", "add-hist-src-ns", "uid-add-hist-src-1", nil)
		require.NoError(t, unstructured.SetNestedField(addHistSrc1.Object, "djE=", "data", "k"))
		addHistPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "source-added-missing-update-hist-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces"}},
						},
					}},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "update-only",
						Expression: `request.operation == 'UPDATE'`,
					},
					{
						Name:       "phase-changed",
						Expression: `oldObject == null ? (1 == 2) : oldObject.metadata.labels["phase"] != object.metadata.labels["phase"]`,
					},
					{
						Name:       "enabled-flag",
						Expression: `object.metadata.labels["enabled"] == "true"`,
					},
				},
				Variables: []admissionregistrationv1.Variable{
					{Name: "nsName", Expression: "object.metadata.name"},
					{Name: "sources", Expression: `resource.List("v1", "secrets", "add-hist-src-ns").items`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, variables.sources)`},
				},
			},
		}
		ctrlAddHist, wmAddHist, clientAddHist, _ := newHarness(t, addHistPol, addHistNewNS, addHistSrc1)
		var (
			completedAddedCreateRequeues atomic.Int32
			lastAddedCreateFailed        atomic.Bool
			lastAddedCreateSucceeded     atomic.Bool
		)
		wmAddHist.SetRequeueTriggerFunc(func(reqCtx context.Context, policyKey string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			op := SourceEventOperationFromContext(reqCtx)
			rc := make([]kyvernov2.RuleContext, 0, len(triggers))
			for _, tr := range triggers {
				rc = append(rc, kyvernov2.RuleContext{Rule: policyKey, Trigger: tr, Synchronize: true})
			}
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-addhist-requeue"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:        kyvernov2.CELGenerate,
					Policy:      policyKey,
					RuleContext: rc,
				},
			}
			if op != "" {
				ur.Spec.Context.AdmissionRequestInfo.Operation = op
			}
			recStatus := &recordingStatusControl{}
			ctrlAddHist.statusControl = recStatus
			pErr := ctrlAddHist.ProcessUR(ur)
			if op == admissionv1.Create {
				lastAddedCreateSucceeded.Store(recStatus.isSuccess())
				lastAddedCreateFailed.Store(recStatus.isFailed() || pErr != nil)
				completedAddedCreateRequeues.Add(1)
			}
			return nil, pErr
		})
		rawAddHistOld, err := addHistOldNS.MarshalJSON()
		require.NoError(t, err)
		rawAddHistNew, err := addHistNewNS.MarshalJSON()
		require.NoError(t, err)
		require.NoError(t, ctrlAddHist.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-addhist-seed"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: addHistPol.Name,
				Context: kyvernov2.UpdateRequestSpecContext{
					AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
						Operation: admissionv1.Update,
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Operation: admissionv1.Update,
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Namespace"},
							Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "namespaces"},
							Name:      addHistNewNS.GetName(),
							Object:    runtime.RawExtension{Raw: rawAddHistNew},
							OldObject: runtime.RawExtension{Raw: rawAddHistOld},
						},
					},
				},
				RuleContext: []kyvernov2.RuleContext{
					{Rule: addHistPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*addHistNewNS)},
				},
			},
		}))
		gotHistClone, err := clientAddHist.GetResource(context.Background(), "v1", "Secret", "add-hist-ns", "hist-sec-1")
		require.NoError(t, err)
		require.NotNil(t, gotHistClone)
		clientAddHist.waitForWatch(t, "secrets", "add-hist-src-ns", 1)

		// Create a second watched source Secret -> triggers watch.Added -> handleSourceAdd -> synthetic CREATE UR!
		addHistSrc2 := makeUnstructured("4", "", "v1", "Secret", "hist-sec-2", "add-hist-src-ns", "uid-add-hist-src-2", nil)
		require.NoError(t, unstructured.SetNestedField(addHistSrc2.Object, "djI=", "data", "k"))
		_, err = clientAddHist.GetDynamicInterface().Resource(secretGVR).Namespace("add-hist-src-ns").Create(context.Background(), addHistSrc2, metav1.CreateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return completedAddedCreateRequeues.Load() >= 1
		}, 5*time.Second, 20*time.Millisecond, "source Added event must finish processing synthetic CREATE requeue")
		assert.True(t, lastAddedCreateSucceeded.Load(), "synthetic CREATE requeue must complete cleanly")
		assert.False(t, lastAddedCreateFailed.Load(), "synthetic CREATE requeue must not fail")
		gotHistSurvived, err := clientAddHist.GetResource(context.Background(), "v1", "Secret", "add-hist-ns", "hist-sec-1")
		require.NoError(t, err, "missing UPDATE history on synthetic CREATE from source Added event must preserve existing clone")
		require.NotNil(t, gotHistSurvived)

		// Control: disable history-independent enabled label, then trigger another source Added event -> clone MUST be deleted!
		disabledAddHistNS := addHistNewNS.DeepCopy()
		disabledAddHistNS.SetLabels(map[string]string{"phase": "ready", "enabled": "false"})
		_, err = clientAddHist.UpdateResource(context.Background(), "v1", "Namespace", "", disabledAddHistNS, false)
		require.NoError(t, err)
		addHistSrc3 := makeUnstructured("5", "", "v1", "Secret", "hist-sec-3", "add-hist-src-ns", "uid-add-hist-src-3", nil)
		_, err = clientAddHist.GetDynamicInterface().Resource(secretGVR).Namespace("add-hist-src-ns").Create(context.Background(), addHistSrc3, metav1.CreateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, gErr := clientAddHist.GetResource(context.Background(), "v1", "Secret", "add-hist-ns", "hist-sec-1")
			return apierrors.IsNotFound(gErr)
		}, 5*time.Second, 20*time.Millisecond, "history-independent rejection of UPDATE must delete clone on synthetic CREATE")

		// Verify updating a watched source to add app.kubernetes.io/managed-by=kyverno is handled as source departure
		// (requeuing triggers and blocking direct-clone propagation, even across a failed reevaluation) rather than copying it!
		mgdNS := makeUnstructured("1", "", "v1", "Namespace", "mgd-transition-ns", "", "uid-mgd-transition-ns", nil)
		mgdSrc := makeUnstructured("2", "", "v1", "Secret", "mgd-sec", "mgd-src-ns", "uid-mgd-src", nil)
		require.NoError(t, unstructured.SetNestedField(mgdSrc.Object, "djE=", "data", "k"))
		mgdPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "managed-label-departure-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "items", Expression: `dyn(resource.List("v1", "secrets", "mgd-src-ns").items).filter(s, !has(s.metadata.labels) || !("app.kubernetes.io/managed-by" in s.metadata.labels))`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, variables.items)`},
				},
			},
		}
		ctrlMgd, wmMgd, clientMgd, _ := newHarness(t, mgdPol, mgdNS, mgdSrc)
		require.NoError(t, ctrlMgd.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-mgd-seed"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: mgdPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: mgdPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*mgdNS)},
				},
			},
		}))
		mgdClone, err := clientMgd.GetResource(context.Background(), "v1", "Secret", "mgd-transition-ns", "mgd-sec")
		require.NoError(t, err)
		require.NotNil(t, mgdClone)
		clientMgd.waitForWatch(t, "secrets", "mgd-src-ns", 1)
		clientMgd.waitForWatch(t, "secrets", "", 1)

		var (
			mgdWritesMu sync.Mutex
			mgdWrites   []string
		)
		dynFakeMgd := clientMgd.Interface.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		recordMgdTargetWrite := func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetNamespace() != "mgd-transition-ns" {
				return false, nil, nil
			}
			var obj runtime.Object
			switch a := action.(type) {
			case ktesting.CreateAction:
				obj = a.GetObject()
			case ktesting.UpdateAction:
				obj = a.GetObject()
			}
			if u, ok := obj.(*unstructured.Unstructured); ok {
				if val, _, _ := unstructured.NestedString(u.Object, "data", "k"); val != "" {
					mgdWritesMu.Lock()
					mgdWrites = append(mgdWrites, val)
					mgdWritesMu.Unlock()
				}
			}
			return false, nil, nil
		}
		dynFakeMgd.PrependReactor("create", "secrets", recordMgdTargetWrite)
		dynFakeMgd.PrependReactor("update", "secrets", recordMgdTargetWrite)

		// Transition mgdSrc to managed-by=kyverno with new payload: must NOT copy djI= into clone and must requeue to remove departed clone!
		becameManaged := mgdSrc.DeepCopy()
		becameManaged.SetResourceVersion("3")
		becameManaged.SetLabels(map[string]string{kyverno.LabelAppManagedBy: kyverno.ValueKyvernoApp})
		require.NoError(t, unstructured.SetNestedField(becameManaged.Object, "djI=", "data", "k"))
		wmMgd.handleUpdate(becameManaged, secretGVR)
		_, err = clientMgd.UpdateResource(context.Background(), "v1", "Secret", "mgd-src-ns", becameManaged, false)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, gErr := clientMgd.GetResource(context.Background(), "v1", "Secret", "mgd-transition-ns", "mgd-sec")
			return apierrors.IsNotFound(gErr)
		}, 5*time.Second, 20*time.Millisecond, "managed-by=kyverno label addition on tracked source must requeue trigger as source departure")
		mgdWritesMu.Lock()
		assert.NotContains(t, mgdWrites, "djI=", "no write to target clone may contain managed revision djI=")
		mgdWritesMu.Unlock()

		// Also verify a second managed revision (djM=) remains blocked after a failed reevaluation merges a UID-less managed observation!
		mgdFailNS := makeUnstructured("1", "", "v1", "Namespace", "mgd-fail-ns", "", "uid-mgd-fail-ns", nil)
		mgdFailSrc := makeUnstructured("2", "", "v1", "Secret", "mgd-fail-sec", "mgd-fail-src-ns", "uid-mgd-fail-src", nil)
		require.NoError(t, unstructured.SetNestedField(mgdFailSrc.Object, "djE=", "data", "k"))
		mgdFailPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "managed-fail-merge-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "mgd-fail-src-ns", "mgd-fail-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlMgdFail, wmMgdFail, clientMgdFail, _ := newHarness(t, mgdFailPol, mgdFailNS, mgdFailSrc)
		wmMgdFail.SetRequeueTriggerFunc(nil)
		require.NoError(t, ctrlMgdFail.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-mgdfail-seed"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: mgdFailPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: mgdFailPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*mgdFailNS)},
				},
			},
		}))
		mgdFailClone, err := clientMgdFail.GetResource(context.Background(), "v1", "Secret", "mgd-fail-ns", "mgd-fail-sec")
		require.NoError(t, err)
		require.NotNil(t, mgdFailClone)

		var (
			mgdFailWritesMu sync.Mutex
			mgdFailWrites   []string
		)
		dynFakeMgdFail := clientMgdFail.Interface.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		recordMgdFailWrite := func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetNamespace() != "mgd-fail-ns" {
				return false, nil, nil
			}
			var obj runtime.Object
			switch a := action.(type) {
			case ktesting.CreateAction:
				obj = a.GetObject()
			case ktesting.UpdateAction:
				obj = a.GetObject()
			}
			if u, ok := obj.(*unstructured.Unstructured); ok {
				if val, _, _ := unstructured.NestedString(u.Object, "data", "k"); val != "" {
					mgdFailWritesMu.Lock()
					mgdFailWrites = append(mgdFailWrites, val)
					mgdFailWritesMu.Unlock()
				}
			}
			return false, nil, nil
		}
		dynFakeMgdFail.PrependReactor("create", "secrets", recordMgdFailWrite)
		dynFakeMgdFail.PrependReactor("update", "secrets", recordMgdFailWrite)

		// Transition mgdFailSrc to managed-by=kyverno (djI=), then fail reevaluation AFTER resource.Get records Found=false, UID=""!
		managedFailV2 := mgdFailSrc.DeepCopy()
		managedFailV2.SetResourceVersion("3")
		managedFailV2.SetLabels(map[string]string{kyverno.LabelAppManagedBy: kyverno.ValueKyvernoApp})
		require.NoError(t, unstructured.SetNestedField(managedFailV2.Object, "djI=", "data", "k"))
		_, err = clientMgdFail.UpdateResource(context.Background(), "v1", "Secret", "mgd-fail-src-ns", managedFailV2, false)
		require.NoError(t, err)

		failingMgdPol := mgdFailPol.DeepCopy()
		failingMgdPol.Spec.Generation = []policiesv1beta1.Generation{
			{Expression: `generator.Apply(variables.source.data.k != "" ? resource.Get("v1", "secrets", "mgd-fail-src-ns", "nonexistent-after-read").metadata.name : "x", [variables.source])`},
		}
		compiledFailingMgd, errsFailingMgd := gpolcompiler.NewCompiler().Compile(failingMgdPol, nil)
		require.Empty(t, errsFailingMgd)
		provMgdFail := ctrlMgdFail.provider.(*testProvider)
		provMgdFail.mu.Lock()
		provMgdFail.policy = gpolengine.Policy{Policy: failingMgdPol, CompiledPolicy: compiledFailingMgd}
		provMgdFail.mu.Unlock()
		statusMgdFail := &recordingStatusControl{}
		ctrlMgdFail.statusControl = statusMgdFail
		require.NoError(t, ctrlMgdFail.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-mgdfail-reeval"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: failingMgdPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: failingMgdPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*mgdFailNS)},
				},
			},
			Status: kyvernov2.UpdateRequestStatus{
				GeneratedResources: []kyverno.ResourceSpec{common.ResourceSpecFromUnstructured(*mgdFailClone)},
			},
		}))
		assert.True(t, statusMgdFail.isFailed(), "reevaluation must fail after merging UID-less managed observation")

		// Deliver a second managed revision (djM=): recorded unmanaged source UID must still block direct-clone propagation!
		managedFailV3 := managedFailV2.DeepCopy()
		managedFailV3.SetResourceVersion("4")
		require.NoError(t, unstructured.SetNestedField(managedFailV3.Object, "djM=", "data", "k"))
		wmMgdFail.handleUpdate(managedFailV3, secretGVR)
		mgdFailWritesMu.Lock()
		assert.NotContains(t, mgdFailWrites, "djI=")
		assert.NotContains(t, mgdFailWrites, "djM=", "second managed revision after failed reevaluation must remain blocked")
		mgdFailWritesMu.Unlock()

		// Verify transient HasExceptions lookup error forces a trigger requeue in handleUpdateFromWatcher
		// (even when a live source watch exists) rather than consuming the source update as an exemption!
		errExNS := makeUnstructured("1", "", "v1", "Namespace", "err-ex-ns", "", "uid-err-ex-ns", nil)
		errExSrc := makeUnstructured("2", "", "v1", "Secret", "err-ex-sec", "err-ex-src-ns", "uid-err-ex-src", nil)
		require.NoError(t, unstructured.SetNestedField(errExSrc.Object, "djE=", "data", "k"))
		errExPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "transient-ex-err-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "err-ex-src-ns", "err-ex-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlErrEx, wmErrEx, clientErrEx, _ := newHarness(t, errExPol, errExNS, errExSrc)
		require.NoError(t, ctrlErrEx.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-errex-seed"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: errExPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: errExPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*errExNS)},
				},
			},
		}))
		wmErrEx.lock.Lock()
		hasLiveWatch := wmErrEx.hasLiveSourceWatchLocked(secretGVR, "err-ex-src-ns")
		wmErrEx.lock.Unlock()
		require.True(t, hasLiveWatch, "live source watch must remain registered to test downstream-watcher exception-error fallback")

		var failExCheck atomic.Bool
		failExCheck.Store(true)
		wmErrEx.SetPolicyExceptionsCheckFunc(func(string) (bool, error) {
			if failExCheck.Load() {
				return false, errors.New("transient exception lister failure")
			}
			return false, nil
		})
		updatedErrExSrc := errExSrc.DeepCopy()
		updatedErrExSrc.SetResourceVersion("3")
		require.NoError(t, unstructured.SetNestedField(updatedErrExSrc.Object, "djI=", "data", "k"))
		// Serve updatedErrExSrc via GET reactor without triggering FakeDynamicClient's watch broadcaster,
		// so sourceWatcher receives zero Modified events and ONLY handleUpdateFromWatcher can trigger fallbackRequeued!
		dynFakeErrEx := clientErrEx.Interface.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		dynFakeErrEx.PrependReactor("get", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
			if ga, ok := action.(ktesting.GetAction); ok && ga.GetNamespace() == "err-ex-src-ns" && ga.GetName() == "err-ex-sec" {
				return true, updatedErrExSrc.DeepCopy(), nil
			}
			return false, nil, nil
		})
		var fallbackRequeued atomic.Int32
		wmErrEx.SetRequeueTriggerFunc(func(_ context.Context, policyKey string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			fallbackRequeued.Add(1)
			failExCheck.Store(false)
			rc := make([]kyvernov2.RuleContext, 0, len(triggers))
			for _, tr := range triggers {
				rc = append(rc, kyvernov2.RuleContext{Rule: policyKey, Trigger: tr, Synchronize: true})
			}
			return nil, ctrlErrEx.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-errex-recovered"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:        kyvernov2.CELGenerate,
					Policy:      policyKey,
					RuleContext: rc,
				},
			})
		})
		wmErrEx.handleUpdate(updatedErrExSrc, secretGVR)
		assert.Equal(t, int32(1), fallbackRequeued.Load(), "downstream watcher must force trigger requeue on exception lookup error even when live source watch exists")
		gotErrExClone, err := clientErrEx.GetResource(context.Background(), "v1", "Secret", "err-ex-ns", "err-ex-sec")
		require.NoError(t, err)
		gotErrExVal, _, _ := unstructured.NestedString(gotErrExClone.Object, "data", "k")
		assert.Equal(t, "djI=", gotErrExVal, "forced requeue after transient exception error must update clone to latest source")

		// Verify matchedFullExceptionsExpiry bases automatic resumption on the LAST expiry of matched FULL exceptions,
		// ignores scoped exceptions, and disables automatic resumption when any matched full exception has no deadline!
		t1 := metav1.NewTime(time.Unix(1700000100, 0))
		t2 := metav1.NewTime(time.Unix(1700000500, 0))
		t3 := metav1.NewTime(time.Unix(1700000900, 0))
		assert.True(t, matchedFullExceptionsExpiry([]engineapi.GenericException{
			engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{ExpiresAt: &t1}}),
			engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{ExpiresAt: &t2}}),
		}).Equal(t2.Time), "two matched full exceptions must resume only after the later deadline")
		assert.True(t, matchedFullExceptionsExpiry([]engineapi.GenericException{
			engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{ExpiresAt: &t1}}),
			engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{}}),
		}).IsZero(), "a matched full exception without deadline must disable automatic timer resumption")
		assert.True(t, matchedFullExceptionsExpiry([]engineapi.GenericException{
			engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{ExpiresAt: &t1}}),
			engineapi.NewCELPolicyException(&policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{ExpiresAt: &t3, AllowedValues: []string{"scoped"}}}),
		}).Equal(t1.Time), "scoped exceptions must not delay resumption after the last matched full exception expires")

		// Verify an expiring PolicyException (spec.expiresAt) blocks direct copies both before expiry AND after expiry
		// while reevaluation is pending, and recovers exclusively via the expiry timer using a controlled clock!
		expNS := makeUnstructured("1", "", "v1", "Namespace", "exp-polex-ns", "", "uid-exp-polex-ns", nil)
		expSrc := makeUnstructured("2", "", "v1", "Secret", "exp-sec", "exp-src-ns", "uid-exp-src", nil)
		require.NoError(t, unstructured.SetNestedField(expSrc.Object, "djE=", "data", "k"))
		expPol := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "expiring-polex-sync-pol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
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
					{Name: "source", Expression: `resource.Get("v1", "secrets", "exp-src-ns", "exp-sec")`},
				},
				Generation: []policiesv1beta1.Generation{
					{Expression: `generator.Apply(variables.nsName, [variables.source])`},
				},
			},
		}
		ctrlExp, wmExp, clientExp, _ := newHarness(t, expPol, expNS, expSrc)
		require.NoError(t, ctrlExp.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-exp-seed"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: expPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: expPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*expNS)},
				},
			},
		}))

		baseNow := time.Now().Round(0)
		// Verify ProcessUR schedules the timer for the exact deadline (+1ms boundary margin),
		// selecting the later full exception and ignoring any later scoped exception.
		earlyFullDeadline := metav1.NewTime(baseNow.Add(30 * time.Minute))
		lateFullDeadline := metav1.NewTime(baseNow.Add(time.Hour))
		laterScopedDeadline := metav1.NewTime(baseNow.Add(2 * time.Hour))
		for _, tc := range []struct {
			name       string
			exceptions []*policiesv1beta1.PolicyException
			wantDelay  time.Duration
		}{
			{
				name: "single full exception",
				exceptions: []*policiesv1beta1.PolicyException{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "single-full-ex", Namespace: "default"},
						Spec: policiesv1beta1.PolicyExceptionSpec{
							ExpiresAt:  &lateFullDeadline,
							PolicyRefs: []policiesv1beta1.PolicyRef{{Name: expPol.Name, Kind: "GeneratingPolicy"}},
						},
					},
				},
				wantDelay: time.Hour + time.Millisecond,
			},
			{
				name: "two matched full exceptions and later scoped exception",
				exceptions: []*policiesv1beta1.PolicyException{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "early-full-ex", Namespace: "default"},
						Spec: policiesv1beta1.PolicyExceptionSpec{
							ExpiresAt:  &earlyFullDeadline,
							PolicyRefs: []policiesv1beta1.PolicyRef{{Name: expPol.Name, Kind: "GeneratingPolicy"}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "late-full-ex", Namespace: "default"},
						Spec: policiesv1beta1.PolicyExceptionSpec{
							ExpiresAt:  &lateFullDeadline,
							PolicyRefs: []policiesv1beta1.PolicyRef{{Name: expPol.Name, Kind: "GeneratingPolicy"}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "later-scoped-ex", Namespace: "default"},
						Spec: policiesv1beta1.PolicyExceptionSpec{
							ExpiresAt:     &laterScopedDeadline,
							AllowedValues: []string{"scoped"},
							PolicyRefs:    []policiesv1beta1.PolicyRef{{Name: expPol.Name, Kind: "GeneratingPolicy"}},
						},
					},
				},
				wantDelay: time.Hour + time.Millisecond,
			},
		} {
			ctrlCase, wmCase, _, _ := newHarness(t, expPol, expNS, expSrc)
			wmCase.nowFunc = func() time.Time { return baseNow }
			caseScheduled := make(chan time.Duration, 1)
			wmCase.expiryWaitFunc = func(ctx context.Context, delay time.Duration) bool {
				select {
				case caseScheduled <- delay:
				default:
				}
				<-ctx.Done()
				return false
			}
			compiledCase, errsCase := gpolcompiler.NewCompiler().Compile(expPol, tc.exceptions)
			require.Empty(t, errsCase, tc.name)
			provCase := ctrlCase.provider.(*testProvider)
			provCase.mu.Lock()
			provCase.policy = gpolengine.Policy{
				Policy:         expPol,
				CompiledPolicy: compiledCase,
				Exceptions:     tc.exceptions,
			}
			provCase.mu.Unlock()
			require.NoError(t, ctrlCase.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-exp-case"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: expPol.Name,
					RuleContext: []kyvernov2.RuleContext{
						{Rule: expPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*expNS)},
					},
				},
			}), tc.name)
			select {
			case gotDelay := <-caseScheduled:
				assert.Equal(t, tc.wantDelay, gotDelay, tc.name)
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for expiry timer registration in case %q", tc.name)
			}
		}

		var clockUnixNano atomic.Int64
		clockUnixNano.Store(baseNow.UnixNano())
		wmExp.nowFunc = func() time.Time {
			return time.Unix(0, clockUnixNano.Load())
		}
		timerScheduled := make(chan time.Duration, 1)
		releaseExpiryTimer := make(chan struct{})
		var releaseTimerOnce sync.Once
		fireExpiryTimer := func() {
			releaseTimerOnce.Do(func() { close(releaseExpiryTimer) })
		}
		t.Cleanup(fireExpiryTimer)
		wmExp.expiryWaitFunc = func(ctx context.Context, delay time.Duration) bool {
			select {
			case timerScheduled <- delay:
			default:
			}
			select {
			case <-ctx.Done():
				return false
			case <-releaseExpiryTimer:
				return true
			}
		}

		// Use a 1-hour future deadline so wall-clock time cannot accidentally expire it while testing active skip behavior.
		expDeadline := metav1.NewTime(baseNow.Add(time.Hour))
		expiringEx := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "short-lived-ex", Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				ExpiresAt:  &expDeadline,
				PolicyRefs: []policiesv1beta1.PolicyRef{{Name: expPol.Name, Kind: "GeneratingPolicy"}},
			},
		}
		compiledWithExp, errsExp := gpolcompiler.NewCompiler().Compile(expPol, []*policiesv1beta1.PolicyException{expiringEx})
		require.Empty(t, errsExp)
		provExp := ctrlExp.provider.(*testProvider)
		provExp.mu.Lock()
		provExp.policy = gpolengine.Policy{
			Policy:         expPol,
			CompiledPolicy: compiledWithExp,
			Exceptions:     []*policiesv1beta1.PolicyException{expiringEx},
		}
		provExp.mu.Unlock()
		require.NoError(t, ctrlExp.ProcessUR(&kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-exp-skip"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: expPol.Name,
				RuleContext: []kyvernov2.RuleContext{
					{Rule: expPol.Name, Synchronize: true, Trigger: common.ResourceSpecFromUnstructured(*expNS)},
				},
			},
		}))
		select {
		case scheduledDelay := <-timerScheduled:
			assert.Equal(t, expDeadline.Sub(baseNow)+time.Millisecond, scheduledDelay, "expiry timer must wait until expDeadline plus the 1ms boundary allowance")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for expiry timer registration")
		}
		wmExp.lock.Lock()
		assert.True(t, wmExp.isTriggerSkippedLocked(expPol.Name, expNS.GetUID()), "trigger must be marked skipped while exception is active")
		wmExp.lock.Unlock()

		// Stage expSrcV2 (djI=) via GET reactor so FakeDynamicClient emits zero watch events:
		// 1) While exception is active, handleUpdate must NOT copy djI=.
		expSrcV2 := expSrc.DeepCopy()
		expSrcV2.SetResourceVersion("3")
		require.NoError(t, unstructured.SetNestedField(expSrcV2.Object, "djI=", "data", "k"))
		dynFakeExp := clientExp.Interface.GetDynamicInterface().(*dynamicfake.FakeDynamicClient)
		dynFakeExp.PrependReactor("get", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
			if ga, ok := action.(ktesting.GetAction); ok && ga.GetNamespace() == "exp-src-ns" && ga.GetName() == "exp-sec" {
				return true, expSrcV2.DeepCopy(), nil
			}
			return false, nil, nil
		})
		hasExActive, err := provExp.HasExceptions(expPol.Name)
		require.NoError(t, err)
		assert.True(t, hasExActive, "active PolicyException control must report HasExceptions=true")
		wmExp.handleUpdate(expSrcV2, secretGVR)
		cloneWhileActive, err := clientExp.GetResource(context.Background(), "v1", "Secret", "exp-polex-ns", "exp-sec")
		require.NoError(t, err)
		valWhileActive, _, _ := unstructured.NestedString(cloneWhileActive.Object, "data", "k")
		assert.Equal(t, "djE=", valWhileActive, "clone must retain old value while PolicyException is active")

		// 2) Advance controlled clock past expDeadline BEFORE reevaluation runs: even multiple back-to-back source events
		// must remain blocked from direct copying while reevaluation is still pending!
		requeueFnSaved := func(reqCtx context.Context, policyKey string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			rc := make([]kyvernov2.RuleContext, 0, len(triggers))
			for _, tr := range triggers {
				rc = append(rc, kyvernov2.RuleContext{Rule: policyKey, Trigger: tr, Synchronize: true})
			}
			return nil, ctrlExp.ProcessUR(&kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-exp-timer-reeval"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:        kyvernov2.CELGenerate,
					Policy:      policyKey,
					RuleContext: rc,
				},
			})
		}
		var pendingReevalCalls atomic.Int32
		wmExp.SetRequeueTriggerFunc(func(context.Context, string, []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			pendingReevalCalls.Add(1)
			return nil, nil
		})
		clockUnixNano.Store(expDeadline.Add(time.Minute).UnixNano())
		pastDeadline := metav1.NewTime(baseNow.Add(-time.Minute))
		expiredEx := expiringEx.DeepCopy()
		expiredEx.Spec.ExpiresAt = &pastDeadline
		compiledExpired, errsExpired := gpolcompiler.NewCompiler().Compile(expPol, []*policiesv1beta1.PolicyException{expiredEx})
		require.Empty(t, errsExpired)
		provExp.mu.Lock()
		provExp.policy = gpolengine.Policy{
			Policy:         expPol,
			CompiledPolicy: compiledExpired,
			Exceptions:     []*policiesv1beta1.PolicyException{expiredEx},
		}
		provExp.mu.Unlock()
		hasExExpired, err := provExp.HasExceptions(expPol.Name)
		require.NoError(t, err)
		assert.False(t, hasExExpired, "expired PolicyException must report HasExceptions=false so post-expiry updates rely on the retained skip marker")
		wmExp.handleUpdate(expSrcV2, secretGVR)
		wmExp.handleUpdate(expSrcV2, secretGVR)
		assert.Equal(t, int32(2), pendingReevalCalls.Load(), "post-expiry source updates before reevaluation completes must keep requeuing trigger")
		cloneBeforeReeval, err := clientExp.GetResource(context.Background(), "v1", "Secret", "exp-polex-ns", "exp-sec")
		require.NoError(t, err)
		valBeforeReeval, _, _ := unstructured.NestedString(cloneBeforeReeval.Object, "data", "k")
		assert.Equal(t, "djE=", valBeforeReeval, "expired skip must keep direct copying blocked until reevaluation completes")

		// 3) Release ONLY the expiry timer, pause its callback before ProcessUR to verify the skip marker stays
		// present and blocks a source update with no active exception, then resume and verify full recovery!
		timerCallbackEntered := make(chan struct{})
		releaseTimerCallback := make(chan struct{})
		var (
			enterTimerOnce      sync.Once
			releaseCallbackOnce sync.Once
			pausedReevals       atomic.Int32
			timerPaused         atomic.Bool
		)
		unblockTimerCallback := func() {
			releaseCallbackOnce.Do(func() {
				timerPaused.Store(false)
				close(releaseTimerCallback)
			})
		}
		t.Cleanup(unblockTimerCallback)
		timerPaused.Store(true)
		wmExp.SetRequeueTriggerFunc(func(reqCtx context.Context, policyKey string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			isFirst := false
			enterTimerOnce.Do(func() { isFirst = true })
			if isFirst {
				close(timerCallbackEntered)
				select {
				case <-reqCtx.Done():
					return nil, reqCtx.Err()
				case <-releaseTimerCallback:
				}
				return requeueFnSaved(reqCtx, policyKey, triggers)
			}
			if timerPaused.Load() {
				pausedReevals.Add(1)
				return nil, nil
			}
			return requeueFnSaved(reqCtx, policyKey, triggers)
		})
		fireExpiryTimer()
		select {
		case <-timerCallbackEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for expiry timer callback to start")
		}
		wmExp.lock.Lock()
		_, markerWhilePaused := wmExp.skippedTriggers[expPol.Name][expNS.GetUID()]
		wmExp.lock.Unlock()
		assert.True(t, markerWhilePaused, "expiry timer must keep skip marker until ProcessUR completes")
		hasExWhilePaused, err := provExp.HasExceptions(expPol.Name)
		require.NoError(t, err)
		assert.False(t, hasExWhilePaused)
		wmExp.handleUpdate(expSrcV2, secretGVR)
		assert.Equal(t, int32(1), pausedReevals.Load(), "source update while expiry callback is paused must requeue instead of copying")
		cloneWhilePaused, err := clientExp.GetResource(context.Background(), "v1", "Secret", "exp-polex-ns", "exp-sec")
		require.NoError(t, err)
		valWhilePaused, _, _ := unstructured.NestedString(cloneWhilePaused.Object, "data", "k")
		assert.Equal(t, "djE=", valWhilePaused, "clone must stay unchanged while expiry callback is paused before ProcessUR")
		unblockTimerCallback()
		require.Eventually(t, func() bool {
			got, gErr := clientExp.GetResource(context.Background(), "v1", "Secret", "exp-polex-ns", "exp-sec")
			if gErr != nil || got == nil {
				return false
			}
			v, _, _ := unstructured.NestedString(got.Object, "data", "k")
			if v != "djI=" {
				return false
			}
			wmExp.lock.Lock()
			_, hasMarker := wmExp.skippedTriggers[expPol.Name][expNS.GetUID()]
			_, hasWatch := wmExp.watchedSources[expPol.Name][expNS.GetUID()]
			wmExp.lock.Unlock()
			return !hasMarker && hasWatch
		}, 5*time.Second, 20*time.Millisecond, "expiry timer alone must update clone, clear skip marker, and restore watchedSources")
	})
}

func TestProcessUR_RequestOldObjectForwarding(t *testing.T) {
	t.Parallel()
	policyName := "oldobj-forwarding-gpol"
	liveTrigger := makeUnstructured("7", "", "v1", "ConfigMap", "trigger-cm", "tenant-a", "uid-trigger-cm", map[string]string{"rev": "live"})
	priorTrigger := makeUnstructured("6", "", "v1", "ConfigMap", "trigger-cm", "tenant-a", "uid-trigger-cm", map[string]string{"rev": "old"})
	rawLive, err := liveTrigger.MarshalJSON()
	require.NoError(t, err)
	rawPrior, err := priorTrigger.MarshalJSON()
	require.NoError(t, err)

	rm := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	rm.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	tests := []struct {
		name             string
		admissionRequest *admissionv1.AdmissionRequest
		wantOldObjNil    bool
		wantOldRev       string
	}{
		{
			name:             "synthetic UPDATE passes live Object and empty OldObject",
			admissionRequest: nil,
			wantOldObjNil:    true,
		},
		{
			name: "admission-derived UPDATE preserves distinct supplied OldObject",
			admissionRequest: &admissionv1.AdmissionRequest{
				Operation: admissionv1.Update,
				Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
				Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				Name:      liveTrigger.GetName(),
				Namespace: liveTrigger.GetNamespace(),
				Object:    runtime.RawExtension{Raw: rawLive},
				OldObject: runtime.RawExtension{Raw: rawPrior},
			},
			wantOldObjNil: false,
			wantOldRev:    "old",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := &capturingEngine{}
			wm := NewWatchManager(logging.WithName("test"), dclient.NewEmptyFakeClient())
			t.Cleanup(wm.Shutdown)
			policy := &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: policyName},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
								Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
							},
						}},
					},
				},
			}
			ctrl := &CELGenerateController{
				client:        &triggerClient{MockClient: &MockClient{}, trigger: liveTrigger},
				restMapper:    rm,
				context:       libs.NewFakeContextProvider(),
				engine:        eng,
				provider:      &testProvider{policy: gpolengine.Policy{Policy: policy}},
				watchManager:  wm,
				statusControl: testStatusControl{},
				eventGen:      testEventGen{},
				log:           logging.WithName("test-gpol-controller"),
			}
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-req-fwd"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELGenerate,
					Policy: policyName,
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							Operation:        admissionv1.Update,
							AdmissionRequest: tc.admissionRequest,
						},
					},
					RuleContext: []kyvernov2.RuleContext{{
						Rule:    policyName,
						Trigger: common.ResourceSpecFromUnstructured(*liveTrigger),
					}},
				},
			}
			require.NoError(t, ctrl.ProcessUR(ur))
			require.Len(t, eng.requests, 1)
			gotReq := eng.requests[0].Request
			assert.Equal(t, admissionv1.Update, gotReq.Operation)

			obj, oldObj, err := admissionutils.ExtractResources(nil, gotReq)
			require.NoError(t, err)
			require.NotNil(t, obj.Object)
			assert.Equal(t, "live", obj.GetLabels()["rev"])
			if tc.wantOldObjNil {
				assert.Empty(t, gotReq.OldObject.Raw)
				assert.Nil(t, gotReq.OldObject.Object)
				assert.Nil(t, oldObj.Object)
			} else {
				require.NotNil(t, oldObj.Object)
				assert.Equal(t, tc.wantOldRev, oldObj.GetLabels()["rev"])
			}
		})
	}
}

func TestBackgroundOperationForTrigger_SubresourceRules(t *testing.T) {
	t.Parallel()
	podsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

	t.Run("subresource-only rule does not match primary resource", func(t *testing.T) {
		t.Parallel()
		match := &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods/status"}},
				},
			}},
		}
		assert.False(t, matchAllowsOperation(match, podsGVR, "default", "my-pod", admissionv1.Update))
		op, ok := selectBackgroundOperation(match, podsGVR, "default", "my-pod", "")
		assert.False(t, ok)
		assert.Empty(t, op)
		assert.Empty(t, backgroundOperationForTrigger(match, podsGVR, "default", "my-pod", ""))
	})

	t.Run("DELETE-only rule skips synthetic background evaluation and preserves downstreams", func(t *testing.T) {
		t.Parallel()
		match := &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
				},
			}},
		}
		op, ok := selectBackgroundOperation(match, cmGVR, "tenant-a", "app-cm", admissionv1.Create)
		assert.False(t, ok)
		assert.Empty(t, op)

		trigger := makeUnstructured("1", "", "v1", "ConfigMap", "app-cm", "tenant-a", "uid-del-tr", nil)
		downstream := makeUnstructured("2", "", "v1", "Secret", "del-clone", "tenant-a", "uid-del-clone", map[string]string{
			kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
			common.GeneratePolicyLabel:      "del-only-gpol",
			common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
			common.GenerateTriggerUIDLabel:  "uid-del-tr",
		})
		mc := &MockClient{}
		secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
		wm := &WatchManager{
			log:    logging.WithName("test"),
			client: mc,
			policyRefs: map[string][]schema.GroupVersionResource{
				"del-only-gpol": {secretGVR},
			},
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				secretGVR: {
					metadataCache: map[types.UID]Resource{
						downstream.GetUID(): {
							Name:      downstream.GetName(),
							Namespace: downstream.GetNamespace(),
							PolicyKey: "del-only-gpol",
							Labels:    downstream.GetLabels(),
							Data:      downstream,
						},
					},
				},
			},
		}
		rm := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
		rm.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
		eng := &countingEngine{}
		policy := &policiesv1beta1.GeneratingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "del-only-gpol"},
			Spec: policiesv1beta1.GeneratingPolicySpec{
				EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
					SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{Enabled: ptr.To(true)},
				},
				MatchConstraints: match,
			},
		}
		ctrl := &CELGenerateController{
			client:        &triggerClient{MockClient: mc, trigger: trigger},
			restMapper:    rm,
			context:       libs.NewFakeContextProvider(),
			engine:        eng,
			provider:      &testProvider{policy: gpolengine.Policy{Policy: policy}},
			watchManager:  wm,
			statusControl: testStatusControl{},
			eventGen:      testEventGen{},
			log:           logging.WithName("test-gpol-controller"),
		}
		ur := &kyvernov2.UpdateRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "ur-del-only"},
			Spec: kyvernov2.UpdateRequestSpec{
				Type:   kyvernov2.CELGenerate,
				Policy: "del-only-gpol",
				RuleContext: []kyvernov2.RuleContext{{
					Rule:        "del-only-gpol",
					Synchronize: true,
					Trigger:     common.ResourceSpecFromUnstructured(*trigger),
				}},
			},
		}
		require.NoError(t, ctrl.ProcessUR(ur))
		assert.Zero(t, eng.calls, "DELETE-only policy must not run synthetic CREATE background evaluation")
		assert.Empty(t, mc.deleted, "DELETE-only policy must not delete existing downstreams on synthetic background requeue")
	})

	t.Run("subresource exclusion does not reject CREATE on base resource", func(t *testing.T) {
		t.Parallel()
		match := &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
				},
			}},
			ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps/status"}},
				},
			}},
		}
		assert.True(t, matchAllowsOperation(match, cmGVR, "default", "app-cm", admissionv1.Create))
		assert.Equal(t, admissionv1.Create, backgroundOperationForTrigger(match, cmGVR, "default", "app-cm", ""))
	})

	t.Run("wildcard subresource rules still match primary resource", func(t *testing.T) {
		t.Parallel()
		for _, pattern := range []string{"*", "*/*", "configmaps/*"} {
			match := &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{pattern}},
					},
				}},
			}
			assert.Equal(t, admissionv1.Update, backgroundOperationForTrigger(match, cmGVR, "default", "app-cm", ""), "pattern %q must match primary configmaps", pattern)
		}
	})
}

type countingGetContext struct {
	libs.Context
	targetNS string
	gets     *atomic.Int32
}

func (c *countingGetContext) GetResource(apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
	if namespace == c.targetNS {
		c.gets.Add(1)
	}
	return c.Context.GetResource(apiVersion, resource, namespace, name)
}

func (c *countingGetContext) GetResourceContext(ctx context.Context, apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
	if namespace == c.targetNS {
		c.gets.Add(1)
	}
	if ca, ok := c.Context.(interface {
		GetResourceContext(context.Context, string, string, string, string) (*unstructured.Unstructured, error)
	}); ok {
		return ca.GetResourceContext(ctx, apiVersion, resource, namespace, name)
	}
	return c.Context.GetResource(apiVersion, resource, namespace, name)
}

func (c *countingGetContext) EnableSourceTracking() {
	if st, ok := c.Context.(libs.SourceTracker); ok {
		st.EnableSourceTracking()
	}
}

func (c *countingGetContext) GetWatchedSources() []libs.WatchedSource {
	if st, ok := c.Context.(libs.SourceTracker); ok {
		return st.GetWatchedSources()
	}
	return nil
}

func (c *countingGetContext) ClearWatchedSources() {
	if st, ok := c.Context.(libs.SourceTracker); ok {
		st.ClearWatchedSources()
	}
}

func (c *countingGetContext) Clone() libs.Context {
	return &countingGetContext{
		Context:  c.Context.Clone(),
		targetNS: c.targetNS,
		gets:     c.gets,
	}
}
