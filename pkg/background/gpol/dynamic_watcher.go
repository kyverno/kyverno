package gpol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	watchTools "k8s.io/client-go/tools/watch"
)

type Resource struct {
	Name      string
	Namespace string
	Hash      string
	Labels    map[string]string
	Data      *unstructured.Unstructured
	// PolicyKey is the verified canonical owner used by restored legacy resources.
	PolicyKey string
	// ServerSideApply records that the generating policy uses server-side apply, so sync
	// writes to this downstream apply what the policy generated instead of replacing it.
	ServerSideApply bool
}

type WatchManager struct {
	// Shared watches and source retries belong to the leader, not an individual UR.
	ctx    context.Context //nolint:containedctx // Owns asynchronous watches/timers for one leadership term; UR contexts remain explicit.
	cancel context.CancelFunc

	// clients
	client dclient.Interface

	// mapper
	restMapper meta.RESTMapper

	// dynamicWatchers references the GVR of the generated resources to the corresponding watcher.
	dynamicWatchers map[schema.GroupVersionResource]*watcher
	// policyRefs maps the policy name to the set of generated resources.
	policyRefs map[string][]schema.GroupVersionResource
	// refCount tracks the number of policies that generates the same resource.
	refCount map[schema.GroupVersionResource]int
	// unmappedAcknowledged keeps UID-qualified acknowledged writes independently
	// of GVR discovery and watch registration until they are cached.
	unmappedAcknowledged map[string]map[types.UID]Resource
	// pendingGenerates tracks, per policy/trigger, generate writes that are being
	// applied but are not yet reflected in the metadata cache. See BeginGenerate.
	pendingGenerates map[string]*pendingGenerate
	// syncFailureCount tracks consecutive propagation failures per downstream UID,
	// used to log escalating warnings so operators can diagnose persistent drift.
	syncFailureCount map[types.UID]int
	// sourceRetries coalesces transient source-to-downstream failures and
	// re-reads the source before replaying. Nil disables scheduling in
	// minimal test fixtures that do not own a manager lifecycle.
	sourceRetries map[sourceSyncRetryKey]*sourceSyncRetry
	retryLimiter  *rate.Limiter

	log  logr.Logger
	lock sync.Mutex
}

type watcher struct {
	watcher       watch.Interface
	metadataCache map[types.UID]Resource
}

// sourceSyncRetryKey identifies a source in a particular watched GVR. Using
// the source UID prevents replay onto a deleted-and-recreated object.
type sourceSyncRetryKey struct {
	gvr        schema.GroupVersionResource
	apiVersion string
	kind       string
	namespace  string
	name       string
	uid        types.UID
}

type sourceSyncRetry struct {
	watcher  *watcher
	failures int
	timer    *time.Timer
}

func NewWatchManager(log logr.Logger, client dclient.Interface) *WatchManager {
	return NewWatchManagerWithContext(context.Background(), log, client)
}

// NewWatchManagerWithContext stops shared watches and retries when the owner ends.
// Callers without a parent lifecycle must call StopWatchers themselves.
func NewWatchManagerWithContext(parentCtx context.Context, log logr.Logger, client dclient.Interface) *WatchManager {
	restMapper, err := restmapperutils.GetRESTMapper(client)
	if err != nil || restMapper == nil {
		log.Error(err, "failed to get RESTMapper, falling back to default mapper")
		restMapper = meta.NewDefaultRESTMapper(nil)
	}
	ctx, cancel := context.WithCancel(parentCtx)
	wm := &WatchManager{
		ctx:                  ctx,
		cancel:               cancel,
		log:                  log,
		client:               client,
		restMapper:           restMapper,
		dynamicWatchers:      map[schema.GroupVersionResource]*watcher{},
		policyRefs:           map[string][]schema.GroupVersionResource{},
		refCount:             map[schema.GroupVersionResource]int{},
		pendingGenerates:     map[string]*pendingGenerate{},
		unmappedAcknowledged: map[string]map[types.UID]Resource{},
		syncFailureCount:     map[types.UID]int{},
		sourceRetries:        map[sourceSyncRetryKey]*sourceSyncRetry{},
		retryLimiter:         rate.NewLimiter(rate.Limit(5), 10),
	}
	context.AfterFunc(ctx, wm.StopWatchers)
	return wm
}

func (wm *WatchManager) lifetimeContext() context.Context {
	if wm.ctx != nil {
		return wm.ctx
	}
	return context.Background() // minimal test fixtures without a lifecycle
}

// operationContext preserves request deadlines and values while also honoring
// explicit manager shutdown, even when the caller has an independent context.
func (wm *WatchManager) operationContext(parent context.Context) (context.Context, context.CancelFunc) {
	if wm.ctx == nil {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(wm.ctx, cancel)
	if wm.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() {
		stop()
		cancel()
	}
}

// pendingGenerate is an open generate window for one policy/trigger pair.
type pendingGenerate struct {
	count int
	// skipped holds the latest event handleUpdate ignored per downstream while
	// the window was open, so it can be re-checked when the window closes.
	skipped map[types.UID]skippedUpdate
}

type skippedUpdate struct {
	gvr schema.GroupVersionResource
	obj *unstructured.Unstructured
}

// generateKey identifies a canonical policy/trigger pair. Namespace/name
// disambiguates a namespaced policy from a same-name cluster policy.
func generateKey(policyName string, triggerUID types.UID) string {
	return policyName + "/" + string(triggerUID)
}

// BeginGenerate marks a generate write for the given policy name and trigger UID
// as in flight, so handleUpdate does not revert a hash mismatch on that
// trigger's downstream while the watcher cache is catching up. The returned
// function closes the window and reverts any edit skipped inside it. It is
// ref-counted and safe to call more than once.
func (wm *WatchManager) BeginGenerate(policyName string, triggerUID types.UID) func() {
	return wm.BeginGenerateWithContext(wm.lifetimeContext(), policyName, triggerUID)
}

func (wm *WatchManager) BeginGenerateWithContext(ctx context.Context, policyName string, triggerUID types.UID) func() {
	ctx, cancel := wm.operationContext(ctx)
	key := generateKey(policyName, triggerUID)
	wm.lock.Lock()
	if wm.pendingGenerates == nil {
		wm.pendingGenerates = map[string]*pendingGenerate{}
	}
	pending := wm.pendingGenerates[key]
	if pending == nil {
		pending = &pendingGenerate{skipped: map[types.UID]skippedUpdate{}}
		wm.pendingGenerates[key] = pending
	}
	pending.count++
	wm.lock.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			defer cancel()
			wm.lock.Lock()
			defer wm.lock.Unlock()
			pending.count--
			if pending.count > 0 {
				return
			}
			if wm.pendingGenerates[key] == pending {
				delete(wm.pendingGenerates, key)
			}
			for uid, s := range pending.skipped {
				watcher, ok := wm.dynamicWatchers[s.gvr]
				if !ok {
					continue
				}
				if cached, ok := watcher.metadataCache[uid]; ok && cached.Hash != "" && cached.Hash != reportutils.CalculateResourceHash(*s.obj) {
					wm.revertDownstreamWithContext(ctx, watcher, uid, s.obj)
				}
			}
		})
	}
}

// SyncWatchers reconciles the watchers and the metadata cache with the resources
// generated by the given policy for the given trigger. It is invoked on a
// per-trigger evaluation, so stale downstream deletion is scoped to that trigger:
// resources generated by the same policy for other triggers are left untouched.
// A nil trigger matches all resources of the policy. useServerSideApply is the policy's
// setting, recorded on each downstream for the writes sync makes to it later.
func (wm *WatchManager) SyncWatchers(policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool) error {
	return wm.SyncWatchersWithContext(wm.lifetimeContext(), policyName, trigger, generatedResources, useServerSideApply)
}

func (wm *WatchManager) SyncWatchersWithContext(ctx context.Context, policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool) error {
	return wm.registerWatchers(ctx, policyName, trigger, generatedResources, useServerSideApply, true)
}

// AddWatchers tracks acknowledged partial writes without pruning resources
// which may still be desired by later, unevaluated generation expressions.
func (wm *WatchManager) AddWatchers(policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool) error {
	return wm.AddWatchersWithContext(wm.lifetimeContext(), policyName, trigger, generatedResources, useServerSideApply)
}

