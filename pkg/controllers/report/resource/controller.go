package resource

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	policiesv1beta1informers "github.com/kyverno/kyverno/pkg/client/informers/externalversions/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers"
	"github.com/kyverno/kyverno/pkg/controllers/report/utils"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	restmapper "github.com/kyverno/kyverno/pkg/utils/restmapper"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	admissionregistrationv1informers "k8s.io/client-go/informers/admissionregistration/v1"
	admissionregistrationv1alpha1informers "k8s.io/client-go/informers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1informers "k8s.io/client-go/informers/admissionregistration/v1beta1"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	admissionregistrationv1alpha1listers "k8s.io/client-go/listers/admissionregistration/v1alpha1"
	admissionregistrationv1beta1listers "k8s.io/client-go/listers/admissionregistration/v1beta1"
	"k8s.io/client-go/tools/cache"
	watchTools "k8s.io/client-go/tools/watch"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/dump"
)

const (
	// Workers is the number of workers for this controller
	Workers        = 1
	ControllerName = "resource-report-controller"
	maxRetries     = 5
	// resyncKey is the queue key of a periodic re-evaluation
	resyncKey = "resync"
	// upper bound of the backoff between restarts of the same watcher
	maxRestartDelay = time.Minute
	// watchers often expire together, a slow list must not hold back the others
	restartWorkers = 3
	// how long the apiserver may take to answer a watch request before it is retried
	watchOpenTimeout = 30 * time.Second
)

type Resource struct {
	Namespace string
	Name      string
	Hash      string
}

type EventType string

const (
	Added    EventType = "ADDED"
	Modified EventType = "MODIFIED"
	// Replayed is a resource a restarted watcher hands out again; it is not new
	Replayed EventType = "REPLAYED"
	Deleted  EventType = "DELETED"
	Stopped  EventType = "STOPPED"
)

type EventHandler func(EventType, types.UID, schema.GroupVersionKind, Resource)

type MetadataCache interface {
	GetResourceHash(uid types.UID) (Resource, schema.GroupVersionKind, schema.GroupVersionResource, bool)
	GetAllResourceKeys() []string
	UpdateResourceHash(schema.GroupVersionResource, types.UID, Resource)
	AddEventHandler(EventHandler)
	Warmup(ctx context.Context) error
}

type Controller interface {
	controllers.Controller
	MetadataCache
}

type watcher struct {
	watcher watch.Interface
	gvk     schema.GroupVersionKind
	hashes  map[types.UID]Resource
	// set once the watcher stopped on its own and was queued for a restart
	expired atomic.Bool
}

// openedWatch is a fresh list and a watch opened from its resource version, ready to become a watcher
type openedWatch struct {
	hashes          map[types.UID]Resource
	resourceVersion string
	first           watch.Interface
}

// cancelableWatch releases the context of its request when it is stopped
type cancelableWatch struct {
	watch.Interface
	cancel context.CancelFunc
}

func (w *cancelableWatch) Stop() {
	w.Interface.Stop()
	w.cancel()
}

type controller struct {
	// clients
	client dclient.Interface

	// listers
	vpolLister     policiesv1beta1listers.ValidatingPolicyLister
	nvpolLister    policiesv1beta1listers.NamespacedValidatingPolicyLister
	mpolLister     policiesv1beta1listers.MutatingPolicyLister
	nmpolLister    policiesv1beta1listers.NamespacedMutatingPolicyLister
	ivpolLister    policiesv1beta1listers.ImageValidatingPolicyLister
	nivpolLister   policiesv1beta1listers.NamespacedImageValidatingPolicyLister
	vapLister      admissionregistrationv1listers.ValidatingAdmissionPolicyLister
	mapV1Lister    admissionregistrationv1listers.MutatingAdmissionPolicyLister
	mapLister      admissionregistrationv1beta1listers.MutatingAdmissionPolicyLister
	mapAlphaLister admissionregistrationv1alpha1listers.MutatingAdmissionPolicyLister

	// queue
	queue workqueue.TypedRateLimitingInterface[any]
	// watchers that stopped on their own and need a fresh list
	restartQueue workqueue.TypedRateLimitingInterface[schema.GroupVersionResource]
	// bounds opening a watch, not how long it stays open
	watchOpenTimeout time.Duration

	// serializes updateDynamicWatchers, which opens new watches without holding lock
	reconcileLock   sync.Mutex
	lock            sync.RWMutex
	dynamicWatchers map[schema.GroupVersionResource]*watcher
	// kinds to watch whose first list or watch failed, retried through restartQueue
	pendingWatchers map[schema.GroupVersionResource]schema.GroupVersionKind
	eventHandlers   []EventHandler
}

