package background

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/background/gpol"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	gpolengine "github.com/kyverno/kyverno/pkg/cel/policies/gpol/engine"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	versionedinformers "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	clocktesting "k8s.io/utils/clock/testing"
)

type deadlineTriggerClient struct {
	dclient.Interface
	observed context.Context
	block    bool
}

func (c *deadlineTriggerClient) GetResource(ctx context.Context, _, _, _, _ string, _ ...string) (*unstructured.Unstructured, error) {
	c.observed = ctx
	if c.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "trigger", "namespace": "default", "uid": "trigger-uid"}}}, nil
}

type deadlineEngine struct {
	block    bool
	observed context.Context
}

func (e *deadlineEngine) Handle(ctx context.Context, _ celengine.EngineRequest, _ gpolengine.Policy, _ bool) (gpolengine.EngineResponse, error) {
	e.observed = ctx
	if e.block {
		<-ctx.Done()
	}
	return gpolengine.EngineResponse{}, ctx.Err()
}

type deadlineProvider struct{}

func (deadlineProvider) Get(context.Context, string) (gpolengine.Policy, error) {
	return gpolengine.Policy{Policy: &policiesv1beta1.GeneratingPolicy{}}, nil
}

func TestSyncUpdateRequest_GenerateDeadline(t *testing.T) {
	previous := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = previous })
	for _, tc := range []struct {
		name        string
		timeout     time.Duration
		block       bool
		engineBlock bool
	}{
		{"trigger deadline", time.Second, true, false},
		{"engine deadline", time.Second, false, true},
		{"success", time.Second, false, false},
		{"zero defaults", 0, false, false},
		{"negative defaults", -time.Second, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "deadline", Namespace: config.KyvernoNamespace()},
				Spec: kyvernov2.UpdateRequestSpec{Type: kyvernov2.CELGenerate,
					Context:     kyvernov2.UpdateRequestSpecContext{AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update, AdmissionRequest: &admissionv1.AdmissionRequest{Operation: admissionv1.Update}}},
					RuleContext: []kyvernov2.RuleContext{{Trigger: kyverno.ResourceSpec{APIVersion: "v1", Kind: "ConfigMap", Namespace: "default", Name: "trigger"}}},
				},
				Status: kyvernov2.UpdateRequestStatus{State: kyvernov2.Pending},
			}
			client := fake.NewSimpleClientset(ur)
			informer := versionedinformers.NewSharedInformerFactory(client, 0).Kyverno().V2().UpdateRequests()
			require.NoError(t, informer.Informer().GetStore().Add(ur))
			trigger := &deadlineTriggerClient{Interface: dclient.NewEmptyFakeClient(), block: tc.block}
			engine := &deadlineEngine{block: tc.engineBlock}
			c := NewController(client, trigger, informer, libs.NewFakeContextProvider(), engine, deadlineProvider{}, &gpol.WatchManager{}, nil, nil, nil, nil, nil).(*controller)
			t.Cleanup(c.queue.ShutDown)
			c.reconcileTimeout = tc.timeout
			started := time.Now()
			err := c.syncUpdateRequest(ur.Namespace + "/" + ur.Name)
			if tc.block || tc.engineBlock {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err)
				_, err = client.KyvernoV2().UpdateRequests(ur.Namespace).Get(context.Background(), ur.Name, metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "successful generation must complete and delete the request")
			}
			require.NotNil(t, trigger.observed)
			deadline, ok := trigger.observed.Deadline()
			require.True(t, ok)
			if !tc.block {
				require.NotNil(t, engine.observed)
				engineDeadline, ok := engine.observed.Deadline()
				require.True(t, ok)
				require.Equal(t, deadline, engineDeadline)
			}
			expected := tc.timeout
			if expected <= 0 {
				expected = defaultReconcileTimeout
			}
			require.WithinDuration(t, started.Add(expected), deadline, 100*time.Millisecond)
		})
	}
}