func (wm *WatchManager) AddWatchersWithContext(ctx context.Context, policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool) error {
	return wm.registerWatchers(ctx, policyName, trigger, generatedResources, useServerSideApply, false)
}

func (wm *WatchManager) registerWatchers(ctx context.Context, policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool, reconcile bool) error {
	ctx, cancel := wm.operationContext(ctx)
	defer cancel()
	wm.lock.Lock()
	defer wm.lock.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := wm.lifetimeContext().Err(); err != nil {
		return err
	}
	logger := wm.log
	// Keep the original references separate from newly registered ones: only
	// a full successful reconciliation may prune GVRs that are no longer desired.
	// rememberGVR below persists new references immediately, including when a
	// later resource mapping or watch setup fails.
	oldGVRs := append([]schema.GroupVersionResource(nil), wm.policyRefs[policyName]...)
	// Retain every acknowledged UID first: RESTMapping can fail at any
	// position, so later objects must not disappear when iteration aborts.
	if wm.unmappedAcknowledged == nil {
		wm.unmappedAcknowledged = make(map[string]map[types.UID]Resource)
	}
	if wm.unmappedAcknowledged[policyName] == nil {
		wm.unmappedAcknowledged[policyName] = make(map[types.UID]Resource)
	}
	for _, res := range generatedResources {
		if res == nil || res.GetUID() == "" {
			continue
		}
		wm.unmappedAcknowledged[policyName][res.GetUID()] = Resource{
			Name: res.GetName(), Namespace: res.GetNamespace(),
			Labels: res.GetLabels(), Data: res, PolicyKey: policyName,
		}
	}
	// Persist the GVR reference as soon as an acknowledged downstream is
	// cached. A later RESTMapping/watch error must not make that first
	// registration invisible to policy-deletion cleanup.
	rememberGVR := func(gvr schema.GroupVersionResource) {
		for _, existing := range wm.policyRefs[policyName] {
			if existing == gvr {
				return
			}
		}
		wm.policyRefs[policyName] = append(wm.policyRefs[policyName], gvr)
		wm.refCount[gvr]++
	}
	newGVRs := make(map[schema.GroupVersionResource]bool)
	// A served-version change may use a different GVR for the same
	// Kubernetes object. Never delete a UID that is still desired.
	desiredUIDs := make(map[types.UID]struct{}, len(generatedResources))
	for _, resource := range generatedResources {
		if resource.GetUID() != "" {
			desiredUIDs[resource.GetUID()] = struct{}{}
		}
	}
	if !reconcile {
		// Retain existing GVR ownership and watcher caches for an incomplete
		// evaluation. Repeated partial retries must not double-count refs.
		for _, gvr := range wm.policyRefs[policyName] {
			newGVRs[gvr] = true
		}
	}
	// start a new watcher for each generated resource
	for _, resource := range generatedResources {
		gvk := resource.GroupVersionKind()
		mapping, err := wm.restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return fmt.Errorf("failed to map gvk to gvr %s (%v)", gvk, err)
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		gvr := mapping.Resource
		logger.V(2).Info("processing generated resource", "gvr", gvr, "name", resource.GetName())
		newGVRs[gvr] = true

		// if an entry for this GVR exists, update cache and ensure the watcher is running
		if existing := wm.dynamicWatchers[gvr]; existing != nil {
			existing.metadataCache[resource.GetUID()] = Resource{
				Name:            resource.GetName(),
				Namespace:       resource.GetNamespace(),
				Labels:          resource.GetLabels(),
				Hash:            reportutils.CalculateResourceHash(*resource),
				Data:            resource,
				ServerSideApply: useServerSideApply,
				PolicyKey:       policyName,
			}
			rememberGVR(gvr)
			delete(wm.unmappedAcknowledged[policyName], resource.GetUID())
			if existing.watcher != nil {
				logger.V(2).Info("watcher already exists for GVR", "gvr", gvr)
				continue
			}
			logger.V(2).Info("restarting watcher for GVR", "gvr", gvr)
			w, err := wm.startWatcherWithCache(resource, gvr, existing.metadataCache)
			if err != nil {
				return err
			}
			wm.dynamicWatchers[gvr] = w
			continue
		}

		// Cache an acknowledged write *before* starting the watch. A watch
		// setup error must not make it invisible to same-process cleanup.
		metadataCache := map[types.UID]Resource{
			resource.GetUID(): {
				Name:            resource.GetName(),
				Namespace:       resource.GetNamespace(),
				Labels:          resource.GetLabels(),
				Hash:            reportutils.CalculateResourceHash(*resource),
				Data:            resource,
				ServerSideApply: useServerSideApply,
				PolicyKey:       policyName,
			},
		}
		wm.dynamicWatchers[gvr] = &watcher{metadataCache: metadataCache}
		rememberGVR(gvr)
		delete(wm.unmappedAcknowledged[policyName], resource.GetUID())
		w, err := wm.startWatcherWithCache(resource, gvr, metadataCache)
		if err != nil {
			return err
		}
		wm.dynamicWatchers[gvr] = w
	}

	// New GVRs were already counted when their cache entries were registered.
	// Re-counting here would double-count the same policy's ownership.

	// process old watchers that are not in the new gvr list.
	// it means that this trigger's evaluation no longer generates those resources.
	for _, oldGVR := range oldGVRs {
		if _, found := newGVRs[oldGVR]; !found {
			// delete the old resources generated by this policy for this trigger
			if oldWatcher, exists := wm.dynamicWatchers[oldGVR]; exists {
				var uidsToDelete []types.UID
				for uid, resource := range oldWatcher.metadataCache {
					// identify resources managed by this specific policy and trigger via labels
					if !matchesResourcePolicy(resource, policyName) {
						continue
					}
					if trigger != nil && resource.Labels[common.GenerateTriggerUIDLabel] != string(trigger.UID) {
						continue
					}
					if _, desired := desiredUIDs[uid]; desired {
						// Same object, now served via another API version.
						// Drop only the obsolete cache entry, not the object.
						delete(oldWatcher.metadataCache, uid)
						continue
					}
					uidsToDelete = append(uidsToDelete, uid)
				}

				for _, uid := range uidsToDelete {
					wm.deleteCachedDownstreamWithContext(ctx, logger, oldWatcher, uid, oldWatcher.metadataCache[uid])
				}

				// other triggers of this policy may still own resources of this GVR:
				// keep the watcher, the ref count and the policy reference in that case
				stillReferenced := false
				for _, resource := range oldWatcher.metadataCache {
					if matchesResourcePolicy(resource, policyName) {
						stillReferenced = true
						break
					}
				}
				if stillReferenced {
					newGVRs[oldGVR] = true
					continue
				}
			}
			if _, counted := wm.refCount[oldGVR]; counted {
				wm.refCount[oldGVR]--
			}
			// stop the watcher if no other policy is using it
			if wm.refCount[oldGVR] <= 0 {
				if oldWatcher, exists := wm.dynamicWatchers[oldGVR]; exists {
					if oldWatcher.watcher != nil {
						oldWatcher.watcher.Stop()
					}
					delete(wm.dynamicWatchers, oldGVR)
					wm.clearSourceRetriesForWatcher(oldGVR, oldWatcher)
				}
				delete(wm.refCount, oldGVR)
			}
		}
	}
	// update the policyRefs with the new GVRs
	wm.policyRefs[policyName] = make([]schema.GroupVersionResource, 0, len(newGVRs))
	for gvr := range newGVRs {
		wm.policyRefs[policyName] = append(wm.policyRefs[policyName], gvr)
	}
	return ctx.Err()
}

