package globalcontext

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2beta1 "github.com/kyverno/kyverno/api/kyverno/v2beta1"
	kyvernov2beta1listers "github.com/kyverno/kyverno/pkg/client/listers/kyverno/v2beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	kconfig "github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/engine/jmespath"
	"github.com/kyverno/kyverno/pkg/event"
	gctxstore "github.com/kyverno/kyverno/pkg/globalcontext/store"
	"github.com/kyverno/kyverno/pkg/metrics"
	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/metric"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// observedCall captures one ObserveProjectionLanguage/ObserveJMESPathFunctionUsage invocation.
type observedCall struct {
	kind  string // "language" or "function"
	value string
	count int
}

// fakeGlobalContextMetrics is a test double for metrics.GlobalContextMetrics.
type fakeGlobalContextMetrics struct {
	mu    sync.Mutex
	calls []observedCall
}

func (f *fakeGlobalContextMetrics) ObserveProjectionLanguage(_ context.Context, _ metric.Observer, language string, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, observedCall{kind: "language", value: language, count: count})
}

func (f *fakeGlobalContextMetrics) ObserveJMESPathFunctionUsage(_ context.Context, _ metric.Observer, function string, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, observedCall{kind: "function", value: function, count: count})
}

func (f *fakeGlobalContextMetrics) RegisterCallback(metric.Callback) (metric.Registration, error) {
	return nil, nil
}

// fakeMetricsManager implements metrics.MetricsConfigManager, exposing only GlobalContextMetrics;
// reportProjectionMetrics never touches the rest of the interface.
type fakeMetricsManager struct {
	gctx *fakeGlobalContextMetrics
}

func (f *fakeMetricsManager) Config() kconfig.MetricsConfiguration { return nil }
func (f *fakeMetricsManager) RecordClientQueries(context.Context, metrics.ClientQueryOperation, metrics.ClientType, string, string) {
}
func (f *fakeMetricsManager) BreakerMetrics() metrics.BreakerMetrics             { return nil }
func (f *fakeMetricsManager) ControllerMetrics() metrics.ControllerMetrics       { return nil }
func (f *fakeMetricsManager) DeletingMetrics() metrics.DeletingMetrics           { return nil }
func (f *fakeMetricsManager) UpdateRequestMetrics() metrics.UpdateRequestMetrics { return nil }
func (f *fakeMetricsManager) TTLInfoMetrics() metrics.TTLInfoMetrics             { return nil }
func (f *fakeMetricsManager) EventMetrics() metrics.EventMetrics                 { return nil }
func (f *fakeMetricsManager) AdmissionMetrics() metrics.AdmissionMetrics         { return nil }
func (f *fakeMetricsManager) DeprecatedAPIRequestMetrics() metrics.DeprecatedAPIRequestMetrics {
	return nil
}
func (f *fakeMetricsManager) LegacyPolicyMetrics() metrics.LegacyPolicyMetrics   { return nil }
func (f *fakeMetricsManager) HTTPMetrics() metrics.HTTPMetrics                   { return nil }
func (f *fakeMetricsManager) VPOLMetrics() metrics.ValidatingMetrics             { return nil }
func (f *fakeMetricsManager) IVPOLMetrics() metrics.ImageValidatingMetrics       { return nil }
func (f *fakeMetricsManager) MPOLMetrics() metrics.MutatingMetrics               { return nil }
func (f *fakeMetricsManager) GPOLMetrics() metrics.GeneratingMetrics             { return nil }
func (f *fakeMetricsManager) GlobalContextMetrics() metrics.GlobalContextMetrics { return f.gctx }

func (f *fakeMetricsManager) PolicyExceptionMetrics() metrics.PolicyExceptionMetrics { return nil }
func (f *fakeMetricsManager) ImageDataCacheMetrics() metrics.ImageDataCacheMetrics   { return nil }

// fakeGCELister is a minimal GlobalContextEntryLister test double backed by a fixed slice,
// so reportProjectionMetrics can be exercised without an informer.
type fakeGCELister struct {
	entries []*kyvernov2beta1.GlobalContextEntry
}

