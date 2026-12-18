package loader

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	kubeTesting "k8s.io/client-go/testing"
)

// createFakeClient returns a dynamic fake client populated with N unstructured objects.
func createFakeClient(objects ...runtime.Object) *fake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	return fake.NewSimpleDynamicClient(scheme, objects...)
}

func TestWorkerPool_SubmitAndReceiveResults(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   2,
		QueueSize: 5,
		Logger:    logger,
	})

	// Create a fake unstructured object
	obj := &unstructured.Unstructured{}
	obj.SetName("test-object")
	obj.SetNamespace("default")
	obj.SetKind("ConfigMap")
	obj.SetAPIVersion("v1")

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}

	client := createFakeClient(obj)
	resourceClient := client.Resource(gvr).Namespace("default")

	task := LoadTask{
		ID:        "task-1",
		GVK:       gvk,
		GVR:       gvr,
		Namespace: "default",
		ListOptions: v1.ListOptions{
			Limit: 100,
		},
		Client: resourceClient,
	}

	wp.SubmitTask(context.Background(), task)

	select {
	case result := <-wp.GetResults():
		assert.NoError(t, result.Error)
		assert.Equal(t, "task-1", result.TaskID)
		assert.Len(t, result.Resources, 1)
		assert.Equal(t, "test-object", result.Resources[0].GetName())
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task result")
	}
	_, cancel := context.WithCancel(context.Background())
	wp.Close(cancel)
}

func TestWorkerPool_Pagination(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 10,
		Logger:    logger,
	})

	// Create multiple fake objects
	var objs []runtime.Object
	for i := 0; i < 250; i++ {
		obj := &unstructured.Unstructured{}
		obj.SetName("obj-" + string(rune(i)))
		obj.SetNamespace("default")
		obj.SetKind("ConfigMap")
		obj.SetAPIVersion("v1")
		objs = append(objs, obj)
	}

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}
	client := createFakeClient(objs...)

	resourceClient := client.Resource(gvr)

	task := LoadTask{
		ID:        "task-paged",
		GVK:       gvk,
		GVR:       gvr,
		Namespace: "",
		ListOptions: v1.ListOptions{
			Limit: 100,
		},
		Client: resourceClient,
	}
	ctx, cancel := context.WithCancel(context.Background())
	wp.SubmitTask(ctx, task)

	select {
	case result := <-wp.GetResults():
		assert.NoError(t, result.Error)
		assert.Equal(t, "task-paged", result.TaskID)
		assert.Len(t, result.Resources, 250)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for paginated result")
	}

	wp.Close(cancel)
}

func TestWorkerPool_ErrorHandling(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})

	var callCount int32
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "failures"}
	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Failure"}

	// Create a client that always fails
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gvr: "FailureList",
	})
	client.PrependReactor("list", "*", func(action kubeTesting.Action) (bool, runtime.Object, error) {
		atomic.AddInt32(&callCount, 1)
		return true, nil, errors.New("API error")
	})

	resourceClient := client.Resource(gvr)

	task := LoadTask{
		ID:        "error-task",
		GVK:       gvk,
		GVR:       gvr,
		Namespace: "",
		ListOptions: v1.ListOptions{
			Limit: 50,
		},
		Client: resourceClient,
	}
	ctx, cancel := context.WithCancel(context.Background())
	wp.SubmitTask(ctx, task)

	select {
	case result := <-wp.GetResults():
		assert.Error(t, result.Error)
		assert.Equal(t, "error-task", result.TaskID)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for error result")
	}

	assert.Equal(t, int32(1), atomic.LoadInt32(&callCount))
	wp.Close(cancel)
}

func TestWorkerPool_GracefulShutdown(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})
	ctx, cancel := context.WithCancel(context.Background())
	wp.Close(cancel)

	// Submitting after close should not panic or deadlock
	task := LoadTask{
		ID: "noop-task",
	}
	wp.SubmitTask(ctx, task)

	select {
	case <-time.After(500 * time.Millisecond):
	}
}

func TestNewWorkerPool_Initialization(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   3,
		QueueSize: 10,
		Logger:    logger,
	})
	_, cancel := context.WithCancel(context.Background())
	defer wp.Close(cancel)

	assert.NotNil(t, wp.taskQueue)
	assert.NotNil(t, wp.resultChan)
	assert.Equal(t, 3, wp.workers)
	assert.Equal(t, 10, cap(wp.taskQueue))
}