// GetDownstreams retrieves all downstream resources generated by a specific policy.
func (wm *WatchManager) GetDownstreams(policyName string) []*unstructured.Unstructured {
	wm.lock.Lock()
	defer wm.lock.Unlock()

	logger := wm.log.WithValues("policyName", policyName)
	logger.V(4).Info("getting downstream resources for policy")

	var downstreams []*unstructured.Unstructured
	if gvrList, exists := wm.policyRefs[policyName]; exists {
		for _, gvr := range gvrList {
			watcher, watcherExists := wm.dynamicWatchers[gvr]
			if !watcherExists {
				continue
			}

			for _, resource := range watcher.metadataCache {
				// identify resources managed by this specific policy via a label
				if matchesResourcePolicy(resource, policyName) {
					// InvalidateDownstreams blanks the hash and leaves the entry so a
					// later delete can still find it. It is not a live trigger.
					if resource.Hash == "" {
						continue
					}
					logger.V(4).Info("found downstream resource", "kind", resource.Data.GetKind(), "name", resource.Name, "namespace", resource.Namespace)
					// create a copy of the resource to avoid modifying the original one
					downstream := resource.Data.DeepCopy()
					downstreams = append(downstreams, downstream)
				}
			}
		}
	} else {
		logger.V(4).Info("no watchers found for policy")
	}
	return downstreams
}

// DeleteDownstreams deletes all downstream resources generated by a policy when the trigger resource is deleted.
// It will not stop the watchers, but will delete the generated resources and remove them from the metadata cache.
func (wm *WatchManager) DeleteDownstreams(policyName string, trigger *kyverno.ResourceSpec) {
	wm.DeleteDownstreamsWithContext(wm.lifetimeContext(), policyName, trigger)
}

func (wm *WatchManager) DeleteDownstreamsWithContext(ctx context.Context, policyName string, trigger *kyverno.ResourceSpec) {
	ctx, cancel := wm.operationContext(ctx)
	defer cancel()
	wm.lock.Lock()
	defer wm.lock.Unlock()

	logger := wm.log.WithValues("policyName", policyName)
	logger.V(2).Info("deleting downstream resources for policy")

	wm.walkDownstreams(policyName, trigger, func(watcher *watcher, uid types.UID, res Resource) {
		wm.deleteCachedDownstreamWithContext(ctx, logger, watcher, uid, res)
	})

	// REST discovery may fail after a successful downstream write. Such
	// acknowledged resources have no watcher GVR, so trigger deletion must
	// clean them up from the independent UID-qualified tracking map.
	if pending := wm.unmappedAcknowledged[policyName]; pending != nil {
		for uid, res := range pending {
			if !matchesResourcePolicy(res, policyName) {
				continue
			}
			if trigger != nil && res.Labels[common.GenerateTriggerUIDLabel] != string(trigger.UID) {
				continue
			}
			// Mirror mapped trigger deletion: use the recorded UID to guard
			// against deleting a same-name replacement in the API server.
			if err := wm.deleteResourceWithContext(ctx, res, uid); err != nil && !apierrors.IsNotFound(err) {
				logger.Error(err, "failed to delete unmapped downstream", "name", res.Name, "namespace", res.Namespace)
				continue // keep this acknowledgement for a later retry
			}
			delete(pending, uid)
		}
		if len(pending) == 0 {
			delete(wm.unmappedAcknowledged, policyName)
		}
	}
}

// InvalidateDownstreams invalidates all downstream resources generated by a policy from the metadata cache without
// deleting the actual resources. Invalidated resources are not restored after an update or a deletion.
// This is used when the policy is updated to generate different resources to avoid
// restoring stale resources from the cache.
func (wm *WatchManager) InvalidateDownstreams(policyName string, trigger *kyverno.ResourceSpec) {
	wm.lock.Lock()
	defer wm.lock.Unlock()

	logger := wm.log.WithValues("policyName", policyName)
	logger.V(2).Info("invalidating downstream resources for policy from metadata cache")

	wm.walkDownstreams(policyName, trigger, func(watcher *watcher, uid types.UID, res Resource) {
		logger.V(4).Info("invalidating downstream resource from metadata cache", "kind", res.Data.GetKind(), "name", res.Name, "namespace", res.Namespace)
		// Setting the hash to an empty string indicates that the resource is no longer valid and should not be restored from the cache.
		// We keep it in the cache so that we can delete it later if it is no longer part of the policy's downstream resources.
		res.Hash = ""
		watcher.metadataCache[uid] = res
	})
}

// SuppressDownstreamRecreation prevents a stale acknowledged downstream from
// being recreated by a watch delete event while UID-preconditioned cleanup runs.
// Failed deletes retain an invalidated cache record for a later retry.
func (wm *WatchManager) SuppressDownstreamRecreation(policyKey string, uid types.UID) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	for _, gvr := range wm.policyRefs[policyKey] {
		if w := wm.dynamicWatchers[gvr]; w != nil {
			if res, found := w.metadataCache[uid]; found && matchesResourcePolicy(res, policyKey) {
				res.Hash = ""
				w.metadataCache[uid] = res
			}
		}
	}
}

// ForgetDownstreamUID removes only a verified, obsolete cached identity after
// its server-side deletion succeeds (or the API confirms it is already gone).
func (wm *WatchManager) ForgetDownstreamUID(policyKey string, uid types.UID) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	if pending := wm.unmappedAcknowledged[policyKey]; pending != nil {
		delete(pending, uid)
		if len(pending) == 0 {
			delete(wm.unmappedAcknowledged, policyKey)
		}
	}
	refs := wm.policyRefs[policyKey]
	keptRefs := make([]schema.GroupVersionResource, 0, len(refs))
	for _, gvr := range refs {
		w := wm.dynamicWatchers[gvr]
		if w == nil {
			keptRefs = append(keptRefs, gvr)
			continue
		}
		if res, found := w.metadataCache[uid]; found && matchesResourcePolicy(res, policyKey) {
			delete(w.metadataCache, uid)
		}
		// Other triggers and siblings of this policy can still require
		// this GVR. Keep the watch until its final policy reference ends.
		stillOwned := false
		for _, res := range w.metadataCache {
			if matchesResourcePolicy(res, policyKey) {
				stillOwned = true
				break
			}
		}
		if stillOwned {
			keptRefs = append(keptRefs, gvr)
			continue
		}
		if wm.refCount[gvr] > 0 {
			wm.refCount[gvr]--
		}
		if wm.refCount[gvr] == 0 {
			if w.watcher != nil {
				w.watcher.Stop()
			}
			delete(wm.dynamicWatchers, gvr)
			delete(wm.refCount, gvr)
		}
	}
	if len(keptRefs) == 0 {
		delete(wm.policyRefs, policyKey)
	} else {
		wm.policyRefs[policyKey] = keptRefs
	}
}

func (wm *WatchManager) walkDownstreams(policyName string, trigger *kyverno.ResourceSpec, walkFunc func(watcher *watcher, uid types.UID, res Resource)) {
	if gvrList, exists := wm.policyRefs[policyName]; exists {
		for _, gvr := range gvrList {
			watcher, watcherExists := wm.dynamicWatchers[gvr]
			if !watcherExists {
				continue
			}

			var uids []types.UID
			for uid, resource := range watcher.metadataCache {
				// identify resources managed by this specific policy via a label
				if matchesResourcePolicy(resource, policyName) {
					if trigger == nil || resource.Labels[common.GenerateTriggerUIDLabel] == string(trigger.UID) {
						uids = append(uids, uid)
					}
				}
			}

			for _, uid := range uids {
				walkFunc(watcher, uid, watcher.metadataCache[uid])
			}
		}
	}
}

// CleanupStaleDownstreams deletes downstream resources that were previously
// generated by the given policy for the given trigger but are no longer part
// of the desired set of generated resources. It is used on trigger updates
// with synchronization enabled, so that resources removed from the desired
// set are cleaned up without deleting and recreating the ones still desired.
func (wm *WatchManager) CleanupStaleDownstreams(policyName string, trigger *kyverno.ResourceSpec, desired []*unstructured.Unstructured) {
	wm.CleanupStaleDownstreamsWithContext(wm.lifetimeContext(), policyName, trigger, desired)
}