func (f *fakeGCELister) List(selector labels.Selector) ([]*kyvernov2beta1.GlobalContextEntry, error) {
	return f.entries, nil
}

func (f *fakeGCELister) Get(name string) (*kyvernov2beta1.GlobalContextEntry, error) {
	for _, gce := range f.entries {
		if gce.Name == name {
			return gce, nil
		}
	}
	return nil, nil
}

var _ kyvernov2beta1listers.GlobalContextEntryLister = &fakeGCELister{}

func callsOfKind(calls []observedCall, kind string) map[string]int {
	out := map[string]int{}
	for _, c := range calls {
		if c.kind == kind {
			out[c.value] = c.count
		}
	}
	return out
}

func TestReportProjectionMetrics(t *testing.T) {
	fakeGctx := &fakeGlobalContextMetrics{}
	metrics.SetManager(&fakeMetricsManager{gctx: fakeGctx})
	t.Cleanup(func() { metrics.SetManager(nil) })

	gceA := &kyvernov2beta1.GlobalContextEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "a"},
		Spec: kyvernov2beta1.GlobalContextEntrySpec{
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{
				{Name: "a", JMESPath: "add(replicas, 1)"},
				{Name: "b", Expression: "object.replicas + 1"},
				{Name: "c", JMESPath: "deployments[*].name"},
			},
		},
	}
	gceB := &kyvernov2beta1.GlobalContextEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "b"},
		Spec: kyvernov2beta1.GlobalContextEntrySpec{
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{
				{Name: "d", JMESPath: "add(replicas, 2)"},
			},
		},
	}

	c := &controller{gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{gceA, gceB}}}
	err := c.reportProjectionMetrics(context.Background(), nil)
	assert.NoError(t, err)

	fakeGctx.mu.Lock()
	defer fakeGctx.mu.Unlock()

	languages := callsOfKind(fakeGctx.calls, "language")
	assert.Equal(t, 3, languages["jmespath"]) // a, c, d
	assert.Equal(t, 1, languages["cel"])      // b

	functions := callsOfKind(fakeGctx.calls, "function")
	assert.Equal(t, 2, functions["add"]) // a and d call add(); c and b never do
	assert.Equal(t, 1, len(functions))
}

func TestReportProjectionMetrics_NoEntries(t *testing.T) {
	fakeGctx := &fakeGlobalContextMetrics{}
	metrics.SetManager(&fakeMetricsManager{gctx: fakeGctx})
	t.Cleanup(func() { metrics.SetManager(nil) })

	c := &controller{gceLister: &fakeGCELister{}}
	err := c.reportProjectionMetrics(context.Background(), nil)
	assert.NoError(t, err)

	fakeGctx.mu.Lock()
	defer fakeGctx.mu.Unlock()

	languages := callsOfKind(fakeGctx.calls, "language")
	assert.Equal(t, 0, languages["jmespath"])
	assert.Equal(t, 0, languages["cel"])
	assert.Equal(t, 0, len(callsOfKind(fakeGctx.calls, "function")))
}

func TestReportProjectionMetrics_NilManager(t *testing.T) {
	metrics.SetManager(nil)

	c := &controller{gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{
		{Spec: kyvernov2beta1.GlobalContextEntrySpec{
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{{Name: "a", JMESPath: "deployments"}},
		}},
	}}}
	assert.NotPanics(t, func() {
		err := c.reportProjectionMetrics(context.Background(), nil)
		assert.NoError(t, err)
	})
}

type stubEntry struct{ stopped bool }

func (s *stubEntry) Get(string) (any, error) { return nil, nil }
func (s *stubEntry) Stop()                   { s.stopped = true }

