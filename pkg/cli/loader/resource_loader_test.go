package loader

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

func TestNewClusterLoader(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		_, cancel := context.WithCancel(context.Background())
		loader, err := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
			Concurrency:   2,
			BatchSize:     100,
		})
		assert.NoError(t, err)
		assert.NotNil(t, loader)
		loader.Close(cancel)
	})

	t.Run("nil client", func(t *testing.T) {
		_, err := NewClusterLoader(nil, ResourceOptions{})
		assert.Error(t, err)
	})

	t.Run("preserves caller-supplied timeout", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		_, cancel := context.WithCancel(context.Background())
		loader, err := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
			Concurrency:   2,
			BatchSize:     100,
			Timeout:       42 * time.Second,
		})
		require.NoError(t, err)
		defer loader.Close(cancel)
		assert.Equal(t, 42*time.Second, loader.resourceOptions.Timeout)
	})

	t.Run("defaults non-positive timeout to 5 minutes", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		_, cancel := context.WithCancel(context.Background())
		loader, err := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
			Concurrency:   2,
			BatchSize:     100,
			Timeout:       0,
		})
		require.NoError(t, err)
		defer loader.Close(cancel)
		assert.Equal(t, 5*time.Minute, loader.resourceOptions.Timeout)
	})
}

func TestClusterLoader_LoadResources(t *testing.T) {
	t.Run("basic load", func(t *testing.T) {
		obj := &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]interface{}{
					"name":      "test-pod",
					"namespace": "default",
				},
			},
		}

		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil, obj)
		loader, _ := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{
				{
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			Concurrency: 2,
			BatchSize:   100, // Must be >= 100 per your validation
			Namespace:   "default",
			Timeout:     5 * time.Minute,
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer loader.Close(cancel)
		result, err := loader.LoadResources(ctx)
		assert.NoError(t, err)
		if assert.Len(t, result.Resources, 1) {
			assert.Equal(t, "test-pod", result.Resources[0].GetName())
		}
	})

	t.Run("closed loader", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		loader, _ := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{
				{
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			Concurrency: 2,
			BatchSize:   100,
			Timeout:     5 * time.Minute,
		})
		ctx, cancel := context.WithCancel(context.Background())
		loader.Close(cancel)
		_, err := loader.LoadResources(ctx)
		assert.Error(t, err)
	})
}

func TestClusterLoader_Options(t *testing.T) {
	t.Run("invalid options", func(t *testing.T) {
		loader := &ClusterLoader{}
		err := loader.validateOptions(ResourceOptions{})
		assert.Error(t, err)
	})

	t.Run("valid options", func(t *testing.T) {
		loader := &ClusterLoader{}
		err := loader.validateOptions(ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
			Concurrency:   2,
			BatchSize:     100,
		})
		assert.NoError(t, err)
	})
}

func TestClusterLoader_Tasks(t *testing.T) {
	t.Run("create tasks", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		loader := &ClusterLoader{
			resourceOptions: ResourceOptions{
				ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
				Namespace:     "test",
			},
			client: client,
		}

		tasks := loader.createLoadingTasks()
		assert.Len(t, tasks, 1)
		assert.Equal(t, "test", tasks[0].Namespace)
	})
}

func TestClusterLoader_Close(t *testing.T) {
	t.Run("double close", func(t *testing.T) {
		client, _ := dclient.NewFakeClient(runtime.NewScheme(), nil)
		loader, _ := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Kind: "Pod"}},
		})
		_, cancel := context.WithCancel(context.Background())
		assert.NoError(t, loader.Close(cancel))
		assert.NoError(t, loader.Close(cancel))
	})
}