func (wm *WatchManager) CleanupStaleDownstreamsWithContext(ctx context.Context, policyName string, trigger *kyverno.ResourceSpec, desired []*unstructured.Unstructured) {
	ctx, cancel := wm.operationContext(ctx)
	defer cancel()
	wm.lock.Lock()
	defer wm.lock.Unlock()

	logger := wm.log.WithValues("policyName", policyName)
	desiredKeys := make(map[string]struct{}, len(desired))
	for _, res := range desired {
		desiredKeys[downstreamKey(res.GroupVersionKind(), res.GetNamespace(), res.GetName())] = struct{}{}
	}
	for _, gvr := range wm.policyRefs[policyName] {
		watcher, exists := wm.dynamicWatchers[gvr]
		if !exists {
			continue
		}
		var uidsToDelete []types.UID
		for uid, resource := range watcher.metadataCache {
			// identify resources managed by this specific policy and trigger via labels
			if !matchesResourcePolicy(resource, policyName) {
				continue
			}
			if trigger != nil && resource.Labels[common.GenerateTriggerUIDLabel] != string(trigger.UID) {
				continue
			}
			if _, ok := desiredKeys[downstreamKey(resource.Data.GroupVersionKind(), resource.Namespace, resource.Name)]; !ok {
				uidsToDelete = append(uidsToDelete, uid)
			}
		}
		for _, uid := range uidsToDelete {
			wm.deleteCachedDownstreamWithContext(ctx, logger, watcher, uid, watcher.metadataCache[uid])
		}
	}
}

// matchesResourcePolicy prefers the verified owner from watcher registration,
// which also makes restored pre-scope-label downstreams safe to track.
func matchesResourcePolicy(resource Resource, policyKey string) bool {
	if resource.PolicyKey != "" {
		return resource.PolicyKey == policyKey
	}
	return matchesPolicyKey(resource.Labels, policyKey)
}

// matchesPolicyKey requires explicit scope from CEL labels; an unmarked
// namespaced-trigger resource remains ambiguous until verified by the
// controller and registered with its canonical policy key.
func matchesPolicyKey(resourceLabels map[string]string, policyKey string) bool {
	policyNamespace, policyName, err := cache.SplitMetaNamespaceKey(policyKey)
	if err != nil || resourceLabels[common.GeneratePolicyLabel] != policyName {
		return false
	}
	if scope, marked := resourceLabels[common.GeneratePolicyScopeLabel]; marked {
		if policyNamespace == "" {
			return scope == common.GeneratePolicyScopeCluster
		}
		return scope == common.GeneratePolicyScopeNamespaced &&
			common.MatchesPolicyTriggerNamespace(resourceLabels, policyNamespace)
	}
	// Historical objects without an explicit scope cannot safely be
	// attributed to either policy when a namespaced trigger is involved.
	// Fail closed rather than risk deleting another policy's downstream.
	if resourceLabels[common.GenerateTriggerNSLabel] != "" {
		return false
	}
	// An unmarked Namespace-triggered downstream could also belong to a
	// namespaced policy. Do not infer ownership without verification.
	return policyNamespace == "" && resourceLabels[common.GenerateTriggerKindLabel] != "Namespace"
}

func downstreamKey(gvk schema.GroupVersionKind, namespace, name string) string {
	return gvk.GroupKind().String() + "/" + namespace + "/" + name
}

// deleteResourceWithUID prevents a stale cache from deleting a replacement
// with the same name. Kubernetes enforces the UID precondition atomically.
func (wm *WatchManager) deleteResourceWithUID(res Resource, uid types.UID) error {
	return wm.deleteResourceWithContext(wm.lifetimeContext(), res, uid)
}

func (wm *WatchManager) deleteResourceWithContext(ctx context.Context, res Resource, uid types.UID) error {
	options := metav1.DeleteOptions{}
	if uid != "" {
		options.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	return wm.client.DeleteResource(ctx, res.Data.GetAPIVersion(), res.Data.GetKind(), res.Namespace, res.Name, false, options)
}

// deleteCachedDownstream deletes one generated object and drops its cache entry
// when the delete succeeds or the object is already gone. Any other error keeps
// the entry so a later pass can retry.
func (wm *WatchManager) deleteCachedDownstream(logger logr.Logger, watcher *watcher, uid types.UID, res Resource) {
	wm.deleteCachedDownstreamWithContext(wm.lifetimeContext(), logger, watcher, uid, res)
}

func (wm *WatchManager) deleteCachedDownstreamWithContext(ctx context.Context, logger logr.Logger, watcher *watcher, uid types.UID, res Resource) {
	logger.V(4).Info("deleting downstream resource", "kind", res.Data.GetKind(), "name", res.Name, "namespace", res.Namespace)
	err := wm.deleteResourceWithContext(ctx, res, uid)
	if err != nil && !apierrors.IsNotFound(err) {
		logger.Error(err, "failed to delete downstream resource", "name", res.Name, "namespace", res.Namespace)
		return
	}
	if apierrors.IsNotFound(err) {
		logger.V(4).Info("downstream resource already gone", "name", res.Name, "namespace", res.Namespace)
	} else {
		logger.V(4).Info("downstream resource deleted", "name", res.Name, "namespace", res.Namespace)
	}
	delete(watcher.metadataCache, uid)
	delete(wm.syncFailureCount, uid)
}

// namespaceMissing reports whether namespace has been deleted. A cluster scoped
// downstream has no namespace, so a failed recreate keeps its cache entry.
func (wm *WatchManager) namespaceMissing(namespace string) bool {
	if namespace == "" {
		return false
	}
	_, err := wm.client.GetResource(wm.lifetimeContext(), "v1", "Namespace", "", namespace)
	return apierrors.IsNotFound(err)
}

// RemoveWatchersForPolicy removes all downstream resources and watchers for a given policy name.
func (wm *WatchManager) RemoveWatchersForPolicy(policyName string, deleteDownstream bool) {
	wm.lock.Lock()
	defer wm.lock.Unlock()

	logger := wm.log.WithValues("policyName", policyName)
	logger.V(2).Info("removing policy resources and watchers")

	// An acknowledged resource can lack a GVR when REST discovery failed.
	// Policy deletion still has enough API version, kind, name and UID to
	// attempt a safe delete without relying on an active watcher.
	if pending := wm.unmappedAcknowledged[policyName]; pending != nil {
		for uid, res := range pending {
			if deleteDownstream {
				if _, cloned := res.Labels[common.GenerateSourceUIDLabel]; !cloned {
					err := wm.deleteResourceWithUID(res, uid)
					if err != nil && !apierrors.IsNotFound(err) {
						logger.Error(err, "failed to delete unmapped acknowledged downstream", "name", res.Name)
						continue
					}
				}
			}
			delete(pending, uid)
		}
		if len(pending) == 0 {
			delete(wm.unmappedAcknowledged, policyName)
		}
	}
	if gvrList, exists := wm.policyRefs[policyName]; exists {
		for _, gvr := range gvrList {
			logger := logger.WithValues("gvr", gvr)
			watcher, watcherExists := wm.dynamicWatchers[gvr]
			if watcherExists {
				var uidsToDelete []types.UID
				for uid, resource := range watcher.metadataCache {
					// identify resources managed by this specific policy via a label
					if matchesResourcePolicy(resource, policyName) {
						uidsToDelete = append(uidsToDelete, uid)
					}
				}

				for _, uid := range uidsToDelete {
					res := watcher.metadataCache[uid]
					// delete the downstream if the policy is deleted and it is the only source that generated it.
					if deleteDownstream {
						if _, exists := res.Labels[common.GenerateSourceUIDLabel]; !exists {
							logger.V(4).Info("deleting downstream resource", "kind", res.Data.GetKind(), "name", res.Name, "namespace", res.Namespace)
							err := wm.deleteResourceWithUID(res, uid)
							if err != nil {
								logger.Error(err, "failed to delete downstream resource", "name", res.Name, "namespace", res.Namespace)
							} else {
								logger.V(4).Info("downstream resource deleted", "name", res.Name, "namespace", res.Namespace)
							}
						}
					}
					// remove the resource and any obsolete retry diagnostics
					delete(watcher.metadataCache, uid)
					delete(wm.syncFailureCount, uid)
				}
			}

			// decrement ref count and stop watcher if no longer needed
			if _, counted := wm.refCount[gvr]; counted {
				wm.refCount[gvr]--
			}
			if wm.refCount[gvr] <= 0 {
				if watcherExists {
					logger.V(3).Info("stopping watcher as it has no more references")
					if watcher.watcher != nil {
						watcher.watcher.Stop()
					}
					delete(wm.dynamicWatchers, gvr)
					wm.clearSourceRetriesForWatcher(gvr, watcher)
				}
				delete(wm.refCount, gvr)
			}
		}
		// Clean up the policy reference
		delete(wm.policyRefs, policyName)
	} else {
		logger.V(4).Info("no watchers found for policy")
	}
}

// StopWatchers stops all dynamic watchers and clears the internal state.
func (wm *WatchManager) StopWatchers() {
	// Cancel before taking the lock: event processing may hold it during an API call.
	if wm.cancel != nil {
		wm.cancel()
	}
	wm.lock.Lock()
	defer wm.lock.Unlock()
	for _, watcher := range wm.dynamicWatchers {
		if watcher.watcher != nil {
			watcher.watcher.Stop()
		}
	}
	wm.dynamicWatchers = map[schema.GroupVersionResource]*watcher{}
	wm.policyRefs = map[string][]schema.GroupVersionResource{}
	wm.refCount = map[schema.GroupVersionResource]int{}
	wm.unmappedAcknowledged = map[string]map[types.UID]Resource{}
	wm.syncFailureCount = map[types.UID]int{}
	for _, retry := range wm.sourceRetries {
		if retry.timer != nil {
			retry.timer.Stop()
		}
	}
	wm.sourceRetries = nil
}

func (wm *WatchManager) startWatcherWithCache(resource *unstructured.Unstructured, gvr schema.GroupVersionResource, metadataCache map[types.UID]Resource) (*watcher, error) {
	if metadataCache == nil {
		metadataCache = map[types.UID]Resource{}
	}
	metadataCache[resource.GetUID()] = Resource{
		Name:      resource.GetName(),
		Namespace: resource.GetNamespace(),
		Labels:    resource.GetLabels(),
		Hash:      reportutils.CalculateResourceHash(*resource),
		Data:      resource,
		// keep the setting SyncWatchers recorded when it restarts a watcher with this cache
		ServerSideApply: metadataCache[resource.GetUID()].ServerSideApply,
		PolicyKey:       metadataCache[resource.GetUID()].PolicyKey,
	}
	resourceVersion := resource.GetResourceVersion()
	logger := wm.log.WithValues("resourceVersion", resourceVersion)
	logger.V(2).Info("start watcher ...")
	watchFunc := func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
		logger.V(3).Info("creating watcher...")
		watch, err := wm.client.GetDynamicInterface().Resource(gvr).Watch(ctx, options)
		if err != nil {
			logger.Error(err, "failed to watch")
		}
		return watch, err
	}
	// RetryWatcher establishes the connection asynchronously and owns its cancellation.
	// Shared watches outlive URs but end with the leader; Stop also cancels pending HTTP requests.
	watchInterface, err := watchTools.NewRetryWatcherWithContext(wm.lifetimeContext(), resourceVersion, &cache.ListWatch{WatchFuncWithContext: watchFunc})
	if err != nil {
		logger.Error(err, "failed to create watcher")
		return nil, err
	} else {
		w := &watcher{
			watcher:       watchInterface,
			metadataCache: metadataCache,
		}
		go func(gvr schema.GroupVersionResource, thisWatcher *watcher) {
			defer func() {
				logger.V(2).Info("watcher stopped")
				wm.lock.Lock()
				defer wm.lock.Unlock()
				if wm.dynamicWatchers[gvr] == thisWatcher {
					thisWatcher.watcher = nil
				}
			}()
			for event := range watchInterface.ResultChan() {
				switch event.Type {
				case watch.Added:
					wm.handleAdd(event.Object.(*unstructured.Unstructured), gvr)
				case watch.Modified:
					wm.handleUpdate(event.Object.(*unstructured.Unstructured), gvr)
				case watch.Deleted:
					wm.handleDelete(event.Object.(*unstructured.Unstructured), gvr)
				case watch.Error:
					logger.Error(errors.New("watch error event received"), "watch error event received", "event", event.Object)
				}
			}
		}(gvr, w)
		return w, nil
	}
}