// A cached entry updated to an uncompilable projection must be evicted, not keep serving stale data.
func TestReconcile_InvalidProjectionEvictsCachedEntry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projection kyvernov2beta1.GlobalContextEntryProjection
	}{
		{name: "uncompilable CEL expression", projection: kyvernov2beta1.GlobalContextEntryProjection{Name: "count", Expression: "object["}},
		{name: "unparsable JMESPath", projection: kyvernov2beta1.GlobalContextEntryProjection{Name: "count", JMESPath: "foo["}},
		{name: "neither field set", projection: kyvernov2beta1.GlobalContextEntryProjection{Name: "count"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gce := &kyvernov2beta1.GlobalContextEntry{
				ObjectMeta: metav1.ObjectMeta{Name: "cached"},
				Spec: kyvernov2beta1.GlobalContextEntrySpec{
					APICall:     &kyvernov2beta1.ExternalAPICall{APICall: kyverno.APICall{URLPath: "/api"}, RefreshInterval: &metav1.Duration{Duration: time.Minute}},
					Projections: []kyvernov2beta1.GlobalContextEntryProjection{tc.projection},
				},
			}
			old := &stubEntry{}
			st := gctxstore.New(0)
			assert.NoError(t, st.Set("cached", old))

			dc, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{})
			assert.NoError(t, err)
			c := &controller{
				gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{gce}},
				store:     st,
				dclient:   dc,
				eventGen:  event.NewFake(),
				jp:        jmespath.New(kconfig.NewDefaultConfiguration(false)),
			}
			err = c.reconcile(context.Background(), logr.Discard(), "cached", "", "cached")

			assert.ErrorIs(t, err, gctxstore.ErrInvalidProjection)
			_, ok := st.Get("cached")
			assert.False(t, ok, "stale entry must be removed")
			assert.True(t, old.stopped)
		})
	}
}

// The webhook only warns for v2beta1 and v2, so the controller must refuse specs it cannot run and evict the stale entry.
func TestReconcile_InvalidSpecEvictsCachedEntry(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec kyvernov2beta1.GlobalContextEntrySpec
	}{
		{name: "zero refresh interval", spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall: &kyvernov2beta1.ExternalAPICall{RefreshInterval: &metav1.Duration{}},
		}},
		{name: "nil refresh interval", spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall: &kyvernov2beta1.ExternalAPICall{},
		}},
		{name: "no source", spec: kyvernov2beta1.GlobalContextEntrySpec{}},
		{name: "both sources", spec: kyvernov2beta1.GlobalContextEntrySpec{
			KubernetesResource: &kyvernov2beta1.KubernetesResource{Group: "apps", Version: "v1", Resource: "deployments"},
			APICall:            &kyvernov2beta1.ExternalAPICall{RefreshInterval: &metav1.Duration{Duration: time.Minute}},
		}},
		{name: "apiCall without service or urlPath", spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall: &kyvernov2beta1.ExternalAPICall{RefreshInterval: &metav1.Duration{Duration: time.Minute}},
		}},
		{name: "resource without version", spec: kyvernov2beta1.GlobalContextEntrySpec{
			KubernetesResource: &kyvernov2beta1.KubernetesResource{Group: "apps", Resource: "deployments"},
		}},
		{name: "resource without resource", spec: kyvernov2beta1.GlobalContextEntrySpec{
			KubernetesResource: &kyvernov2beta1.KubernetesResource{Group: "apps", Version: "v1"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gce := &kyvernov2beta1.GlobalContextEntry{ObjectMeta: metav1.ObjectMeta{Name: "cached"}, Spec: tc.spec}
			old := &stubEntry{}
			st := gctxstore.New(0)
			assert.NoError(t, st.Set("cached", old))
			c := &controller{
				gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{gce}},
				store:     st,
				eventGen:  event.NewFake(),
			}
			err := c.reconcile(context.Background(), logr.Discard(), "cached", "", "cached")
			assert.ErrorIs(t, err, gctxstore.ErrInvalidEntry)
			_, ok := st.Get("cached")
			assert.False(t, ok, "stale entry must be removed")
			assert.True(t, old.stopped)
		})
	}
}