func TestWorkerPool_ResultChannelClosing(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})
	_, cancel := context.WithCancel(context.Background())
	wp.Close(cancel)

	// Verify result channel is closed after processing
	_, ok := <-wp.GetResults()
	assert.False(t, ok, "Result channel should be closed after Close()")
}

type blockingResourceClient struct {
	dynamic.ResourceInterface
	started     chan struct{}
	startedOnce sync.Once
}

func (c *blockingResourceClient) List(ctx context.Context, opts v1.ListOptions) (*unstructured.UnstructuredList, error) {
	c.startedOnce.Do(func() {
		close(c.started)
	})
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestWorkerPool_CloseCancelsInFlightRequest(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})

	client := &blockingResourceClient{
		started: make(chan struct{}),
	}

	task := LoadTask{
		ID:        "blocking-task",
		Namespace: "default",
		Client:    client,
	}

	wp.SubmitTask(context.Background(), task)

	select {
	case <-client.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task to start")
	}

	// Calling Close(nil) must cancel wp.ctx via wp.Cancel(), unblocking List and allowing Close to return promptly
	done := make(chan struct{})
	go func() {
		wp.Close(nil)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WorkerPool.Close(nil) hung waiting for in-flight List request to complete")
	}

	var results []LoadTaskResult
	for res := range wp.GetResults() {
		results = append(results, res)
	}
	if assert.Len(t, results, 1) {
		assert.Equal(t, "blocking-task", results[0].TaskID)
		assert.ErrorIs(t, results[0].Error, context.Canceled)
	}
}

func TestWorkerPool_CloseCancelsInFlightRequestWithFullResultBuffer(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})

	// Fill resultChan to capacity so the worker's post-cancellation send must not block Close().
	wp.resultChan <- LoadTaskResult{TaskID: "completed-task"}

	client := &blockingResourceClient{
		started: make(chan struct{}),
	}

	wp.SubmitTask(context.Background(), LoadTask{
		ID:        "blocking-task",
		Namespace: "default",
		Client:    client,
	})

	select {
	case <-client.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task to start")
	}

	done := make(chan struct{})
	go func() {
		wp.Close(nil)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WorkerPool.Close(nil) hung when resultChan was full")
	}

	var results []LoadTaskResult
	for res := range wp.GetResults() {
		results = append(results, res)
	}
	if assert.NotEmpty(t, results) {
		assert.Equal(t, "completed-task", results[0].TaskID)
	}
}

func TestWorkerPool_IdempotentCloseAndConcurrentSubmit(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   2,
		QueueSize: 4,
		Logger:    logger,
	})

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}
	obj := &unstructured.Unstructured{}
	obj.SetName("test-cm")
	obj.SetNamespace("default")
	obj.SetKind("ConfigMap")
	obj.SetAPIVersion("v1")
	resourceClient := createFakeClient(obj).Resource(gvr).Namespace("default")

	progressed := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			if i == 1 {
				close(progressed)
				<-release
			}
			wp.SubmitTask(context.Background(), LoadTask{
				ID:        "concurrent-task",
				GVK:       gvk,
				GVR:       gvr,
				Namespace: "default",
				Client:    resourceClient,
			})
		}
	}()

	select {
	case <-progressed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for submitter progress")
	}

	close(release)
	wp.Close(nil)
	wp.Close(nil)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for concurrent submitter to finish")
	}

	// Submitting after closure must be a safe no-op.
	wp.SubmitTask(context.Background(), LoadTask{
		ID:        "post-close-task",
		GVK:       gvk,
		GVR:       gvr,
		Namespace: "default",
		Client:    resourceClient,
	})

	for range wp.GetResults() {
	}
}

