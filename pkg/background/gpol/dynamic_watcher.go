package gpol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
	watchTools "k8s.io/client-go/tools/watch"
)

const (
	defaultSourceListTimeout   = 15 * time.Second
	defaultSourceRetryInterval = 200 * time.Millisecond
	maxSourceRetryInterval     = 5 * time.Second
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

// RequeueTriggerFunc requests background re-evaluation of the given triggers for policyKey.
// Any triggers whose UpdateRequest could not be created yet should be returned in unsubmitted
// if the caller wants WatchManager to retry them with backoff; return nil unsubmitted when the
// callee either succeeded or already queued unsubmitted batches onto its own rate-limited queue.
type RequeueTriggerFunc func(ctx context.Context, policyKey string, triggers []kyverno.ResourceSpec) (unsubmitted []kyverno.ResourceSpec, err error)

type sourceWatchKey struct {
	GVR       schema.GroupVersionResource
	Namespace string
}

func watchKeyForSource(src libs.WatchedSource) sourceWatchKey {
	return sourceWatchKey{
		GVR:       src.GVR,
		Namespace: src.Namespace,
	}
}

type sourceEventOpKey struct{}

// WithSourceEventOperation annotates ctx with the admission operation implied by a source watch event.
func WithSourceEventOperation(ctx context.Context, op admissionv1.Operation) context.Context {
	if op == "" {
		return ctx
	}
	return context.WithValue(ctx, sourceEventOpKey{}, op)
}

// SourceEventOperationFromContext extracts any source watch event operation stored on ctx.
func SourceEventOperationFromContext(ctx context.Context) admissionv1.Operation {
	if ctx == nil {
		return ""
	}
	op, _ := ctx.Value(sourceEventOpKey{}).(admissionv1.Operation)
	return op
}

type sourceObjState struct {
	name            string
	namespace       string
	resourceVersion string
	labels          map[string]string
}

type triggerWatchedSources struct {
	trigger             kyverno.ResourceSpec
	sources             []libs.WatchedSource
	unmanagedSourceUIDs map[types.UID]struct{}
	commitSeq           uint64
	complete            bool
	allowDirectClone    bool
	expectedDownstreams int
}

type pendingSourceRequeue struct {
	trigger kyverno.ResourceSpec
	op      admissionv1.Operation
}

type pendingCloneDeleteKey struct {
	gvr           schema.GroupVersionResource
	policyKey     string
	triggerUID    types.UID
	sourceUID     types.UID
	downstreamUID types.UID
}

type skippedTriggerState struct {
	trigger   kyverno.ResourceSpec
	seq       uint64
	expiresAt time.Time
	cancel    context.CancelFunc
}

func sourceObservedUID(src libs.WatchedSource, uid types.UID) bool {
	if uid == "" {
		return false
	}
	if src.UID == uid {
		return true
	}
	_, inList := src.ItemRVs[uid]
	return inList
}

func entryObservedSourceUID(entry triggerWatchedSources, gvr schema.GroupVersionResource, uid types.UID) bool {
	if uid == "" {
		return false
	}
	if _, ok := entry.unmanagedSourceUIDs[uid]; ok {
		return true
	}
	for _, src := range entry.sources {
		if src.GVR == gvr && sourceObservedUID(src, uid) {
			return true
		}
	}
	return false
}

func collectUnmanagedSourceUIDs(prior map[types.UID]struct{}, sources []libs.WatchedSource) map[types.UID]struct{} {
	var out map[types.UID]struct{}
	if len(prior) > 0 {
		out = maps.Clone(prior)
	}
	addUID := func(uid types.UID) {
		if uid == "" {
			return
		}
		if out == nil {
			out = make(map[types.UID]struct{})
		}
		out[uid] = struct{}{}
	}
	for _, src := range sources {
		addUID(src.UID)
		for uid := range src.ItemRVs {
			addUID(uid)
		}
	}
	return out
}

func matchesWatchedSource(src libs.WatchedSource, gvr schema.GroupVersionResource, obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	return matchesSourceMeta(src, gvr, obj.GetNamespace(), obj.GetName(), obj.GetLabels())
}

func matchesSourceMeta(src libs.WatchedSource, gvr schema.GroupVersionResource, namespace, name string, objLabels map[string]string) bool {
	if objLabels[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp {
		return false
	}
	if src.GVR != gvr {
		return false
	}
	if src.Namespace != "" && src.Namespace != namespace {
		return false
	}
	if src.Name != "" && src.Name != name {
		return false
	}
	if len(src.Selector) > 0 && !labels.SelectorFromSet(src.Selector).Matches(labels.Set(objLabels)) {
		return false
	}
	return true
}

type sourceWatcher struct {
	ctx    context.Context //nolint:containedctx // manages lifetime of the scoped RetryWatcher and reconnect loop
	cancel context.CancelFunc

	mu          sync.Mutex
	activeWatch watch.Interface
	lastObjects map[types.UID]sourceObjState
	stopped     bool
	closed      bool
}

func (sw *sourceWatcher) stop() {
	sw.mu.Lock()
	sw.stopped = true
	w := sw.activeWatch
	sw.mu.Unlock()
	if sw.cancel != nil {
		sw.cancel()
	}
	if w != nil {
		w.Stop()
	}
}

func (sw *sourceWatcher) isStopped() bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.stopped
}

func (sw *sourceWatcher) isClosed() bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.closed
}

func (sw *sourceWatcher) markClosed() {
	sw.mu.Lock()
	sw.closed = true
	sw.mu.Unlock()
}

func (sw *sourceWatcher) setActiveWatch(w watch.Interface) bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.stopped {
		return false
	}
	sw.activeWatch = w
	return true
}

type WatchManager struct {
	// clients
	client dclient.Interface

	// mapper
	restMapper meta.RESTMapper

	// dynamicWatchers references the GVR of the generated resources to the corresponding watcher.
	dynamicWatchers map[schema.GroupVersionResource]*watcher
	// policyRefs maps the policy name to the set of generated resources.
	policyRefs map[string][]schema.GroupVersionResource
	// sourceWatchers tracks active source watches keyed by (GVR, Namespace).
	sourceWatchers map[sourceWatchKey]*sourceWatcher
	// sourceRefs maps the policy key to the set of watched (GVR, Namespace) keys.
	sourceRefs map[string][]sourceWatchKey
	// sourceRefCount tracks the number of policies watching each (GVR, Namespace) source key.
	sourceRefCount map[sourceWatchKey]int
	// watchedSources maps policyKey -> trigger UID -> trigger spec + watched source selectors.
	watchedSources map[string]map[types.UID]triggerWatchedSources
	// skippedTriggers records triggers whose latest evaluation returned RuleStatusSkip (PolicyException)
	// so source updates do not propagate into exempted clones after watchedSources is released.
	skippedTriggers map[string]map[types.UID]skippedTriggerState
	// policySourceGen increments whenever RemoveWatchersForPolicy runs so an unlocked
	// registration in flight for a deleted/disabled policy drops its pending commit.
	policySourceGen map[string]uint64
	// triggerSourceSeq allocates monotonically increasing tokens per (policyKey, triggerUID)
	// so an older concurrent evaluation cannot overwrite a newer evaluation's source set.
	triggerSourceSeq map[string]map[types.UID]uint64
	// triggerRemovedSeq records the latest token invalidated by RemoveTriggerSources per
	// (policyKey, triggerUID) so evaluations started before removal cannot resurrect watches.
	triggerRemovedSeq map[string]map[types.UID]uint64
	// requeueTriggers enqueues triggers when a watched source appears or changes label-selector membership.
	requeueTriggers       RequeueTriggerFunc
	policyHasExceptions   func(policyKey string) bool
	policyExceptionsCheck func(policyKey string) (bool, error)
	// pendingSourceRequeues holds unsubmitted trigger requeues awaiting backoff retry per policyKey.
	pendingSourceRequeues map[string][]pendingSourceRequeue
	requeueRetrying       map[string]bool
	// pendingCloneDeletes retains failed source-driven downstream clone deletions for backoff retry,
	// mapping each key to the latest conflict-verified live ResourceVersion (or "" to use cached RV).
	pendingCloneDeletes  map[pendingCloneDeleteKey]string
	inflightCloneDeletes map[string]map[chan struct{}]struct{}
	cloneDeleteRetrying  bool
	// refCount tracks the number of policies watching the same downstream GVR.
	refCount map[schema.GroupVersionResource]int
	// unmappedAcknowledged keeps UID-qualified acknowledged writes independently
	// of GVR discovery and watch registration until they are cached.
	unmappedAcknowledged map[string]map[types.UID]Resource
	// pendingGenerates tracks, per policy/trigger, generate writes that are being
	// applied but are not yet reflected in the metadata cache. See BeginGenerate.
	pendingGenerates map[string]*pendingGenerate
	// inflightWatchers tracks live watcher/retry goroutines so StopWatchers waits
	// for in-flight callbacks to finish before returning.
	inflightWatchers    map[chan struct{}]struct{}
	onStopWatchersDrain func(int)
	nowFunc             func() time.Time
	expiryWaitFunc      func(context.Context, time.Duration) bool

	watchCtx     context.Context //nolint:containedctx // cancelled on StopWatchers/Shutdown to abort in-flight watch/list I/O
	watchCancel  context.CancelFunc
	shuttingDown bool

	sourceListTimeout   time.Duration
	sourceRetryInterval time.Duration

	log  logr.Logger
	lock sync.Mutex
}

type watcher struct {
	watcher       watch.Interface
	metadataCache map[types.UID]Resource
}

func NewWatchManager(log logr.Logger, client dclient.Interface) *WatchManager {
	restMapper, err := restmapperutils.GetRESTMapper(client)
	if err != nil || restMapper == nil {
		log.Error(err, "failed to get RESTMapper, falling back to default mapper")
		restMapper = meta.NewDefaultRESTMapper(nil)
	}
	return &WatchManager{
		log:                  log,
		client:               client,
		restMapper:           restMapper,
		dynamicWatchers:      map[schema.GroupVersionResource]*watcher{},
		policyRefs:           map[string][]schema.GroupVersionResource{},
		sourceWatchers:       map[sourceWatchKey]*sourceWatcher{},
		sourceRefs:           map[string][]sourceWatchKey{},
		sourceRefCount:       map[sourceWatchKey]int{},
		watchedSources:       map[string]map[types.UID]triggerWatchedSources{},
		refCount:             map[schema.GroupVersionResource]int{},
		pendingGenerates:     map[string]*pendingGenerate{},
		unmappedAcknowledged: map[string]map[types.UID]Resource{},
		sourceListTimeout:    defaultSourceListTimeout,
		sourceRetryInterval:  defaultSourceRetryInterval,
	}
}

// SetRequeueTriggerFunc registers the callback invoked when a watched source resource is added
// or changes label-selector membership.
func (wm *WatchManager) SetRequeueTriggerFunc(fn RequeueTriggerFunc) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	wm.requeueTriggers = fn
}

// SetPolicyHasExceptionsFunc registers an optional callback reporting whether policyKey currently
// has active PolicyExceptions that require full CEL evaluation rather than direct clone fast-path.
func (wm *WatchManager) SetPolicyHasExceptionsFunc(fn func(policyKey string) bool) {
	if wm == nil {
		return
	}
	wm.lock.Lock()
	defer wm.lock.Unlock()
	wm.policyHasExceptions = fn
	if fn == nil {
		wm.policyExceptionsCheck = nil
	} else {
		wm.policyExceptionsCheck = func(policyKey string) (bool, error) {
			return fn(policyKey), nil
		}
	}
}

func (wm *WatchManager) SetPolicyExceptionsCheckFunc(fn func(policyKey string) (bool, error)) {
	if wm == nil {
		return
	}
	wm.lock.Lock()
	defer wm.lock.Unlock()
	wm.policyExceptionsCheck = fn
}

func (wm *WatchManager) ensurePolicyExceptionsCheckFunc(fn func(policyKey string) (bool, error)) {
	if wm == nil || fn == nil {
		return
	}
	wm.lock.Lock()
	if wm.policyExceptionsCheck == nil && wm.policyHasExceptions == nil {
		wm.policyExceptionsCheck = fn
	}
	wm.lock.Unlock()
}

func (wm *WatchManager) checkPolicyExceptionsLocked(policyKey string) (bool, error) {
	if wm == nil || policyKey == "" {
		return false, nil
	}
	if wm.policyExceptionsCheck != nil {
		return wm.policyExceptionsCheck(policyKey)
	}
	if wm.policyHasExceptions != nil {
		return wm.policyHasExceptions(policyKey), nil
	}
	return false, nil
}