func TestReconcile_InvalidProjectionNameEvictsCachedEntry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projection kyvernov2beta1.GlobalContextEntryProjection
	}{
		{name: "empty name", projection: kyvernov2beta1.GlobalContextEntryProjection{Expression: "object.size()"}},
		{name: "neither jmesPath nor expression", projection: kyvernov2beta1.GlobalContextEntryProjection{Name: "count"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gce := &kyvernov2beta1.GlobalContextEntry{
				ObjectMeta: metav1.ObjectMeta{Name: "cached"},
				Spec: kyvernov2beta1.GlobalContextEntrySpec{
					APICall:     &kyvernov2beta1.ExternalAPICall{APICall: kyverno.APICall{URLPath: "/api"}, RefreshInterval: &metav1.Duration{Duration: time.Minute}},
					Projections: []kyvernov2beta1.GlobalContextEntryProjection{tc.projection},
				},
			}
			old := &stubEntry{}
			st := gctxstore.New(0)
			assert.NoError(t, st.Set("cached", old))
			c := &controller{
				gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{gce}},
				store:     st,
				eventGen:  event.NewFake(),
			}
			err := c.reconcile(context.Background(), logr.Discard(), "cached", "", "cached")
			assert.ErrorIs(t, err, gctxstore.ErrInvalidProjection)
			_, ok := st.Get("cached")
			assert.False(t, ok, "stale entry must be removed")
			assert.True(t, old.stopped)
		})
	}
}

// An entry that fails to build still gets the DeprecatedFieldPresent Event.
func TestReconcile_ReportsDeprecationWhenBuildFails(t *testing.T) {
	gce := &kyvernov2beta1.GlobalContextEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "bad"},
		Spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall:     &kyvernov2beta1.ExternalAPICall{APICall: kyverno.APICall{URLPath: "/api"}, RefreshInterval: &metav1.Duration{Duration: time.Minute}},
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{{Name: "count", JMESPath: "foo["}},
		},
	}
	dc, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{})
	assert.NoError(t, err)
	events := &recordingEvents{}
	c := &controller{
		gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{gce}},
		store:     gctxstore.New(0),
		dclient:   dc,
		eventGen:  events,
		jp:        jmespath.New(kconfig.NewDefaultConfiguration(false)),
	}
	err = c.reconcile(context.Background(), logr.Discard(), "bad", "", "bad")
	assert.ErrorIs(t, err, gctxstore.ErrInvalidProjection)
	assert.Len(t, events.infos, 1)
	assert.Equal(t, event.DeprecatedFieldPresent, events.infos[0].Reason)
}

type recordingEvents struct{ infos []event.Info }

func (r *recordingEvents) Add(infos ...event.Info) { r.infos = append(r.infos, infos...) }

// An entry that still uses jmesPath gets a DeprecatedFieldPresent Warning Event; a CEL-only entry does not.
func TestReportDeprecations(t *testing.T) {
	for _, tc := range []struct {
		name       string
		projection kyvernov2beta1.GlobalContextEntryProjection
		wantEvent  bool
	}{
		{name: "jmesPath", projection: kyvernov2beta1.GlobalContextEntryProjection{Name: "count", JMESPath: "items | length(@)"}, wantEvent: true},
		{name: "expression", projection: kyvernov2beta1.GlobalContextEntryProjection{Name: "count", Expression: "object.items.size()"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// empty TypeMeta, as lister objects have
			gce := &kyvernov2beta1.GlobalContextEntry{
				ObjectMeta: metav1.ObjectMeta{Name: "gce"},
				Spec:       kyvernov2beta1.GlobalContextEntrySpec{Projections: []kyvernov2beta1.GlobalContextEntryProjection{tc.projection}},
			}
			events := &recordingEvents{}
			c := &controller{eventGen: events}
			c.reportDeprecations(logr.Discard(), gce)
			if !tc.wantEvent {
				assert.Empty(t, events.infos)
				return
			}
			assert.Len(t, events.infos, 1)
			assert.Equal(t, event.DeprecatedFieldPresent, events.infos[0].Reason)
			assert.Equal(t, "Warning", events.infos[0].Type)
			assert.Equal(t, "GlobalContextEntry", events.infos[0].Regarding.Kind)
			assert.Contains(t, events.infos[0].Message, "spec.projections[0].jmesPath is deprecated")
			assert.Contains(t, events.infos[0].Message, "planned for removal in 1.22")
		})
	}
}

