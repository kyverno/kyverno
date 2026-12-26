package controller

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/metrics"
	"github.com/stretchr/testify/assert"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
)

// mock workqueue
type mockWorkqueue[T comparable] struct {
	workqueue.TypedRateLimitingInterface[T]
	forgotten   []T
	rateLimited []T
	numRequeues int
}

func (m *mockWorkqueue[T]) Forget(obj T) {
	m.forgotten = append(m.forgotten, obj)
}

func (m *mockWorkqueue[T]) AddRateLimited(obj T) {
	m.rateLimited = append(m.rateLimited, obj)
}

func (m *mockWorkqueue[T]) NumRequeues(obj T) int {
	return m.numRequeues
}

func TestHandleErr(t *testing.T) {
	// no error
	t.Run("no error", func(t *testing.T) {
		queue := &mockWorkqueue[string]{}
		handleErr(context.Background(), logr.Discard(), "test", queue, 5, nil, "foo")
		assert.Equal(t, []string{"foo"}, queue.forgotten)
		assert.Empty(t, queue.rateLimited)
	})
	// not found error
	t.Run("not found error", func(t *testing.T) {
		queue := &mockWorkqueue[string]{}
		handleErr(context.Background(), logr.Discard(), "test", queue, 5, k8errors.NewNotFound(schema.GroupResource{}, ""), "foo")
		assert.Equal(t, []string{"foo"}, queue.forgotten)
		assert.Empty(t, queue.rateLimited)
	})
	// max retries
	t.Run("max retries", func(t *testing.T) {
		queue := &mockWorkqueue[string]{numRequeues: 5}
		handleErr(context.Background(), logr.Discard(), "test", queue, 5, errors.New("some error"), "foo")
		assert.Equal(t, []string{"foo"}, queue.forgotten)
		assert.Empty(t, queue.rateLimited)
	})
	// retry
	t.Run("retry", func(t *testing.T) {
		queue := &mockWorkqueue[string]{numRequeues: 4}
		handleErr(context.Background(), logr.Discard(), "test", queue, 5, errors.New("some error"), "foo")
		assert.Empty(t, queue.forgotten)
		assert.Equal(t, []string{"foo"}, queue.rateLimited)
	})
}

type recordingControllerMetrics struct {
	requeues []int
	drops    int
}

func (m *recordingControllerMetrics) RecordReconcileIncrease(context.Context, string) {}

func (m *recordingControllerMetrics) RecordRequeueIncrease(_ context.Context, _ string, requeues int) {
	m.requeues = append(m.requeues, requeues)
}

func (m *recordingControllerMetrics) RecordQueueDrop(context.Context, string) {
	m.drops++
}

type fakeMetricsManager struct {
	metrics.MetricsConfigManager
	controller metrics.ControllerMetrics
}

func (m fakeMetricsManager) ControllerMetrics() metrics.ControllerMetrics {
	return m.controller
}

func TestHandleErrRequeueMetric(t *testing.T) {
	previous := metrics.GetManager()
	t.Cleanup(func() { metrics.SetManager(previous) })

	tests := []struct {
		name         string
		numRequeues  int
		maxRetries   int
		wantRequeues []int
		wantDrops    int
	}{
		{name: "below the cap", numRequeues: 4, maxRetries: math.MaxInt, wantRequeues: []int{4}},
		{name: "at the cap", numRequeues: maxRequeuesLabel, maxRetries: math.MaxInt, wantRequeues: []int{maxRequeuesLabel}},
		{name: "above the cap", numRequeues: 1000, maxRetries: math.MaxInt, wantRequeues: []int{maxRequeuesLabel}},
		{name: "retry limit reached", numRequeues: 20, maxRetries: 20, wantDrops: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := &recordingControllerMetrics{}
			metrics.SetManager(fakeMetricsManager{controller: recorder})
			queue := &mockWorkqueue[string]{numRequeues: tt.numRequeues}

			handleErr(context.Background(), logr.Discard(), "test", queue, tt.maxRetries, errors.New("some error"), "foo")

			assert.Equal(t, tt.wantRequeues, recorder.requeues)
			assert.Equal(t, tt.wantDrops, recorder.drops)
			if tt.wantDrops == 0 {
				assert.Equal(t, []string{"foo"}, queue.rateLimited)
			} else {
				assert.Equal(t, []string{"foo"}, queue.forgotten)
				assert.Empty(t, queue.rateLimited)
			}
		})
	}
}
