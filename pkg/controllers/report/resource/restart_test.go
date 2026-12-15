package resource

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"gotest.tools/v3/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"
)

var (
	configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	configMapGVK  = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	secretsGVR    = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	secretGVK     = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
)

type startedWatch struct {
	resourceVersion string
	watcher         *watch.RaceFreeFakeWatcher
}

// fakeCluster serves configmaps from whatever list is currently set, keeps
// secrets empty and hands out every watch it creates on the watches channel.
type fakeCluster struct {
	*dynamicfake.FakeDynamicClient

	mu            sync.Mutex
	list          *unstructured.UnstructuredList
	failLists     int
	rejectWatches int
	stallWatches  int
	watchContexts []context.Context
	listGate      chan struct{}
	listing       chan struct{}
	watches       chan startedWatch
}

func newFakeCluster() *fakeCluster {
	c := &fakeCluster{
		FakeDynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[schema.GroupVersionResource]string{configMapsGVR: "ConfigMapList", secretsGVR: "SecretList"},
		),
		listing: make(chan struct{}, 8),
		watches: make(chan startedWatch, 8),
	}
	c.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.failLists > 0 {
			c.failLists--
			return true, nil, errors.New("apiserver unavailable")
		}
		if action.GetResource() != configMapsGVR {
			list := &unstructured.UnstructuredList{}
			list.SetResourceVersion(c.list.GetResourceVersion())
			return true, list, nil
		}
		return true, c.list.DeepCopy(), nil
	})
	c.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		c.mu.Lock()
		reject := c.rejectWatches > 0
		if reject {
			c.rejectWatches--
		}
		c.mu.Unlock()
		if reject {
			return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("watch is not allowed"))
		}
		w := watch.NewRaceFreeFake()
		c.watches <- startedWatch{
			resourceVersion: action.(k8stesting.WatchAction).GetWatchRestrictions().ResourceVersion,
			watcher:         w,
		}
		return true, w, nil
	})
	return c
}

// Resource holds lists outside of the fake client, which runs every reactor
// under a single lock and would serialize them.
func (c *fakeCluster) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return heldResource{c.FakeDynamicClient.Resource(gvr), c}
}

type heldResource struct {
	dynamic.NamespaceableResourceInterface
	cluster *fakeCluster
}

func (r heldResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	r.cluster.mu.Lock()
	gate := r.cluster.listGate
	r.cluster.mu.Unlock()
	if gate != nil {
		select {
		case r.cluster.listing <- struct{}{}:
		default:
		}
		<-gate
	}
	return r.NamespaceableResourceInterface.List(ctx, opts)
}

// Watch records the context of every watch and leaves stalled ones unanswered until it is done.
func (r heldResource) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	r.cluster.mu.Lock()
	r.cluster.watchContexts = append(r.cluster.watchContexts, ctx)
	stall := r.cluster.stallWatches > 0
	if stall {
		r.cluster.stallWatches--
	}
	r.cluster.mu.Unlock()
	if stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.NamespaceableResourceInterface.Watch(ctx, opts)
}

func (c *fakeCluster) setList(resourceVersion string, names ...string) {
	list := &unstructured.UnstructuredList{}
	list.SetResourceVersion(resourceVersion)
	for _, name := range names {
		list.Items = append(list.Items, configMap(name))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = list
}

func configMap(name string) unstructured.Unstructured {
	obj := unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("ConfigMap")
	obj.SetNamespace("default")
	obj.SetName(name)
	obj.SetUID(types.UID(name))
	return obj
}

func (c *fakeCluster) failNextLists(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failLists = n
}

func (c *fakeCluster) rejectNextWatches(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rejectWatches = n
}

func (c *fakeCluster) stallNextWatches(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stallWatches = n
}

func (c *fakeCluster) lastWatchContext() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.watchContexts[len(c.watchContexts)-1]
}

// holdLists blocks every list until the returned channel is closed.
func (c *fakeCluster) holdLists() chan struct{} {
	gate := make(chan struct{})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listGate = gate
	return gate
}

func (c *fakeCluster) awaitListing(t *testing.T) {
	t.Helper()
	select {
	case <-c.listing:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a list")
	}
}

func (c *fakeCluster) nextWatch(t *testing.T) startedWatch {
	t.Helper()
	select {
	case w := <-c.watches:
		return w
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a watch")
		return startedWatch{}
	}
}

