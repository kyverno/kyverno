package background

import (
	"context"
	"errors"
	"fmt"
	"time"

	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	common "github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/background/gpol"
	"github.com/kyverno/kyverno/pkg/background/mpol"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	gpolengine "github.com/kyverno/kyverno/pkg/cel/policies/gpol/engine"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	kyvernov2informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/kyverno/v2"
	kyvernov2listers "github.com/kyverno/kyverno/pkg/client/listers/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/event"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
)

const (
	maxRetries              = 10
	defaultReconcileTimeout = 2 * time.Minute
	// emptyStateRecoveryDelay waits out the creator's initial Pending write.
	// Admission retries that write for up to 3s (generator.applyResource) and
	// may create another request if it keeps failing. Recovering sooner races
	// that write: the creator's UpdateStatus then conflicts, and the caller
	// can submit a second request for work this one is about to run.
	emptyStateRecoveryDelay = 5 * time.Second
)

type Controller interface {
	// Run starts workers
	Run(context.Context, int)
}

// controller manages the life-cycle of UpdateRequests (UR v2) for CEL
// GeneratingPolicy and MutatingPolicy, and drops legacy kyverno.io/v1
// mutate/generate URs left over from pre-1.20 releases.
type controller struct {
	// clients
	client        dclient.Interface
	kyvernoClient versioned.Interface

	// listers
	urLister kyvernov2listers.UpdateRequestNamespaceLister

	informersSynced []cache.InformerSynced

	// queue
	queue workqueue.TypedRateLimitingInterface[any]

	// reconcileTimeout bounds how long a single UR reconciliation may run.
	// The deadline is propagated to context-aware generate, mutate and status calls.
	reconcileTimeout time.Duration

	context      libs.Context
	gpolEngine   gpolengine.Engine
	gpolProvider gpolengine.Provider
	watchManager *gpol.WatchManager

	mpolEngine    mpolengine.Engine
	restMapper    meta.RESTMapper
	eventGen      event.Interface
	configuration config.Configuration
}

// NewController returns an instance of the UpdateRequest controller
func NewController(
	kyvernoClient versioned.Interface,
	client dclient.Interface,
	urInformer kyvernov2informers.UpdateRequestInformer,
	context libs.Context,
	gpolEngine gpolengine.Engine,
	gpolProvider gpolengine.Provider,
	watchManager *gpol.WatchManager,
	mpolEngine mpolengine.Engine,
	restMapper meta.RESTMapper,
	eventGen event.Interface,
	configuration config.Configuration,
	reportsConfig reportutils.ReportingConfiguration,
) Controller {
	return newController(kyvernoClient, client, urInformer, context, gpolEngine, gpolProvider, watchManager, mpolEngine, restMapper, eventGen, configuration, reportsConfig, clock.RealClock{})
}

func newController(
	kyvernoClient versioned.Interface,
	client dclient.Interface,
	urInformer kyvernov2informers.UpdateRequestInformer,
	context libs.Context,
	gpolEngine gpolengine.Engine,
	gpolProvider gpolengine.Provider,
	watchManager *gpol.WatchManager,
	mpolEngine mpolengine.Engine,
	restMapper meta.RESTMapper,
	eventGen event.Interface,
	configuration config.Configuration,
	reportsConfig reportutils.ReportingConfiguration,
	queueClock clock.WithTicker,
) Controller {
	urLister := urInformer.Lister().UpdateRequests(config.KyvernoNamespace())
	c := controller{
		client:           client,
		kyvernoClient:    kyvernoClient,
		urLister:         urLister,
		reconcileTimeout: defaultReconcileTimeout,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedMaxOfRateLimiter[any](
				workqueue.NewTypedItemExponentialFailureRateLimiter[any](
					500*time.Millisecond, // base delay per key
					30*time.Second,       // max delay per key
				),
				// Keep aggregate rate limiting when many distinct URs fail.
				&workqueue.TypedBucketRateLimiter[any]{
					Limiter: rate.NewLimiter(rate.Limit(10), 100),
				},
			),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: "background", Clock: queueClock},
		),
		context:       context,
		gpolEngine:    gpolEngine,
		gpolProvider:  gpolProvider,
		watchManager:  watchManager,
		mpolEngine:    mpolEngine,
		restMapper:    restMapper,
		eventGen:      eventGen,
		configuration: configuration,
	}
	_, _ = urInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addUR,
		UpdateFunc: c.updateUR,
	})

	c.informersSynced = []cache.InformerSynced{urInformer.Informer().HasSynced}

	return &c
}

func (c *controller) Run(ctx context.Context, workers int) {
	defer runtime.HandleCrash()
	defer c.queue.ShutDown()

	logger.V(4).Info("starting")
	defer logger.V(4).Info("shutting down")

	if !cache.WaitForNamedCacheSync("background", ctx.Done(), c.informersSynced...) {
		return
	}

	for i := 0; i < workers; i++ {
		go wait.UntilWithContext(ctx, c.worker, time.Second)
	}

	<-ctx.Done()
}

