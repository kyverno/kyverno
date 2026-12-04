package loader

import (
	"context"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type WorkerPool struct {
	workers    int
	taskQueue  chan LoadTask
	resultChan chan LoadTaskResult
	wg         sync.WaitGroup
	submitWg   sync.WaitGroup
	mu         sync.RWMutex
	closed     bool
	closeOnce  sync.Once
	logger     *logrus.Logger
	ctx        context.Context
	cancel     context.CancelFunc
}

type WorkerPoolConfig struct {
	Workers   int
	QueueSize int
	Logger    *logrus.Logger
}

type LoadTask struct {
	ID          string
	GVK         schema.GroupVersionKind
	GVR         schema.GroupVersionResource
	Namespace   string
	ListOptions metav1.ListOptions
	Client      dynamic.ResourceInterface
}

type LoadTaskResult struct {
	TaskID    string
	Resources []*unstructured.Unstructured
	Error     error
	Duration  time.Duration
	APICall   bool
}

func NewWorkerPool(config WorkerPoolConfig) *WorkerPool {
	ctx, cancel := context.WithCancel(context.Background())
	wp := &WorkerPool{
		workers:    config.Workers,
		taskQueue:  make(chan LoadTask, config.QueueSize),
		resultChan: make(chan LoadTaskResult, config.QueueSize),
		logger:     config.Logger,
		ctx:        ctx,
		cancel:     cancel,
	}

	for i := 0; i < config.Workers; i++ {
		wp.wg.Add(1)
		go wp.worker(wp.ctx, i)
	}

	return wp
}

func (wp *WorkerPool) worker(ctx context.Context, id int) {
	defer wp.wg.Done()
	wp.logger.WithField("worker_id", id).Debug("Worker started")

	for {
		select {
		case <-ctx.Done():
			wp.logger.WithField("worker_id", id).Debug("Worker stopping")
			return
		case task, ok := <-wp.taskQueue:
			if !ok {
				return
			}

			result := wp.processTask(ctx, task)

			select {
			case wp.resultChan <- result:
			case <-ctx.Done():
				// Best-effort non-blocking send so canceled tasks deterministically
				// deliver results when the channel has capacity, without blocking Close().
				select {
				case wp.resultChan <- result:
				default:
				}
				return
			}
		}
	}
}

func (wp *WorkerPool) processTask(ctx context.Context, task LoadTask) LoadTaskResult {
	start := time.Now()
	result := LoadTaskResult{TaskID: task.ID}

	var allResources []*unstructured.Unstructured
	continueToken := ""

	opts := task.ListOptions.DeepCopy()
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	opts.Limit = limit

	for {
		opts.Continue = continueToken

		list, err := task.Client.List(ctx, *opts)
		if err != nil {
			result.Error = err
			break
		}

		for i := range list.Items {
			allResources = append(allResources, &list.Items[i])
		}

		continueToken = list.GetContinue()
		if continueToken == "" {
			break
		}
	}

	result.Resources = allResources
	result.Duration = time.Since(start)
	return result
}

func (wp *WorkerPool) SubmitTask(ctx context.Context, task LoadTask) {
	wp.mu.RLock()
	if wp.closed {
		wp.mu.RUnlock()
		wp.logger.Debug("worker pool is closed; ignoring submitted task: ", task.ID)
		return
	}
	var wpDone <-chan struct{}
	if wp.ctx != nil {
		wpDone = wp.ctx.Done()
	}

	// Fast-path: check cancellation and attempt non-blocking enqueue while holding
	// RLock so a concurrent Close cannot strand a task in taskQueue.
	select {
	case <-ctx.Done():
		wp.mu.RUnlock()
		wp.logger.Debug("context cancelled; ignoring submitted task: ", task.ID)
		return
	case <-wpDone:
		wp.mu.RUnlock()
		wp.logger.Debug("worker pool is closed; ignoring submitted task: ", task.ID)
		return
	default:
	}

	select {
	case wp.taskQueue <- task:
		wp.mu.RUnlock()
		return
	default:
	}

	wp.submitWg.Add(1)
	wp.mu.RUnlock()
	defer wp.submitWg.Done()

	select {
	case wp.taskQueue <- task:
		return
	case <-ctx.Done():
		wp.logger.Debug("context cancelled; ignoring submitted task: ", task.ID)
		return
	case <-wpDone:
		wp.logger.Debug("worker pool is closed; ignoring submitted task: ", task.ID)
		return
	}
}

func (wp *WorkerPool) GetResults() <-chan LoadTaskResult {
	return wp.resultChan
}

func (wp *WorkerPool) Cancel() {
	wp.mu.Lock()
	defer wp.mu.Unlock()
	if wp.cancel != nil {
		wp.cancel()
	}
}

func (wp *WorkerPool) Close(cancel context.CancelFunc) {
	wp.closeOnce.Do(func() {
		wp.mu.Lock()
		wpCancel := wp.cancel
		wp.closed = true
		wp.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if wpCancel != nil {
			wpCancel()
		}
		wp.wg.Wait()
		wp.submitWg.Wait()
		close(wp.taskQueue)
		for range wp.taskQueue {
		}
		close(wp.resultChan)
	})
}