func newTestController(t *testing.T, cluster *fakeCluster) *controller {
	t.Helper()
	c := &controller{
		client: dclient.NewFakeClientWithDisco(cluster, nil, nil),
		restartQueue: workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemExponentialFailureRateLimiter[schema.GroupVersionResource](10*time.Millisecond, 100*time.Millisecond),
		),
		watchOpenTimeout: watchOpenTimeout,
		dynamicWatchers:  map[schema.GroupVersionResource]*watcher{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		c.restartQueue.ShutDown()
		c.stopDynamicWatchers()
	})
	addWatcher(t, c, ctx, configMapsGVR, configMapGVK)
	for range restartWorkers {
		go c.processRestarts(ctx)
	}
	return c
}

func addWatcher(t *testing.T, c *controller, ctx context.Context, gvr schema.GroupVersionResource, gvk schema.GroupVersionKind) {
	t.Helper()
	opened, err := c.openWatcher(ctx, logr.Discard(), gvr)
	assert.NilError(t, err)
	c.lock.Lock()
	defer c.lock.Unlock()
	w, err := c.startWatcher(ctx, logr.Discard(), gvr, gvk, opened)
	assert.NilError(t, err)
	c.dynamicWatchers[gvr] = w
}

func currentWatcher(c *controller, gvr schema.GroupVersionResource) *watcher {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.dynamicWatchers[gvr]
}

// awaitReplaced waits until the restart swapped in a new watcher. The fake cluster hands out
// a watch before the restart takes the lock, so a watch alone does not mean the cache is updated.
func awaitReplaced(t *testing.T, c *controller, gvr schema.GroupVersionResource, old *watcher) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for current := currentWatcher(c, gvr); current == nil || current == old; current = currentWatcher(c, gvr) {
		assert.Assert(t, time.Now().Before(deadline), "timed out waiting for the watcher to be replaced")
		time.Sleep(time.Millisecond)
	}
}

func expireWatch(w startedWatch) {
	w.watcher.Error(&apierrors.NewResourceExpired("too old resource version: " + w.resourceVersion).ErrStatus)
}

func assertCached(t *testing.T, c *controller, uid string, want bool) {
	t.Helper()
	_, _, _, cached := c.GetResourceHash(types.UID(uid))
	assert.Equal(t, cached, want, "resource %s", uid)
}

func TestWatcherRestartsFromFreshListOnExpiredResourceVersion(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a", "b")
	c := newTestController(t, cluster)

	var mu sync.Mutex
	var deleted []types.UID
	c.AddEventHandler(func(eventType EventType, uid types.UID, _ schema.GroupVersionKind, _ Resource) {
		if eventType == Deleted {
			mu.Lock()
			defer mu.Unlock()
			deleted = append(deleted, uid)
		}
	})

	first := cluster.nextWatch(t)
	assert.Equal(t, first.resourceVersion, "100")
	old := currentWatcher(c, configMapsGVR)

	// a is deleted and c is created while nothing is watching
	cluster.setList("200", "b", "c")
	expireWatch(first)

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "200")
	awaitReplaced(t, c, configMapsGVR, old)
	assertCached(t, c, "a", false)
	assertCached(t, c, "b", true)
	assertCached(t, c, "c", true)
	mu.Lock()
	defer mu.Unlock()
	assert.DeepEqual(t, deleted, []types.UID{"a"})
}

func TestWatcherRestartIsRetriedUntilListSucceeds(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)

	first := cluster.nextWatch(t)
	old := currentWatcher(c, configMapsGVR)
	cluster.setList("300", "a", "b")
	// more failures than the six attempts the restart used to give up after
	cluster.failNextLists(7)
	expireWatch(first)

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "300")
	awaitReplaced(t, c, configMapsGVR, old)
	assertCached(t, c, "b", true)
}

func TestWatcherRestartBacksOffWhenWatchIsRejected(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)

	first := cluster.nextWatch(t)
	old := currentWatcher(c, configMapsGVR)
	cluster.setList("200", "a")
	// listing works but watching does not, every restart attempt fails
	cluster.rejectNextWatches(3)
	expireWatch(first)

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "200")
	awaitReplaced(t, c, configMapsGVR, old)
	// one requeue for the expired watcher, then one per rejected restart
	assert.Equal(t, c.restartQueue.NumRequeues(configMapsGVR), 4)
}