func TestClusterLoader_executeTasks(t *testing.T) {
	t.Run("empty tasks", func(t *testing.T) {
		cl := &ClusterLoader{}
		results, err := cl.executeTasks(context.Background(), nil)
		require.NoError(t, err)
		assert.Nil(t, results)
	})

	t.Run("context cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		cl := &ClusterLoader{
			logger: logrus.New(),
			workerPool: &WorkerPool{
				taskQueue:  make(chan LoadTask, 5),
				resultChan: make(chan LoadTaskResult, 5),
				logger:     logrus.New(),
			},
			resourceOptions: ResourceOptions{
				Timeout: 1 * time.Second,
			},
		}

		tasks := []LoadTask{{ID: "task-0"}}
		results, err := cl.executeTasks(ctx, tasks)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, results)
	})

	t.Run("timeout returns error when ContinueOnError is false", func(t *testing.T) {
		cl := &ClusterLoader{
			logger: logrus.New(),
			workerPool: &WorkerPool{
				taskQueue:  make(chan LoadTask, 5),
				resultChan: make(chan LoadTaskResult, 5),
				logger:     logrus.New(),
			},
			resourceOptions: ResourceOptions{
				Timeout:         50 * time.Millisecond,
				ContinueOnError: false,
			},
		}

		tasks := []LoadTask{{ID: "task-0"}}
		start := time.Now()
		results, err := cl.executeTasks(context.Background(), tasks)
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "timeout waiting for task results")
		assert.Nil(t, results)
		assert.Less(t, elapsed, 500*time.Millisecond)
	})

	t.Run("timeout stops immediately and returns partial results when ContinueOnError is true", func(t *testing.T) {
		resChan := make(chan LoadTaskResult, 5)
		// Provide 1 result for task-0; task-1 and task-2 never send results
		resChan <- LoadTaskResult{TaskID: "task-0"}

		cl := &ClusterLoader{
			logger: logrus.New(),
			workerPool: &WorkerPool{
				taskQueue:  make(chan LoadTask, 5),
				resultChan: resChan,
				logger:     logrus.New(),
			},
			resourceOptions: ResourceOptions{
				Timeout:         60 * time.Millisecond,
				ContinueOnError: true,
			},
		}

		// 3 expected tasks: 1 arrives, 2 time out
		tasks := []LoadTask{{ID: "task-0"}, {ID: "task-1"}, {ID: "task-2"}}
		start := time.Now()
		results, err := cl.executeTasks(context.Background(), tasks)
		elapsed := time.Since(start)

		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "task-0", results[0].TaskID)
		// Must exit on the first timeout (approx 60ms), NOT wait for all 2 missing tasks sequentially (which would take >= 120ms)
		assert.Less(t, elapsed, 110*time.Millisecond)
	})

	t.Run("all tasks succeed and timer resets across results", func(t *testing.T) {
		resChan := make(chan LoadTaskResult, 5)
		timeout := 80 * time.Millisecond

		cl := &ClusterLoader{
			logger: logrus.New(),
			workerPool: &WorkerPool{
				taskQueue:  make(chan LoadTask, 5),
				resultChan: resChan,
				logger:     logrus.New(),
			},
			resourceOptions: ResourceOptions{
				Timeout:         timeout,
				ContinueOnError: false,
			},
		}

		// Asynchronously deliver result 0 at 40ms (< timeout) and result 1 at 90ms.
		// Total duration (~90ms) exceeds initial timeout (80ms), verifying timer reset after result 0.
		cl.workerPool.wg.Add(1)
		go func() {
			defer cl.workerPool.wg.Done()
			time.Sleep(40 * time.Millisecond)
			resChan <- LoadTaskResult{TaskID: "task-0"}
			time.Sleep(50 * time.Millisecond)
			resChan <- LoadTaskResult{TaskID: "task-1"}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		tasks := []LoadTask{{ID: "task-0"}, {ID: "task-1"}}
		results, err := cl.executeTasks(ctx, tasks)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, "task-0", results[0].TaskID)
		assert.Equal(t, "task-1", results[1].TaskID)
	})

	t.Run("closed result channel returns error when ContinueOnError is false", func(t *testing.T) {
		resChan := make(chan LoadTaskResult, 2)
		resChan <- LoadTaskResult{TaskID: "task-0"}
		close(resChan)

		cl := &ClusterLoader{
			logger: logrus.New(),
			workerPool: &WorkerPool{
				taskQueue:  make(chan LoadTask, 5),
				resultChan: resChan,
				logger:     logrus.New(),
			},
			resourceOptions: ResourceOptions{
				Timeout:         1 * time.Second,
				ContinueOnError: false,
			},
		}

		tasks := []LoadTask{{ID: "task-0"}, {ID: "task-1"}}
		results, err := cl.executeTasks(context.Background(), tasks)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worker pool closed while waiting for task results")
		assert.Nil(t, results)
	})

	t.Run("closed result channel returns partial results when ContinueOnError is true", func(t *testing.T) {
		resChan := make(chan LoadTaskResult, 2)
		resChan <- LoadTaskResult{TaskID: "task-0"}
		close(resChan)

		cl := &ClusterLoader{
			logger: logrus.New(),
			workerPool: &WorkerPool{
				taskQueue:  make(chan LoadTask, 5),
				resultChan: resChan,
				logger:     logrus.New(),
			},
			resourceOptions: ResourceOptions{
				Timeout:         1 * time.Second,
				ContinueOnError: true,
			},
		}

		tasks := []LoadTask{{ID: "task-0"}, {ID: "task-1"}, {ID: "task-2"}}
		results, err := cl.executeTasks(context.Background(), tasks)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "task-0", results[0].TaskID)
	})

	t.Run("submits more tasks than queue capacity without dropping or deadlocking", func(t *testing.T) {
		obj := &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]interface{}{
					"name":      "test-pod",
					"namespace": "default",
				},
			},
		}
		client, err := dclient.NewFakeClient(runtime.NewScheme(), nil, obj)
		require.NoError(t, err)

		cl, err := NewClusterLoader(client, ResourceOptions{
			ResourceTypes: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			Concurrency:   1, // QueueSize = 2
			BatchSize:     100,
			Namespace:     "default",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		defer cl.Close(cancel)

		gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
		gvk := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}
		resourceClient := client.GetDynamicInterface().Resource(gvr).Namespace("default")

		var tasks []LoadTask
		for i := 0; i < 10; i++ {
			tasks = append(tasks, LoadTask{
				ID:        "task-" + string(rune('0'+i)),
				GVK:       gvk,
				GVR:       gvr,
				Namespace: "default",
				Client:    resourceClient,
			})
		}

		results, err := cl.executeTasks(ctx, tasks)
		require.NoError(t, err)
		assert.Len(t, results, 10)
	})

	t.Run("real worker pool cancels in-flight task on caller context cancellation", func(t *testing.T) {
		logger := logrus.New()
		wp := NewWorkerPool(WorkerPoolConfig{Workers: 1, QueueSize: 2, Logger: logger})
		cl := &ClusterLoader{
			logger:          logger,
			workerPool:      wp,
			resourceOptions: ResourceOptions{Timeout: 5 * time.Second},
		}

		started := make(chan struct{})
		cancelled := make(chan struct{})
		client := &observingBlockingClient{started: started, cancelled: cancelled}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()

		type res struct {
			items []LoadTaskResult
			err   error
		}
		done := make(chan res, 1)
		go func() {
			items, err := cl.executeTasks(ctx, []LoadTask{{ID: "task-0", Client: client}})
			done <- res{items: items, err: err}
		}()

		select {
		case r := <-done:
			require.ErrorIs(t, r.err, context.Canceled)
			assert.Nil(t, r.items)
		case <-time.After(2 * time.Second):
			t.Fatal("executeTasks hung after caller cancellation")
		}

		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight List did not observe cancellation")
		}
	})

	for _, continueOnError := range []bool{false, true} {
		name := fmt.Sprintf("real worker pool cancels in-flight task on timeout (ContinueOnError=%v)", continueOnError)
		t.Run(name, func(t *testing.T) {
			logger := logrus.New()
			wp := NewWorkerPool(WorkerPoolConfig{Workers: 1, QueueSize: 2, Logger: logger})
			cl := &ClusterLoader{
				logger:     logger,
				workerPool: wp,
				resourceOptions: ResourceOptions{
					Timeout:         250 * time.Millisecond,
					ContinueOnError: continueOnError,
				},
			}

			started := make(chan struct{})
			cancelled := make(chan struct{})
			client := &observingBlockingClient{started: started, cancelled: cancelled}

			type res struct {
				items []LoadTaskResult
				err   error
			}
			done := make(chan res, 1)
			go func() {
				items, err := cl.executeTasks(context.Background(), []LoadTask{{ID: "task-0", Client: client}})
				done <- res{items: items, err: err}
			}()

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for worker List to start")
			}

			select {
			case r := <-done:
				if continueOnError {
					require.NoError(t, r.err)
					assert.Empty(t, r.items)
				} else {
					require.Error(t, r.err)
					assert.Contains(t, r.err.Error(), "timeout waiting for task results")
					assert.Nil(t, r.items)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("executeTasks hung after timeout")
			}

			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("in-flight List did not observe cancellation on timeout")
			}
		})
	}
}

type observingBlockingClient struct {
	dynamic.ResourceInterface
	started     chan struct{}
	cancelled   chan struct{}
	startedOnce sync.Once
	cancelOnce  sync.Once
}

func (c *observingBlockingClient) List(ctx context.Context, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	c.startedOnce.Do(func() { close(c.started) })
	<-ctx.Done()
	c.cancelOnce.Do(func() { close(c.cancelled) })
	return nil, ctx.Err()
}

func TestClusterLoader_LoadResourcesOneShot(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      "test-pod",
				"namespace": "default",
			},
		},
	}
	client, err := dclient.NewFakeClient(runtime.NewScheme(), nil, obj)
	require.NoError(t, err)

	cl, err := NewClusterLoader(client, ResourceOptions{
		ResourceTypes: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
		Concurrency:   1,
		BatchSize:     100,
		Namespace:     "default",
		Timeout:       5 * time.Second,
	})
	require.NoError(t, err)
	defer cl.Close(nil)

	_, err = cl.LoadResources(context.Background())
	require.NoError(t, err)

	_, err = cl.LoadResources(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already been used")
}