// Use the real generated HTTP client: fake reactors ignore context cancellation.
func TestSyncUpdateRequest_StatusCallsHonorDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		state         kyvernov2.UpdateRequestState
		kind          kyvernov2.RequestType
		blockedMethod string
	}{
		{"mutate policy read", kyvernov2.Pending, kyvernov2.CELMutate, http.MethodGet},
		{"live status read", kyvernov2.Skip, kyvernov2.CELGenerate, http.MethodGet},
		{"failed reset", kyvernov2.Failed, kyvernov2.CELGenerate, http.MethodPut},
		{"completed delete", kyvernov2.Completed, kyvernov2.CELGenerate, http.MethodDelete},
		{"success status", kyvernov2.Pending, kyvernov2.CELGenerate, http.MethodPut},
		{"failure status", kyvernov2.Pending, kyvernov2.RequestType("unknown"), http.MethodPut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ur := &kyvernov2.UpdateRequest{TypeMeta: metav1.TypeMeta{APIVersion: "kyverno.io/v2", Kind: "UpdateRequest"}, ObjectMeta: metav1.ObjectMeta{Name: "status-deadline", Namespace: config.KyvernoNamespace()}, Spec: kyvernov2.UpdateRequestSpec{Type: tc.kind, Policy: "policy"}, Status: kyvernov2.UpdateRequestStatus{State: tc.state}}
			canceled := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.Method == tc.blockedMethod {
					select {
					case <-r.Context().Done():
						canceled <- struct{}{}
					case <-time.After(2 * time.Second):
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(ur)
			}))
			defer server.Close()
			live, err := versioned.NewForConfig(&rest.Config{Host: server.URL})
			require.NoError(t, err)
			cacheClient := fake.NewSimpleClientset(ur)
			informer := versionedinformers.NewSharedInformerFactory(cacheClient, 0).Kyverno().V2().UpdateRequests()
			require.NoError(t, informer.Informer().GetStore().Add(ur))
			c := NewController(live, nil, informer, nil, nil, nil, nil, nil, nil, nil, nil, nil).(*controller)
			t.Cleanup(c.queue.ShutDown)
			c.reconcileTimeout = 500 * time.Millisecond
			err = c.syncUpdateRequest(ur.Namespace + "/" + ur.Name)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("HTTP status operation did not observe cancellation")
			}
		})
	}
}

func TestWorker_TimeoutThenRetrySucceeds(t *testing.T) {
	previous := reportutils.ReportingCfg
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = previous })
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "timeout-recovery", Namespace: config.KyvernoNamespace()},
		Spec: kyvernov2.UpdateRequestSpec{Type: kyvernov2.CELGenerate,
			Context:     kyvernov2.UpdateRequestSpecContext{AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{Operation: admissionv1.Update, AdmissionRequest: &admissionv1.AdmissionRequest{Operation: admissionv1.Update}}},
			RuleContext: []kyvernov2.RuleContext{{Trigger: kyverno.ResourceSpec{APIVersion: "v1", Kind: "ConfigMap", Namespace: "default", Name: "trigger"}}},
		},
		Status: kyvernov2.UpdateRequestStatus{State: kyvernov2.Pending},
	}
	client := fake.NewSimpleClientset(ur)
	informer := versionedinformers.NewSharedInformerFactory(client, 0).Kyverno().V2().UpdateRequests()
	require.NoError(t, informer.Informer().GetStore().Add(ur))
	clk := &observedQueueClock{FakeClock: clocktesting.NewFakeClock(time.Now()), deadlines: make(chan time.Time, 100)}
	trigger := &deadlineTriggerClient{Interface: dclient.NewEmptyFakeClient(), block: true}
	c := newController(client, trigger, informer, libs.NewFakeContextProvider(), &deadlineEngine{}, deadlineProvider{}, &gpol.WatchManager{}, nil, nil, nil, nil, nil, clk).(*controller)
	t.Cleanup(c.queue.ShutDown)
	c.reconcileTimeout = time.Second
	key := ur.Namespace + "/" + ur.Name
	c.queue.Add(key)
	processOne := func() {
		t.Helper()
		done := make(chan bool, 1)
		go func() { done <- c.processNextWorkItemWithContext(context.Background()) }()
		select {
		case processed := <-done:
			require.True(t, processed)
		case <-time.After(10 * time.Second):
			t.Fatal("worker did not finish the queued reconciliation")
		}
	}
	var firstCtx context.Context
	for attempt := 0; attempt < maxRetries+2; attempt++ {
		processOne()
		if firstCtx == nil {
			firstCtx = trigger.observed
		}
		require.NotNil(t, trigger.observed)
		require.ErrorIs(t, trigger.observed.Err(), context.DeadlineExceeded)
		require.Equal(t, attempt+1, c.queue.NumRequeues(key), "timeouts must remain retryable beyond the ordinary error limit")
		require.Zero(t, c.queue.Len(), "failed request must wait for its retry deadline")
		pending, err := client.KyvernoV2().UpdateRequests(ur.Namespace).Get(context.Background(), ur.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, kyvernov2.Pending, pending.Status.State, "timeout must retain retryable work")
		delay := min((500*time.Millisecond)<<min(attempt, 6), 30*time.Second)
		awaitQueueDeadline(t, clk, clk.Now().Add(delay))
		clk.Step(delay)
		require.Eventually(t, func() bool { return c.queue.Len() == 1 }, 5*time.Second, time.Millisecond)
	}
	trigger.block = false
	processOne()
	secondCtx := trigger.observed
	require.NotSame(t, firstCtx, secondCtx)
	firstDeadline, _ := firstCtx.Deadline()
	secondDeadline, ok := secondCtx.Deadline()
	require.True(t, ok)
	require.True(t, secondDeadline.After(firstDeadline), "retry must receive a fresh reconciliation deadline")
	_, err := client.KyvernoV2().UpdateRequests(ur.Namespace).Get(context.Background(), ur.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "successful retry must delete the completed request")
	require.Zero(t, c.queue.NumRequeues(key), "successful retry must forget its failure count")
	require.Zero(t, c.queue.Len())
}