func (wm *WatchManager) handleAdd(obj *unstructured.Unstructured, gvr schema.GroupVersionResource) {
	wm.log.V(4).Info("Resource added", "name", obj.GetName(), "namespace", obj.GetNamespace())
}

func (wm *WatchManager) handleUpdate(obj *unstructured.Unstructured, gvr schema.GroupVersionResource) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	// Waiting for another source must not consume this event's API budget.
	ctx, cancel := context.WithTimeout(wm.lifetimeContext(), 30*time.Second)
	defer cancel()
	wm.handleUpdateLocked(ctx, obj, gvr, nil)
}

// expectedRetry identifies a delayed replay. Validate it under the same lock as
// propagation so a newer event or watcher replacement cannot be overwritten.
func (wm *WatchManager) handleUpdateWithContext(ctx context.Context, obj *unstructured.Unstructured, gvr schema.GroupVersionResource, expectedRetry *sourceSyncRetry) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	wm.handleUpdateLocked(ctx, obj, gvr, expectedRetry)
}

// handleUpdateLocked requires wm.lock to cover event identity checks and writes.
func (wm *WatchManager) handleUpdateLocked(ctx context.Context, obj *unstructured.Unstructured, gvr schema.GroupVersionResource, expectedRetry *sourceSyncRetry) {
	if ctx.Err() != nil {
		// Explicit-context callers and retries can expire waiting for the lock.
		// Retain source work, but never replay downstream drift as a source event.
		if expectedRetry == nil {
			if w := wm.dynamicWatchers[gvr]; w != nil {
				if _, downstream := w.metadataCache[obj.GetUID()]; !downstream {
					wm.clearSourceSyncRetry(sourceSyncKey(obj, gvr))
					wm.scheduleSourceSyncRetry(obj, gvr)
				}
			}
		} else if wm.sourceRetries[sourceSyncKey(obj, gvr)] == expectedRetry && wm.dynamicWatchers[gvr] == expectedRetry.watcher {
			wm.scheduleSourceSyncRetryKey(sourceSyncKey(obj, gvr))
		}
		return
	}

	wm.log.V(4).Info("Resource updated", "name", obj.GetName(), "namespace", obj.GetNamespace())
	watcher, exists := wm.dynamicWatchers[gvr]
	if expectedRetry != nil && (watcher != expectedRetry.watcher || wm.sourceRetries[sourceSyncKey(obj, gvr)] != expectedRetry) {
		return
	}
	if exists {
		uid := obj.GetUID()
		// the metadata cache is used to track the generated resources.
		// if the resource is not in the cache, it means it is one of the following:
		// - it is the source resource with sync enabled, and we need to update the downstream resources.
		// - it is the source resource with sync disabled, and we do nothing.
		// - it is the downstream resource with sync disabled, and we do nothing.
		if _, ok := watcher.metadataCache[uid]; !ok {
			if expectedRetry == nil {
				// A fresh watch event supersedes any in-flight replay, even if this write fails.
				wm.clearSourceSyncRetry(sourceSyncKey(obj, gvr))
			}
			source := obj.DeepCopy()
			// clean up parameters that shouldn't be copied
			source.SetUID("")
			source.SetSelfLink("")
			source.SetCreationTimestamp(metav1.Time{})
			source.SetManagedFields(nil)
			source.SetResourceVersion("")
			// fetch downstreams that have the source UID label.
			sourceLabel := map[string]string{
				common.GenerateSourceUIDLabel: string(uid),
			}
			selector := &metav1.LabelSelector{MatchLabels: sourceLabel}
			downstreams, err := wm.client.ListResource(ctx, obj.GetAPIVersion(), obj.GetKind(), "", selector)
			if err != nil {
				wm.log.Error(err, "failed to list downstream resources")
				wm.scheduleSourceSyncRetry(obj, gvr)
				// A list failure does not return items; do not dereference nil.
				return
			}
			anyFailed := false
			for _, downstream := range downstreams.Items {
				// if the downstream doesn't exist in the metadata cache, it means sync is disabled.
				cached, exists := watcher.metadataCache[downstream.GetUID()]
				if !exists {
					continue
				}
				// update the downstream resources with the source information. Copy the source for
				// each downstream, since the metadata set below differs per downstream.
				newResource := source.DeepCopy()
				newResource.SetName(downstream.GetName())
				newResource.SetNamespace(downstream.GetNamespace())
				newResource.SetKind(downstream.GetKind())
				newResource.SetAPIVersion(downstream.GetAPIVersion())
				newResource.SetLabels(downstream.GetLabels())
				// The content comes from the source, whose resourceVersion means nothing for the
				// downstream, so carry the downstream's own. Custom resources reject an update that
				// has no resourceVersion, which used to leave every CRD downstream unsynced.
				newResource.SetResourceVersion(downstream.GetResourceVersion())
				newResource.SetOwnerReferences(downstreamOwnerReferences(obj, &downstream))
				written, err := wm.propagateToDownstreamWithContext(ctx, cached.ServerSideApply, &downstream, newResource)
				if err != nil {
					anyFailed = true
					wm.trackSyncFailure(downstream.GetUID(), downstream.GetName(), downstream.GetNamespace(), err)
				} else {
					wm.clearSyncFailure(downstream.GetUID())
					wm.log.V(4).Info("downstream resource updated", "name", downstream.GetName(), "namespace", downstream.GetNamespace())
					hash := reportutils.CalculateResourceHash(*newResource)
					if cached.ServerSideApply && written != nil {
						// the apply keeps what other managers own on the downstream, so track the
						// object it returned rather than the source content alone
						hash = reportutils.CalculateResourceHash(*written)
					}
					// update the metadata cache for the downstream resource
					watcher.metadataCache[downstream.GetUID()] = Resource{
						Name:            downstream.GetName(),
						Namespace:       downstream.GetNamespace(),
						Labels:          downstream.GetLabels(),
						Hash:            hash,
						Data:            newResource,
						ServerSideApply: cached.ServerSideApply,
						PolicyKey:       cached.PolicyKey,
					}
					wm.log.V(4).Info("resource metadata updated", "name", downstream.GetName(), "namespace", downstream.GetNamespace(), "hash", hash)
				}
			}
			if anyFailed {
				wm.scheduleSourceSyncRetry(obj, gvr)
			} else {
				wm.clearSourceSyncRetry(sourceSyncKey(obj, gvr))
			}
		} else {
			// if the resource is already in the cache, then it is the downstream resource that has been updated and it is sync enabled.
			hash := watcher.metadataCache[uid].Hash
			// if the cached resource has not been invalidated and is different from the hash of the resource,
			// then we need to revert the downstream resource as it means that it has been updated by the user.
			if hash != "" && hash != reportutils.CalculateResourceHash(*obj) {
				cached := watcher.metadataCache[uid]
				cachedLabels := cached.Labels
				policyKey := cached.PolicyKey
				if policyKey == "" {
					policyKey = cachedLabels[common.GeneratePolicyLabel]
				}
				key := generateKey(policyKey, types.UID(cachedLabels[common.GenerateTriggerUIDLabel]))
				if pending := wm.pendingGenerates[key]; pending != nil {
					// Likely Kyverno's own write racing the cache refresh (see
					// BeginGenerate); re-checked when the window closes.
					pending.skipped[uid] = skippedUpdate{gvr: gvr, obj: obj.DeepCopy()}
					wm.log.V(4).Info("downstream resource changed while its own generate write is in flight, skipping revert", "name", obj.GetName(), "namespace", obj.GetNamespace())
					return
				}
				wm.revertDownstreamWithContext(ctx, watcher, uid, obj)
			}
		}
	}
}