// worker runs a worker thread that just dequeues items, processes them, and marks them done.
// It enforces that the syncHandler is never invoked concurrently with the same key.
func (c *controller) worker(ctx context.Context) {
	for c.processNextWorkItemWithContext(ctx) {
	}
}

// Retain the original entrypoint for tests that process one queued item.
func (c *controller) processNextWorkItem() bool {
	return c.processNextWorkItemWithContext(context.Background())
}

func (c *controller) processNextWorkItemWithContext(parentCtx context.Context) bool {
	key, quit := c.queue.Get()
	if quit {
		return false
	}

	defer c.queue.Done(key)
	err := c.syncUpdateRequestWithContext(parentCtx, key.(string))
	c.handleErr(err, key)
	return true
}

func (c *controller) handleErr(err error, key interface{}) {
	if err == nil {
		c.queue.Forget(key)
		return
	}

	if apierrors.IsNotFound(err) {
		c.queue.Forget(key)
		logger.V(4).Info("Dropping update request from the queue", "key", key, "error", err.Error())
		return
	}

	// A deadline can leave a live UR Pending without a status event to enqueue it
	// again. Keep that work rate-limited until it succeeds or is deleted.
	if errors.Is(err, context.DeadlineExceeded) || c.queue.NumRequeues(key) < maxRetries {
		logger.V(3).Info("retrying update request", "key", key, "error", err.Error())
		c.queue.AddRateLimited(key)
		return
	}

	logger.Error(err, "failed to process update request", "key", key)
	c.queue.Forget(key)
}

func (c *controller) syncUpdateRequest(key string) error {
	return c.syncUpdateRequestWithContext(context.Background(), key)
}

func (c *controller) syncUpdateRequestWithContext(parentCtx context.Context, key string) error {
	timeout := c.reconcileTimeout
	if timeout <= 0 {
		timeout = defaultReconcileTimeout
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	startTime := time.Now()
	logger.V(4).Info("started sync", "key", key, "startTime", startTime)
	_, urName, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}
	ur, err := c.urLister.Get(urName)
	if err != nil {
		return err
	}

	// Deep-copy otherwise we are mutating our cache.
	ur = ur.DeepCopy()
	switch ur.Spec.GetRequestType() {
	case kyvernov2.Mutate, kyvernov2.Generate:
		return c.dropLegacyUpdateRequestWithContext(ctx, ur)
	}

	if ur.Status.State == kyvernov2.Pending {
		if err := c.processUR(ctx, ur); err != nil {
			return fmt.Errorf("failed to process UR %s: %w", key, err)
		}
	}

	urStatus, err := c.reconcileURStatusWithContext(ctx, ur, time.Now())
	if err != nil {
		return err
	}

	logger.V(4).Info("synced update request", "key", key, "processingTime", time.Since(startTime).String(), "ur status", urStatus)
	return nil
}

func (c *controller) enqueueUpdateRequest(obj interface{}) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		logger.Error(err, "failed to extract name")
		return
	}
	logger.V(5).Info("enqueued update request", "ur", key)
	c.queue.Add(key)
}

func (c *controller) addUR(obj interface{}) {
	ur := obj.(*kyvernov2.UpdateRequest)
	c.enqueueUpdateRequest(ur)
}

func (c *controller) updateUR(_, cur interface{}) {
	curUr := cur.(*kyvernov2.UpdateRequest)
	switch curUr.Spec.GetRequestType() {
	case kyvernov2.Mutate, kyvernov2.Generate:
		// dropLegacyUpdateRequest runs before the Pending check in
		// syncUpdateRequest and deletes regardless of state, so a legacy UR
		// must always re-enqueue here too - including Skip/Completed, which
		// the state filter below would otherwise drop. Without this, a
		// legacy UR whose delete attempt exhausted maxRetries would only be
		// retried on controller restart, since resyncs arrive as Update
		// events and would hit that filter.
		c.enqueueUpdateRequest(curUr)
		return
	}
	if curUr.Status.State == kyvernov2.Skip || curUr.Status.State == kyvernov2.Completed {
		return
	}
	// A retry (a Failed UR, or a Pending one with RetryCount > 0) backs off
	// instead of an immediate re-enqueue.
	if curUr.Status.State == kyvernov2.Failed || curUr.Status.RetryCount > 0 {
		key, err := cache.MetaNamespaceKeyFunc(curUr)
		if err != nil {
			logger.Error(err, "failed to extract name")
			return
		}
		delay := wait.Jitter(defaultRetryBackoff(curUr.Status.RetryCount), 0.2)
		logger.V(3).Info("retrying update request with backoff", "key", key, "retryCount", curUr.Status.RetryCount, "delay", delay)
		c.queue.AddAfter(key, delay)
		return
	}
	c.enqueueUpdateRequest(curUr)
}