func TestWatcherRestartWithRejectedWatchKeepsOldWatcher(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	cluster.nextWatch(t)
	old := currentWatcher(c, configMapsGVR)

	var mu sync.Mutex
	var notified []EventType
	c.AddEventHandler(func(eventType EventType, _ types.UID, _ schema.GroupVersionKind, _ Resource) {
		mu.Lock()
		defer mu.Unlock()
		notified = append(notified, eventType)
	})
	mu.Lock()
	notified = nil
	mu.Unlock()

	// restart by hand rather than through the workers, so no retry can run before the checks;
	// the old watch stays open, nothing is queued
	old.expired.Store(true)
	cluster.setList("200", "b")
	cluster.rejectNextWatches(1)
	assert.Assert(t, c.restartWatcher(context.Background(), configMapsGVR) != nil, "a rejected watch fails the restart")

	assert.Assert(t, currentWatcher(c, configMapsGVR) == old, "a rejected restart keeps the old watcher")
	assertCached(t, c, "a", true)
	assertCached(t, c, "b", false)
	mu.Lock()
	assert.Equal(t, len(notified), 0, "a rejected restart notifies nothing: %v", notified)
	mu.Unlock()

	// the retry succeeds and returns once the replacement is published
	assert.NilError(t, c.restartWatcher(context.Background(), configMapsGVR))
	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "200")
	assert.Assert(t, currentWatcher(c, configMapsGVR) != old)
	assertCached(t, c, "a", false)
	assertCached(t, c, "b", true)
}

func TestWatcherRestartSkipsWatcherThatDidNotExpire(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	cluster.nextWatch(t)
	healthy := currentWatcher(c, configMapsGVR)

	// a restart queued for a watcher that was removed meanwhile, the gvr is watched again
	// by a healthy watcher by the time the item is processed
	assert.NilError(t, c.restartWatcher(context.Background(), configMapsGVR))
	assert.Assert(t, currentWatcher(c, configMapsGVR) == healthy, "a healthy watcher is not restarted")
	select {
	case w := <-cluster.watches:
		t.Fatalf("a healthy watcher was restarted from resource version %s", w.resourceVersion)
	default:
	}
}

func TestSkippedRestartForgetsBackoff(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	cluster.nextWatch(t)

	// the workers find a healthy watcher and skip the restart
	c.restartQueue.AddRateLimited(configMapsGVR)
	deadline := time.Now().Add(10 * time.Second)
	for c.restartQueue.NumRequeues(configMapsGVR) != 0 {
		assert.Assert(t, time.Now().Before(deadline), "a healthy watcher inherited the backoff of a skipped restart")
		time.Sleep(time.Millisecond)
	}
}

func TestRestartDroppedWhileListingForgetsBackoffUnlessNeeded(t *testing.T) {
	for _, tt := range []struct {
		name string
		// change is applied under the lock while the restart is listing
		change func(*controller)
		want   int
	}{{
		name:   "removed",
		change: func(c *controller) { delete(c.dynamicWatchers, configMapsGVR) },
		want:   0,
	}, {
		name: "replaced by a watcher that expired too",
		change: func(c *controller) {
			w := &watcher{watcher: watch.NewRaceFreeFake(), gvk: configMapGVK}
			w.expired.Store(true)
			c.dynamicWatchers[configMapsGVR] = w
		},
		want: 1,
	}, {
		name: "pending again",
		change: func(c *controller) {
			delete(c.dynamicWatchers, configMapsGVR)
			c.pendingWatchers = map[schema.GroupVersionResource]schema.GroupVersionKind{configMapsGVR: configMapGVK}
		},
		want: 1,
	}} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newFakeCluster()
			cluster.setList("100", "a")
			c := newTestController(t, cluster)
			cluster.nextWatch(t)
			// stop the workers and count one failure, so only the restart below changes the backoff
			c.restartQueue.ShutDown()
			c.restartQueue.AddRateLimited(configMapsGVR)
			old := currentWatcher(c, configMapsGVR)
			defer old.watcher.Stop()
			old.expired.Store(true)

			gate := cluster.holdLists()
			done := make(chan error, 1)
			go func() { done <- c.restartWatcher(context.Background(), configMapsGVR) }()
			cluster.awaitListing(t)
			c.lock.Lock()
			tt.change(c)
			c.lock.Unlock()
			close(gate)
			assert.NilError(t, <-done)
			assert.Equal(t, c.restartQueue.NumRequeues(configMapsGVR), tt.want)
		})
	}
}