// trackSyncFailure increments the consecutive failure count for a downstream UID
// and logs at increasing severity so operators notice persistent drift. The caller
// must hold wm.lock.
func (wm *WatchManager) trackSyncFailure(uid types.UID, name, namespace string, err error) {
	if wm.syncFailureCount == nil {
		wm.syncFailureCount = map[types.UID]int{}
	}
	wm.syncFailureCount[uid]++
	count := wm.syncFailureCount[uid]
	if count <= 3 {
		wm.log.Error(err, "failed to propagate source change to downstream resource",
			"uid", uid, "name", name, "namespace", namespace, "consecutiveFailures", count)
	} else {
		// Escalate: persistent failure likely indicates a systemic issue
		// (RBAC, quota, webhook blocking updates, etc.)
		wm.log.Error(err, "PERSISTENT sync failure: downstream resource is drifted from source",
			"uid", uid, "name", name, "namespace", namespace, "consecutiveFailures", count,
			"hint", "check RBAC permissions, resource quotas, and validating webhooks that may block Kyverno's updates")
	}
}

// clearSyncFailure resets the failure counter after a successful propagation. The
// caller must hold wm.lock.
func (wm *WatchManager) clearSyncFailure(uid types.UID) {
	if wm.syncFailureCount == nil {
		return
	}
	if prev, ok := wm.syncFailureCount[uid]; ok && prev > 0 {
		wm.log.V(2).Info("downstream sync recovered after previous failures",
			"uid", uid, "previousFailures", prev)
	}
	delete(wm.syncFailureCount, uid)
}

// sourceSyncKey records enough identity to re-fetch the latest persisted
// source rather than replaying a potentially stale informer event.
func sourceSyncKey(source *unstructured.Unstructured, gvr schema.GroupVersionResource) sourceSyncRetryKey {
	return sourceSyncRetryKey{
		gvr:        gvr,
		apiVersion: source.GetAPIVersion(),
		kind:       source.GetKind(),
		namespace:  source.GetNamespace(),
		name:       source.GetName(),
		uid:        source.GetUID(),
	}
}

// The following retry helpers must be called with wm.lock held, except for
// retrySourceSync which acquires the lock itself.
func (wm *WatchManager) clearSourceSyncRetry(key sourceSyncRetryKey) {
	if retry := wm.sourceRetries[key]; retry != nil {
		if retry.timer != nil {
			retry.timer.Stop()
		}
		delete(wm.sourceRetries, key)
	}
}

func (wm *WatchManager) clearSourceRetriesForWatcher(gvr schema.GroupVersionResource, stopped *watcher) {
	for key, retry := range wm.sourceRetries {
		if key.gvr == gvr && retry.watcher == stopped {
			wm.clearSourceSyncRetry(key)
		}
	}
}

func (wm *WatchManager) scheduleSourceSyncRetry(source *unstructured.Unstructured, gvr schema.GroupVersionResource) {
	wm.scheduleSourceSyncRetryKey(sourceSyncKey(source, gvr))
}

func (wm *WatchManager) scheduleSourceSyncRetryKey(key sourceSyncRetryKey) {
	// Minimal test fixtures without a manager lifecycle do not schedule
	// asynchronous writes. Production managers initialize this map.
	if wm.lifetimeContext().Err() != nil || wm.sourceRetries == nil || key.uid == "" || key.name == "" {
		return
	}
	active := wm.dynamicWatchers[key.gvr]
	if active == nil {
		return
	}
	retry := wm.sourceRetries[key]
	if retry != nil && retry.timer != nil {
		return // coalesce multiple downstream failures for the same source
	}
	if retry == nil || retry.watcher != active {
		retry = &sourceSyncRetry{watcher: active}
		wm.sourceRetries[key] = retry
	}
	retry.failures++
	// 500ms, 1s, 2s, ..., 30s capped, with jitter.
	shift := retry.failures - 1
	if shift > 6 {
		shift = 6
	}
	delay := (500 * time.Millisecond) * time.Duration(1<<uint(shift))
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	delay = wait.Jitter(delay, 0.2)
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	// Pace distinct failing sources as well as repeated attempts for one UID.
	if wm.retryLimiter != nil {
		if reservation := wm.retryLimiter.Reserve(); reservation.OK() && reservation.Delay() > delay {
			delay = reservation.Delay()
		}
	}
	retry.timer = time.AfterFunc(delay, func() { wm.retrySourceSync(key, retry) })
}

