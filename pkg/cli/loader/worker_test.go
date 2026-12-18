package loader

import (
	"context"
	"errors"
	"fmt"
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

func TestWorkerPool_BackpressureLosslessSubmission(t *testing.T) {
	logger := logrus.New()
	wp := NewWorkerPool(WorkerPoolConfig{
		Workers:   2,
		QueueSize: 4,
		Logger:    logger,
	})

	const totalTasks = 14
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}

	obj := &unstructured.Unstructured{}
	obj.SetName("test-object")
	obj.SetNamespace("default")
	obj.SetKind("ConfigMap")
	obj.SetAPIVersion("v1")

	client := createFakeClient(obj)
	client.PrependReactor("list", "configmaps", func(action kubeTesting.Action) (bool, runtime.Object, error) {
		time.Sleep(10 * time.Millisecond)
		return false, nil, nil
	})
	resourceClient := client.Resource(gvr).Namespace("default")

	ctx, cancel := context.WithCancel(context.Background())
	defer wp.Close(cancel)

	var submitWG sync.WaitGroup
	submitWG.Add(1)
	go func() {
		defer submitWG.Done()
		for i := 0; i < totalTasks; i++ {
			wp.SubmitTask(ctx, LoadTask{
				ID:          fmt.Sprintf("task-%d", i),
				GVK:         gvk,
				GVR:         gvr,
				Namespace:   "default",
				ListOptions: v1.ListOptions{Limit: 100},
				Client:      resourceClient,
			})
		}
	}()

	seen := make(map[string]bool, totalTasks)
	deadline := time.After(5 * time.Second)
	for i := 0; i < totalTasks; i++ {
		select {
		case result := <-wp.GetResults():
			assert.NoError(t, result.Error)
			assert.Len(t, result.Resources, 1)
			seen[result.TaskID] = true
		case <-deadline:
			t.Fatalf("timed out waiting for all %d results; received %d", totalTasks, len(seen))
		}
	}

	submitWG.Wait()
	assert.Len(t, seen, totalTasks)
}

func TestWorkerPool_BlockedSubmitUnblocksOnCancelAndClose(t *testing.T) {
	newBlockedPool := func(t *testing.T) (*WorkerPool, LoadTask, func()) {
		t.Helper()
		logger := logrus.New()
		wp := NewWorkerPool(WorkerPoolConfig{
			Workers:   1,
			QueueSize: 1,
			Logger:    logger,
		})

		gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
		gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlock := func() {
			releaseOnce.Do(func() { close(release) })
		}
		t.Cleanup(unlock)

		cm := &unstructured.Unstructured{}
		cm.SetAPIVersion("v1")
		cm.SetKind("ConfigMap")
		cm.SetName("seed")
		cm.SetNamespace("default")
		client := createFakeClient(cm)
		client.PrependReactor("list", "configmaps", func(action kubeTesting.Action) (bool, runtime.Object, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return false, nil, nil
		})

		task := LoadTask{
			ID:          "task-1",
			GVK:         gvk,
			GVR:         gvr,
			Namespace:   "default",
			ListOptions: v1.ListOptions{Limit: 100},
			Client:      client.Resource(gvr).Namespace("default"),
		}
		// Task 1 occupies the single worker; wait until it enters List.
		wp.SubmitTask(t.Context(), task)
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not start first task")
		}
		// Task 2 fills the QueueSize=1 buffer.
		task.ID = "task-2"
		wp.SubmitTask(t.Context(), task)

		task.ID = "task-blocked"
		return wp, task, unlock
	}

	t.Run("context cancel unblocks SubmitTask", func(t *testing.T) {
		wp, blockedTask, unlock := newBlockedPool(t)
		defer func() {
			unlock()
			wp.Close(nil)
		}()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			wp.SubmitTask(ctx, blockedTask)
			close(done)
		}()

		// Give SubmitTask a moment to enter the blocking select, then cancel.
		time.Sleep(20 * time.Millisecond)
		cancel()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("SubmitTask did not return after context cancellation")
		}
	})

	t.Run("Close unblocks SubmitTask", func(t *testing.T) {
		wp, blockedTask, unlock := newBlockedPool(t)

		done := make(chan struct{})
		go func() {
			wp.SubmitTask(t.Context(), blockedTask)
			close(done)
		}()

		time.Sleep(20 * time.Millisecond)
		closeDone := make(chan struct{})
		go func() {
			wp.Close(nil)
			close(closeDone)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("SubmitTask did not return after Close(nil)")
		}

		unlock()
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Close(nil) did not return after unlocking worker")
		}
	})
}

func TestWorkerPreservesAndFillsListItemTypeMetadata(t *testing.T) {
	for _, gvk := range []schema.GroupVersionKind{{Group: "alpha.example.com", Version: "v1", Kind: "Widget"}, {Group: "beta.example.com", Version: "v1", Kind: "Widget"}} {
		t.Run(gvk.Group, func(t *testing.T) {
			client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvk.GroupVersion().WithResource("widgets"): "WidgetList"})
			page := 0
			client.PrependReactor("list", "widgets", func(action kubeTesting.Action) (bool, runtime.Object, error) {
				page++
				if page == 1 {
					list := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "missing"}}}}}
					list.SetContinue("next")
					return true, list, nil
				}
				return true, &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{Object: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{"name": "core"}}}}}, nil
			})
			pool := &WorkerPool{}
			result := pool.processTask(context.Background(), LoadTask{GVK: gvk, Client: client.Resource(gvk.GroupVersion().WithResource("widgets"))})
			if result.Error != nil || len(result.Resources) != 2 {
				t.Fatalf("unexpected result: %+v", result)
			}
			if got := result.Resources[0].GroupVersionKind(); got != gvk {
				t.Errorf("missing metadata: got %v, want %v", got, gvk)
			}
			if got := result.Resources[1].GroupVersionKind(); got != (schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}) {
				t.Errorf("explicit metadata changed: %v", got)
			}
		})
	}
}
