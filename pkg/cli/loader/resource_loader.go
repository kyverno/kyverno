package loader

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	utils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const avgSequentialCallTime = 300 * time.Millisecond

type ClusterLoader struct {
	client          dclient.Interface
	workerPool      *WorkerPool
	resourceOptions ResourceOptions
	logger          *logrus.Logger
	mutex           sync.RWMutex
	closed          bool
}

func LoadResourcesConcurrent(policies []engineapi.GenericPolicy, dClient dclient.Interface, resourceOptions ResourceOptions, showPerformance bool) ([]*unstructured.Unstructured, error) {
	resourceLoader, err := NewClusterLoader(dClient, resourceOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource loader: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer resourceLoader.Close(cancel)
	result, err := resourceLoader.LoadResources(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load resources: %w", err)
	}

	if showPerformance {
		printLoadingSummary(result.Report)
	}

	return result.Resources, nil
}

func NewClusterLoader(client dclient.Interface, resourceOptions ResourceOptions) (*ClusterLoader, error) {
	if client == nil {
		return nil, fmt.Errorf("dynamic client cannot be nil")
	}
	resourceOptions.Timeout = 5 * time.Minute
	cl := &ClusterLoader{
		client:          client,
		resourceOptions: resourceOptions,
		logger:          logrus.New(),
	}

	cl.workerPool = NewWorkerPool(WorkerPoolConfig{
		Workers:   resourceOptions.Concurrency,
		QueueSize: resourceOptions.Concurrency * 2,
		Logger:    cl.logger,
	})

	return cl, nil
}

func (cl *ClusterLoader) LoadResources(ctx context.Context) (*ResourceResult, error) {
	startTime := time.Now()

	cl.mutex.RLock()
	if cl.closed {
		cl.mutex.RUnlock()
		return nil, fmt.Errorf("loader is closed")
	}
	cl.mutex.RUnlock()

	if err := cl.validateOptions(cl.resourceOptions); err != nil {
		return nil, fmt.Errorf("invalid options: %w", err)
	}

	tasks, err := cl.createLoadingTasks()
	if err != nil {
		return nil, err
	}

	results, err := cl.executeTasks(ctx, tasks)
	if err != nil {
		return nil, fmt.Errorf("task execution failed: %w", err)
	}

	for _, result := range results {
		if result.Error == nil {
			continue
		}
		if errors.Is(result.Error, context.Canceled) || errors.Is(result.Error, context.DeadlineExceeded) || !cl.resourceOptions.ContinueOnError {
			return nil, fmt.Errorf("loading %s: %w", result.TaskID, result.Error)
		}
		cl.logger.WithError(result.Error).WithField("task", result.TaskID).Warn("cluster scan is incomplete")
	}

	finalResult := cl.aggregateResults(results, startTime, cl.resourceOptions.Concurrency)

	return finalResult, nil
}

func (cl *ClusterLoader) validateOptions(options ResourceOptions) error {
	if len(options.ResourceTypes) == 0 {
		return fmt.Errorf("at least one resource type must be specified")
	}

	if options.Concurrency < 1 {
		return fmt.Errorf("concurrency must be greater than 1")
	}

	if options.Concurrency > 32 {
		return fmt.Errorf("concurrency cannot exceed 32")
	}

	if options.BatchSize < 100 {
		return fmt.Errorf("batch size cannot be less than 100")
	}

	if options.BatchSize > 20000 {
		return fmt.Errorf("batch size cannot exceed 20000")
	}

	return nil
}

func (cl *ClusterLoader) createLoadingTasks() ([]LoadTask, error) {
	var tasks []LoadTask
	taskID := 0
	gvks := cl.resourceOptions.ResourceTypes
	restMapper, err := utils.GetRESTMapper(cl.client)
	if err != nil {
		return nil, fmt.Errorf("create REST mapper: %w", err)
	}
	for _, gvk := range gvks {
		mapping, err := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return nil, fmt.Errorf("map %s: %w", gvk, err)
		}
		gvr := mapping.Resource
		client := cl.client.GetDynamicInterface().Resource(gvr)

		listOptions := metav1.ListOptions{
			Limit: int64(cl.resourceOptions.BatchSize),
		}

		if cl.resourceOptions.Namespace != "" {
			tasks = append(tasks, LoadTask{
				ID:          fmt.Sprintf("%s (task-%d)", gvk, taskID),
				GVK:         gvk,
				GVR:         gvr,
				Namespace:   cl.resourceOptions.Namespace,
				ListOptions: listOptions,
				Client:      client.Namespace(cl.resourceOptions.Namespace),
			})
		} else {
			tasks = append(tasks, LoadTask{
				ID:          fmt.Sprintf("%s (task-%d)", gvk, taskID),
				GVK:         gvk,
				GVR:         gvr,
				Namespace:   "",
				ListOptions: listOptions,
				Client:      client,
			})
		}
		taskID++
	}

	return tasks, nil
}