// retrySourceSync never holds the manager lock while fetching the live source;
// its UID and watcher are re-checked before replay to avoid stale writes after
// deletion, recreation, or policy/watcher teardown.
func (wm *WatchManager) retrySourceSync(key sourceSyncRetryKey, expected *sourceSyncRetry) {
	wm.lock.Lock()
	if wm.lifetimeContext().Err() != nil || wm.sourceRetries[key] != expected || wm.dynamicWatchers[key.gvr] != expected.watcher {
		if wm.sourceRetries[key] == expected {
			wm.clearSourceSyncRetry(key)
		}
		wm.lock.Unlock()
		return
	}
	expected.timer = nil
	wm.lock.Unlock()

	ctx, cancel := context.WithTimeout(wm.lifetimeContext(), 30*time.Second)
	defer cancel()
	live, err := wm.client.GetResource(ctx, key.apiVersion, key.kind, key.namespace, key.name)

	wm.lock.Lock()
	if wm.sourceRetries[key] != expected || wm.dynamicWatchers[key.gvr] != expected.watcher {
		wm.lock.Unlock()
		return
	}
	if apierrors.IsNotFound(err) || (err == nil && live != nil && live.GetUID() != key.uid) {
		wm.clearSourceSyncRetry(key)
		wm.lock.Unlock()
		return
	}
	if err != nil || live == nil {
		if err == nil {
			err = errors.New("live source lookup returned no resource")
		}
		wm.log.Error(err, "failed to refetch source for downstream sync retry",
			"kind", key.kind, "name", key.name, "namespace", key.namespace)
		wm.scheduleSourceSyncRetryKey(key)
		wm.lock.Unlock()
		return
	}
	wm.lock.Unlock()

	// handleUpdate will reschedule this source if any write still fails, or
	// clear its retry state after all downstreams are synchronized.
	wm.handleUpdateWithContext(ctx, live, key.gvr, expected)
}

// revertDownstream restores the cached desired state of a downstream. The caller
// must hold wm.lock.

func (wm *WatchManager) revertDownstreamWithContext(ctx context.Context, watcher *watcher, uid types.UID, obj *unstructured.Unstructured) {
	cachedLabels := watcher.metadataCache[uid].Labels
	policyName := cachedLabels[common.GeneratePolicyLabel]
	wm.log.V(3).Info("downstream resource modified externally, reverting to policy-defined state",
		"name", obj.GetName(), "namespace", obj.GetNamespace(),
		"policy", policyName, "triggerUID", cachedLabels[common.GenerateTriggerUIDLabel])
	cached := watcher.metadataCache[uid]
	var err error
	if cached.ServerSideApply {
		// Apply what the generate field manager applied before. Server-side apply leaves
		// what other managers own on the object alone, and an apply that changes nothing
		// is not written, so sync does not fight a controller that keeps its own metadata
		// on the downstream, like the annotation Crossplane keeps on a Usage.
		var applied *unstructured.Unstructured
		if applied, err = wm.applyDownstreamWithContext(ctx, appliedConfiguration(cached.Data, obj)); err == nil && applied != nil {
			// Track the object as the apply left it, with what other managers own still on it,
			// so their next update is not taken for drift again. The desired content stays as
			// the policy generated it.
			cached.Hash = reportutils.CalculateResourceHash(*applied)
			watcher.metadataCache[uid] = cached
		}
	} else {
		// create a copy of the resource to avoid modifying the cache
		downstream := cached.Data.DeepCopy()
		// clean up parameters that shouldn't be copied
		downstream.SetUID("")
		downstream.SetSelfLink("")
		downstream.SetCreationTimestamp(metav1.Time{})
		downstream.SetManagedFields(nil)
		// Carry the resourceVersion of the object we just observed. The cached copy holds the
		// resourceVersion from when it was generated, which is stale by now, and an empty one
		// is accepted only by some built-in kinds: custom resources, and built-ins such as
		// PodDisruptionBudget, reject an update without one, which left them unsynced.
		downstream.SetResourceVersion(obj.GetResourceVersion())
		// Finalizers and owner references are not part of the drift check and belong to whoever
		// set them, such as the finalizer Crossplane adds to a Usage, so keep the live ones.
		downstream.SetFinalizers(obj.GetFinalizers())
		downstream.SetOwnerReferences(obj.GetOwnerReferences())
		_, err = wm.client.UpdateResource(ctx, downstream.GetAPIVersion(), downstream.GetKind(), downstream.GetNamespace(), downstream, false)
	}
	if err != nil {
		wm.log.Error(err, "failed to revert downstream resource", "name", obj.GetName(), "namespace", obj.GetNamespace())
	} else {
		wm.log.V(4).Info("downstream resource reverted", "name", obj.GetName(), "namespace", obj.GetNamespace())
	}
}

