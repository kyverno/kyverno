package background

import (
	"testing"
	"testing/synctest"
	"time"

	reportresource "github.com/kyverno/kyverno/pkg/controllers/report/resource"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
)

// processOnce takes the next key off the queue and re-arms it the way reconcile does.
func processOnce(t *testing.T, c *controller, forceDelay time.Duration) string {
	t.Helper()
	key, shutdown := c.queue.Get()
	assert.False(t, shutdown)
	c.queue.AddAfter(key, forceDelay)
	c.queue.Done(key)
	c.queue.Forget(key)
	return key
}

func newEnqueueTestController() *controller {
	return &controller{queue: workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-background-enqueue"},
	)}
}

func TestHandleResourceEvent_AddedIsScannedOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const forceDelay = time.Hour
		c := newEnqueueTestController()
		defer c.queue.ShutDown()

		// a new policy starts watching the kind: its resources arrive as Added events while
		// enqueueResources queues every known key for an immediate scan
		c.handleResourceEvent(reportresource.Added, "uid-1", schema.GroupVersionKind{}, reportresource.Resource{Namespace: "ns"})
		synctest.Wait()
		assert.Equal(t, 1, c.queue.Len(), "an added resource is queued immediately")
		c.queue.Add("ns/uid-1")
		synctest.Wait()
		assert.Equal(t, 1, c.queue.Len(), "an added resource is scanned right away")
		assert.Equal(t, "ns/uid-1", processOnce(t, c, forceDelay))

		// well past enqueueDelay, but before the periodic rescan
		time.Sleep(2 * enqueueDelay)
		synctest.Wait()
		assert.Equal(t, 0, c.queue.Len(), "the resource must not be scanned a second time")

		time.Sleep(forceDelay)
		synctest.Wait()
		assert.Equal(t, 1, c.queue.Len(), "the periodic rescan still fires")
	})
}

func TestHandleResourceEvent_ModifiedIsDelayed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newEnqueueTestController()
		defer c.queue.ShutDown()

		c.handleResourceEvent(reportresource.Modified, "uid-1", schema.GroupVersionKind{}, reportresource.Resource{})
		synctest.Wait()
		assert.Equal(t, 0, c.queue.Len())
		time.Sleep(enqueueDelay)
		synctest.Wait()
		assert.Equal(t, 1, c.queue.Len())
	})
}

func TestHandleResourceEvent_DeletedIsIgnored(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newEnqueueTestController()
		defer c.queue.ShutDown()

		c.handleResourceEvent(reportresource.Deleted, "uid-1", schema.GroupVersionKind{}, reportresource.Resource{})
		time.Sleep(2 * enqueueDelay)
		synctest.Wait()
		assert.Equal(t, 0, c.queue.Len())
	})
}

func TestHandleResourceEvent_ReplayIsDelayed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newEnqueueTestController()
		defer c.queue.ShutDown()

		c.handleResourceEvent(reportresource.Replayed, "uid-1", schema.GroupVersionKind{}, reportresource.Resource{Namespace: "ns"})
		synctest.Wait()
		assert.Equal(t, 0, c.queue.Len(), "a replay does not scan right away")
		time.Sleep(enqueueDelay)
		synctest.Wait()
		assert.Equal(t, 1, c.queue.Len(), "a replay is scanned after enqueueDelay")
	})
}

func TestHandleResourceEvent_ReplayCoalescesWithPendingModified(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const forceDelay = time.Hour
		c := newEnqueueTestController()
		defer c.queue.ShutDown()

		// a pending delayed visit, then the watcher restarts and replays the same resource
		c.handleResourceEvent(reportresource.Modified, "uid-1", schema.GroupVersionKind{}, reportresource.Resource{Namespace: "ns"})
		c.handleResourceEvent(reportresource.Replayed, "uid-1", schema.GroupVersionKind{}, reportresource.Resource{Namespace: "ns"})
		synctest.Wait()
		assert.Equal(t, 0, c.queue.Len(), "a replay does not scan right away")

		time.Sleep(enqueueDelay)
		synctest.Wait()
		assert.Equal(t, 1, c.queue.Len(), "the two delayed visits coalesce into one scan")
		assert.Equal(t, "ns/uid-1", processOnce(t, c, forceDelay))

		time.Sleep(2 * enqueueDelay)
		synctest.Wait()
		assert.Equal(t, 0, c.queue.Len(), "the resource must not be scanned a second time")
	})
}