func (wm *WatchManager) hasPolicyExceptions(policyKey string) bool {
	if wm == nil || policyKey == "" {
		return false
	}
	wm.lock.Lock()
	checkFn := wm.policyExceptionsCheck
	legacyFn := wm.policyHasExceptions
	wm.lock.Unlock()
	if checkFn != nil {
		has, err := checkFn(policyKey)
		return err != nil || has
	}
	return legacyFn != nil && legacyFn(policyKey)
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
					wm.revertDownstream(watcher, uid, s.obj)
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
	return wm.registerWatchers(policyName, trigger, generatedResources, useServerSideApply, true)
}

// AddWatchers tracks acknowledged partial writes without pruning resources
// which may still be desired by later, unevaluated generation expressions.
func (wm *WatchManager) AddWatchers(policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool) error {
	return wm.registerWatchers(policyName, trigger, generatedResources, useServerSideApply, false)
}

// NextSourceEvalToken allocates an ordering token for one (policyName, triggerUID) evaluation
// before CEL execution starts, preventing an older slower evaluation from overwriting a newer
// evaluation's committed source set when SyncSourceWatchersWithToken commits outside wm.lock.
func (wm *WatchManager) NextSourceEvalToken(policyName string, triggerUID types.UID) uint64 {
	if policyName == "" || triggerUID == "" {
		return 0
	}
	wm.lock.Lock()
	defer wm.lock.Unlock()
	return wm.nextSourceEvalTokenLocked(policyName, triggerUID)
}

func (wm *WatchManager) nextSourceEvalTokenLocked(policyName string, triggerUID types.UID) uint64 {
	if wm.triggerSourceSeq == nil {
		wm.triggerSourceSeq = map[string]map[types.UID]uint64{}
	}
	if wm.triggerSourceSeq[policyName] == nil {
		wm.triggerSourceSeq[policyName] = map[types.UID]uint64{}
	}
	wm.triggerSourceSeq[policyName][triggerUID]++
	return wm.triggerSourceSeq[policyName][triggerUID]
}

// SyncSourceWatchers replaces the watched source dependencies (from resource.Get / resource.List)
// recorded for trigger under policyName and ensures dynamic source watchers are active even when
// zero downstream resources were generated.
//
// Permissions: namespace-scoped reads (src.Namespace != "") open a LIST+WATCH scoped to that
// namespace (requiring get, list, watch on that namespace), while unscoped reads (src.Namespace == "")
// open an all-namespaces LIST+WATCH (requiring cluster-wide list and watch on the GVR).
func (wm *WatchManager) SyncSourceWatchers(policyName string, trigger *kyverno.ResourceSpec, sources []libs.WatchedSource) error {
	return wm.registerSourceWatchers(policyName, trigger, sources, false, 0, false, false, 0)
}

// SyncSourceWatchersWithToken is SyncSourceWatchers ordered by an evaluation token from NextSourceEvalToken.
func (wm *WatchManager) SyncSourceWatchersWithToken(policyName string, trigger *kyverno.ResourceSpec, sources []libs.WatchedSource, evalToken uint64) error {
	return wm.registerSourceWatchers(policyName, trigger, sources, false, evalToken, false, false, 0)
}

// SyncSourceWatchersWithState records watched sources together with whether the desired downstream
// set for trigger was completely synced, whether direct source-to-clone fast-path updates are safe,
// and how many downstream objects belong to that desired set.
func (wm *WatchManager) SyncSourceWatchersWithState(
	policyName string,
	trigger *kyverno.ResourceSpec,
	sources []libs.WatchedSource,
	evalToken uint64,
	complete bool,
	allowDirectClone bool,
	expectedDownstreams int,
) error {
	return wm.registerSourceWatchers(policyName, trigger, sources, false, evalToken, complete, allowDirectClone, expectedDownstreams)
}

// AddSourceWatchers merges newly observed source dependencies into any existing registration for
// trigger without dropping dependencies that a partial/failed evaluation did not reach.
func (wm *WatchManager) AddSourceWatchers(policyName string, trigger *kyverno.ResourceSpec, sources []libs.WatchedSource) error {
	return wm.registerSourceWatchers(policyName, trigger, sources, true, 0, false, false, 0)
}

// AddSourceWatchersWithToken is AddSourceWatchers ordered by an evaluation token from NextSourceEvalToken.
func (wm *WatchManager) AddSourceWatchersWithToken(policyName string, trigger *kyverno.ResourceSpec, sources []libs.WatchedSource, evalToken uint64) error {
	return wm.registerSourceWatchers(policyName, trigger, sources, true, evalToken, false, false, 0)
}

func (wm *WatchManager) registerSourceWatchers(
	policyName string,
	trigger *kyverno.ResourceSpec,
	sources []libs.WatchedSource,
	merge bool,
	evalToken uint64,
	complete bool,
	allowDirectClone bool,
	expectedDownstreams int,
) error {
	if trigger == nil || trigger.UID == "" {
		return nil
	}
	triggerCopy := *trigger

	wm.lock.Lock()
	if wm.shuttingDown {
		wm.lock.Unlock()
		return nil
	}
	startPolicyGen := wm.policySourceGen[policyName]
	if evalToken == 0 {
		evalToken = wm.nextSourceEvalTokenLocked(policyName, trigger.UID)
	}
	if evalToken <= wm.triggerRemovedSeq[policyName][trigger.UID] {
		wm.lock.Unlock()
		return nil
	}
	prevEntry := wm.watchedSources[policyName][trigger.UID]
	if (!merge || prevEntry.complete) && prevEntry.commitSeq > evalToken {
		wm.lock.Unlock()
		return nil
	}
	if !merge && len(sources) == 0 {
		wm.recordTriggerRemovedSeqLocked(policyName, trigger.UID, evalToken)
		wm.deleteTriggerSourcesEntryLocked(policyName, trigger.UID)
		wm.clearTriggerSkippedLocked(policyName, trigger.UID)
		wm.lock.Unlock()
		return nil
	}
	if !allowDirectClone {
		if byTrigger, exists := wm.watchedSources[policyName]; exists {
			if existing, hasExisting := byTrigger[trigger.UID]; hasExisting {
				existing.complete = false
				existing.allowDirectClone = false
				existing.expectedDownstreams = 0
				if evalToken > existing.commitSeq {
					existing.commitSeq = evalToken
				}
				byTrigger[trigger.UID] = existing
				prevEntry = existing
			}
		}
	}
	if merge && len(sources) == 0 {
		wm.lock.Unlock()
		return nil
	}

	var existingSources []libs.WatchedSource
	if merge {
		existingSources = prevEntry.sources
	}
	effective := mergeWatchedSources(existingSources, sources)
	var neededKeys []sourceWatchKey
	for _, src := range effective {
		key := watchKeyForSource(src)
		if slices.Contains(neededKeys, key) {
			continue
		}
		cur := wm.sourceWatchers[key]
		if cur == nil || cur.isClosed() || cur.isStopped() {
			neededKeys = append(neededKeys, key)
		}
	}
	parentCtx := wm.ensureWatchContextLocked()
	wm.lock.Unlock()

	type pendingStart struct {
		sw       *sourceWatcher
		initialW watch.Interface
	}
	var (
		requeueFn RequeueTriggerFunc
		checkCtx  context.Context
		installed map[sourceWatchKey]*sourceWatcher
	)
	cleanupInstalledLocked := func() {
		for key, sw := range installed {
			if wm.sourceRefCount[key] <= 0 && wm.sourceWatchers[key] == sw {
				sw.stop()
				delete(wm.sourceWatchers, key)
				delete(wm.sourceRefCount, key)
			}
		}
	}
	// Loop in case another policy releases a shared (GVR, Namespace) watcher during our unlocked
	// LIST window so every effective key is guaranteed to have a live watcher under wm.lock.
	for {
		started := make(map[sourceWatchKey]pendingStart, len(neededKeys))
		stopPending := func() {
			for _, ps := range started {
				ps.sw.stop()
			}
		}
		for _, key := range neededKeys {
			sw, initialW, err := wm.prepareSourceWatcher(parentCtx, key)
			if err != nil {
				stopPending()
				if len(installed) > 0 {
					wm.lock.Lock()
					cleanupInstalledLocked()
					wm.lock.Unlock()
				}
				return err
			}
			started[key] = pendingStart{sw: sw, initialW: initialW}
		}

		wm.lock.Lock()
		curEntry := wm.watchedSources[policyName][trigger.UID]
		if wm.shuttingDown ||
			wm.policySourceGen[policyName] != startPolicyGen ||
			evalToken <= wm.triggerRemovedSeq[policyName][trigger.UID] ||
			((!merge || curEntry.complete) && curEntry.commitSeq > evalToken) {
			cleanupInstalledLocked()
			wm.lock.Unlock()
			stopPending()
			return nil
		}
		if wm.sourceWatchers == nil {
			wm.sourceWatchers = map[sourceWatchKey]*sourceWatcher{}
		}
		if wm.sourceRefs == nil {
			wm.sourceRefs = map[string][]sourceWatchKey{}
		}
		if wm.sourceRefCount == nil {
			wm.sourceRefCount = map[sourceWatchKey]int{}
		}
		if wm.watchedSources == nil {
			wm.watchedSources = map[string]map[types.UID]triggerWatchedSources{}
		}
		if wm.watchedSources[policyName] == nil {
			wm.watchedSources[policyName] = map[types.UID]triggerWatchedSources{}
		}

		for key, ps := range started {
			cur := wm.sourceWatchers[key]
			if cur != nil && !cur.isClosed() && !cur.isStopped() {
				ps.sw.stop()
				continue
			}
			wm.sourceWatchers[key] = ps.sw
			if installed == nil {
				installed = make(map[sourceWatchKey]*sourceWatcher, len(started))
			}
			installed[key] = ps.sw
			done := wm.registerInflightLocked()
			go wm.runSourceWatcher(key, ps.sw, ps.initialW, done)
		}

		if merge {
			effective = mergeWatchedSources(curEntry.sources, sources)
		}
		neededKeys = neededKeys[:0]
		for _, src := range effective {
			key := watchKeyForSource(src)
			if slices.Contains(neededKeys, key) {
				continue
			}
			cur := wm.sourceWatchers[key]
			if cur == nil || cur.isClosed() || cur.isStopped() {
				neededKeys = append(neededKeys, key)
			}
		}
		if len(neededKeys) > 0 {
			parentCtx = wm.ensureWatchContextLocked()
			wm.lock.Unlock()
			continue
		}

		commitSeq := evalToken
		if curEntry.commitSeq > commitSeq {
			commitSeq = curEntry.commitSeq
		}
		entryComplete := complete
		entryAllowDirect := allowDirectClone && complete
		entryExpected := expectedDownstreams
		if merge {
			entryComplete = false
			entryAllowDirect = false
			entryExpected = 0
		}
		wm.watchedSources[policyName][trigger.UID] = triggerWatchedSources{
			trigger:             triggerCopy,
			sources:             effective,
			unmanagedSourceUIDs: collectUnmanagedSourceUIDs(curEntry.unmanagedSourceUIDs, effective),
			commitSeq:           commitSeq,
			complete:            entryComplete,
			allowDirectClone:    entryAllowDirect,
			expectedDownstreams: entryExpected,
		}
		if !merge {
			wm.clearTriggerSkippedLocked(policyName, trigger.UID)
		}
		for _, src := range effective {
			wm.rememberSourceKeyLocked(policyName, watchKeyForSource(src))
		}
		wm.reconcileSourceRefsLocked(policyName)
		requeueFn = wm.requeueTriggers
		checkCtx = wm.ensureWatchContextLocked()
		wm.lock.Unlock()
		break
	}

	// Catch up every newly observed dependency outside wm.lock; retry inconclusive checks with backoff.
	if requeueFn != nil {
		var inconclusive []libs.WatchedSource
		caughtUp := false
		for _, src := range sources {
			changed, err := wm.sourceChangedSinceObservationForTrigger(checkCtx, policyName, triggerCopy.UID, src)
			if changed {
				wm.dispatchRequeueWithOp(requeueFn, "", map[string][]kyverno.ResourceSpec{
					policyName: {triggerCopy},
				})
				caughtUp = true
				break
			}
			if err != nil {
				inconclusive = append(inconclusive, src.Clone())
			}
		}
		if !caughtUp && len(inconclusive) > 0 {
			wm.scheduleCatchUpRetry(checkCtx, requeueFn, policyName, triggerCopy, startPolicyGen, inconclusive)
		}
	}
	return nil
}