// The deprecation Event is emitted once per entry generation, and again after jmesPath is removed and re-added.
func TestReportDeprecations_OncePerGeneration(t *testing.T) {
	gce := &kyvernov2beta1.GlobalContextEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "gce", UID: "u1", Generation: 1},
		Spec: kyvernov2beta1.GlobalContextEntrySpec{Projections: []kyvernov2beta1.GlobalContextEntryProjection{
			{Name: "count", JMESPath: "items | length(@)"},
		}},
	}
	events := &recordingEvents{}
	c := &controller{eventGen: events}
	c.reportDeprecations(logr.Discard(), gce)
	c.reportDeprecations(logr.Discard(), gce)
	assert.Len(t, events.infos, 1, "same generation emits once")

	gce.Generation = 2
	c.reportDeprecations(logr.Discard(), gce)
	assert.Len(t, events.infos, 2, "bumped generation emits again")

	gce.Generation = 3
	gce.Spec.Projections[0] = kyvernov2beta1.GlobalContextEntryProjection{Name: "count", Expression: "object.items.size()"}
	c.reportDeprecations(logr.Discard(), gce)
	assert.Len(t, events.infos, 2, "no jmesPath emits nothing")

	gce.Spec.Projections[0] = kyvernov2beta1.GlobalContextEntryProjection{Name: "count", JMESPath: "items | length(@)"}
	c.reportDeprecations(logr.Discard(), gce)
	assert.Len(t, events.infos, 3, "re-added jmesPath emits again")
}

// Rules that stay admission warnings must not make the controller refuse an entry that runs fine.
func TestValidateRunnable_AdmissionOnlyRulesNotRefused(t *testing.T) {
	apiCall := func(c kyverno.APICall) *kyvernov2beta1.ExternalAPICall {
		return &kyvernov2beta1.ExternalAPICall{APICall: c, RefreshInterval: &metav1.Duration{Duration: time.Minute}}
	}
	for _, tc := range []struct {
		name string
		spec kyvernov2beta1.GlobalContextEntrySpec
	}{
		{name: "projection named like the entry", spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall:     apiCall(kyverno.APICall{URLPath: "/api"}),
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{{Name: "cached", Expression: "object.size()"}},
		}},
		{name: "data with GET", spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall: apiCall(kyverno.APICall{URLPath: "/api", Method: "GET", Data: []kyverno.RequestData{{Key: "k"}}}),
		}},
		{name: "service and urlPath", spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall: apiCall(kyverno.APICall{Service: &kyverno.ServiceCall{URL: "http://x"}, URLPath: "/api"}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gce := &kyvernov2beta1.GlobalContextEntry{ObjectMeta: metav1.ObjectMeta{Name: "cached"}, Spec: tc.spec}
			assert.NoError(t, validateRunnable(gce))
		})
	}
}

// A refused entry emits one GlobalContextEntryInvalid Event per generation, and again after it becomes valid and invalid again.
func TestReconcile_RefusedEntryEmitsOncePerGeneration(t *testing.T) {
	gce := &kyvernov2beta1.GlobalContextEntry{ObjectMeta: metav1.ObjectMeta{Name: "bad", UID: "u1", Generation: 1}}
	events := &recordingEvents{}
	c := &controller{
		gceLister: &fakeGCELister{entries: []*kyvernov2beta1.GlobalContextEntry{gce}},
		store:     gctxstore.New(0),
		eventGen:  events,
	}
	reconcile := func() {
		assert.ErrorIs(t, c.reconcile(context.Background(), logr.Discard(), "bad", "", "bad"), gctxstore.ErrInvalidEntry)
	}
	reconcile()
	reconcile()
	assert.Len(t, events.infos, 1)
	assert.Equal(t, event.GlobalContextEntryInvalid, events.infos[0].Reason)
	assert.Equal(t, "Warning", events.infos[0].Type)
	assert.Contains(t, events.infos[0].Message, "kubernetesResource or apiCall")

	gce.Generation = 2
	reconcile()
	assert.Len(t, events.infos, 2)
}