func downstreamOwnerReferences(source, downstream *unstructured.Unstructured) []metav1.OwnerReference {
	refs := downstream.GetOwnerReferences()
	// if the source is namespaced and in a namespace other than the downstream then it's
	// owner references are invalid. use the existing downstream's
	if source.GetNamespace() != "" && source.GetNamespace() != downstream.GetNamespace() {
		return refs
	}
	// we will be copying the source's owner references to the downstream.
	// record the ones that already existed in the downstream to avoid having them twice
	seen := make(map[types.UID]struct{}, len(refs))
	for _, ref := range refs {
		seen[ref.UID] = struct{}{}
	}
	for _, ref := range source.GetOwnerReferences() {
		if _, ok := seen[ref.UID]; !ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

// propagateToDownstream writes a changed source's content to one of its downstreams. A policy
// using server-side apply applies it. The labels are the live downstream's, so the apply keeps
// only the ones Kyverno applied, along with the owner references and finalizers Kyverno applied
// before, since leaving those out of the apply would remove them. Otherwise the downstream is
// replaced with an update.

func (wm *WatchManager) propagateToDownstreamWithContext(ctx context.Context, serverSideApply bool, downstream, newResource *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if !serverSideApply {
		return wm.client.UpdateResource(ctx, newResource.GetAPIVersion(), newResource.GetKind(), newResource.GetNamespace(), newResource, false)
	}
	cfg := applyConfiguration(newResource)
	if applied, ok := appliedByGenerate(downstream); ok {
		cfg.SetLabels(onlyKeys(cfg.GetLabels(), applied.labels))
		cfg.SetOwnerReferences(applied.ownerReferencesOf(downstream))
		cfg.SetFinalizers(applied.finalizersOf(downstream))
	} else {
		cfg.SetLabels(generateLabels(cfg.GetLabels()))
	}
	return wm.applyDownstreamWithContext(ctx, cfg)
}

// applyDownstream server-side applies cfg as the field manager generate uses.
func (wm *WatchManager) applyDownstream(cfg *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	return wm.applyDownstreamWithContext(wm.lifetimeContext(), cfg)
}

func (wm *WatchManager) applyDownstreamWithContext(ctx context.Context, cfg *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	return wm.client.ApplyResource(ctx, cfg.GetAPIVersion(), cfg.GetKind(), cfg.GetNamespace(), cfg.GetName(), cfg, false, "generate")
}

// applyConfiguration returns the content of a generated object to apply: its name, namespace,
// labels, annotations and every field outside metadata and status. Server-set metadata,
// finalizers and owner references are left out.
func applyConfiguration(obj *unstructured.Unstructured) *unstructured.Unstructured {
	src := obj.DeepCopy()
	out := &unstructured.Unstructured{Object: map[string]interface{}{}}
	for field, value := range src.Object {
		if field != "metadata" && field != "status" {
			out.Object[field] = value
		}
	}
	out.SetName(src.GetName())
	out.SetNamespace(src.GetNamespace())
	out.SetLabels(src.GetLabels())
	out.SetAnnotations(src.GetAnnotations())
	return out
}

// appliedConfiguration returns the configuration to revert a downstream to: the content of
// desired (the cached copy) with only the labels, annotations, owner references and finalizers
// the generate field manager applied. The cached copy can hold metadata other managers own, since
// it is refreshed from the server, so this leaves that out instead of taking it over. What Kyverno
// applied is read from the cached copy's managedFields, or from the live object's when the cached
// copy has none, as after a source change was propagated to it. Without a record of an earlier
// apply Kyverno owns nothing on the object, so the apply keeps only the labels Kyverno puts on
// every generated resource and leaves the rest of the metadata out, which removes nothing.
func appliedConfiguration(desired, live *unstructured.Unstructured) *unstructured.Unstructured {
	cfg := applyConfiguration(desired)
	record := desired
	applied, ok := appliedByGenerate(desired)
	if !ok {
		record = live
		applied, ok = appliedByGenerate(live)
	}
	if ok {
		cfg.SetLabels(onlyKeys(desired.GetLabels(), applied.labels))
		cfg.SetAnnotations(onlyKeys(desired.GetAnnotations(), applied.annotations))
		cfg.SetOwnerReferences(applied.ownerReferencesOf(record))
		cfg.SetFinalizers(applied.finalizersOf(record))
	} else {
		cfg.SetLabels(generateLabels(desired.GetLabels()))
		cfg.SetAnnotations(nil)
	}
	return cfg
}

// generateLabels returns the labels Kyverno puts on every generated resource: the managed-by
// label and the generate.kyverno.io ones.
func generateLabels(labels map[string]string) map[string]string {
	var out map[string]string
	for k, v := range labels {
		if k == kyverno.LabelAppManagedBy || strings.HasPrefix(k, "generate.kyverno.io/") {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// generateFieldManager is the field manager generate applies with (dclient prefixes "kyverno-").
const generateFieldManager = "kyverno-generate"

// appliedMetadata is the metadata the generate field manager owns on an object.
type appliedMetadata struct {
	labels      map[string]bool
	annotations map[string]bool
	finalizers  map[string]bool
	ownerUIDs   map[types.UID]bool
}

// appliedByGenerate reads which labels, annotations, owner references and finalizers the generate
// field manager applied to obj, from its server-side apply entry in managedFields. It reports
// false when obj has no such entry, e.g. when it was created without server-side apply.
func appliedByGenerate(obj *unstructured.Unstructured) (appliedMetadata, bool) {
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != generateFieldManager || entry.Operation != metav1.ManagedFieldsOperationApply || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Metadata struct {
				Labels          map[string]json.RawMessage `json:"f:labels"`
				Annotations     map[string]json.RawMessage `json:"f:annotations"`
				OwnerReferences map[string]json.RawMessage `json:"f:ownerReferences"`
				Finalizers      map[string]json.RawMessage `json:"f:finalizers"`
			} `json:"f:metadata"`
		}
		if err := json.Unmarshal(entry.FieldsV1.Raw, &fields); err != nil {
			return appliedMetadata{}, false
		}
		applied := appliedMetadata{
			labels:      fieldNames(fields.Metadata.Labels),
			annotations: fieldNames(fields.Metadata.Annotations),
			finalizers:  map[string]bool{},
			ownerUIDs:   map[types.UID]bool{},
		}
		// owner references are keyed by uid, k:{"uid":"..."}
		for key := range fields.Metadata.OwnerReferences {
			var ref struct {
				UID types.UID `json:"uid"`
			}
			if value, found := strings.CutPrefix(key, "k:"); found && json.Unmarshal([]byte(value), &ref) == nil {
				applied.ownerUIDs[ref.UID] = true
			}
		}
		// finalizers are a set of values, v:"..."
		for key := range fields.Metadata.Finalizers {
			var name string
			if value, found := strings.CutPrefix(key, "v:"); found && json.Unmarshal([]byte(value), &name) == nil {
				applied.finalizers[name] = true
			}
		}
		return applied, true
	}
	return appliedMetadata{}, false
}

func (a appliedMetadata) ownerReferencesOf(obj *unstructured.Unstructured) []metav1.OwnerReference {
	var refs []metav1.OwnerReference
	for _, ref := range obj.GetOwnerReferences() {
		if a.ownerUIDs[ref.UID] {
			refs = append(refs, ref)
		}
	}
	return refs
}

func (a appliedMetadata) finalizersOf(obj *unstructured.Unstructured) []string {
	var finalizers []string
	for _, finalizer := range obj.GetFinalizers() {
		if a.finalizers[finalizer] {
			finalizers = append(finalizers, finalizer)
		}
	}
	return finalizers
}

// fieldNames returns the names of the f:<name> entries of a managedFields map.
func fieldNames(fields map[string]json.RawMessage) map[string]bool {
	names := make(map[string]bool, len(fields))
	for key := range fields {
		if name, found := strings.CutPrefix(key, "f:"); found {
			names[name] = true
		}
	}
	return names
}

// onlyKeys returns the entries of m whose keys are in keep.
func onlyKeys(m map[string]string, keep map[string]bool) map[string]string {
	var out map[string]string
	for k, v := range m {
		if keep[k] {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

func (wm *WatchManager) handleDelete(obj *unstructured.Unstructured, gvr schema.GroupVersionResource) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	if wm.lifetimeContext().Err() != nil {
		return
	}

	wm.log.V(4).Info("Resource deleted", "name", obj.GetName(), "namespace", obj.GetNamespace())
	watcher, exists := wm.dynamicWatchers[gvr]
	if exists {
		uid := obj.GetUID()
		labels := obj.GetLabels()
		managedBy := labels[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp
		// the source resource is deleted, we need to clean up the downstream resources.
		if !managedBy {
			wm.clearSourceSyncRetry(sourceSyncKey(obj, gvr))
			wm.log.V(4).Info("source resource deleted, removing downstreams", "name", obj.GetName(), "namespace", obj.GetNamespace())
			// fetch downstreams that have the source UID label.
			sourceLabel := map[string]string{
				common.GenerateSourceUIDLabel: string(uid),
			}
			selector := &metav1.LabelSelector{MatchLabels: sourceLabel}
			downstreams, err := wm.client.ListResource(wm.lifetimeContext(), obj.GetAPIVersion(), obj.GetKind(), "", selector)
			if err != nil {
				wm.log.Error(err, "failed to list downstream resources")
			} else {
				for _, downstream := range downstreams.Items {
					// if the downstream doesn't exist in the metadata cache, it means sync is disabled.
					if _, exists := watcher.metadataCache[downstream.GetUID()]; !exists {
						continue
					}
					wm.deleteCachedDownstream(wm.log, watcher, downstream.GetUID(), watcher.metadataCache[downstream.GetUID()])
				}
			}
		} else {
			if resource, ok := watcher.metadataCache[uid]; ok {
				// if the resource is already in the cache, then it is the downstream resource that has been deleted by the user or the controller.
				wm.log.V(4).Info("downstream resource deleted", "name", obj.GetName(), "namespace", obj.GetNamespace())
				// we need to revert it back unless it has been invalidated by the policy update.
				if resource.Hash == "" {
					delete(watcher.metadataCache, uid)
					delete(wm.syncFailureCount, uid)
					return
				}
				var created *unstructured.Unstructured
				var err error
				if resource.ServerSideApply {
					// recreate it the way the policy generates it, so it carries Kyverno's apply record
					created, err = wm.applyDownstream(appliedConfiguration(resource.Data, resource.Data))
				} else {
					// create a copy of the resource to avoid modifying the cache
					downstream := resource.Data.DeepCopy()
					// clean up parameters that shouldn't be copied
					downstream.SetUID("")
					downstream.SetSelfLink("")
					downstream.SetCreationTimestamp(metav1.Time{})
					downstream.SetManagedFields(nil)
					downstream.SetResourceVersion("")
					created, err = wm.client.CreateResource(wm.lifetimeContext(), downstream.GetAPIVersion(), downstream.GetKind(), downstream.GetNamespace(), downstream, false)
				}
				if err != nil {
					wm.log.Error(err, "failed to revert downstream resource", "name", obj.GetName(), "namespace", obj.GetNamespace())
					// The namespace is gone, so another recreate cannot succeed.
					if wm.namespaceMissing(resource.Namespace) {
						delete(watcher.metadataCache, uid)
						delete(wm.syncFailureCount, uid)
					}
				} else {
					wm.log.V(4).Info("downstream resource reverted", "name", obj.GetName(), "namespace", obj.GetNamespace())
					// The API server assigns a new UID to the recreated resource. Re-register
					// the cache entry under the new UID, otherwise the recreated resource is
					// unknown to the cache and a subsequent deletion is not reverted
					// (https://github.com/kyverno/kyverno/issues/17265).
					if created != nil && created.GetUID() != "" && created.GetUID() != uid {
						watcher.metadataCache[created.GetUID()] = watcher.metadataCache[uid]
						delete(watcher.metadataCache, uid)
						delete(wm.syncFailureCount, uid)
					}
				}
			}
		}
	}
}