func (wm *WatchManager) scheduleCatchUpRetry(
	checkCtx context.Context,
	requeueFn RequeueTriggerFunc,
	policyName string,
	trigger kyverno.ResourceSpec,
	expectedPolicyGen uint64,
	pending []libs.WatchedSource,
) {
	wm.lock.Lock()
	if wm.shuttingDown || wm.policySourceGen[policyName] != expectedPolicyGen {
		wm.lock.Unlock()
		return
	}
	done := wm.registerInflightLocked()
	backoff := wm.getSourceRetryInterval()
	wm.lock.Unlock()

	go func() {
		defer wm.finishInflight(done)
		remaining := pending
		for len(remaining) > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-checkCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			wm.lock.Lock()
			active := !wm.shuttingDown && wm.policySourceGen[policyName] == expectedPolicyGen
			_, triggerTracked := wm.watchedSources[policyName][trigger.UID]
			wm.lock.Unlock()
			if !active || !triggerTracked {
				return
			}

			var next []libs.WatchedSource
			for _, src := range remaining {
				changed, err := wm.sourceChangedSinceObservationForTrigger(checkCtx, policyName, trigger.UID, src)
				if changed {
					wm.dispatchRequeueWithOp(requeueFn, "", map[string][]kyverno.ResourceSpec{
						policyName: {trigger},
					})
					return
				}
				if err != nil {
					next = append(next, src)
				}
			}
			remaining = next
			if backoff < maxSourceRetryInterval {
				backoff *= 2
				if backoff > maxSourceRetryInterval {
					backoff = maxSourceRetryInterval
				}
			}
		}
	}()
}

func mergeWatchedSources(existing, incoming []libs.WatchedSource) []libs.WatchedSource {
	out := make([]libs.WatchedSource, 0, len(existing)+len(incoming))
	for _, s := range existing {
		out = append(out, s.Clone())
	}
	for _, s := range incoming {
		replaced := false
		for i := range out {
			if out[i].SameTarget(s) {
				merged := s.Clone()
				if merged.UID == "" && out[i].UID != "" {
					merged.UID = out[i].UID
				}
				if len(out[i].ItemRVs) > 0 {
					if merged.ItemRVs == nil {
						merged.ItemRVs = maps.Clone(out[i].ItemRVs)
					} else {
						for uid, rv := range out[i].ItemRVs {
							if _, exists := merged.ItemRVs[uid]; !exists {
								merged.ItemRVs[uid] = rv
							}
						}
					}
				}
				out[i] = merged
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, s.Clone())
		}
	}
	return out
}

func (wm *WatchManager) now() time.Time {
	if wm != nil && wm.nowFunc != nil {
		return wm.nowFunc()
	}
	return time.Now()
}

func (wm *WatchManager) waitUntilExpiry(ctx context.Context, delay time.Duration) bool {
	if wm != nil && wm.expiryWaitFunc != nil {
		return wm.expiryWaitFunc(ctx, delay)
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C:
		return true
	}
}

// RemoveTriggerSources drops any watched source dependencies recorded for trigger under policyName.
func (wm *WatchManager) RemoveTriggerSources(policyName string, trigger *kyverno.ResourceSpec) {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	wm.removeTriggerSourcesLocked(policyName, trigger)
}

// MarkTriggerSkipped drops watched source dependencies for trigger and records that the trigger is
// exempted by a PolicyException so downstream source watchers do not copy new source revisions into
// existing clones while the exemption remains in effect.
func (wm *WatchManager) MarkTriggerSkipped(policyName string, trigger *kyverno.ResourceSpec) {
	wm.MarkTriggerSkippedWithTokenAndExpiry(policyName, trigger, 0, time.Time{})
}

// MarkTriggerSkippedWithToken is MarkTriggerSkipped ordered by an evaluation token from
// NextSourceEvalToken so an older concurrent skip cannot overwrite source watches committed
// by a newer passing evaluation.
func (wm *WatchManager) MarkTriggerSkippedWithToken(policyName string, trigger *kyverno.ResourceSpec, evalToken uint64) {
	wm.MarkTriggerSkippedWithTokenAndExpiry(policyName, trigger, evalToken, time.Time{})
}

// MarkTriggerSkippedWithTokenAndExpiry records an exception skip ordered by evalToken and, when
// expiresAt is non-zero, schedules an expiry re-evaluation while keeping direct source copying
// blocked until a completed re-evaluation replaces the skip state.
func (wm *WatchManager) MarkTriggerSkippedWithTokenAndExpiry(
	policyName string,
	trigger *kyverno.ResourceSpec,
	evalToken uint64,
	expiresAt time.Time,
) {
	if wm == nil || policyName == "" || trigger == nil || trigger.UID == "" {
		return
	}
	wm.lock.Lock()
	defer wm.lock.Unlock()
	if wm.shuttingDown {
		return
	}
	if evalToken == 0 {
		evalToken = wm.nextSourceEvalTokenLocked(policyName, trigger.UID)
	}
	if evalToken <= wm.triggerRemovedSeq[policyName][trigger.UID] {
		return
	}
	if curEntry := wm.watchedSources[policyName][trigger.UID]; curEntry.commitSeq > evalToken {
		return
	}
	if curSkip, ok := wm.skippedTriggers[policyName][trigger.UID]; ok && curSkip.seq > evalToken {
		return
	}
	wm.recordTriggerRemovedSeqLocked(policyName, trigger.UID, evalToken)
	wm.deleteTriggerSourcesEntryLocked(policyName, trigger.UID)
	wm.clearTriggerSkippedLocked(policyName, trigger.UID)
	if wm.skippedTriggers == nil {
		wm.skippedTriggers = map[string]map[types.UID]skippedTriggerState{}
	}
	if wm.skippedTriggers[policyName] == nil {
		wm.skippedTriggers[policyName] = map[types.UID]skippedTriggerState{}
	}
	var expCancel context.CancelFunc
	if !expiresAt.IsZero() {
		var expCtx context.Context
		expCtx, expCancel = context.WithCancel(wm.ensureWatchContextLocked())
		done := wm.registerInflightLocked()
		triggerCopy := *trigger
		expectedSeq := evalToken
		now := wm.now()
		go func() {
			defer wm.finishInflight(done)
			defer expCancel()
			delay := expiresAt.Sub(now)
			if delay <= 0 {
				delay = 0
			} else {
				delay += time.Millisecond
			}
			if !wm.waitUntilExpiry(expCtx, delay) {
				return
			}
			var requeueFn RequeueTriggerFunc
			wm.lock.Lock()
			cur, ok := wm.skippedTriggers[policyName][triggerCopy.UID]
			if wm.shuttingDown || !ok || cur.seq != expectedSeq {
				wm.lock.Unlock()
				return
			}
			// Keep cur in skippedTriggers (in expiredPendingReeval state) so any source updates
			// arriving before ProcessUR finishes stay blocked from direct copying and remain retryable.
			requeueFn = wm.requeueTriggers
			wm.lock.Unlock()
			wm.dispatchRequeueWithOp(requeueFn, "", map[string][]kyverno.ResourceSpec{
				policyName: {triggerCopy},
			})
		}()
	}
	wm.skippedTriggers[policyName][trigger.UID] = skippedTriggerState{
		trigger:   *trigger,
		seq:       evalToken,
		expiresAt: expiresAt,
		cancel:    expCancel,
	}
}

func (wm *WatchManager) checkTriggerSkippedLocked(policyName string, triggerUID types.UID) (activeSkip bool, expiredPendingReeval bool) {
	state, skipped := wm.skippedTriggers[policyName][triggerUID]
	if !skipped {
		return false, false
	}
	if !state.expiresAt.IsZero() && wm.now().After(state.expiresAt) {
		// Retain the expired marker until a completed evaluation replaces it, keeping direct
		// source copying blocked and forcing trigger requeues on intervening source updates.
		return false, true
	}
	return true, false
}

func (wm *WatchManager) isTriggerSkippedLocked(policyName string, triggerUID types.UID) bool {
	activeSkip, _ := wm.checkTriggerSkippedLocked(policyName, triggerUID)
	return activeSkip
}

// RequeuePolicyTriggers schedules background re-evaluation for all known triggers of policyName
// (skipped triggers, active source-watched triggers, and cached downstreams) when PolicyExceptions
// referencing policyName are added, updated, or deleted.
func (wm *WatchManager) RequeuePolicyTriggers(policyName string) int {
	if wm == nil || policyName == "" {
		return 0
	}
	var (
		requeueFn RequeueTriggerFunc
		toRequeue map[string][]kyverno.ResourceSpec
	)
	wm.lock.Lock()
	if wm.shuttingDown || wm.requeueTriggers == nil {
		wm.lock.Unlock()
		return 0
	}
	requeueFn = wm.requeueTriggers
	for _, state := range wm.skippedTriggers[policyName] {
		appendUniqueTrigger(&toRequeue, policyName, state.trigger)
	}
	for _, entry := range wm.watchedSources[policyName] {
		appendUniqueTrigger(&toRequeue, policyName, entry.trigger)
	}
	for _, dw := range wm.dynamicWatchers {
		if dw == nil {
			continue
		}
		for _, res := range dw.metadataCache {
			if matchesResourcePolicy(res, policyName) {
				appendUniqueTrigger(&toRequeue, policyName, common.TriggerFromLabels(res.Labels))
			}
		}
	}
	for _, res := range wm.unmappedAcknowledged[policyName] {
		appendUniqueTrigger(&toRequeue, policyName, common.TriggerFromLabels(res.Labels))
	}
	wm.lock.Unlock()

	count := len(toRequeue[policyName])
	if count > 0 {
		wm.dispatchRequeueWithOp(requeueFn, "", toRequeue)
	}
	return count
}

func (wm *WatchManager) clearTriggerSkippedLocked(policyName string, triggerUID types.UID) {
	if byTrigger, ok := wm.skippedTriggers[policyName]; ok {
		if prev, exists := byTrigger[triggerUID]; exists && prev.cancel != nil {
			prev.cancel()
		}
		delete(byTrigger, triggerUID)
		if len(byTrigger) == 0 {
			delete(wm.skippedTriggers, policyName)
		}
	}
}

func (wm *WatchManager) rememberSourceKeyLocked(policyName string, key sourceWatchKey) {
	if slices.Contains(wm.sourceRefs[policyName], key) {
		return
	}
	wm.sourceRefs[policyName] = append(wm.sourceRefs[policyName], key)
	wm.sourceRefCount[key]++
}

func (wm *WatchManager) deleteTriggerSourcesEntryLocked(policyName string, triggerUID types.UID) {
	if byTrigger, ok := wm.watchedSources[policyName]; ok {
		delete(byTrigger, triggerUID)
		if len(byTrigger) == 0 {
			delete(wm.watchedSources, policyName)
		}
	}
	wm.reconcileSourceRefsLocked(policyName)
}

func (wm *WatchManager) recordTriggerRemovedSeqLocked(policyName string, triggerUID types.UID, seq uint64) {
	if triggerUID == "" || seq == 0 {
		return
	}
	if wm.triggerRemovedSeq == nil {
		wm.triggerRemovedSeq = map[string]map[types.UID]uint64{}
	}
	if wm.triggerRemovedSeq[policyName] == nil {
		wm.triggerRemovedSeq[policyName] = map[types.UID]uint64{}
	}
	if seq > wm.triggerRemovedSeq[policyName][triggerUID] {
		wm.triggerRemovedSeq[policyName][triggerUID] = seq
	}
}

func (wm *WatchManager) removeTriggerSourcesLocked(policyName string, trigger *kyverno.ResourceSpec) {
	if policyName == "" {
		return
	}
	if trigger == nil {
		if wm.policySourceGen == nil {
			wm.policySourceGen = map[string]uint64{}
		}
		wm.policySourceGen[policyName]++
		delete(wm.watchedSources, policyName)
		delete(wm.triggerSourceSeq, policyName)
		delete(wm.triggerRemovedSeq, policyName)
		wm.reconcileSourceRefsLocked(policyName)
		return
	}
	if trigger.UID != "" {
		wm.recordTriggerRemovedSeqLocked(policyName, trigger.UID, wm.nextSourceEvalTokenLocked(policyName, trigger.UID))
	}
	wm.deleteTriggerSourcesEntryLocked(policyName, trigger.UID)
}

func (wm *WatchManager) reconcileSourceRefsLocked(policyName string) {
	desired := make(map[sourceWatchKey]bool)
	for _, entry := range wm.watchedSources[policyName] {
		for _, src := range entry.sources {
			desired[watchKeyForSource(src)] = true
		}
	}
	oldKeys := append([]sourceWatchKey(nil), wm.sourceRefs[policyName]...)
	kept := make([]sourceWatchKey, 0, len(desired))
	for _, key := range oldKeys {
		if desired[key] {
			kept = append(kept, key)
			continue
		}
		wm.releaseSourceKeyLocked(key)
	}
	if len(kept) == 0 {
		delete(wm.sourceRefs, policyName)
	} else {
		wm.sourceRefs[policyName] = kept
	}
}

func (wm *WatchManager) releaseSourceKeyLocked(key sourceWatchKey) {
	if _, counted := wm.sourceRefCount[key]; counted {
		wm.sourceRefCount[key]--
	}
	if wm.sourceRefCount[key] <= 0 {
		if existing, exists := wm.sourceWatchers[key]; exists {
			existing.stop()
			delete(wm.sourceWatchers, key)
		}
		delete(wm.sourceRefCount, key)
	}
}

