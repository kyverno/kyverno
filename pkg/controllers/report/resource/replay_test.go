package resource

import (
	"sync"
	"testing"

	"gotest.tools/v3/assert"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type notified struct {
	EventType EventType
	UID       types.UID
}

// A watcher restart hands out the resources it already knows as Replayed, not Added, so the
// background controller keeps them on the delayed path. Resources created while the watcher
// was down are new and go out as Added.
func TestWatcherRestartReplaysKnownResources(t *testing.T) {
	cluster := newFakeCluster()
	cluster.setList("100", "a")
	c := newTestController(t, cluster)

	var mu sync.Mutex
	var events []notified
	c.AddEventHandler(func(eventType EventType, uid types.UID, _ schema.GroupVersionKind, _ Resource) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, notified{eventType, uid})
	})
	snapshot := func() []notified {
		// the restart notifies under the controller lock, wait for it to be released
		c.lock.RLock()
		defer c.lock.RUnlock()
		mu.Lock()
		defer mu.Unlock()
		return append([]notified(nil), events...)
	}

	first := cluster.nextWatch(t)
	assert.DeepEqual(t, snapshot(), []notified{{Added, "a"}})
	old := currentWatcher(c, configMapsGVR)

	// b is created while nothing is watching, and the first list of the restart fails
	cluster.setList("200", "a", "b")
	cluster.failNextLists(1)
	expireWatch(first)

	cluster.nextWatch(t)
	awaitReplaced(t, c, configMapsGVR, old)
	assertCached(t, c, "a", true)
	got := snapshot()
	assert.Equal(t, len(got), 3, "a failed restart notifies nothing: %v", got)
	assert.DeepEqual(t, got[0], notified{Added, "a"})
	replayed := map[notified]bool{}
	for _, e := range got[1:] {
		replayed[e] = true
	}
	assert.DeepEqual(t, replayed, map[notified]bool{{Replayed, "a"}: true, {Added, "b"}: true})
}