func TestWatcherRestartGivesUpOnStalledWatch(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	cluster.nextWatch(t)
	old := currentWatcher(c, configMapsGVR)
	c.watchOpenTimeout = 50 * time.Millisecond

	// listing works but the watch request is never answered
	old.expired.Store(true)
	cluster.setList("200", "b")
	cluster.stallNextWatches(1)
	done := make(chan error, 1)
	go func() { done <- c.restartWatcher(context.Background(), configMapsGVR) }()
	select {
	case err := <-done:
		assert.ErrorContains(t, err, "watch did not open within")
	case <-time.After(10 * time.Second):
		t.Fatal("the restart is stuck opening a watch")
	}
	assert.Assert(t, currentWatcher(c, configMapsGVR) == old, "a stalled restart keeps the old watcher")
	assertCached(t, c, "a", true)
}

func TestStalledReconnectIsRetried(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	first := cluster.nextWatch(t)
	current := currentWatcher(c, configMapsGVR)
	c.watchOpenTimeout = 50 * time.Millisecond

	// the stream ends normally and the first reconnect is never answered
	cluster.stallNextWatches(1)
	first.watcher.Stop()
	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "100")
	assert.Assert(t, currentWatcher(c, configMapsGVR) == current, "a reconnect keeps the watcher")
}

func TestOpenedWatchOutlivesOpenTimeout(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	cluster.nextWatch(t)
	c.watchOpenTimeout = 200 * time.Millisecond

	w, err := c.openWatch(context.Background(), logr.Discard(), configMapsGVR, "100")
	assert.NilError(t, err)
	ctx := cluster.lastWatchContext()
	time.Sleep(2 * c.watchOpenTimeout)
	assert.NilError(t, ctx.Err(), "the open timeout ended a healthy watch")
	w.Stop()
	assert.ErrorIs(t, ctx.Err(), context.Canceled, "stopping the watch releases its context")
}

func TestWatcherRestartDoesNotBlockCacheWhileListing(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)

	first := cluster.nextWatch(t)
	gate := cluster.holdLists()
	defer close(gate)
	expireWatch(first)
	cluster.awaitListing(t)

	cached := make(chan bool)
	go func() {
		_, _, _, ok := c.GetResourceHash("a")
		cached <- ok
	}()
	select {
	case ok := <-cached:
		assert.Assert(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("cache read blocked while the restart was listing")
	}
}

func TestEventsFromReplacedWatcherAreDropped(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	cluster.nextWatch(t)

	c.lock.RLock()
	old := c.dynamicWatchers[configMapsGVR]
	want := old.hashes["a"].Hash
	c.lock.RUnlock()
	// replace a watcher that is still running, its in-flight events must not
	// reach the replacement
	old.expired.Store(true)
	assert.NilError(t, c.restartWatcher(context.Background(), configMapsGVR))

	stale := configMap("a")
	stale.SetLabels(map[string]string{"stale": "true"})
	c.updateHash(Modified, &stale, configMapsGVR, old)
	got, _, _, ok := c.GetResourceHash("a")
	assert.Assert(t, ok)
	assert.Equal(t, got.Hash, want)

	c.deleteHash(&stale, configMapsGVR, old)
	assertCached(t, c, "a", true)
}

func TestWatcherRestartsDoNotWaitForEachOther(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	configMaps := cluster.nextWatch(t)
	addWatcher(t, c, context.Background(), secretsGVR, secretGVK)
	secrets := cluster.nextWatch(t)

	gate := cluster.holdLists()
	defer close(gate)
	// both expire together, the second restart must not queue behind the first list
	expireWatch(configMaps)
	expireWatch(secrets)
	cluster.awaitListing(t)
	cluster.awaitListing(t)
}

func TestRestartRateLimiterBacksOffUpToMaxDelay(t *testing.T) {
	limiter := newRestartRateLimiter()
	var delays []time.Duration
	for range 8 {
		delays = append(delays, limiter.When(configMapsGVR))
	}
	assert.DeepEqual(t, delays, []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, maxRestartDelay, maxRestartDelay,
	})
	limiter.Forget(configMapsGVR)
	assert.Equal(t, limiter.When(configMapsGVR), time.Second, "a forgotten watcher starts over")
}