func (cl *ClusterLoader) executeTasks(ctx context.Context, tasks []LoadTask) ([]LoadTaskResult, error) {
	if len(tasks) == 0 {
		return nil, nil
	}

	submitCtx, cancelSubmit := context.WithCancel(ctx)
	var submitWG sync.WaitGroup
	submitWG.Add(1)
	go func() {
		defer submitWG.Done()
		for _, task := range tasks {
			if submitCtx.Err() != nil {
				return
			}
			cl.workerPool.SubmitTask(submitCtx, task)
		}
	}()
	defer func() {
		cancelSubmit()
		submitWG.Wait()
	}()

	results := make([]LoadTaskResult, 0, len(tasks))
	expectedResults := len(tasks)
	timer := time.NewTimer(cl.resourceOptions.Timeout)
	defer timer.Stop()

	for i := 0; i < expectedResults; i++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result, ok := <-cl.workerPool.GetResults():
			if !ok {
				if len(results) < expectedResults {
					return nil, fmt.Errorf("worker pool closed before all tasks completed: received %d of %d", len(results), expectedResults)
				}
				return results, nil
			}
			results = append(results, result)
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(cl.resourceOptions.Timeout)
		case <-timer.C:
			return nil, fmt.Errorf("timeout waiting for task results: received %d of %d: %w", len(results), expectedResults, context.DeadlineExceeded)
		}
	}

	return results, nil
}

func (cl *ClusterLoader) aggregateResults(results []LoadTaskResult, startTime time.Time, workers int) *ResourceResult {
	var allResources []*unstructured.Unstructured
	var errors []LoadError
	totalDuration := time.Since(startTime)
	apiCallCount := 0

	for _, result := range results {
		if result.Error != nil {
			errors = append(errors, LoadError{
				ResourceType: result.TaskID,
				Error:        result.Error,
				Retryable:    true,
				Timestamp:    time.Now(),
			})
		} else {
			allResources = append(allResources, result.Resources...)
		}

		if result.APICall {
			apiCallCount++
		}
	}

	return &ResourceResult{
		Resources: allResources,
		Report: LoadReport{
			TotalRequested:     len(results),
			SuccessfullyLoaded: len(allResources),
			Failed:             len(errors),
			Duration:           totalDuration,
			Errors:             errors,
			APICallsCount:      apiCallCount,
			ConcurrentWorkers:  workers,
		},
	}
}

func (cl *ClusterLoader) Close(cancel context.CancelFunc) error {
	cl.mutex.Lock()
	defer cl.mutex.Unlock()

	if cl.closed {
		return nil
	}

	cl.closed = true

	if cl.workerPool != nil {
		cl.workerPool.Close(cancel)
	}

	return nil
}

func printLoadingSummary(report LoadReport) {
	fmt.Printf("\nResource Loading Performance:\n")
	fmt.Printf("  Duration: %s\n", report.Duration)
	fmt.Printf("  Resources loaded: %d\n", report.SuccessfullyLoaded)
	fmt.Printf("  API calls: %d\n", report.APICallsCount)
	fmt.Printf("  Concurrent workers: %d\n", report.ConcurrentWorkers)

	if len(report.Errors) > 0 {
		fmt.Printf("  Errors: %d\n", len(report.Errors))
		for _, err := range report.Errors {
			fmt.Printf("    - %s: %s\n", err.ResourceType, err.Error)
		}
	}

	sequentialEstimate := time.Duration(report.APICallsCount) * avgSequentialCallTime
	if sequentialEstimate > report.Duration {
		improvement := float64(sequentialEstimate-report.Duration) / float64(sequentialEstimate) * 100
		fmt.Printf("  Estimated improvement: %.1f%% faster than sequential\n", improvement)
	}
}