// emptyStateRecoveryWait reports how long to leave an empty UpdateRequest
// alone. A zero creation timestamp has no in-flight writer to wait for.
// A timestamp in the future (clock skew) waits the full delay.
func emptyStateRecoveryWait(created, now time.Time) time.Duration {
	if created.IsZero() {
		return 0
	}
	age := now.Sub(created)
	if age < 0 {
		return emptyStateRecoveryDelay
	}
	if age >= emptyStateRecoveryDelay {
		return 0
	}
	return emptyStateRecoveryDelay - age
}

func (c *controller) requeueUpdateRequest(obj interface{}, delay time.Duration) {
	if c.queue == nil || delay <= 0 {
		return
	}
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		logger.Error(err, "failed to extract name")
		return
	}
	logger.V(4).Info("delaying empty update request recovery", "ur", key, "delay", delay)
	c.queue.AddAfter(key, delay)
}

// defaultRetryBackoff paces UR retries (300ms, 600ms, 1.2s..., capped at
// 10s) against retryOrDeleteOnFailure's RetryCount>3 delete threshold.
func defaultRetryBackoff(retryCount int) time.Duration {
	const (
		base     = 300 * time.Millisecond
		maxDelay = 10 * time.Second
	)
	d := base
	for i := 1; i < retryCount; i++ {
		d *= 2
		if d >= maxDelay {
			return maxDelay
		}
	}
	return d
}

func (c *controller) processUR(ctx context.Context, ur *kyvernov2.UpdateRequest) error {
	statusControl := common.NewStatusControlWithContext(ctx, c.kyvernoClient, c.urLister)
	switch t := ur.Spec.GetRequestType(); t {
	case kyvernov2.CELGenerate:
		ctrl := gpol.NewCELGenerateController(c.client, c.kyvernoClient, c.context, c.gpolEngine, c.gpolProvider, c.watchManager, statusControl, c.eventGen, logger, c.configuration)
		return ctrl.ProcessUR(ctx, ur)
	case kyvernov2.CELMutate:
		processor := mpol.NewProcessor(c.client, c.kyvernoClient, c.mpolEngine, c.restMapper, c.context, statusControl, c.eventGen, c.configuration)
		return processor.ProcessWithContext(ctx, ur)
	default:
		_, err := statusControl.Failed(ur.GetName(), fmt.Sprintf("unsupported update request type %q", t), nil)
		return err
	}
}

func (c *controller) reconcileURStatus(ur *kyvernov2.UpdateRequest) (kyvernov2.UpdateRequestState, error) {
	return c.reconcileURStatusAt(ur, time.Now())
}

func (c *controller) reconcileURStatusAt(ur *kyvernov2.UpdateRequest, now time.Time) (kyvernov2.UpdateRequestState, error) {
	return c.reconcileURStatusWithContext(context.Background(), ur, now)
}

func (c *controller) reconcileURStatusWithContext(ctx context.Context, ur *kyvernov2.UpdateRequest, now time.Time) (kyvernov2.UpdateRequestState, error) {
	new, err := c.kyvernoClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, ur.GetName(), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// UR was already deleted (e.g., by another controller or manually), nothing to do
			logger.V(4).Info("update request not found, skipping reconciliation", "name", ur.GetName())
			return kyvernov2.Skip, nil
		}
		// Return error to force retry - do NOT fall back to stale data as this can cause
		// Completed URs to never be deleted if the informer event handler ignores them
		return "", fmt.Errorf("failed to fetch latest UR status for %s: %w", ur.GetName(), err)
	}

	var errUpdate error
	switch new.Status.State {
	case kyvernov2.Completed:
		errUpdate = c.kyvernoClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Delete(ctx, ur.GetName(), metav1.DeleteOptions{})
	case kyvernov2.Failed:
		new.Status.State = kyvernov2.Pending
		_, errUpdate = c.kyvernoClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).UpdateStatus(ctx, new, metav1.UpdateOptions{})
	case "":
		// Create and the initial Pending write are separate calls. A failed
		// status write leaves the request empty. Sync only runs Pending, and
		// the cases above only repair Failed and Completed, so the request
		// would sit forever and still count toward updateRequestThreshold.
		// Wait out the creator's retry window, then set Pending. The status
		// update requeues the normal processing path. This uses the object
		// just read, so a newer Pending, Skip, Failed, or Completed state is
		// handled by its own case instead of this one.
		if wait := emptyStateRecoveryWait(new.CreationTimestamp.Time, now); wait > 0 {
			c.requeueUpdateRequest(new, wait)
			return new.Status.State, nil
		}
		new.Status.State = kyvernov2.Pending
		_, errUpdate = c.kyvernoClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).UpdateStatus(ctx, new, metav1.UpdateOptions{})
	}
	return new.Status.State, errUpdate
}