func (wm *WatchManager) sourceResourceClient(gvr schema.GroupVersionResource, namespace string) dynamic.ResourceInterface {
	nri := wm.client.GetDynamicInterface().Resource(gvr)
	if namespace != "" {
		return nri.Namespace(namespace)
	}
	return nri
}

func (wm *WatchManager) getSourceListTimeout() time.Duration {
	if wm.sourceListTimeout > 0 {
		return wm.sourceListTimeout
	}
	return defaultSourceListTimeout
}

func (wm *WatchManager) getSourceRetryInterval() time.Duration {
	if wm.sourceRetryInterval > 0 {
		return wm.sourceRetryInterval
	}
	return defaultSourceRetryInterval
}

func (wm *WatchManager) sourceChangedSinceObservationForTrigger(
	parentCtx context.Context,
	policyName string,
	triggerUID types.UID,
	src libs.WatchedSource,
) (bool, error) {
	if wm.client == nil || wm.client.GetDynamicInterface() == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(parentCtx, wm.getSourceListTimeout())
	defer cancel()

	resClient := wm.sourceResourceClient(src.GVR, src.Namespace)
	if src.Name != "" {
		obj, err := resClient.Get(ctx, src.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				if src.Found && src.UID != "" {
					_ = wm.deleteClonesByPolicyTriggerSourceUID(parentCtx, policyName, triggerUID, src.UID)
				}
				return src.Found, nil
			}
			return false, err
		}
		existsNow := obj != nil && obj.GetLabels()[kyverno.LabelAppManagedBy] != kyverno.ValueKyvernoApp
		if existsNow != src.Found {
			return true, nil
		}
		if existsNow && src.UID != "" && obj.GetUID() != src.UID {
			return true, nil
		}
		if existsNow && src.ResourceVersion != "" && obj.GetResourceVersion() != src.ResourceVersion {
			return true, nil
		}
		return false, nil
	}

	opts := metav1.ListOptions{}
	if len(src.Selector) > 0 {
		opts.LabelSelector = labels.SelectorFromSet(src.Selector).String()
	}
	list, err := resClient.List(ctx, opts)
	if err != nil {
		return false, err
	}
	if list == nil {
		return false, errors.New("source catch-up list returned nil response")
	}
	var currentItemRVs map[types.UID]string
	nonKyvernoCount := 0
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetLabels()[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp {
			continue
		}
		nonKyvernoCount++
		if uid := item.GetUID(); uid != "" {
			if currentItemRVs == nil {
				currentItemRVs = make(map[types.UID]string)
			}
			currentItemRVs[uid] = item.GetResourceVersion()
		}
	}
	if !src.Found {
		return nonKyvernoCount > 0, nil
	}
	if nonKyvernoCount == 0 {
		return true, nil
	}
	return !maps.Equal(src.ItemRVs, currentItemRVs), nil
}

func (wm *WatchManager) registerWatchers(policyName string, trigger *kyverno.ResourceSpec, generatedResources []*unstructured.Unstructured, useServerSideApply bool, reconcile bool) error {
	wm.lock.Lock()
	defer wm.lock.Unlock()
	if wm.shuttingDown {
		return nil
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

		gvr := mapping.Resource
		logger.V(2).Info("processing generated resource", "gvr", gvr, "name", resource.GetName())
		newGVRs[gvr] = true

		// if an entry for this GVR exists, update cache and ensure the watcher is running
		if existing := wm.dynamicWatchers[gvr]; existing != nil {
			wm.pruneStalePendingCloneDeletesOnSyncLocked(gvr, resource.GetUID(), types.UID(resource.GetLabels()[common.GenerateSourceUIDLabel]))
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
		wm.pruneStalePendingCloneDeletesOnSyncLocked(gvr, resource.GetUID(), types.UID(resource.GetLabels()[common.GenerateSourceUIDLabel]))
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
					wm.deleteCachedDownstream(logger, oldWatcher, uid, oldWatcher.metadataCache[uid])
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
	return nil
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
	wm.lock.Lock()
	defer wm.lock.Unlock()

	logger := wm.log.WithValues("policyName", policyName)
	logger.V(2).Info("deleting downstream resources for policy")

	wm.walkDownstreams(policyName, trigger, func(watcher *watcher, uid types.UID, res Resource) {
		wm.deleteCachedDownstream(logger, watcher, uid, res)
	})
	if trigger != nil && trigger.UID != "" {
		wm.clearTriggerSkippedLocked(policyName, trigger.UID)
	} else {
		delete(wm.skippedTriggers, policyName)
	}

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
			if err := wm.deleteResourceWithUID(res, uid); err != nil && !apierrors.IsNotFound(err) {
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
			wm.deleteCachedDownstream(logger, watcher, uid, watcher.metadataCache[uid])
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
	return wm.deleteResourceWithUIDContext(context.TODO(), res, uid)
}

func (wm *WatchManager) deleteResourceWithUIDContext(ctx context.Context, res Resource, uid types.UID) error {
	return wm.deleteResourceWithUIDAndRVContext(ctx, res, uid, "")
}

func (wm *WatchManager) deleteResourceWithUIDAndRVContext(ctx context.Context, res Resource, uid types.UID, rv string) error {
	options := metav1.DeleteOptions{}
	if uid != "" || rv != "" {
		precond := &metav1.Preconditions{}
		if uid != "" {
			precond.UID = &uid
		}
		if rv != "" {
			precond.ResourceVersion = &rv
		}
		options.Preconditions = precond
	}
	return wm.client.DeleteResource(ctx, res.Data.GetAPIVersion(), res.Data.GetKind(), res.Namespace, res.Name, false, options)
}

// deleteCachedDownstream deletes one generated object and drops its cache entry
// when the delete succeeds or the object is already gone. Any other error keeps
// the entry so a later pass can retry.
func (wm *WatchManager) deleteCachedDownstream(logger logr.Logger, watcher *watcher, uid types.UID, res Resource) bool {
	logger.V(4).Info("deleting downstream resource", "kind", res.Data.GetKind(), "name", res.Name, "namespace", res.Namespace)
	err := wm.deleteResourceWithUID(res, uid)
	if err != nil && !apierrors.IsNotFound(err) {
		logger.Error(err, "failed to delete downstream resource", "name", res.Name, "namespace", res.Namespace)
		return false
	}
	if apierrors.IsNotFound(err) {
		logger.V(4).Info("downstream resource already gone", "name", res.Name, "namespace", res.Namespace)
	} else {
		logger.V(4).Info("downstream resource deleted", "name", res.Name, "namespace", res.Namespace)
	}
	delete(watcher.metadataCache, uid)
	return true
}

// namespaceMissing reports whether namespace has been deleted. A cluster scoped
// downstream has no namespace, so a failed recreate keeps its cache entry.
func (wm *WatchManager) namespaceMissing(namespace string) bool {
	if namespace == "" {
		return false
	}
	_, err := wm.client.GetResource(context.TODO(), "v1", "Namespace", "", namespace)
	return apierrors.IsNotFound(err)
}

// RemoveWatchersForPolicy removes all downstream resources and watchers for a given policy name.
func (wm *WatchManager) RemoveWatchersForPolicy(policyName string, deleteDownstream bool) {
	inflightDones := wm.removeWatchersForPolicyLocked(policyName, deleteDownstream)
	for _, done := range inflightDones {
		<-done
	}
}

func (wm *WatchManager) removeWatchersForPolicyLocked(policyName string, deleteDownstream bool) []<-chan struct{} {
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
					// remove the resource from the metadata cache
					delete(watcher.metadataCache, uid)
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
				}
				delete(wm.refCount, gvr)
			}
		}
		// Clean up the policy reference
		delete(wm.policyRefs, policyName)
	} else {
		logger.V(4).Info("no watchers found for policy")
	}
	wm.removeTriggerSourcesLocked(policyName, nil)
	for _, st := range wm.skippedTriggers[policyName] {
		if st.cancel != nil {
			st.cancel()
		}
	}
	delete(wm.skippedTriggers, policyName)
	delete(wm.pendingSourceRequeues, policyName)
	for k := range wm.pendingCloneDeletes {
		if k.policyKey == policyName {
			delete(wm.pendingCloneDeletes, k)
		}
	}
	inflightDones := make([]<-chan struct{}, 0, len(wm.inflightCloneDeletes[policyName]))
	for done := range wm.inflightCloneDeletes[policyName] {
		inflightDones = append(inflightDones, done)
	}
	return inflightDones
}

// Shutdown permanently stops all watchers, cancels in-flight watch/list I/O, prevents new
// registrations, and waits for all consumer/retry goroutines to finish.
func (wm *WatchManager) Shutdown() {
	wm.lock.Lock()
	wm.shuttingDown = true
	wm.lock.Unlock()
	wm.StopWatchers()
}

// StopWatchers stops all dynamic and source watchers, waits for in-flight watch callbacks to
// finish, and clears the internal state.
func (wm *WatchManager) StopWatchers() {
	for {
		wm.lock.Lock()
		if wm.watchCancel != nil {
			wm.watchCancel()
			wm.watchCancel = nil
			wm.watchCtx = nil
		}
		for _, watcher := range wm.dynamicWatchers {
			if watcher.watcher != nil {
				watcher.watcher.Stop()
			}
		}
		for _, sw := range wm.sourceWatchers {
			sw.stop()
		}
		dones := make([]<-chan struct{}, 0, len(wm.inflightWatchers))
		for done := range wm.inflightWatchers {
			dones = append(dones, done)
		}
		for _, byPolicy := range wm.inflightCloneDeletes {
			for done := range byPolicy {
				dones = append(dones, done)
			}
		}
		wm.dynamicWatchers = map[schema.GroupVersionResource]*watcher{}
		wm.policyRefs = map[string][]schema.GroupVersionResource{}
		wm.sourceWatchers = map[sourceWatchKey]*sourceWatcher{}
		wm.sourceRefs = map[string][]sourceWatchKey{}
		wm.sourceRefCount = map[sourceWatchKey]int{}
		wm.watchedSources = map[string]map[types.UID]triggerWatchedSources{}
		wm.skippedTriggers = nil
		wm.triggerSourceSeq = map[string]map[types.UID]uint64{}
		wm.triggerRemovedSeq = map[string]map[types.UID]uint64{}
		wm.pendingSourceRequeues = map[string][]pendingSourceRequeue{}
		wm.requeueRetrying = map[string]bool{}
		wm.pendingCloneDeletes = nil
		wm.cloneDeleteRetrying = false
		wm.refCount = map[schema.GroupVersionResource]int{}
		wm.unmappedAcknowledged = map[string]map[types.UID]Resource{}
		drainHook := wm.onStopWatchersDrain
		wm.lock.Unlock()
		if len(dones) == 0 {
			return
		}
		if drainHook != nil {
			drainHook(len(dones))
		}
		for _, done := range dones {
			<-done
		}
	}
}

func (wm *WatchManager) ensureWatchContextLocked() context.Context {
	if wm.watchCtx == nil {
		wm.watchCtx, wm.watchCancel = context.WithCancel(context.Background())
	}
	return wm.watchCtx
}

func (wm *WatchManager) registerInflightLocked() chan struct{} {
	done := make(chan struct{})
	if wm.inflightWatchers == nil {
		wm.inflightWatchers = map[chan struct{}]struct{}{}
	}
	wm.inflightWatchers[done] = struct{}{}
	return done
}

func (wm *WatchManager) finishInflight(done chan struct{}) {
	wm.lock.Lock()
	delete(wm.inflightWatchers, done)
	close(done)
	wm.lock.Unlock()
}