func TestWorkerPool_SubmitTaskBackpressureNoDrop(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 2,
		Logger:    logger,
	})
	defer wp.Close(nil)

	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}
	obj := &unstructured.Unstructured{}
	obj.SetName("test-cm")
	obj.SetNamespace("default")
	obj.SetKind("ConfigMap")
	obj.SetAPIVersion("v1")
	resourceClient := createFakeClient(obj).Resource(gvr).Namespace("default")

	const totalTasks = 10
	go func() {
		for i := 0; i < totalTasks; i++ {
			wp.SubmitTask(context.Background(), LoadTask{
				ID:        "task-" + string(rune('0'+i)),
				GVK:       gvk,
				GVR:       gvr,
				Namespace: "default",
				Client:    resourceClient,
			})
		}
	}()

	var results []LoadTaskResult
	deadline := time.After(5 * time.Second)
	for len(results) < totalTasks {
		select {
		case res, ok := <-wp.GetResults():
			if !ok {
				t.Fatalf("resultChan closed early after %d/%d results", len(results), totalTasks)
			}
			assert.NoError(t, res.Error)
			results = append(results, res)
		case <-deadline:
			t.Fatalf("timed out waiting for result %d/%d; tasks were dropped", len(results)+1, totalTasks)
		}
	}
	assert.Len(t, results, totalTasks)
}

func TestWorkerPool_SubmitTaskUnblocksOnCloseAndCancel(t *testing.T) {
	t.Run("unblocks on Close without deadlocking RLock", func(t *testing.T) {
		logger := logrus.New()
		wp := NewWorkerPool(WorkerPoolConfig{
			Workers:   1,
			QueueSize: 1,
			Logger:    logger,
		})

		blockingClient := &blockingResourceClient{started: make(chan struct{})}
		// 1st task occupies the single worker; 2nd fills the queue of size 1.
		wp.SubmitTask(context.Background(), LoadTask{ID: "in-flight", Namespace: "default", Client: blockingClient})
		select {
		case <-blockingClient.started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for blocking task to start")
		}
		wp.SubmitTask(context.Background(), LoadTask{ID: "queued", Namespace: "default", Client: blockingClient})

		// 3rd task must block on full taskQueue, then unblock when Close(nil) is called.
		submitDone := make(chan struct{})
		go func() {
			wp.SubmitTask(context.Background(), LoadTask{ID: "blocked-on-queue", Namespace: "default", Client: blockingClient})
			close(submitDone)
		}()

		// Give the goroutine a moment to enter the blocking select on taskQueue.
		time.Sleep(20 * time.Millisecond)

		closeDone := make(chan struct{})
		go func() {
			wp.Close(nil)
			close(closeDone)
		}()

		select {
		case <-submitDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SubmitTask remained blocked after Close(nil)")
		}
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Close(nil) deadlocked with blocked SubmitTask")
		}

		assert.Empty(t, wp.taskQueue, "taskQueue should be drained after Close()")
		_, ok := <-wp.taskQueue
		assert.False(t, ok, "taskQueue should be closed after Close()")
	})

	t.Run("unblocks on caller context cancellation", func(t *testing.T) {
		logger := logrus.New()
		wp := NewWorkerPool(WorkerPoolConfig{
			Workers:   1,
			QueueSize: 1,
			Logger:    logger,
		})
		defer wp.Close(nil)

		blockingClient := &blockingResourceClient{started: make(chan struct{})}
		wp.SubmitTask(context.Background(), LoadTask{ID: "in-flight", Namespace: "default", Client: blockingClient})
		select {
		case <-blockingClient.started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for blocking task to start")
		}
		wp.SubmitTask(context.Background(), LoadTask{ID: "queued", Namespace: "default", Client: blockingClient})

		ctx, cancel := context.WithCancel(context.Background())
		submitDone := make(chan struct{})
		go func() {
			wp.SubmitTask(ctx, LoadTask{ID: "cancelled-submit", Namespace: "default", Client: blockingClient})
			close(submitDone)
		}()

		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case <-submitDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SubmitTask remained blocked after caller context cancellation")
		}
	})
}

func TestWorkerPool_CloseWithReEntrantCancelCallback(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})

	done := make(chan struct{})
	go func() {
		wp.Close(wp.Cancel)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WorkerPool.Close(wp.Cancel) deadlocked")
	}
}

func TestWorkerPool_CloseInvokesCancelAfterPriorClose(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   1,
		QueueSize: 1,
		Logger:    logger,
	})

	wp.Close(nil)

	ctx, cancel := context.WithCancel(context.Background())
	wp.Close(cancel)

	assert.ErrorIs(t, ctx.Err(), context.Canceled, "caller cancel callback must run even after an earlier Close(nil)")
}