func NewController(
	client dclient.Interface,
	vpolInformer policiesv1beta1informers.ValidatingPolicyInformer,
	nvpolInformer policiesv1beta1informers.NamespacedValidatingPolicyInformer,
	mpolInformer policiesv1beta1informers.MutatingPolicyInformer,
	nmpolInformer policiesv1beta1informers.NamespacedMutatingPolicyInformer,
	ivpolInformer policiesv1beta1informers.ImageValidatingPolicyInformer,
	nivpolInformer policiesv1beta1informers.NamespacedImageValidatingPolicyInformer,
	vapInformer admissionregistrationv1informers.ValidatingAdmissionPolicyInformer,
	mapV1Informer admissionregistrationv1informers.MutatingAdmissionPolicyInformer,
	mapInformer admissionregistrationv1beta1informers.MutatingAdmissionPolicyInformer,
	mapAlphaInformer admissionregistrationv1alpha1informers.MutatingAdmissionPolicyInformer,
) Controller {
	c := controller{
		client: client,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[any](),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: ControllerName},
		),
		restartQueue:     workqueue.NewTypedRateLimitingQueue(newRestartRateLimiter()),
		watchOpenTimeout: watchOpenTimeout,
		dynamicWatchers:  map[schema.GroupVersionResource]*watcher{},
	}
	if vpolInformer != nil {
		c.vpolLister = vpolInformer.Lister()
		c.refreshOnResync(vpolInformer.Informer())
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, vpolInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if nvpolInformer != nil {
		c.nvpolLister = nvpolInformer.Lister()
		c.refreshOnResync(nvpolInformer.Informer())
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, nvpolInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mpolInformer != nil {
		c.mpolLister = mpolInformer.Lister()
		c.refreshOnResync(mpolInformer.Informer())
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, mpolInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if nmpolInformer != nil {
		c.nmpolLister = nmpolInformer.Lister()
		c.refreshOnResync(nmpolInformer.Informer())
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, nmpolInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if ivpolInformer != nil {
		c.ivpolLister = ivpolInformer.Lister()
		c.refreshOnResync(ivpolInformer.Informer())
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, ivpolInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if nivpolInformer != nil {
		c.nivpolLister = nivpolInformer.Lister()
		c.refreshOnResync(nivpolInformer.Informer())
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, nivpolInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if vapInformer != nil {
		c.vapLister = vapInformer.Lister()
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, vapInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapV1Informer != nil {
		c.mapV1Lister = mapV1Informer.Lister()
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, mapV1Informer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapInformer != nil {
		c.mapLister = mapInformer.Lister()
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, mapInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	if mapAlphaInformer != nil {
		c.mapAlphaLister = mapAlphaInformer.Lister()
		if _, _, err := controllerutils.AddDefaultEventHandlers(logger, mapAlphaInformer.Informer(), c.queue); err != nil {
			logger.Error(err, "failed to register event handlers")
		}
	}
	return &c
}

// refreshOnResync re-evaluates the watched kinds on a policy informer's resync. A policy target whose
// CRD is registered after the policy changes no object, so nothing else would start watching it.
func (c *controller) refreshOnResync(informer cache.SharedInformer) {
	if err := controllerutils.AddResyncHandler(informer, func(metav1.Object) {
		// one key for every policy, as each reconcile covers all of them
		c.queue.Add(resyncKey)
	}); err != nil {
		logger.Error(err, "failed to register resync handler")
	}
}

func (c *controller) Warmup(ctx context.Context) error {
	return c.updateDynamicWatchers(ctx)
}

func (c *controller) Run(ctx context.Context, workers int) {
	for range restartWorkers {
		go c.processRestarts(ctx)
	}
	controllerutils.Run(ctx, logger, ControllerName, time.Second, c.queue, workers, maxRetries, c.reconcile)
	c.restartQueue.ShutDown()
	c.stopDynamicWatchers()
}

func (c *controller) processRestarts(ctx context.Context) {
	for {
		gvr, shutdown := c.restartQueue.Get()
		if shutdown {
			return
		}
		if err := c.restartWatcher(ctx, gvr); err != nil {
			logger.Error(err, "failed to restart watcher, will retry", "gvr", gvr)
			c.restartQueue.AddRateLimited(gvr)
		}
		c.restartQueue.Done(gvr)
	}
}

// restartWatcher replaces the watcher of a gvr with one started from a fresh list.
// Events were missed while it was down, so resources deleted meanwhile are dropped.
func (c *controller) restartWatcher(ctx context.Context, gvr schema.GroupVersionResource) error {
	c.lock.RLock()
	old, ok := c.dynamicWatchers[gvr]
	gvk, pending := c.pendingWatchers[gvr]
	c.lock.RUnlock()
	if !ok && pending {
		return c.startPendingWatcher(ctx, gvr, gvk)
	}
	// the item is keyed by gvr only: the watcher that expired may have been removed and the
	// gvr watched again since, a healthy watcher must not be restarted
	if !ok || !old.expired.Load() {
		// nor inherit the backoff of the one it replaced
		c.restartQueue.Forget(gvr)
		return nil
	}
	logger := logger.WithValues("gvr", gvr, "gvk", old.gvk)
	// list and open the watch without holding the lock, a slow apiserver must not block cache readers
	opened, err := c.openWatcher(ctx, logger, gvr)
	if err != nil {
		return err
	}
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.dynamicWatchers[gvr] != old {
		// removed or replaced while we were listing
		opened.first.Stop()
		c.forgetStaleBackoff(gvr)
		return nil
	}
	w, err := c.watchResources(ctx, logger, gvr, old.gvk, opened.hashes, opened.resourceVersion, opened.first)
	if err != nil {
		return err
	}
	old.watcher.Stop()
	// resources known before the restart are replayed so they stay on the delayed path,
	// only those created while the watcher was down are new
	for uid, resource := range w.hashes {
		eventType := Added
		if _, known := old.hashes[uid]; known {
			eventType = Replayed
		}
		c.notify(eventType, uid, old.gvk, resource)
	}
	for uid, resource := range old.hashes {
		if _, exists := w.hashes[uid]; !exists {
			c.notify(Deleted, uid, old.gvk, resource)
		}
	}
	c.dynamicWatchers[gvr] = w
	return nil
}

// forgetStaleBackoff resets the backoff of a gvr whose restart was dropped, unless its current
// watcher or pending start still needs it. The caller must hold the lock.
func (c *controller) forgetStaleBackoff(gvr schema.GroupVersionResource) {
	if _, pending := c.pendingWatchers[gvr]; pending {
		return
	}
	if w := c.dynamicWatchers[gvr]; w != nil && w.expired.Load() {
		return
	}
	c.restartQueue.Forget(gvr)
}

// startPendingWatcher retries a kind whose first list or watch failed when it was added,
// so it gets watched without waiting for an unrelated policy change.
func (c *controller) startPendingWatcher(ctx context.Context, gvr schema.GroupVersionResource, gvk schema.GroupVersionKind) error {
	logger := logger.WithValues("gvr", gvr, "gvk", gvk)
	opened, err := c.openWatcher(ctx, logger, gvr)
	if err != nil {
		return err
	}
	c.lock.Lock()
	defer c.lock.Unlock()
	if pendingGVK, ok := c.pendingWatchers[gvr]; !ok || pendingGVK != gvk || c.dynamicWatchers[gvr] != nil {
		// no longer wanted, or watched meanwhile
		opened.first.Stop()
		c.forgetStaleBackoff(gvr)
		return nil
	}
	w, err := c.startWatcher(ctx, logger, gvr, gvk, opened)
	if err != nil {
		return err
	}
	delete(c.pendingWatchers, gvr)
	c.dynamicWatchers[gvr] = w
	// a watcher that dies soon after starting backs off from the shortest delay
	c.restartQueue.Forget(gvr)
	return nil
}

func (c *controller) GetResourceHash(uid types.UID) (Resource, schema.GroupVersionKind, schema.GroupVersionResource, bool) {
	c.lock.RLock()
	defer c.lock.RUnlock()
	for gvr, watcher := range c.dynamicWatchers {
		if resource, exists := watcher.hashes[uid]; exists {
			return resource, watcher.gvk, gvr, true
		}
	}
	return Resource{}, schema.GroupVersionKind{}, schema.GroupVersionResource{}, false
}

func (c *controller) GetAllResourceKeys() []string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	var keys []string
	for _, watcher := range c.dynamicWatchers {
		for uid, resource := range watcher.hashes {
			key := string(uid)
			if resource.Namespace != "" {
				key = resource.Namespace + "/" + key
			}
			keys = append(keys, key)
		}
	}
	return keys
}

func (c *controller) UpdateResourceHash(gvr schema.GroupVersionResource, uid types.UID, hash Resource) {
	c.lock.Lock()
	defer c.lock.Unlock()
	w := c.dynamicWatchers[gvr]
	if w == nil {
		// watcher may have been removed by updateDynamicWatchers during concurrent policy changes
		return
	}
	w.hashes[uid] = hash
}

func (c *controller) AddEventHandler(eventHandler EventHandler) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.eventHandlers = append(c.eventHandlers, eventHandler)
	for _, watcher := range c.dynamicWatchers {
		for uid, resource := range watcher.hashes {
			eventHandler(Added, uid, watcher.gvk, resource)
		}
	}
}

func listResourceHashes(ctx context.Context, list func(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error)) (map[types.UID]Resource, string, error) {
	return controllerutils.ListIndexByUID(ctx, metav1.ListOptions{}, list, func(item runtime.Object) (types.UID, Resource) {
		obj := item.(*unstructured.Unstructured)
		return obj.GetUID(), Resource{
			Hash:      reportutils.CalculateResourceHash(*obj),
			Namespace: obj.GetNamespace(),
			Name:      obj.GetName(),
		}
	})
}

// openWatcher lists gvr and opens a watch from the list. It does network I/O, call it without the lock.
func (c *controller) openWatcher(ctx context.Context, logger logr.Logger, gvr schema.GroupVersionResource) (*openedWatch, error) {
	hashes, resourceVersion, err := c.listResources(ctx, logger, gvr)
	if err != nil {
		return nil, err
	}
	first, err := c.openWatch(ctx, logger, gvr, resourceVersion)
	if err != nil {
		return nil, err
	}
	return &openedWatch{hashes: hashes, resourceVersion: resourceVersion, first: first}, nil
}

// startWatcher turns an opened watch into a watcher and notifies its resources, the caller must hold the lock.
func (c *controller) startWatcher(ctx context.Context, logger logr.Logger, gvr schema.GroupVersionResource, gvk schema.GroupVersionKind, opened *openedWatch) (*watcher, error) {
	w, err := c.watchResources(ctx, logger, gvr, gvk, opened.hashes, opened.resourceVersion, opened.first)
	if err != nil {
		return nil, err
	}
	for uid, resource := range opened.hashes {
		c.notify(Added, uid, gvk, resource)
	}
	return w, nil
}

func (c *controller) listResources(ctx context.Context, logger logr.Logger, gvr schema.GroupVersionResource) (map[types.UID]Resource, string, error) {
	hashes, resourceVersion, err := listResourceHashes(ctx, c.client.GetDynamicInterface().Resource(gvr).List)
	if err != nil {
		if apierrors.IsForbidden(err) {
			logger.Error(err, "reports-controller is missing RBAC to list/watch this resource - "+
				"grant it via reportsController.rbac.clusterRole.extraResources in the Helm values",
				"gvr", gvr)
		} else {
			logger.Error(err, "failed to list resources")
		}
		return nil, "", err
	}
	return hashes, resourceVersion, nil
}

// openWatch opens a watch on gvr from resourceVersion with the options the retry watcher uses.
// The retry watcher opens its first watch in the background and reports a rejection only by
// closing, so callers establish it up front: a watcher that cannot watch is never swapped in.
func (c *controller) openWatch(ctx context.Context, logger logr.Logger, gvr schema.GroupVersionResource, resourceVersion string) (watch.Interface, error) {
	return c.watchWithOptions(ctx, logger, gvr, metav1.ListOptions{ResourceVersion: resourceVersion, AllowWatchBookmarks: true})
}

// watchWithOptions waits for the apiserver to answer the watch request. That wait is bounded, so an
// unanswered request can be retried; how long the opened watch lasts is not.
func (c *controller) watchWithOptions(ctx context.Context, logger logr.Logger, gvr schema.GroupVersionResource, options metav1.ListOptions) (watch.Interface, error) {
	logger.V(3).Info("creating watcher...", "resourceVersion", options.ResourceVersion)
	// a context deadline would also end the opened watch, so cancel by hand until it is open
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(c.watchOpenTimeout, cancel)
	w, err := c.client.GetDynamicInterface().Resource(gvr).Watch(ctx, options)
	if !timer.Stop() {
		if err == nil {
			w.Stop()
		}
		err = fmt.Errorf("watch did not open within %s", c.watchOpenTimeout)
	}
	if err != nil {
		cancel()
		logger.Error(err, "failed to watch", "gvr", gvr)
		return nil, err
	}
	return &cancelableWatch{Interface: w, cancel: cancel}, nil
}

// watchResources starts watching gvr from resourceVersion, handing out first, a watch already
// opened from it, before any new one. It does no network I/O, the caller must hold the lock and
// notifies the listed resources once the watcher is running.
func (c *controller) watchResources(ctx context.Context, logger logr.Logger, gvr schema.GroupVersionResource, gvk schema.GroupVersionKind, hashes map[types.UID]Resource, resourceVersion string, first watch.Interface) (*watcher, error) {
	logger = logger.WithValues("resourceVersion", resourceVersion)
	logger.V(2).Info("start watcher ...")
	watchInterface, err := watchTools.NewRetryWatcherWithContext(ctx, resourceVersion, &cache.ListWatch{
		WatchFunc: func(options metav1.ListOptions) (watch.Interface, error) {
			// the retry watcher calls this from a single goroutine
			if opened := first; opened != nil {
				first = nil
				return opened, nil
			}
			return c.watchWithOptions(ctx, logger, gvr, options)
		},
	})
	if err != nil {
		first.Stop()
		logger.Error(err, "failed to create watcher")
		return nil, err
	}
	w := &watcher{
		watcher: watchInterface,
		gvk:     gvk,
		hashes:  hashes,
	}
	go func(gvr schema.GroupVersionResource) {
		started := time.Now()
		defer logger.V(2).Info("watcher stopped")
		defer func() {
			// the retry watcher gives up for good on errors like an expired resource
			// version, start over from a fresh list unless we stopped it ourselves
			if ctx.Err() != nil {
				return
			}
			// callers hold the lock from watchResources until w is published, so a watch
			// that stops right away still finds w here once they release it
			c.lock.RLock()
			defer c.lock.RUnlock()
			if c.dynamicWatchers[gvr] != w {
				return
			}
			w.expired.Store(true)
			// keep backing off watchers that die right after a restart,
			// one that ran fine for a while starts over with a short delay
			if time.Since(started) > maxRestartDelay {
				c.restartQueue.Forget(gvr)
			}
			c.restartQueue.AddRateLimited(gvr)
		}()
		defer func() {
			// a retry watcher stopped before its first receive never took the opened watch;
			// the result channel is closed after its last receive, so first is no longer shared
			if first != nil {
				first.Stop()
			}
		}()
		for event := range watchInterface.ResultChan() {
			switch event.Type {
			case watch.Added:
				c.updateHash(Added, event.Object.(*unstructured.Unstructured), gvr, w)
			case watch.Modified:
				c.updateHash(Modified, event.Object.(*unstructured.Unstructured), gvr, w)
			case watch.Deleted:
				c.deleteHash(event.Object.(*unstructured.Unstructured), gvr, w)
			case watch.Error:
				errObject := apierrors.FromObject(event.Object)
				statusErr, ok := errObject.(*apierrors.StatusError)
				if !ok {
					logger.Error(fmt.Errorf("unknown error object: %s", dump.Pretty(event.Object)), "unexpected watch error type")
					continue
				}

				logger.Error(statusErr, fmt.Sprintf("watch error for gvr: %s", gvr))
			}
		}
	}(gvr)
	return w, nil
}

// kindsFromPolicyAndAutogen resolves the kind list for a policy's own match constraints plus every
// autogen'd config's match constraints (built-in controllers and extraction-mode custom-CRD targets
// alike) - so background-scan discovers and watches the same kinds autogen targets at admission time.
func kindsFromPolicyAndAutogen(matchConstraints *admissionregistrationv1.MatchResources, autogenMatchConstraints []*admissionregistrationv1.MatchResources, restMapper meta.RESTMapper) []string {
	kinds := admissionpolicy.GetKinds(matchConstraints, restMapper)
	for _, autogenMatchConstraint := range autogenMatchConstraints {
		kinds = append(kinds, admissionpolicy.GetKinds(autogenMatchConstraint, restMapper)...)
	}
	return kinds
}

func (c *controller) updateDynamicWatchers(ctx context.Context) error {
	c.reconcileLock.Lock()
	defer c.reconcileLock.Unlock()
	gvkToGvr := map[schema.GroupVersionKind]schema.GroupVersionResource{}
	restMapper, err := restmapper.GetRESTMapper(c.client)
	if err != nil {
		return err
	}
	if c.vapLister != nil {
		vapPolicies, err := utils.FetchValidatingAdmissionPolicies(c.vapLister)
		if err != nil {
			return err
		}
		// fetch kinds from validating admission policies
		for _, policy := range vapPolicies {
			kinds := admissionpolicy.GetKinds(policy.Spec.MatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.mapLister != nil {
		mapPolicies, err := utils.FetchMutatingAdmissionPolicies(c.mapLister)
		if err != nil {
			return err
		}
		for _, policy := range mapPolicies {
			converted := admissionpolicy.ConvertMatchResources(policy.Spec.MatchConstraints)
			kinds := admissionpolicy.GetKinds(converted, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.mapV1Lister != nil {
		mapPolicies, err := utils.FetchMutatingAdmissionPoliciesV1(c.mapV1Lister)
		if err != nil {
			return err
		}
		for _, policy := range mapPolicies {
			converted := admissionpolicy.ConvertMatchResources(policy.Spec.MatchConstraints)
			kinds := admissionpolicy.GetKinds(converted, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.mapAlphaLister != nil {
		mapAlphaPolicies, err := utils.FetchMutatingAdmissionPoliciesAlpha(c.mapAlphaLister)
		if err != nil {
			return err
		}
		for _, policy := range mapAlphaPolicies {
			var matchConstraints *admissionregistrationv1beta1.MatchResources
			if policy.Spec.MatchConstraints != nil {
				matchConstraints = &admissionregistrationv1beta1.MatchResources{
					ResourceRules:        convertResourceRulesForResourceController(policy.Spec.MatchConstraints.ResourceRules),
					ExcludeResourceRules: convertResourceRulesForResourceController(policy.Spec.MatchConstraints.ExcludeResourceRules),
					MatchPolicy:          (*admissionregistrationv1beta1.MatchPolicyType)(policy.Spec.MatchConstraints.MatchPolicy),
				}
			}
			converted := admissionpolicy.ConvertMatchResources(matchConstraints)
			kinds := admissionpolicy.GetKinds(converted, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.vpolLister != nil {
		vpols, err := utils.FetchValidatingPolicies(c.vpolLister)
		if err != nil {
			return err
		}
		// fetch kinds from validating admission policies, including autogen'd targets
		for _, policy := range vpols {
			var autogenMatchConstraints []*admissionregistrationv1.MatchResources
			for _, autogen := range policy.Status.Autogen.Configs {
				autogenMatchConstraints = append(autogenMatchConstraints, autogen.Spec.MatchConstraints)
			}
			kinds := kindsFromPolicyAndAutogen(policy.Spec.MatchConstraints, autogenMatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.nvpolLister != nil {
		vpols, err := utils.FetchNamespacedValidatingPolicies(c.nvpolLister, "")
		if err != nil {
			return err
		}
		// fetch kinds from validating admission policies, including autogen'd targets
		for _, policy := range vpols {
			var autogenMatchConstraints []*admissionregistrationv1.MatchResources
			for _, autogen := range policy.Status.Autogen.Configs {
				autogenMatchConstraints = append(autogenMatchConstraints, autogen.Spec.MatchConstraints)
			}
			kinds := kindsFromPolicyAndAutogen(policy.Spec.MatchConstraints, autogenMatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.mpolLister != nil {
		mpols, err := utils.FetchMutatingPolicies(c.mpolLister)
		if err != nil {
			return err
		}
		// fetch kinds from mutating admission policies, including autogen'd targets
		for _, policy := range mpols {
			var autogenMatchConstraints []*admissionregistrationv1.MatchResources
			for _, autogen := range policy.Status.Autogen.Configs {
				autogenMatchConstraints = append(autogenMatchConstraints, autogen.Spec.MatchConstraints)
			}
			kinds := kindsFromPolicyAndAutogen(policy.Spec.MatchConstraints, autogenMatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.nmpolLister != nil {
		mpols, err := utils.FetchNamespacedMutatingPolicies(c.nmpolLister, "")
		if err != nil {
			return err
		}
		// fetch kinds from mutating admission policies, including autogen'd targets
		for _, policy := range mpols {
			var autogenMatchConstraints []*admissionregistrationv1.MatchResources
			for _, autogen := range policy.Status.Autogen.Configs {
				autogenMatchConstraints = append(autogenMatchConstraints, autogen.Spec.MatchConstraints)
			}
			kinds := kindsFromPolicyAndAutogen(policy.Spec.MatchConstraints, autogenMatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.ivpolLister != nil {
		ivpols, err := utils.FetchImageVerificationPolicies(c.ivpolLister)
		if err != nil {
			return err
		}
		// fetch kinds from image verification admission policies, including autogen'd targets
		for _, policy := range ivpols {
			var autogenMatchConstraints []*admissionregistrationv1.MatchResources
			for _, autogen := range policy.Status.Autogen.Configs {
				autogenMatchConstraints = append(autogenMatchConstraints, autogen.Spec.MatchConstraints)
			}
			kinds := kindsFromPolicyAndAutogen(policy.Spec.MatchConstraints, autogenMatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	if c.nivpolLister != nil {
		ivpols, err := utils.FetchNamespacedImageVerificationPolicies(c.nivpolLister, "")
		if err != nil {
			return err
		}
		// fetch kinds from image verification admission policies, including autogen'd targets
		for _, policy := range ivpols {
			var autogenMatchConstraints []*admissionregistrationv1.MatchResources
			for _, autogen := range policy.Status.Autogen.Configs {
				autogenMatchConstraints = append(autogenMatchConstraints, autogen.Spec.MatchConstraints)
			}
			kinds := kindsFromPolicyAndAutogen(policy.Spec.MatchConstraints, autogenMatchConstraints, restMapper)
			for _, kind := range kinds {
				group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
				c.addGVKToGVRMapping(group, version, kind, subresource, gvkToGvr)
			}
		}
	}
	// list and open the new kinds without the lock, a slow apiserver must not block cache readers;
	// only this function adds kinds and it runs once at a time, so none is added meanwhile
	c.lock.RLock()
	missing := map[schema.GroupVersionKind]schema.GroupVersionResource{}
	for gvk, gvr := range gvkToGvr {
		if c.dynamicWatchers[gvr] == nil {
			missing[gvk] = gvr
		}
	}
	c.lock.RUnlock()
	opened := map[schema.GroupVersionResource]*openedWatch{}
	failed := map[schema.GroupVersionResource]schema.GroupVersionKind{}
	for gvk, gvr := range missing {
		if opened[gvr] != nil {
			continue
		}
		logger := logger.WithValues("gvr", gvr, "gvk", gvk)
		if o, err := c.openWatcher(ctx, logger, gvr); err != nil {
			logger.Error(err, "failed to start watcher, will retry")
			failed[gvr] = gvk
		} else {
			delete(failed, gvr)
			opened[gvr] = o
		}
	}
	c.lock.Lock()
	defer c.lock.Unlock()
	dynamicWatchers := map[schema.GroupVersionResource]*watcher{}
	for gvk, gvr := range gvkToGvr {
		logger := logger.WithValues("gvr", gvr, "gvk", gvk)
		// if we already have one, transfer it to the new map
		if c.dynamicWatchers[gvr] != nil {
			dynamicWatchers[gvr] = c.dynamicWatchers[gvr]
			delete(c.dynamicWatchers, gvr)
		} else if o := opened[gvr]; o != nil {
			delete(opened, gvr)
			if w, err := c.startWatcher(ctx, logger, gvr, gvk, o); err != nil {
				logger.Error(err, "failed to start watcher, will retry")
				failed[gvr] = gvk
			} else {
				dynamicWatchers[gvr] = w
			}
		}
	}
	for _, o := range opened {
		o.first.Stop()
	}
	// a kind that failed now is retried with backoff, as this reconcile is not run again
	// until a policy changes; kinds no longer wanted drop out of the pending set
	c.pendingWatchers = failed
	for gvr := range failed {
		c.restartQueue.AddRateLimited(gvr)
	}
	oldDynamicWatcher := c.dynamicWatchers
	c.dynamicWatchers = dynamicWatchers
	// shutdown remaining watcher
	for gvr, watcher := range oldDynamicWatcher {
		watcher.watcher.Stop()
		delete(oldDynamicWatcher, gvr)
		for uid, resource := range watcher.hashes {
			c.notify(Stopped, uid, watcher.gvk, resource)
		}
	}
	return nil
}

func (c *controller) addGVKToGVRMapping(group, version, kind, subresource string, gvrMap map[schema.GroupVersionKind]schema.GroupVersionResource) {
	gvrss, err := c.client.Discovery().FindResources(group, version, kind, subresource)
	if err != nil {
		logger.Error(err, "failed to get gvr from kind", "kind", kind)
	} else {
		for gvrs, api := range gvrss {
			if gvrs.SubResource == "" {
				gvk := schema.GroupVersionKind{Group: gvrs.Group, Version: gvrs.Version, Kind: gvrs.Kind}
				if !reportutils.IsGvkSupported(gvk) {
					logger.V(2).Info("kind is not supported", "gvk", gvk)
				} else {
					if slices.Contains(api.Verbs, "list") && slices.Contains(api.Verbs, "watch") {
						gvrMap[gvk] = gvrs.GroupVersionResource()
					} else {
						logger.V(2).Info("list/watch not supported for kind", "kind", kind)
					}
				}
			}
		}
	}
}

func (c *controller) stopDynamicWatchers() {
	c.lock.Lock()
	defer c.lock.Unlock()
	for _, watcher := range c.dynamicWatchers {
		watcher.watcher.Stop()
	}
	c.dynamicWatchers = map[schema.GroupVersionResource]*watcher{}
}

func (c *controller) notify(eventType EventType, uid types.UID, gvk schema.GroupVersionKind, obj Resource) {
	for _, handler := range c.eventHandlers {
		handler(eventType, uid, gvk, obj)
	}
}

// updateHash and deleteHash drop events from a watcher that was stopped or replaced meanwhile.
func (c *controller) updateHash(eventType EventType, obj *unstructured.Unstructured, gvr schema.GroupVersionResource, from *watcher) {
	c.lock.Lock()
	defer c.lock.Unlock()
	watcher, exists := c.dynamicWatchers[gvr]
	if exists && watcher == from {
		uid := obj.GetUID()
		hash := reportutils.CalculateResourceHash(*obj)
		if exists && hash != watcher.hashes[uid].Hash {
			watcher.hashes[uid] = Resource{
				Hash:      hash,
				Namespace: obj.GetNamespace(),
				Name:      obj.GetName(),
			}
			c.notify(eventType, uid, watcher.gvk, watcher.hashes[uid])
		}
	}
}

func (c *controller) deleteHash(obj *unstructured.Unstructured, gvr schema.GroupVersionResource, from *watcher) {
	c.lock.Lock()
	defer c.lock.Unlock()
	watcher, exists := c.dynamicWatchers[gvr]
	if exists && watcher == from {
		uid := obj.GetUID()
		hash := watcher.hashes[uid]
		delete(watcher.hashes, uid)
		c.notify(Deleted, uid, watcher.gvk, hash)
	}
}

func (c *controller) reconcile(ctx context.Context, logger logr.Logger, key, namespace, name string) error {
	return c.updateDynamicWatchers(ctx)
}

func convertResourceRulesForResourceController(rules []admissionregistrationv1alpha1.NamedRuleWithOperations) []admissionregistrationv1beta1.NamedRuleWithOperations {
	result := make([]admissionregistrationv1beta1.NamedRuleWithOperations, len(rules))
	for i, r := range rules {
		result[i] = admissionregistrationv1beta1.NamedRuleWithOperations{
			ResourceNames: r.ResourceNames,
			RuleWithOperations: admissionregistrationv1beta1.RuleWithOperations{
				Operations: convertOperationsForResourceController(r.Operations),
				Rule: admissionregistrationv1beta1.Rule{
					APIGroups:   r.APIGroups,
					APIVersions: r.APIVersions,
					Resources:   r.Resources,
					Scope:       r.Scope,
				},
			},
		}
	}
	return result
}

func convertOperationsForResourceController(ops []admissionregistrationv1alpha1.OperationType) []admissionregistrationv1beta1.OperationType {
	result := make([]admissionregistrationv1beta1.OperationType, len(ops))
	copy(result, ops)
	return result
}

// newRestartRateLimiter backs off restarts of the same watcher from one second up to maxRestartDelay.
func newRestartRateLimiter() workqueue.TypedRateLimiter[schema.GroupVersionResource] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[schema.GroupVersionResource](time.Second, maxRestartDelay)
}