func (wm *WatchManager) listSourceState(parentCtx context.Context, key sourceWatchKey) (string, map[types.UID]sourceObjState, error) {
	if wm.client == nil || wm.client.GetDynamicInterface() == nil {
		return "", nil, errors.New("dynamic client is not configured")
	}
	listCtx, cancel := context.WithTimeout(parentCtx, wm.getSourceListTimeout())
	defer cancel()

	list, err := wm.sourceResourceClient(key.GVR, key.Namespace).List(listCtx, metav1.ListOptions{})
	if err != nil {
		return "", nil, err
	}
	if list == nil {
		return "", nil, errors.New("source list returned nil response")
	}
	rv := list.GetResourceVersion()
	if rv == "" || rv == "0" {
		// Real apiservers always populate ListMeta.ResourceVersion on a successful LIST;
		// in-memory fake dynamic trackers leave it empty while RetryWatcher requires >= "1".
		rv = "1"
	}
	initialObjects := make(map[types.UID]sourceObjState, len(list.Items))
	for i := range list.Items {
		item := &list.Items[i]
		if item.GetLabels()[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp {
			continue
		}
		if uid := item.GetUID(); uid != "" {
			initialObjects[uid] = snapshotSourceObj(item)
		}
	}
	return rv, initialObjects, nil
}

func snapshotSourceObj(obj *unstructured.Unstructured) sourceObjState {
	return sourceObjState{
		name:            obj.GetName(),
		namespace:       obj.GetNamespace(),
		resourceVersion: obj.GetResourceVersion(),
		labels:          maps.Clone(obj.GetLabels()),
	}
}

func (wm *WatchManager) newSourceRetryWatcher(swCtx context.Context, key sourceWatchKey, resourceVersion string) (watch.Interface, error) {
	logger := wm.log.WithValues("gvr", key.GVR.String(), "namespace", key.Namespace, "resourceVersion", resourceVersion)
	watchFunc := func(options metav1.ListOptions) (watch.Interface, error) {
		w, err := wm.sourceResourceClient(key.GVR, key.Namespace).Watch(swCtx, options)
		if err != nil && swCtx.Err() == nil {
			logger.Error(err, "failed to watch source")
		}
		return w, err
	}
	return watchTools.NewRetryWatcherWithContext(swCtx, resourceVersion, &cache.ListWatch{WatchFunc: watchFunc})
}

func (wm *WatchManager) prepareSourceWatcher(parentCtx context.Context, key sourceWatchKey) (*sourceWatcher, watch.Interface, error) {
	rv, initialObjects, err := wm.listSourceState(parentCtx, key)
	if err != nil {
		return nil, nil, err
	}
	swCtx, swCancel := context.WithCancel(parentCtx)
	watchInterface, err := wm.newSourceRetryWatcher(swCtx, key, rv)
	if err != nil {
		swCancel()
		return nil, nil, err
	}
	sw := &sourceWatcher{
		ctx:         swCtx,
		cancel:      swCancel,
		activeWatch: watchInterface,
		lastObjects: initialObjects,
	}
	return sw, watchInterface, nil
}

func (wm *WatchManager) runSourceWatcher(key sourceWatchKey, sw *sourceWatcher, initialWatch watch.Interface, done chan struct{}) {
	logger := wm.log.WithValues("gvr", key.GVR.String(), "namespace", key.Namespace)
	defer func() {
		sw.markClosed()
		wm.finishInflight(done)
	}()

	currentWatch := initialWatch
	for {
		for event := range currentWatch.ResultChan() {
			if event.Type == watch.Error {
				logger.Error(errors.New("source watch error event received"), "source watch error event received", "event", event.Object)
				continue
			}
			obj, ok := event.Object.(*unstructured.Unstructured)
			if !ok || obj == nil {
				continue
			}
			switch event.Type {
			case watch.Added:
				wm.handleSourceAdd(sw, key, obj)
			case watch.Modified:
				wm.handleSourceUpdate(sw, key, obj)
			case watch.Deleted:
				wm.handleSourceDelete(sw, key, obj)
			}
		}
		if sw.isStopped() || sw.ctx.Err() != nil {
			return
		}
		nextWatch, ok := wm.reconnectSourceWatcher(key, sw)
		if !ok {
			return
		}
		currentWatch = nextWatch
	}
}

func (wm *WatchManager) reconnectSourceWatcher(key sourceWatchKey, sw *sourceWatcher) (watch.Interface, bool) {
	backoff := wm.getSourceRetryInterval()
	for {
		if sw.isStopped() || sw.ctx.Err() != nil {
			return nil, false
		}
		wm.lock.Lock()
		stillActive := !wm.shuttingDown && wm.sourceWatchers[key] == sw
		wm.lock.Unlock()
		if !stillActive {
			return nil, false
		}

		rv, freshObjects, err := wm.listSourceState(sw.ctx, key)
		if err == nil {
			newWatch, watchErr := wm.newSourceRetryWatcher(sw.ctx, key, rv)
			if watchErr == nil {
				if !sw.setActiveWatch(newWatch) {
					newWatch.Stop()
					return nil, false
				}
				wm.reconcileSourceStateAfterReconnect(sw, key, freshObjects)
				return newWatch, true
			}
		}

		timer := time.NewTimer(backoff)
		select {
		case <-sw.ctx.Done():
			timer.Stop()
			return nil, false
		case <-timer.C:
		}
		if backoff < maxSourceRetryInterval {
			backoff *= 2
			if backoff > maxSourceRetryInterval {
				backoff = maxSourceRetryInterval
			}
		}
	}
}

func (wm *WatchManager) reconcileSourceStateAfterReconnect(sw *sourceWatcher, key sourceWatchKey, freshObjects map[types.UID]sourceObjState) {
	sw.mu.Lock()
	prevMap := sw.lastObjects
	sw.lastObjects = freshObjects
	sw.mu.Unlock()

	type reconnectCleanupTarget struct {
		policyKey string
		trigger   kyverno.ResourceSpec
		sourceUID types.UID
	}
	var (
		requeueFn      RequeueTriggerFunc
		toRequeue      map[string][]kyverno.ResourceSpec
		cleanupTargets []reconnectCleanupTarget
		cleanupCtx     context.Context
	)
	wm.lock.Lock()
	if wm.sourceWatchers[key] == sw {
		requeueFn = wm.requeueTriggers
		cleanupCtx = wm.ensureWatchContextLocked()
		for policyKey, byTrigger := range wm.watchedSources {
			for _, entry := range byTrigger {
				if shouldRequeueAfterReconnect(entry.sources, key, prevMap, freshObjects) {
					appendUniqueTrigger(&toRequeue, policyKey, entry.trigger)
				}
				for uid, prev := range prevMap {
					if _, stillExists := freshObjects[uid]; stillExists {
						continue
					}
					for _, src := range entry.sources {
						if watchKeyForSource(src) != key {
							continue
						}
						if sourceObservedUID(src, uid) || matchesSourceMeta(src, key.GVR, prev.namespace, prev.name, prev.labels) {
							cleanupTargets = append(cleanupTargets, reconnectCleanupTarget{
								policyKey: policyKey,
								trigger:   entry.trigger,
								sourceUID: uid,
							})
							break
						}
					}
				}
			}
		}
	}
	wm.lock.Unlock()

	for _, target := range cleanupTargets {
		if !wm.deleteClonesByPolicyTriggerSourceUID(cleanupCtx, target.policyKey, target.trigger.UID, target.sourceUID) {
			appendUniqueTrigger(&toRequeue, target.policyKey, target.trigger)
		}
	}
	wm.dispatchRequeueWithOp(requeueFn, "", toRequeue)
}

func shouldRequeueAfterReconnect(sources []libs.WatchedSource, key sourceWatchKey, prevMap, freshMap map[types.UID]sourceObjState) bool {
	for _, src := range sources {
		if watchKeyForSource(src) != key {
			continue
		}
		for uid, curr := range freshMap {
			matchedCurr := matchesSourceMeta(src, key.GVR, curr.namespace, curr.name, curr.labels)
			prev, existed := prevMap[uid]
			if !existed {
				if matchedCurr {
					return true
				}
				continue
			}
			matchedPrev := matchesSourceMeta(src, key.GVR, prev.namespace, prev.name, prev.labels)
			if matchedPrev != matchedCurr {
				return true
			}
			if matchedCurr && prev.resourceVersion != curr.resourceVersion {
				return true
			}
		}
		for uid, prev := range prevMap {
			if _, stillExists := freshMap[uid]; !stillExists {
				if matchesSourceMeta(src, key.GVR, prev.namespace, prev.name, prev.labels) {
					return true
				}
			}
		}
	}
	return false
}

func appendUniqueTrigger(toRequeue *map[string][]kyverno.ResourceSpec, policyKey string, trigger kyverno.ResourceSpec) {
	if policyKey == "" || trigger.UID == "" {
		return
	}
	if *toRequeue == nil {
		*toRequeue = map[string][]kyverno.ResourceSpec{}
	}
	for _, existing := range (*toRequeue)[policyKey] {
		if existing.UID == trigger.UID {
			return
		}
	}
	(*toRequeue)[policyKey] = append((*toRequeue)[policyKey], trigger)
}

func (wm *WatchManager) handleSourceAdd(sw *sourceWatcher, key sourceWatchKey, obj *unstructured.Unstructured) {
	if obj == nil || obj.GetLabels()[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp {
		return
	}
	if uid := obj.GetUID(); uid != "" {
		sw.mu.Lock()
		sw.lastObjects[uid] = snapshotSourceObj(obj)
		sw.mu.Unlock()
	}

	var (
		requeueFn RequeueTriggerFunc
		toRequeue map[string][]kyverno.ResourceSpec
	)
	wm.lock.Lock()
	if wm.sourceWatchers[key] == sw {
		requeueFn = wm.requeueTriggers
		for policyKey, byTrigger := range wm.watchedSources {
			for _, entry := range byTrigger {
				for _, src := range entry.sources {
					if watchKeyForSource(src) == key && matchesWatchedSource(src, key.GVR, obj) {
						appendUniqueTrigger(&toRequeue, policyKey, entry.trigger)
						break
					}
				}
			}
		}
	}
	wm.lock.Unlock()

	wm.dispatchRequeueWithOp(requeueFn, admissionv1.Create, toRequeue)
}

type cachedDownstreamCheck struct {
	apiVersion string
	kind       string
	namespace  string
	name       string
	uid        types.UID
	sourceUID  types.UID
}

// collectFastPathLivenessChecksLocked separates full-set downstream validation (livenessChecks)
// from propagation targeting: livenessChecks ensures no generated clone for the trigger was deleted
// or relabeled out-of-band, while actual propagation in handleUpdateFromWatcher updates only clones
// whose GenerateSourceUIDLabel matches sourceUID.
func (wm *WatchManager) collectFastPathLivenessChecksLocked(
	policyKey string,
	entry triggerWatchedSources,
	gvr schema.GroupVersionResource,
	sourceUID types.UID,
	updatedObj *unstructured.Unstructured,
) ([]cachedDownstreamCheck, bool) {
	if sourceUID == "" || !entry.complete || !entry.allowDirectClone || entry.expectedDownstreams <= 0 {
		return nil, false
	}
	var observed []libs.WatchedSource
	for _, src := range entry.sources {
		if src.GVR == gvr && sourceObservedUID(src, sourceUID) {
			observed = append(observed, src)
		}
	}
	if len(observed) != 1 {
		return nil, false
	}
	if updatedObj != nil {
		if !matchesWatchedSource(observed[0], gvr, updatedObj) {
			return nil, false
		}
		if observed[0].Name != "" {
			for _, src := range entry.sources {
				if src.GVR == gvr &&
					(src.Namespace == "" || src.Namespace == updatedObj.GetNamespace()) &&
					len(src.Selector) > 0 &&
					!matchesWatchedSource(src, gvr, updatedObj) {
					return nil, false
				}
			}
		}
	}
	dw, exists := wm.dynamicWatchers[gvr]
	if !exists || dw == nil || dw.watcher == nil {
		return nil, false
	}
	livenessChecks := make([]cachedDownstreamCheck, 0, entry.expectedDownstreams)
	matchingSourceTargets := 0
	for _, refGVR := range wm.policyRefs[policyKey] {
		w := wm.dynamicWatchers[refGVR]
		if w == nil || w.watcher == nil {
			return nil, false
		}
		for cachedUID, res := range w.metadataCache {
			if !matchesResourcePolicy(res, policyKey) {
				continue
			}
			if types.UID(res.Labels[common.GenerateTriggerUIDLabel]) != entry.trigger.UID {
				continue
			}
			resSourceUID := types.UID(res.Labels[common.GenerateSourceUIDLabel])
			if res.Hash == "" || resSourceUID == "" || res.Data == nil {
				return nil, false
			}
			if resSourceUID == sourceUID && refGVR != gvr {
				return nil, false
			}
			livenessChecks = append(livenessChecks, cachedDownstreamCheck{
				apiVersion: res.Data.GetAPIVersion(),
				kind:       res.Data.GetKind(),
				namespace:  res.Namespace,
				name:       res.Name,
				uid:        cachedUID,
				sourceUID:  resSourceUID,
			})
			if refGVR == gvr && resSourceUID == sourceUID {
				matchingSourceTargets++
			}
		}
	}
	if matchingSourceTargets == 0 || len(livenessChecks) != entry.expectedDownstreams {
		return nil, false
	}
	return livenessChecks, true
}

func (wm *WatchManager) allDownstreamsLive(parentCtx context.Context, checks []cachedDownstreamCheck) bool {
	if wm.client == nil || len(checks) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(parentCtx, wm.getSourceListTimeout())
	defer cancel()
	for _, d := range checks {
		if d.apiVersion == "" || d.kind == "" || d.name == "" || d.uid == "" || d.sourceUID == "" {
			return false
		}
		live, err := wm.client.GetResource(ctx, d.apiVersion, d.kind, d.namespace, d.name)
		if err != nil || live == nil || live.GetUID() != d.uid {
			return false
		}
		if types.UID(live.GetLabels()[common.GenerateSourceUIDLabel]) != d.sourceUID {
			return false
		}
	}
	return true
}

func (wm *WatchManager) handledByDownstreamFastPathLocked(
	policyKey string,
	entry triggerWatchedSources,
	gvr schema.GroupVersionResource,
	sourceUID types.UID,
	updatedObj *unstructured.Unstructured,
) bool {
	_, ok := wm.collectFastPathLivenessChecksLocked(policyKey, entry, gvr, sourceUID, updatedObj)
	return ok
}

func (wm *WatchManager) handleSourceUpdate(sw *sourceWatcher, key sourceWatchKey, obj *unstructured.Unstructured) {
	if obj == nil {
		return
	}
	uid := obj.GetUID()
	isManaged := obj.GetLabels()[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp
	sw.mu.Lock()
	prevObj, hadPrev := sw.lastObjects[uid]
	if isManaged {
		if !hadPrev {
			sw.mu.Unlock()
			return
		}
		delete(sw.lastObjects, uid)
	} else if uid != "" {
		sw.lastObjects[uid] = snapshotSourceObj(obj)
	}
	sw.mu.Unlock()

	type pendingFastPathVerify struct {
		policyKey string
		trigger   kyverno.ResourceSpec
		checks    []cachedDownstreamCheck
	}
	var (
		requeueFn RequeueTriggerFunc
		toRequeue map[string][]kyverno.ResourceSpec
		toVerify  []pendingFastPathVerify
		verifyCtx context.Context
	)
	wm.lock.Lock()
	if wm.sourceWatchers[key] == sw {
		requeueFn = wm.requeueTriggers
		verifyCtx = wm.ensureWatchContextLocked()
		for policyKey, byTrigger := range wm.watchedSources {
			for _, entry := range byTrigger {
				needsRequeue := false
				var fastPathChecks []cachedDownstreamCheck
				for _, src := range entry.sources {
					if watchKeyForSource(src) != key {
						continue
					}
					matchedBefore := hadPrev && matchesSourceMeta(src, key.GVR, prevObj.namespace, prevObj.name, prevObj.labels)
					matchesNow := matchesWatchedSource(src, key.GVR, obj)
					if matchedBefore != matchesNow {
						needsRequeue = true
						break
					}
					if matchesNow && prevObj.resourceVersion != obj.GetResourceVersion() {
						checks, ok := wm.collectFastPathLivenessChecksLocked(policyKey, entry, key.GVR, uid, obj)
						if !ok {
							needsRequeue = true
							break
						}
						fastPathChecks = checks
					}
				}
				if needsRequeue {
					appendUniqueTrigger(&toRequeue, policyKey, entry.trigger)
				} else if len(fastPathChecks) > 0 {
					toVerify = append(toVerify, pendingFastPathVerify{
						policyKey: policyKey,
						trigger:   entry.trigger,
						checks:    fastPathChecks,
					})
				}
			}
		}
	}
	wm.lock.Unlock()

	for _, v := range toVerify {
		if wm.hasPolicyExceptions(v.policyKey) || !wm.allDownstreamsLive(verifyCtx, v.checks) {
			appendUniqueTrigger(&toRequeue, v.policyKey, v.trigger)
		}
	}

	wm.dispatchRequeueWithOp(requeueFn, admissionv1.Update, toRequeue)
}

func (wm *WatchManager) registerInflightCloneDeleteLocked(policyKey string) chan struct{} {
	done := make(chan struct{})
	if wm.inflightCloneDeletes == nil {
		wm.inflightCloneDeletes = map[string]map[chan struct{}]struct{}{}
	}
	if wm.inflightCloneDeletes[policyKey] == nil {
		wm.inflightCloneDeletes[policyKey] = map[chan struct{}]struct{}{}
	}
	wm.inflightCloneDeletes[policyKey][done] = struct{}{}
	return done
}

func (wm *WatchManager) finishInflightCloneDelete(policyKey string, done chan struct{}) {
	wm.lock.Lock()
	if byPolicy, ok := wm.inflightCloneDeletes[policyKey]; ok {
		delete(byPolicy, done)
		if len(byPolicy) == 0 {
			delete(wm.inflightCloneDeletes, policyKey)
		}
	}
	close(done)
	wm.lock.Unlock()
}

func liveCloneMatchesPendingKey(liveObj *unstructured.Unstructured, origLabels map[string]string, k pendingCloneDeleteKey) bool {
	if liveObj == nil || liveObj.GetUID() != k.downstreamUID {
		return false
	}
	liveLabels := liveObj.GetLabels()
	if liveLabels[kyverno.LabelAppManagedBy] != kyverno.ValueKyvernoApp {
		return false
	}
	if types.UID(liveLabels[common.GenerateSourceUIDLabel]) != k.sourceUID {
		return false
	}
	if k.triggerUID != "" && types.UID(liveLabels[common.GenerateTriggerUIDLabel]) != k.triggerUID {
		return false
	}
	if k.policyKey != "" {
		if matchesPolicyKey(liveLabels, k.policyKey) {
			return true
		}
		// Allow legacy unmarked objects only when neither original nor live labels carry scope
		// and policy-name + trigger identity labels remain unchanged.
		_, liveMarked := liveLabels[common.GeneratePolicyScopeLabel]
		_, origMarked := origLabels[common.GeneratePolicyScopeLabel]
		if liveMarked || origMarked {
			return false
		}
		_, policyName, err := cache.SplitMetaNamespaceKey(k.policyKey)
		if err != nil || liveLabels[common.GeneratePolicyLabel] != policyName {
			return false
		}
		if liveLabels[common.GenerateTriggerNSLabel] != origLabels[common.GenerateTriggerNSLabel] ||
			liveLabels[common.GenerateTriggerKindLabel] != origLabels[common.GenerateTriggerKindLabel] {
			return false
		}
	}
	return true
}

func (wm *WatchManager) attemptPendingCloneDelete(parentCtx context.Context, k pendingCloneDeleteKey, scheduleRetry bool) bool {
	wm.lock.Lock()
	if wm.shuttingDown {
		wm.lock.Unlock()
		return false
	}
	overrideRV, stillPending := wm.pendingCloneDeletes[k]
	if !stillPending {
		wm.lock.Unlock()
		return true
	}
	if k.policyKey != "" && k.triggerUID != "" && wm.pendingGenerates[generateKey(k.policyKey, k.triggerUID)] != nil {
		if scheduleRetry {
			wm.startCloneDeleteRetryWorkerLocked()
		}
		wm.lock.Unlock()
		return false
	}
	dw := wm.dynamicWatchers[k.gvr]
	if dw == nil {
		delete(wm.pendingCloneDeletes, k)
		wm.lock.Unlock()
		return true
	}
	res, exists := dw.metadataCache[k.downstreamUID]
	if !exists || res.Data == nil ||
		types.UID(res.Labels[common.GenerateSourceUIDLabel]) != k.sourceUID ||
		(k.policyKey != "" && !matchesResourcePolicy(res, k.policyKey)) ||
		(k.triggerUID != "" && types.UID(res.Labels[common.GenerateTriggerUIDLabel]) != k.triggerUID) {
		delete(wm.pendingCloneDeletes, k)
		wm.lock.Unlock()
		return true
	}
	checkedRV := overrideRV
	if checkedRV == "" {
		checkedRV = res.Data.GetResourceVersion()
	}
	resCopy := res
	resCopy.Data = res.Data.DeepCopy()
	done := wm.registerInflightCloneDeleteLocked(k.policyKey)
	wm.lock.Unlock()
	defer wm.finishInflightCloneDelete(k.policyKey, done)

	delCtx, cancel := context.WithTimeout(parentCtx, wm.getSourceListTimeout())
	err := wm.deleteResourceWithUIDAndRVContext(delCtx, resCopy, k.downstreamUID, checkedRV)
	cancel()
	if err == nil || apierrors.IsNotFound(err) {
		wm.lock.Lock()
		if dw := wm.dynamicWatchers[k.gvr]; dw != nil {
			if cur, ok := dw.metadataCache[k.downstreamUID]; ok &&
				types.UID(cur.Labels[common.GenerateSourceUIDLabel]) == k.sourceUID &&
				(k.policyKey == "" || matchesResourcePolicy(cur, k.policyKey)) &&
				(k.triggerUID == "" || types.UID(cur.Labels[common.GenerateTriggerUIDLabel]) == k.triggerUID) {
				delete(dw.metadataCache, k.downstreamUID)
			}
		}
		wm.clearPendingCloneDeletesForDownstreamSourceLocked(k.gvr, k.downstreamUID, k.sourceUID)
		wm.lock.Unlock()
		return true
	}
	if apierrors.IsConflict(err) {
		getCtx, getCancel := context.WithTimeout(parentCtx, wm.getSourceListTimeout())
		liveObj, getErr := wm.client.GetResource(getCtx, resCopy.Data.GetAPIVersion(), resCopy.Data.GetKind(), resCopy.Namespace, resCopy.Name)
		getCancel()
		wm.lock.Lock()
		defer wm.lock.Unlock()
		if apierrors.IsNotFound(getErr) {
			if dw := wm.dynamicWatchers[k.gvr]; dw != nil {
				if cur, ok := dw.metadataCache[k.downstreamUID]; ok &&
					types.UID(cur.Labels[common.GenerateSourceUIDLabel]) == k.sourceUID &&
					(k.policyKey == "" || matchesResourcePolicy(cur, k.policyKey)) &&
					(k.triggerUID == "" || types.UID(cur.Labels[common.GenerateTriggerUIDLabel]) == k.triggerUID) {
					delete(dw.metadataCache, k.downstreamUID)
				}
			}
			wm.clearPendingCloneDeletesForDownstreamSourceLocked(k.gvr, k.downstreamUID, k.sourceUID)
			return true
		}
		if getErr == nil && liveObj != nil {
			if !liveCloneMatchesPendingKey(liveObj, resCopy.Labels, k) {
				delete(wm.pendingCloneDeletes, k)
				return true
			}
			if _, stillPending := wm.pendingCloneDeletes[k]; stillPending && !wm.shuttingDown {
				wm.pendingCloneDeletes[k] = liveObj.GetResourceVersion()
				if scheduleRetry {
					wm.startCloneDeleteRetryWorkerLocked()
				}
				return false
			}
			return !wm.shuttingDown
		}
		if _, stillPending := wm.pendingCloneDeletes[k]; stillPending && !wm.shuttingDown {
			if scheduleRetry {
				wm.startCloneDeleteRetryWorkerLocked()
			}
			return false
		}
		return !wm.shuttingDown
	}
	if parentCtx.Err() == nil {
		wm.log.Error(err, "failed to delete downstream resource", "name", resCopy.Name, "namespace", resCopy.Namespace)
	}
	wm.lock.Lock()
	_, stillPending = wm.pendingCloneDeletes[k]
	if stillPending && !wm.shuttingDown && scheduleRetry {
		wm.startCloneDeleteRetryWorkerLocked()
	}
	shuttingDown := wm.shuttingDown
	wm.lock.Unlock()
	if !stillPending {
		return !shuttingDown
	}
	return false
}

func (wm *WatchManager) deleteClonesByPolicyTriggerSourceUID(
	parentCtx context.Context,
	policyKey string,
	triggerUID types.UID,
	sourceUID types.UID,
) bool {
	if sourceUID == "" {
		return true
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	wm.lock.Lock()
	if wm.shuttingDown {
		wm.lock.Unlock()
		return false
	}
	var keys []pendingCloneDeleteKey
	for gvr, dw := range wm.dynamicWatchers {
		if dw == nil {
			continue
		}
		for cachedUID, res := range dw.metadataCache {
			if res.Data == nil || types.UID(res.Labels[common.GenerateSourceUIDLabel]) != sourceUID {
				continue
			}
			if policyKey != "" && !matchesResourcePolicy(res, policyKey) {
				continue
			}
			if triggerUID != "" && types.UID(res.Labels[common.GenerateTriggerUIDLabel]) != triggerUID {
				continue
			}
			resolvedPolicyKey := policyKey
			if resolvedPolicyKey == "" {
				resolvedPolicyKey = res.PolicyKey
				if resolvedPolicyKey == "" {
					resolvedPolicyKey = res.Labels[common.GeneratePolicyLabel]
				}
			}
			key := pendingCloneDeleteKey{
				gvr:           gvr,
				policyKey:     resolvedPolicyKey,
				triggerUID:    triggerUID,
				sourceUID:     sourceUID,
				downstreamUID: cachedUID,
			}
			if wm.pendingCloneDeletes == nil {
				wm.pendingCloneDeletes = map[pendingCloneDeleteKey]string{}
			}
			if _, exists := wm.pendingCloneDeletes[key]; !exists {
				wm.pendingCloneDeletes[key] = ""
			}
			keys = append(keys, key)
		}
	}
	wm.lock.Unlock()

	allDeleted := true
	for _, key := range keys {
		if !wm.attemptPendingCloneDelete(parentCtx, key, true) {
			allDeleted = false
		}
	}
	return allDeleted
}

func (wm *WatchManager) clearPendingCloneDeletesForDownstreamSourceLocked(gvr schema.GroupVersionResource, downstreamUID, sourceUID types.UID) {
	for k := range wm.pendingCloneDeletes {
		if k.gvr == gvr && k.downstreamUID == downstreamUID && (sourceUID == "" || k.sourceUID == sourceUID) {
			delete(wm.pendingCloneDeletes, k)
		}
	}
}

func (wm *WatchManager) pruneStalePendingCloneDeletesOnSyncLocked(gvr schema.GroupVersionResource, downstreamUID, newSourceUID types.UID) {
	if downstreamUID == "" {
		return
	}
	for k := range wm.pendingCloneDeletes {
		if k.gvr == gvr && k.downstreamUID == downstreamUID && k.sourceUID != newSourceUID {
			delete(wm.pendingCloneDeletes, k)
		}
	}
}

func (wm *WatchManager) hasPendingCloneDeleteForSourceLocked(gvr schema.GroupVersionResource, downstreamUID, sourceUID types.UID) bool {
	for k := range wm.pendingCloneDeletes {
		if k.gvr == gvr && k.downstreamUID == downstreamUID && (sourceUID == "" || k.sourceUID == sourceUID) {
			return true
		}
	}
	return false
}

func (wm *WatchManager) startCloneDeleteRetryWorkerLocked() {
	if wm.shuttingDown || wm.cloneDeleteRetrying || len(wm.pendingCloneDeletes) == 0 {
		return
	}
	wm.cloneDeleteRetrying = true
	retryCtx := wm.ensureWatchContextLocked()
	done := wm.registerInflightLocked()
	backoff := wm.getSourceRetryInterval()

	go func() {
		defer wm.finishInflight(done)
		for {
			timer := time.NewTimer(backoff)
			select {
			case <-retryCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			wm.lock.Lock()
			if wm.shuttingDown || len(wm.pendingCloneDeletes) == 0 {
				wm.cloneDeleteRetrying = false
				wm.lock.Unlock()
				return
			}
			keys := make([]pendingCloneDeleteKey, 0, len(wm.pendingCloneDeletes))
			for k := range wm.pendingCloneDeletes {
				keys = append(keys, k)
			}
			wm.lock.Unlock()

			for _, k := range keys {
				wm.lock.Lock()
				shuttingDown := wm.shuttingDown
				wm.lock.Unlock()
				if shuttingDown {
					break
				}
				_ = wm.attemptPendingCloneDelete(retryCtx, k, false)
			}

			wm.lock.Lock()
			if len(wm.pendingCloneDeletes) == 0 {
				wm.cloneDeleteRetrying = false
				wm.lock.Unlock()
				return
			}
			wm.lock.Unlock()

			if backoff < maxSourceRetryInterval {
				backoff *= 2
				if backoff > maxSourceRetryInterval {
					backoff = maxSourceRetryInterval
				}
			}
		}
	}()
}

func (wm *WatchManager) handleSourceDelete(sw *sourceWatcher, key sourceWatchKey, obj *unstructured.Unstructured) {
	if obj == nil {
		return
	}
	uid := obj.GetUID()
	isManaged := obj.GetLabels()[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp
	var (
		prevObj sourceObjState
		hadPrev bool
	)
	if uid != "" {
		sw.mu.Lock()
		prevObj, hadPrev = sw.lastObjects[uid]
		delete(sw.lastObjects, uid)
		sw.mu.Unlock()
	}
	if isManaged && !hadPrev && uid == "" {
		return
	}

	type matchedTarget struct {
		policyKey        string
		trigger          kyverno.ResourceSpec
		fastPathEligible bool
	}
	var (
		requeueFn      RequeueTriggerFunc
		toRequeue      map[string][]kyverno.ResourceSpec
		cleanupTargets []matchedTarget
		cleanupCtx     context.Context
	)
	wm.lock.Lock()
	if wm.sourceWatchers[key] == sw {
		requeueFn = wm.requeueTriggers
		cleanupCtx = wm.ensureWatchContextLocked()
		for policyKey, byTrigger := range wm.watchedSources {
			for _, entry := range byTrigger {
				for _, src := range entry.sources {
					if watchKeyForSource(src) != key {
						continue
					}
					matched := sourceObservedUID(src, uid) ||
						matchesWatchedSource(src, key.GVR, obj) ||
						(hadPrev && matchesSourceMeta(src, key.GVR, prevObj.namespace, prevObj.name, prevObj.labels))
					if matched {
						cleanupTargets = append(cleanupTargets, matchedTarget{
							policyKey:        policyKey,
							trigger:          entry.trigger,
							fastPathEligible: uid != "" && wm.handledByDownstreamFastPathLocked(policyKey, entry, key.GVR, uid, nil),
						})
						break
					}
				}
			}
		}
	}
	wm.lock.Unlock()

	for _, target := range cleanupTargets {
		cleanupOK := true
		if uid != "" {
			cleanupOK = wm.deleteClonesByPolicyTriggerSourceUID(cleanupCtx, target.policyKey, target.trigger.UID, uid)
		}
		if !target.fastPathEligible || wm.hasPolicyExceptions(target.policyKey) || !cleanupOK {
			appendUniqueTrigger(&toRequeue, target.policyKey, target.trigger)
		}
	}

	wm.dispatchRequeueWithOp(requeueFn, "", toRequeue)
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
	return wm.startRetryWatcher(resource.GetResourceVersion(), gvr, metadataCache)
}

func (wm *WatchManager) startRetryWatcher(resourceVersion string, gvr schema.GroupVersionResource, metadataCache map[types.UID]Resource) (*watcher, error) {
	logger := wm.log.WithValues("resourceVersion", resourceVersion)
	logger.V(2).Info("start watcher ...")
	watchCtx := wm.ensureWatchContextLocked()
	watchFunc := func(options metav1.ListOptions) (watch.Interface, error) {
		logger.V(3).Info("creating watcher...")
		watch, err := wm.client.GetDynamicInterface().Resource(gvr).Watch(watchCtx, options)
		if err != nil && watchCtx.Err() == nil {
			logger.Error(err, "failed to watch")
		}
		return watch, err
	}
	watchInterface, err := watchTools.NewRetryWatcherWithContext(watchCtx, resourceVersion, &cache.ListWatch{WatchFunc: watchFunc})
	if err != nil {
		logger.Error(err, "failed to create watcher")
		return nil, err
	}
	w := &watcher{
		watcher:       watchInterface,
		metadataCache: metadataCache,
	}
	done := wm.registerInflightLocked()
	go func(gvr schema.GroupVersionResource, thisWatcher *watcher, done chan struct{}) {
		defer func() {
			logger.V(2).Info("watcher stopped")
			wm.lock.Lock()
			if wm.dynamicWatchers[gvr] == thisWatcher {
				thisWatcher.watcher = nil
			}
			delete(wm.inflightWatchers, done)
			close(done)
			wm.lock.Unlock()
		}()
		for event := range watchInterface.ResultChan() {
			switch event.Type {
			case watch.Added:
				wm.handleAdd(event.Object.(*unstructured.Unstructured), gvr)
			case watch.Modified:
				wm.handleUpdateFromWatcher(thisWatcher, event.Object.(*unstructured.Unstructured), gvr)
			case watch.Deleted:
				wm.handleDelete(event.Object.(*unstructured.Unstructured), gvr)
			case watch.Error:
				logger.Error(errors.New("watch error event received"), "watch error event received", "event", event.Object)
			}
		}
	}(gvr, w, done)
	return w, nil
}

func (wm *WatchManager) handleAdd(obj *unstructured.Unstructured, _ schema.GroupVersionResource) {
	wm.log.V(4).Info("Resource added", "name", obj.GetName(), "namespace", obj.GetNamespace())
}

func (wm *WatchManager) dispatchRequeueWithOp(requeueFn RequeueTriggerFunc, op admissionv1.Operation, toRequeue map[string][]kyverno.ResourceSpec) {
	if requeueFn == nil || len(toRequeue) == 0 {
		return
	}
	wm.lock.Lock()
	if wm.shuttingDown {
		wm.lock.Unlock()
		return
	}
	ctx := WithSourceEventOperation(wm.ensureWatchContextLocked(), op)
	wm.lock.Unlock()

	for policyKey, triggers := range toRequeue {
		unsubmitted, err := requeueFn(ctx, policyKey, triggers)
		if err != nil {
			wm.log.Error(err, "failed to requeue triggers for watched source event", "policy", policyKey)
		}
		if len(unsubmitted) > 0 {
			wm.scheduleRequeueRetry(requeueFn, policyKey, op, unsubmitted)
		}
	}
}

func appendUniquePendingSourceRequeue(pending *map[string][]pendingSourceRequeue, policyKey string, op admissionv1.Operation, trigger kyverno.ResourceSpec) {
	if policyKey == "" || trigger.UID == "" {
		return
	}
	if *pending == nil {
		*pending = map[string][]pendingSourceRequeue{}
	}
	for _, existing := range (*pending)[policyKey] {
		if existing.op == op && existing.trigger.UID == trigger.UID {
			return
		}
	}
	(*pending)[policyKey] = append((*pending)[policyKey], pendingSourceRequeue{
		trigger: trigger,
		op:      op,
	})
}

func (wm *WatchManager) scheduleRequeueRetry(requeueFn RequeueTriggerFunc, policyKey string, op admissionv1.Operation, triggers []kyverno.ResourceSpec) {
	wm.lock.Lock()
	if wm.shuttingDown {
		wm.lock.Unlock()
		return
	}
	if wm.pendingSourceRequeues == nil {
		wm.pendingSourceRequeues = map[string][]pendingSourceRequeue{}
	}
	if wm.requeueRetrying == nil {
		wm.requeueRetrying = map[string]bool{}
	}
	for _, tr := range triggers {
		appendUniquePendingSourceRequeue(&wm.pendingSourceRequeues, policyKey, op, tr)
	}
	if wm.requeueRetrying[policyKey] {
		wm.lock.Unlock()
		return
	}
	wm.requeueRetrying[policyKey] = true
	retryCtx := wm.ensureWatchContextLocked()
	done := wm.registerInflightLocked()
	backoff := wm.getSourceRetryInterval()
	wm.lock.Unlock()

	go func() {
		defer wm.finishInflight(done)
		for {
			timer := time.NewTimer(backoff)
			select {
			case <-retryCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			wm.lock.Lock()
			if wm.shuttingDown {
				wm.requeueRetrying[policyKey] = false
				wm.lock.Unlock()
				return
			}
			items := wm.pendingSourceRequeues[policyKey]
			delete(wm.pendingSourceRequeues, policyKey)
			if len(items) == 0 {
				wm.requeueRetrying[policyKey] = false
				wm.lock.Unlock()
				return
			}
			wm.lock.Unlock()

			type opBatch struct {
				op       admissionv1.Operation
				triggers []kyverno.ResourceSpec
			}
			var batches []opBatch
			batchIdx := make(map[admissionv1.Operation]int)
			for _, item := range items {
				idx, exists := batchIdx[item.op]
				if !exists {
					idx = len(batches)
					batchIdx[item.op] = idx
					batches = append(batches, opBatch{op: item.op})
				}
				batches[idx].triggers = append(batches[idx].triggers, item.trigger)
			}

			for _, b := range batches {
				unsubmitted, err := requeueFn(WithSourceEventOperation(retryCtx, b.op), policyKey, b.triggers)
				if err != nil && retryCtx.Err() == nil {
					wm.log.Error(err, "retrying trigger requeue failed", "policy", policyKey)
				}
				if len(unsubmitted) > 0 {
					wm.lock.Lock()
					for _, tr := range unsubmitted {
						appendUniquePendingSourceRequeue(&wm.pendingSourceRequeues, policyKey, b.op, tr)
					}
					wm.lock.Unlock()
				}
			}

			wm.lock.Lock()
			if len(wm.pendingSourceRequeues[policyKey]) == 0 {
				wm.requeueRetrying[policyKey] = false
				wm.lock.Unlock()
				return
			}
			wm.lock.Unlock()

			if backoff < maxSourceRetryInterval {
				backoff *= 2
				if backoff > maxSourceRetryInterval {
					backoff = maxSourceRetryInterval
				}
			}
		}
	}()
}

func (wm *WatchManager) hasLiveSourceWatchLocked(gvr schema.GroupVersionResource, namespace string) bool {
	nsKey := sourceWatchKey{GVR: gvr, Namespace: namespace}
	clusterKey := sourceWatchKey{GVR: gvr, Namespace: ""}
	return (wm.sourceWatchers[nsKey] != nil && !wm.sourceWatchers[nsKey].isClosed() && !wm.sourceWatchers[nsKey].isStopped()) ||
		(wm.sourceWatchers[clusterKey] != nil && !wm.sourceWatchers[clusterKey].isClosed() && !wm.sourceWatchers[clusterKey].isStopped())
}

func (wm *WatchManager) authorizeDirectCloneUpdateLocked(
	policyKey string,
	entry triggerWatchedSources,
	gvr schema.GroupVersionResource,
	obj *unstructured.Unstructured,
) (allow bool, needsRequeue bool) {
	hasEx, exErr := wm.checkPolicyExceptionsLocked(policyKey)
	if exErr != nil {
		return false, true
	}
	if !entry.complete || !entry.allowDirectClone || hasEx {
		// Do not authorize a direct copy when evaluation was incomplete, PolicyExceptions apply,
		// or policy matching/expressions can depend on source content beyond pure cloning.
		return false, !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace())
	}
	uid := obj.GetUID()
	var observed []libs.WatchedSource
	for _, src := range entry.sources {
		if src.GVR == gvr && sourceObservedUID(src, uid) {
			observed = append(observed, src)
		}
	}
	if len(observed) > 1 {
		return false, !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace())
	}
	if len(observed) == 1 {
		if !matchesWatchedSource(observed[0], gvr, obj) {
			return false, !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace())
		}
		if observed[0].Name != "" {
			for _, src := range entry.sources {
				if src.GVR == gvr &&
					(src.Namespace == "" || src.Namespace == obj.GetNamespace()) &&
					len(src.Selector) > 0 &&
					!matchesWatchedSource(src, gvr, obj) {
					return false, !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace())
				}
			}
		}
		return true, false
	}

	hasApplicable := false
	matchedAny := false
	unmatchedSelector := false
	for _, src := range entry.sources {
		if src.GVR != gvr || (src.Namespace != "" && src.Namespace != obj.GetNamespace()) {
			continue
		}
		hasApplicable = true
		if matchesWatchedSource(src, gvr, obj) {
			matchedAny = true
		} else if len(src.Selector) > 0 {
			unmatchedSelector = true
		}
	}
	if !hasApplicable {
		return true, false
	}
	if !matchedAny {
		return false, false
	}
	if unmatchedSelector {
		return false, !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace())
	}
	return true, false
}

func (wm *WatchManager) handleUpdate(obj *unstructured.Unstructured, gvr schema.GroupVersionResource) {
	wm.handleUpdateFromWatcher(nil, obj, gvr)
}

func (wm *WatchManager) handleUpdateFromWatcher(expectedWatcher *watcher, obj *unstructured.Unstructured, gvr schema.GroupVersionResource) {
	var (
		requeueFn       RequeueTriggerFunc
		fallbackRequeue map[string][]kyverno.ResourceSpec
	)
	wm.lock.Lock()
	defer func() {
		wm.lock.Unlock()
		wm.dispatchRequeueWithOp(requeueFn, admissionv1.Update, fallbackRequeue)
	}()

	wm.log.V(4).Info("Resource updated", "name", obj.GetName(), "namespace", obj.GetNamespace())
	watcher, exists := wm.dynamicWatchers[gvr]
	if exists && (expectedWatcher == nil || watcher == expectedWatcher) {
		uid := obj.GetUID()
		// the metadata cache is used to track the generated resources.
		// if the resource is not in the cache, it means it is one of the following:
		// - it is the source resource with sync enabled, and we need to update the downstream resources.
		// - it is the source resource with sync disabled, and we do nothing.
		// - it is the downstream resource with sync disabled, and we do nothing.
		if _, ok := watcher.metadataCache[uid]; !ok {
			if len(watcher.metadataCache) == 0 {
				return
			}
			source := obj.DeepCopy()
			// clean up parameters that shouldn't be copied
			source.SetUID("")
			source.SetSelfLink("")
			source.SetCreationTimestamp(metav1.Time{})
			source.SetManagedFields(nil)
			source.SetResourceVersion("")
			requeueCachedTarget := func(cached Resource) {
				dPolicyKey := cached.PolicyKey
				if dPolicyKey == "" {
					dPolicyKey = cached.Labels[common.GeneratePolicyLabel]
				}
				dTriggerUID := types.UID(cached.Labels[common.GenerateTriggerUIDLabel])
				var tr kyverno.ResourceSpec
				if entry, tracked := wm.watchedSources[dPolicyKey][dTriggerUID]; tracked {
					tr = entry.trigger
				} else {
					tr = common.TriggerFromLabels(cached.Labels)
				}
				if dPolicyKey != "" && tr.UID != "" {
					requeueFn = wm.requeueTriggers
					appendUniqueTrigger(&fallbackRequeue, dPolicyKey, tr)
				}
			}
			// fetch downstreams that have the source UID label.
			sourceLabel := map[string]string{
				common.GenerateSourceUIDLabel: string(uid),
			}
			selector := &metav1.LabelSelector{MatchLabels: sourceLabel}
			downstreams, err := wm.client.ListResource(context.TODO(), obj.GetAPIVersion(), obj.GetKind(), "", selector)
			if err != nil {
				wm.log.Error(err, "failed to list downstream resources")
				for _, cached := range watcher.metadataCache {
					if types.UID(cached.Labels[common.GenerateSourceUIDLabel]) == uid {
						requeueCachedTarget(cached)
					}
				}
				return
			}
			if downstreams == nil {
				for _, cached := range watcher.metadataCache {
					if types.UID(cached.Labels[common.GenerateSourceUIDLabel]) == uid {
						requeueCachedTarget(cached)
					}
				}
				return
			}
			for _, downstream := range downstreams.Items {
				// if the downstream doesn't exist in the metadata cache, it means sync is disabled.
				cached, exists := watcher.metadataCache[downstream.GetUID()]
				if !exists {
					continue
				}
				if types.UID(downstream.GetLabels()[common.GenerateSourceUIDLabel]) != uid ||
					types.UID(cached.Labels[common.GenerateSourceUIDLabel]) != uid {
					continue
				}
				dPolicyKey := cached.PolicyKey
				if dPolicyKey == "" {
					dPolicyKey = cached.Labels[common.GeneratePolicyLabel]
				}
				dTriggerUID := types.UID(cached.Labels[common.GenerateTriggerUIDLabel])
				stillSkipped, justExpired := wm.checkTriggerSkippedLocked(dPolicyKey, dTriggerUID)
				if justExpired {
					requeueCachedTarget(cached)
					continue
				}
				if stillSkipped {
					if entry, tracked := wm.watchedSources[dPolicyKey][dTriggerUID]; tracked && !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace()) {
						requeueFn = wm.requeueTriggers
						appendUniqueTrigger(&fallbackRequeue, dPolicyKey, entry.trigger)
					}
					continue
				}
				hasEx, exErr := wm.checkPolicyExceptionsLocked(dPolicyKey)
				if exErr != nil {
					requeueCachedTarget(cached)
					continue
				}
				if hasEx {
					if entry, tracked := wm.watchedSources[dPolicyKey][dTriggerUID]; tracked {
						if !wm.hasLiveSourceWatchLocked(gvr, obj.GetNamespace()) {
							requeueFn = wm.requeueTriggers
							appendUniqueTrigger(&fallbackRequeue, dPolicyKey, entry.trigger)
						}
					} else {
						requeueCachedTarget(cached)
					}
					continue
				}
				if entry, tracked := wm.watchedSources[dPolicyKey][dTriggerUID]; tracked &&
					(obj.GetLabels()[kyverno.LabelAppManagedBy] != kyverno.ValueKyvernoApp || entryObservedSourceUID(entry, gvr, uid)) {
					allow, needsRequeue := wm.authorizeDirectCloneUpdateLocked(dPolicyKey, entry, gvr, obj)
					if !allow {
						if needsRequeue {
							requeueFn = wm.requeueTriggers
							appendUniqueTrigger(&fallbackRequeue, dPolicyKey, entry.trigger)
						}
						continue
					}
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
				written, err := wm.propagateToDownstream(cached.ServerSideApply, &downstream, newResource)
				if err != nil {
					wm.log.Error(err, "failed to update downstream resource", "name", downstream.GetName(), "namespace", downstream.GetNamespace())
					requeueCachedTarget(cached)
				} else {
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
				wm.revertDownstream(watcher, uid, obj)
			}
		}
	}
}

// revertDownstream restores the cached desired state of a downstream. The caller
// must hold wm.lock.
func (wm *WatchManager) revertDownstream(watcher *watcher, uid types.UID, obj *unstructured.Unstructured) {
	wm.log.V(4).Info("downstream resource updated by user, reverting changes", "name", obj.GetName(), "namespace", obj.GetNamespace())
	cached := watcher.metadataCache[uid]
	var err error
	if cached.ServerSideApply {
		// Apply what the generate field manager applied before. Server-side apply leaves
		// what other managers own on the object alone, and an apply that changes nothing
		// is not written, so sync does not fight a controller that keeps its own metadata
		// on the downstream, like the annotation Crossplane keeps on a Usage.
		var applied *unstructured.Unstructured
		if applied, err = wm.applyDownstream(appliedConfiguration(cached.Data, obj)); err == nil && applied != nil {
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
		_, err = wm.client.UpdateResource(context.TODO(), downstream.GetAPIVersion(), downstream.GetKind(), downstream.GetNamespace(), downstream, false)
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
func (wm *WatchManager) propagateToDownstream(serverSideApply bool, downstream, newResource *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if !serverSideApply {
		return wm.client.UpdateResource(context.TODO(), newResource.GetAPIVersion(), newResource.GetKind(), newResource.GetNamespace(), newResource, false)
	}
	cfg := applyConfiguration(newResource)
	if applied, ok := appliedByGenerate(downstream); ok {
		cfg.SetLabels(onlyKeys(cfg.GetLabels(), applied.labels))
		cfg.SetOwnerReferences(applied.ownerReferencesOf(downstream))
		cfg.SetFinalizers(applied.finalizersOf(downstream))
	} else {
		cfg.SetLabels(generateLabels(cfg.GetLabels()))
	}
	return wm.applyDownstream(cfg)
}

// applyDownstream server-side applies cfg as the field manager generate uses.
func (wm *WatchManager) applyDownstream(cfg *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	return wm.client.ApplyResource(context.TODO(), cfg.GetAPIVersion(), cfg.GetKind(), cfg.GetNamespace(), cfg.GetName(), cfg, false, "generate")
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

	wm.log.V(4).Info("Resource deleted", "name", obj.GetName(), "namespace", obj.GetNamespace())
	watcher, exists := wm.dynamicWatchers[gvr]
	if exists {
		uid := obj.GetUID()
		labels := obj.GetLabels()
		managedBy := labels[kyverno.LabelAppManagedBy] == kyverno.ValueKyvernoApp
		// the source resource is deleted, we need to clean up the downstream resources.
		if !managedBy {
			wm.log.V(4).Info("source resource deleted, removing downstreams", "name", obj.GetName(), "namespace", obj.GetNamespace())
			// fetch downstreams that have the source UID label.
			sourceLabel := map[string]string{
				common.GenerateSourceUIDLabel: string(uid),
			}
			selector := &metav1.LabelSelector{MatchLabels: sourceLabel}
			downstreams, err := wm.client.ListResource(context.TODO(), obj.GetAPIVersion(), obj.GetKind(), "", selector)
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
			objSourceUID := types.UID(labels[common.GenerateSourceUIDLabel])
			if wm.hasPendingCloneDeleteForSourceLocked(gvr, uid, objSourceUID) {
				// The source is gone and this delete comes from pending source cleanup; do not recreate.
				if cur, exists := watcher.metadataCache[uid]; exists &&
					(objSourceUID == "" || types.UID(cur.Labels[common.GenerateSourceUIDLabel]) == objSourceUID) {
					delete(watcher.metadataCache, uid)
				}
				wm.clearPendingCloneDeletesForDownstreamSourceLocked(gvr, uid, objSourceUID)
				return
			}
			if resource, ok := watcher.metadataCache[uid]; ok {
				// if the resource is already in the cache, then it is the downstream resource that has been deleted by the user or the controller.
				wm.log.V(4).Info("downstream resource deleted", "name", obj.GetName(), "namespace", obj.GetNamespace())
				// we need to revert it back unless it has been invalidated by the policy update.
				if resource.Hash == "" {
					delete(watcher.metadataCache, uid)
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
					created, err = wm.client.CreateResource(context.TODO(), downstream.GetAPIVersion(), downstream.GetKind(), downstream.GetNamespace(), downstream, false)
				}
				if err != nil {
					wm.log.Error(err, "failed to revert downstream resource", "name", obj.GetName(), "namespace", obj.GetNamespace())
					// The namespace is gone, so another recreate cannot succeed.
					if wm.namespaceMissing(resource.Namespace) {
						delete(watcher.metadataCache, uid)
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
					}
				}
			}
		}
	}
}
