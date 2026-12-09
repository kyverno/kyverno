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
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{},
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
	c.lock.Lock()
	defer c.lock.Unlock()
	w, err := c.startWatcher(ctx, logr.Discard(), gvr, gvk)
	assert.NilError(t, err)
	c.dynamicWatchers[gvr] = w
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

	// a is deleted and c is created while nothing is watching
	cluster.setList("200", "b", "c")
	expireWatch(first)

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "200")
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
	cluster.setList("300", "a", "b")
	// more failures than the six attempts the restart used to give up after
	cluster.failNextLists(7)
	expireWatch(first)

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "300")
	assertCached(t, c, "b", true)
}

func TestWatcherRestartBacksOffWhenWatchIsRejected(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)

	first := cluster.nextWatch(t)
	cluster.setList("200", "a")
	// listing works but watching does not, every restart attempt fails
	cluster.rejectNextWatches(3)
	expireWatch(first)

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "200")
	// one requeue for the expired watcher, then one per rejected restart
	assert.Equal(t, c.restartQueue.NumRequeues(configMapsGVR), 4)
}

func TestWatcherRestartWithRejectedWatchKeepsOldWatcher(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)
	c.lock.RLock()
	old := c.dynamicWatchers[configMapsGVR]
	c.lock.RUnlock()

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

	first := cluster.nextWatch(t)
	cluster.setList("200", "b")
	cluster.rejectNextWatches(2)
	expireWatch(first)
	// one requeue for the expired watcher and one for the first rejected restart, the
	// second rejection is still pending so the state below is the one a failure leaves
	deadline := time.Now().Add(10 * time.Second)
	for c.restartQueue.NumRequeues(configMapsGVR) < 2 {
		assert.Assert(t, time.Now().Before(deadline), "timed out waiting for a rejected restart")
		time.Sleep(time.Millisecond)
	}

	c.lock.RLock()
	current := c.dynamicWatchers[configMapsGVR]
	c.lock.RUnlock()
	assert.Assert(t, current == old, "a rejected restart keeps the old watcher")
	assertCached(t, c, "a", true)
	assertCached(t, c, "b", false)
	mu.Lock()
	assert.Equal(t, len(notified), 0, "a rejected restart notifies nothing: %v", notified)
	mu.Unlock()

	second := cluster.nextWatch(t)
	assert.Equal(t, second.resourceVersion, "200")
	assertCached(t, c, "a", false)
	assertCached(t, c, "b", true)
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
