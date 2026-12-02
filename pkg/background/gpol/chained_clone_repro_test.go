package gpol

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	gpolvalidation "github.com/kyverno/kyverno/pkg/cel/policies/gpol"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

// This client models acknowledged writes and queues their Modified events.
// It is not an API server or an implementation of server-side field ownership.
type chainReproClient struct {
	dclient.Interface
	objects map[string]*unstructured.Unstructured
	events  []*unstructured.Unstructured
	writes  []recordedWrite
	nextRV  int
	// listErr, when set, makes ListResource fail the way the real client can:
	// a nil list with an error.
	listErr error
	// listFailCount, when positive, makes the next N ListResource calls fail
	// with a transient error then succeed. Used by list-error-retry.
	listFailCount int
	// listFailForUID, when set, fails the first N ListResource calls whose
	// selector matches the given source UID (other selectors untouched), then
	// succeeds. Used by list-error-retry-hub-hop; listFailCount is preserved.
	listFailForUID *listFailForUIDConfig
	// listBlockForUID, when set, makes ListResource wait for ctx.Done() and
	// return (nil, ctx.Err()) for calls whose selector matches the given
	// source UID. Used by list-cancelled to exercise context cancellation of
	// the downstream list for a specific hop.
	listBlockForUID *listBlockForUIDConfig
	// listCalls counts ListResource invocations so tests can assert the
	// downstream list is gated on the in-memory cache.
	listCalls int
	// updateCtx/applyCtx capture the contexts passed to UpdateResource/ApplyResource
	// at the moment of each call, so tests can assert downstream writes are bounded
	// by a deadline instead of context.TODO(). Never judge the context after drain()
	// — the production helper has already canceled it by then.
	updateCtx []*writeCtxRecord
	applyCtx  []*writeCtxRecord
	// failWriteOnceFor, when set to a "namespace/name" key, makes the next
	// UpdateResource/ApplyResource call for that target return failWriteErr
	// without writing or queueing an event, then clears both fields.
	failWriteOnceFor string
	failWriteErr     error
	// failWriteCommitThenFor, when set to a "namespace/name" key, makes the next
	// UpdateResource/ApplyResource call for that target persist the object
	// (store it, bump the resourceVersion, queue its event) and then return
	// failWriteCommitThenErr instead of the written object. Models a write that
	// storage acknowledged but whose response reports context.DeadlineExceeded.
	failWriteCommitThenFor string
	failWriteCommitThenErr error
	// listDelay, when positive, makes ListResource sleep that long before
	// returning. Used by delayed-list-write-budget.
	listDelay time.Duration
}

// listBlockForUIDConfig selects per-source-UID list blocking injected into the fake.
type listBlockForUIDConfig struct {
	uid types.UID
}

// writeCtxRecord captures the state of a write context at the moment the
// API call is made, so tests can assert the context was live and had a
// fresh deadline at entry time.
type writeCtxRecord struct {
	ctx       context.Context
	err       error
	remaining time.Duration
}

// listFailForUIDConfig selects per-source-UID list failures injected into the fake.
type listFailForUIDConfig struct {
	uid       types.UID
	remaining int
}

// recordedWrite is one acknowledged write: its key and the data.version it carried.
type recordedWrite struct {
	key     string
	version string
}

func (c *chainReproClient) GetResource(_ context.Context, _, _kind, namespace, name string, _ ...string) (*unstructured.Unstructured, error) {
	if obj := c.objects[namespace+"/"+name]; obj != nil {
		return obj.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, name)
}

func (c *chainReproClient) ListResource(ctx context.Context, _, _, namespace string, selector *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	c.listCalls++
	if c.listDelay > 0 {
		time.Sleep(c.listDelay)
	}
	if c.listBlockForUID != nil &&
		listSelectorMatchesSourceUID(selector, c.listBlockForUID.uid) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if c.listFailForUID != nil && c.listFailForUID.remaining > 0 &&
		listSelectorMatchesSourceUID(selector, c.listFailForUID.uid) {
		c.listFailForUID.remaining--
		return nil, fmt.Errorf("transient list failure for source uid %s", c.listFailForUID.uid)
	}
	if c.listFailCount > 0 {
		c.listFailCount--
		return nil, fmt.Errorf("transient list failure")
	}
	if c.listErr != nil {
		return nil, c.listErr
	}
	sel, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, err
	}
	list := &unstructured.UnstructuredList{}
	for _, obj := range c.objects {
		if (namespace == "" || namespace == obj.GetNamespace()) && sel.Matches(labels.Set(obj.GetLabels())) {
			list.Items = append(list.Items, *obj.DeepCopy())
		}
	}
	sort.Slice(list.Items, func(i, j int) bool {
		if list.Items[i].GetNamespace() != list.Items[j].GetNamespace() {
			return list.Items[i].GetNamespace() < list.Items[j].GetNamespace()
		}
		return list.Items[i].GetName() < list.Items[j].GetName()
	})
	return list, nil
}

// listSelectorMatchesSourceUID reports whether selector pins the
// generate.kyverno.io/source-uid label to uid, i.e. the list is for the downstreams
// of the source identified by uid.
func listSelectorMatchesSourceUID(selector *metav1.LabelSelector, uid types.UID) bool {
	if selector == nil || selector.MatchLabels == nil {
		return false
	}
	return selector.MatchLabels[common.GenerateSourceUIDLabel] == string(uid)
}

func (c *chainReproClient) write(obj interface{}, update bool) (*unstructured.Unstructured, error) {
	out := obj.(*unstructured.Unstructured).DeepCopy()
	key := out.GetNamespace() + "/" + out.GetName()
	prior := c.objects[key]
	if update && prior == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, out.GetName())
	}
	if update && out.GetResourceVersion() != prior.GetResourceVersion() {
		return nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, out.GetName(), fmt.Errorf("stale resourceVersion"))
	}
	if prior != nil {
		out.SetUID(prior.GetUID())
	} else {
		out.SetUID(types.UID("uid-" + out.GetNamespace()))
	}
	c.nextRV++
	out.SetResourceVersion(fmt.Sprint(c.nextRV))
	c.objects[key] = out.DeepCopy()
	c.events = append(c.events, out.DeepCopy())
	version, _, _ := unstructured.NestedString(out.Object, "data", "version")
	c.writes = append(c.writes, recordedWrite{key: key, version: version})
	return out.DeepCopy(), nil
}

func (c *chainReproClient) CreateResource(_ context.Context, _, _, _ string, obj interface{}, _ bool) (*unstructured.Unstructured, error) {
	return c.write(obj, false)
}

func (c *chainReproClient) UpdateResource(ctx context.Context, _, _, _ string, obj interface{}, _ bool, _ ...string) (*unstructured.Unstructured, error) {
	c.updateCtx = append(c.updateCtx, recordWriteCtx(ctx))
	out := obj.(*unstructured.Unstructured)
	key := out.GetNamespace() + "/" + out.GetName()
	if c.failWriteOnceFor == key && c.failWriteErr != nil {
		err := c.failWriteErr
		c.failWriteOnceFor = ""
		c.failWriteErr = nil
		return nil, err
	}
	written, err := c.write(obj, true)
	if err != nil {
		return nil, err
	}
	if c.failWriteCommitThenFor == key && c.failWriteCommitThenErr != nil {
		err := c.failWriteCommitThenErr
		c.failWriteCommitThenFor = ""
		c.failWriteCommitThenErr = nil
		return nil, err
	}
	return written, nil
}

func (c *chainReproClient) ApplyResource(ctx context.Context, _, _, _, _ string, obj interface{}, _ bool, _ string, _ ...string) (*unstructured.Unstructured, error) {
	c.applyCtx = append(c.applyCtx, recordWriteCtx(ctx))
	out := obj.(*unstructured.Unstructured)
	key := out.GetNamespace() + "/" + out.GetName()
	if c.failWriteOnceFor == key && c.failWriteErr != nil {
		err := c.failWriteErr
		c.failWriteOnceFor = ""
		c.failWriteErr = nil
		return nil, err
	}
	written, err := c.write(obj, false)
	if err != nil {
		return nil, err
	}
	if c.failWriteCommitThenFor == key && c.failWriteCommitThenErr != nil {
		err := c.failWriteCommitThenErr
		c.failWriteCommitThenFor = ""
		c.failWriteCommitThenErr = nil
		return nil, err
	}
	return written, nil
}

// recordWriteCtx captures the context state at the moment of the API call.
func recordWriteCtx(ctx context.Context) *writeCtxRecord {
	rec := &writeCtxRecord{ctx: ctx, err: ctx.Err()}
	if deadline, ok := ctx.Deadline(); ok {
		rec.remaining = time.Until(deadline)
	}
	return rec
}

func TestChainedCloneSynchronization(t *testing.T) {
	previous := libs.LibraryContext
	t.Cleanup(func() { libs.LibraryContext = previous })
	for _, ssa := range []bool{false, true} {
		for _, scenario := range []string{"single-hop-control", "two-hop-chain", "tamper-control", "deferred-accepted", "deferred-tampered", "deferred-invalidated", "deferred-removed", "no-op-convergence", "invalidated-entry", "invalidated-downstream", "list-error", "list-error-recovery", "list-error-retry", "list-error-retry-hub-hop", "sync-disabled-downstream", "aliased-clone-data", "downstream-metadata-preserved", "write-context-bounded", "no-cached-downstream", "owner-reference-only-change-cross-namespace", "live-drift-repaired", "downstream-write-error", "delayed-list-write-budget", "write-deadline-expired", "write-deadline-after-persist", "list-cancelled", "ssa-foreign-annotation-no-churn", "ssa-tampered-owned-label", "self-reference", "two-policy-cycle"} {
			t.Run(fmt.Sprintf("%s/ssa=%t", scenario, ssa), func(t *testing.T) {
				ctx := context.Background()
				gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
				mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
				mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
				seed := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": map[string]interface{}{"name": "settings", "namespace": "seed", "uid": "uid-seed", "resourceVersion": "10"},
					"data":     map[string]interface{}{"version": "v1"},
				}}
				client := &chainReproClient{objects: map[string]*unstructured.Unstructured{"seed/settings": seed}, nextRV: 100}
				library, err := libs.NewContextProvider(client, nil, nil, mapper, false)
				require.NoError(t, err)
				clone := func(policy, target string, source *unstructured.Unstructured) *unstructured.Unstructured {
					library.ClearGeneratedResources()
					library.SetGenerateContext(policy, "", target, "", "v1", "", "Namespace", "trigger-"+target, false, ssa)
					require.NoError(t, library.GenerateResources(target, []map[string]interface{}{source.DeepCopy().Object}))
					require.Len(t, library.GetGeneratedResources(), 1)
					return library.GetGeneratedResources()[0].DeepCopy()
				}
				hub := clone("seed-to-hub", "hub", seed)
				leaf := clone("hub-to-leaf", "leaf", hub)
				require.Equal(t, string(seed.GetUID()), hub.GetLabels()[common.GenerateSourceUIDLabel])
				require.Equal(t, string(hub.GetUID()), leaf.GetLabels()[common.GenerateSourceUIDLabel])
				require.Equal(t, kyverno.ValueKyvernoApp, hub.GetLabels()[kyverno.LabelAppManagedBy])
				cached := func(obj *unstructured.Unstructured) Resource {
					return Resource{Name: obj.GetName(), Namespace: obj.GetNamespace(), Hash: reportutils.CalculateResourceHash(*obj), Labels: obj.GetLabels(), Data: obj.DeepCopy(), ServerSideApply: ssa}
				}
				w := &watcher{metadataCache: map[types.UID]Resource{leaf.GetUID(): cached(leaf)}}
				if scenario != "single-hop-control" {
					w.metadataCache[hub.GetUID()] = cached(hub)
				}
				wm := &WatchManager{log: logr.Discard(), client: client, dynamicWatchers: map[schema.GroupVersionResource]*watcher{gvr: w}}
				client.events, client.writes = nil, nil // initial generation is complete
				version := func(namespace string) string {
					v, found, err := unstructured.NestedString(client.objects[namespace+"/settings"].Object, "data", "version")
					require.NoError(t, err)
					require.True(t, found)
					return v
				}
				getAnnotation := func(namespace, key string) string {
					v, found, err := unstructured.NestedString(client.objects[namespace+"/settings"].Object, "metadata", "annotations", key)
					require.NoError(t, err)
					if !found {
						return ""
					}
					return v
				}
				drain := func() {
					for delivered := 0; len(client.events) > 0; delivered++ {
						require.Less(t, delivered, 10, "watch handling must converge")
						event := client.events[0]
						client.events = client.events[1:]
						wm.handleUpdate(event, gvr)
					}
				}
				deliverOne := func() {
					require.NotEmpty(t, client.events, "expected a pending event")
					event := client.events[0]
					client.events = client.events[1:]
					wm.handleUpdate(event, gvr)
				}
				if scenario == "deferred-accepted" || scenario == "deferred-tampered" {
					// a hub update lands while the generate window for its policy/trigger
					// is open: the mismatch is skipped and re-checked when the window closes
					closer := wm.BeginGenerate("seed-to-hub", types.UID("trigger-hub"))
					value := "v2"
					if scenario == "deferred-tampered" {
						value = "tampered"
					}
					changed := hub.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, value, "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					// the generate completes and the cache is refreshed; the refreshed hash
					// decides whether the skipped update is forwarded or reverted
					if scenario == "deferred-accepted" {
						w.metadataCache[hub.GetUID()] = cached(changed)
					}
					closer()
					drain()
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					if scenario == "deferred-accepted" {
						require.Equal(t, "v2", version("leaf"), "an accepted deferred hub update must propagate to the second policy's clone")
						for _, wr := range client.writes {
							require.NotEqual(t, "tampered", wr.version, "no write payload may carry tampered content")
						}
					} else {
						require.Equal(t, "v1", version("hub"), "a deferred tampered hub edit must be reverted")
						require.Equal(t, "v1", version("leaf"), "tampered content must never reach P2's leaf")
						for _, wr := range client.writes {
							if strings.HasPrefix(wr.key, "leaf/") {
								require.Equal(t, "v1", wr.version, "a write to P2's leaf must carry the trusted v1 value")
							}
						}
					}
					return
				}
				// deferred-invalidated check: after drain() and before closer(), invalidate
				// the hub cache entry (Hash == ""); the closer must not forward the
				// skipped update or cause any writes.
				if scenario == "deferred-invalidated" {
					closer := wm.BeginGenerate("seed-to-hub", types.UID("trigger-hub"))
					changed := hub.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					// invalidate the hub entry before closer()
					cachedHub := w.metadataCache[hub.GetUID()]
					cachedHub.Hash = ""
					w.metadataCache[hub.GetUID()] = cachedHub
					client.writes = nil // count only closer writes
					closer()
					drain()
					require.Empty(t, client.writes, "closer must not write when hub entry is invalidated")
					require.Equal(t, "v1", version("leaf"), "leaf must remain at v1")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// deferred-removed check: after drain() and before closer(), delete the
				// hub cache entry entirely; the closer must not forward the skipped
				// update or cause any writes.
				if scenario == "deferred-removed" {
					closer := wm.BeginGenerate("seed-to-hub", types.UID("trigger-hub"))
					changed := hub.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					// remove the hub entry before closer()
					delete(w.metadataCache, hub.GetUID())
					client.writes = nil // count only closer writes
					closer()
					drain()
					require.Empty(t, client.writes, "closer must not write when hub entry is removed")
					require.Equal(t, "v1", version("leaf"), "leaf must remain at v1")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// no-op/convergence check: after the chain converges, re-delivering the
				// hub's current accepted state must cause zero additional watcher writes
				if scenario == "no-op-convergence" {
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					client.writes = nil // convergence complete; reset the write counter
					// re-deliver the hub's current accepted state as a watch event
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					require.Empty(t, client.writes, "re-delivering converged hub state must cause no watcher writes")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					require.Equal(t, "v2", version("hub"))
					require.Equal(t, "v2", version("leaf"))
					return
				}
				// invalidated-entry check: an invalidated hub cache entry (Hash == "",
				// as InvalidateDownstreams does) must not distribute an updated hub to
				// the leaf that clones from it
				if scenario == "invalidated-entry" {
					cachedHub := w.metadataCache[hub.GetUID()]
					cachedHub.Hash = "" // invalidate, as InvalidateDownstreams does
					w.metadataCache[hub.GetUID()] = cachedHub
					changed := hub.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Empty(t, client.writes, "an invalidated entry must not trigger any watcher writes")
					require.Equal(t, "v2", version("hub"), "the hub update itself is applied")
					require.Equal(t, "v1", version("leaf"), "an invalidated hub entry must not distribute to P2's leaf")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// invalidated-downstream check: an invalidated leaf cache entry (Hash == "",
				// as InvalidateDownstreams does) must not be resurrected when the hub updates.
				// The seed update should propagate: seed -> hub (accepted) -> leaf (skipped because invalidated)
				// while an active sibling leaf in namespace "sibling" still reaches v2.
				// The fake's ListResource returns items sorted by namespace/name so the
				// invalidated leaf is genuinely first, distinguishing continue from return.
				if scenario == "invalidated-downstream" {
					sibling := clone("hub-to-leaf", "sibling", hub)
					require.Equal(t, string(hub.GetUID()), sibling.GetLabels()[common.GenerateSourceUIDLabel])
					w.metadataCache[sibling.GetUID()] = cached(sibling)
					cachedLeaf := w.metadataCache[leaf.GetUID()]
					cachedLeaf.Hash = "" // invalidate, as InvalidateDownstreams does
					w.metadataCache[leaf.GetUID()] = cachedLeaf
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					// Hub write is expected (seed -> hub) and sibling must be updated, but no leaf write should occur
					for _, wr := range client.writes {
						require.False(t, strings.HasPrefix(wr.key, "leaf/"), "an invalidated leaf entry must not trigger any watcher writes")
					}
					require.Equal(t, "v2", version("hub"), "the hub update is applied")
					require.Equal(t, "v2", version("sibling"), "the active sibling leaf must still reach v2")
					require.Equal(t, "v1", version("leaf"), "an invalidated leaf entry must not be resurrected by hub update")
					t.Logf("hub=%s leaf=%s sibling=%s watcherWrites=%v", version("hub"), version("leaf"), version("sibling"), client.writes)
					return
				}
				// list-error check: a transient downstream-list failure must not panic
				// the watcher or write anything; the next watch event retries and the
				// chain still converges
				if scenario == "list-error" {
					client.listErr = fmt.Errorf("transient list failure")
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Empty(t, client.writes, "a failed downstream list must not cause watcher writes")
					require.Equal(t, "v1", version("hub"), "a failed downstream list must leave the hub unchanged")
					require.Equal(t, "v1", version("leaf"), "a failed downstream list must leave the leaf unchanged")
					// the list recovers; re-delivering the source's current state retries
					// the propagation and the chain converges
					client.listErr = nil
					wm.handleUpdate(client.objects["seed/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed once the list recovers")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// list-error-recovery: seed propagation updates the hub to v2, then
				// listing the hub's downstreams fails. Clearing the error and replaying
				// the hub event covers recovery through the accepted cached-hub path.
				if scenario == "list-error-recovery" {
					// Phase 1: deliver only the seed event so the hub reaches v2 while
					// the hub event is still pending and the leaf has not been updated.
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					deliverOne()
					require.Equal(t, "v2", version("hub"), "phase 1: seed propagation must update the hub to v2")
					require.Equal(t, "v1", version("leaf"), "phase 1: leaf must remain at v1 before the hub event is delivered")
					require.Len(t, client.events, 1, "phase 1: exactly one hub event must be pending")
					// Phase 2: fail listing the hub's downstreams while draining the pending hub event.
					client.listErr = fmt.Errorf("transient list failure")
					client.writes = nil
					drain()
					require.Empty(t, client.writes, "a failed downstream list must not cause watcher writes")
					require.Equal(t, "v2", version("hub"), "the hub must retain the accepted state")
					require.Equal(t, "v1", version("leaf"), "the leaf must remain at v1 after the failed list")
					// Phase 3: clear the error and replay the hub event through the accepted cached-hub path.
					client.listErr = nil
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("leaf"), "replaying the hub event must propagate the accepted hub state to the leaf")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// list-error-retry: transient downstream-list failures are retried inline.
				// The first 2 list attempts fail, the 3rd succeeds; with no hand-delivered
				// replay event the bounded retry must converge the chain to v2.
				if scenario == "list-error-retry" {
					client.listFailCount = 2
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed after transient list retries")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone after transient list retries")
					require.Zero(t, client.listFailCount, "all injected list failures must be consumed by retries")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// list-error-retry-hub-hop: fail the first 2 hub-hop downstream lists
				// (source UID = hub), leave the seed-hop list (source UID = seed)
				// untouched. The bounded inline retry in syncSourceDownstreams must
				// consume the failures and converge the chain with no hand-delivered
				// replay.
				if scenario == "list-error-retry-hub-hop" {
					client.listFailForUID = &listFailForUIDConfig{uid: types.UID("uid-hub"), remaining: 2}
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the leaf through retried hub-hop lists")
					require.Zero(t, client.listFailForUID.remaining, "all injected hub-hop list failures must be consumed by retries")
					t.Logf("hub=%s leaf=%s watcherWrites=%v remaining=%d", version("hub"), version("leaf"), client.writes, client.listFailForUID.remaining)
					return
				}
				// sync-disabled-downstream: the leaf exists in the fake with the
				// source-UID label but is not tracked in metadataCache
				// (synchronize-disabled model). The hub hop must still succeed,
				// but the leaf must never be written and must stay at v1.
				if scenario == "sync-disabled-downstream" {
					delete(w.metadataCache, leaf.GetUID())
					client.objects["leaf/settings"] = leaf.DeepCopy()
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v1", version("leaf"), "a synchronize-disabled leaf must stay at v1")
					for _, wr := range client.writes {
						require.False(t, strings.HasPrefix(wr.key, "leaf/"), "no write to a synchronize-disabled leaf")
					}
					require.Equal(t, "v1", version("leaf"), "leaf remains at v1 after propagation")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				if scenario == "aliased-clone-data" {
					// two leaves clone from the same hub (same object name, different namespaces)
					sibling := clone("hub-to-leaf", "sibling", hub)
					require.Equal(t, string(hub.GetUID()), sibling.GetLabels()[common.GenerateSourceUIDLabel])
					w.metadataCache[sibling.GetUID()] = cached(sibling)
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					// each cached Data must retain its own namespace (not aliased by the loop)
					require.Equal(t, "leaf", w.metadataCache[leaf.GetUID()].Data.GetNamespace(), "cached Data for first leaf must keep its namespace")
					require.Equal(t, "sibling", w.metadataCache[sibling.GetUID()].Data.GetNamespace(), "cached Data for second leaf must keep its namespace")
					// tamper the first-listed leaf; revert must target the right object
					target := leaf
					if listed, lerr := client.ListResource(ctx, "v1", "ConfigMap", "", &metav1.LabelSelector{MatchLabels: map[string]string{common.GenerateSourceUIDLabel: string(hub.GetUID())}}); lerr == nil && len(listed.Items) > 0 && listed.Items[0].GetNamespace() == "sibling" {
						target = sibling
					}
					tampered := client.objects[target.GetNamespace()+"/settings"].DeepCopy()
					require.NoError(t, unstructured.SetNestedField(tampered.Object, "tampered", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", tampered.GetNamespace(), tampered, false)
					require.NoError(t, err)
					drain()
					require.Equal(t, "v2", version("leaf"), "leaf must be restored to v2 after tamper")
					require.Equal(t, "v2", version("sibling"), "sibling must remain at v2 after tamper")
					t.Logf("hub=%s leaf=%s sibling=%s watcherWrites=%v", version("hub"), version("leaf"), version("sibling"), client.writes)
					return
				}
				changed := seed.DeepCopy()
				value := "v2"
				if scenario == "single-hop-control" {
					changed = hub.DeepCopy()
				} else if scenario == "tamper-control" {
					changed, value = hub.DeepCopy(), "tampered"
				}
				// downstream-metadata-preserved: an accepted hub update must not
				// overwrite the leaf's own finalizers and owner references with the
				// source's. The leaf keeps exactly its own metadata and never
				// carries the hub's. Metadata is set on the stored objects (the ones
				// the production code reads from ListResource/watch events), not on
				// the detached DeepCopy() variables `hub`/`leaf`.
				if scenario == "downstream-metadata-preserved" {
					hubObj := client.objects["hub/settings"]
					leafObj := client.objects["leaf/settings"]
					hubObj.SetFinalizers([]string{"hub.example.com/keep"})
					hubObj.SetOwnerReferences([]metav1.OwnerReference{{Name: "hub-owner", APIVersion: "v1", Kind: "ConfigMap", UID: "uid-hub-owner"}})
					leafObj.SetFinalizers([]string{"leaf.example.com/keep"})
					leafObj.SetOwnerReferences([]metav1.OwnerReference{{Name: "leaf-owner", APIVersion: "v1", Kind: "ConfigMap", UID: "uid-leaf-owner"}})
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					if !ssa {
						// The fake's ApplyResource replaces the whole stored object with the
						// apply config (applyConfiguration drops metadata outside name,
						// namespace, labels and annotations), so it does not model SSA field
						// ownership: finalizers/ownerReferences would not survive a real SSA
						// write here. Assert metadata preservation only in the non-SSA path,
						// where the production code copies the live downstream's finalizers
						// and owner references onto the update.
						require.Equal(t, []string{"leaf.example.com/keep"}, client.objects["leaf/settings"].GetFinalizers(), "the leaf must keep its own finalizers")
						require.Equal(t, []metav1.OwnerReference{{Name: "leaf-owner", APIVersion: "v1", Kind: "ConfigMap", UID: "uid-leaf-owner"}}, client.objects["leaf/settings"].GetOwnerReferences(), "the leaf must keep its own owner references")
						for _, f := range client.objects["leaf/settings"].GetFinalizers() {
							require.NotEqual(t, "hub.example.com/keep", f, "the leaf must not carry the hub's finalizer")
						}
						for _, o := range client.objects["leaf/settings"].GetOwnerReferences() {
							require.NotEqual(t, "hub-owner", o.Name, "the leaf must not carry the hub's owner reference")
						}
					}
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// write-context-bounded: the context passed to UpdateResource/ApplyResource
				// must carry a deadline and be live at entry time (err == nil, remaining > 0),
				// so a hung downstream write cannot block watch events behind wm.lock
				// indefinitely. The old < 6s upper bound alone is not sufficient because
				// an expired deadline is negative and also passes it.
				if scenario == "write-context-bounded" {
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					var rec *writeCtxRecord
					if ssa {
						require.NotEmpty(t, client.applyCtx, "the downstream write must receive a context")
						rec = client.applyCtx[len(client.applyCtx)-1]
					} else {
						require.NotEmpty(t, client.updateCtx, "the downstream write must receive a context")
						rec = client.updateCtx[len(client.updateCtx)-1]
					}
					require.NotNil(t, rec, "the downstream write must receive a context")
					require.NoError(t, rec.err, "the write context must be live at entry time (not already canceled)")
					require.Greater(t, rec.remaining, time.Duration(0), "the write context must have positive remaining budget at entry")
					require.LessOrEqual(t, rec.remaining, 5*time.Second, "the write context deadline must be within the 5s bound")
					t.Logf("hub=%s leaf=%s watcherWrites=%v remaining=%v", version("hub"), version("leaf"), client.writes, rec.remaining)
					return
				}
				// delayed-list-write-budget: a 4s list delay must not consume the
				// write budget. The write context is created AFTER listing completes,
				// so the recorded remaining budget at the leaf write must be > 4s
				// (a pre-list 5s context would have under 1s left).
				if scenario == "delayed-list-write-budget" {
					client.listDelay = 4 * time.Second
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					var rec *writeCtxRecord
					if ssa {
						require.NotEmpty(t, client.applyCtx, "the downstream write must receive a context")
						rec = client.applyCtx[len(client.applyCtx)-1]
					} else {
						require.NotEmpty(t, client.updateCtx, "the downstream write must receive a context")
						rec = client.updateCtx[len(client.updateCtx)-1]
					}
					require.NotNil(t, rec, "the downstream write must receive a context")
					require.NoError(t, rec.err, "the write context must be live at entry time")
					require.Greater(t, rec.remaining, 4*time.Second, "the write context must have > 4s remaining, proving it was created after the 4s list delay")
					t.Logf("hub=%s leaf=%s watcherWrites=%v remaining=%v", version("hub"), version("leaf"), client.writes, rec.remaining)
					return
				}
				// write-deadline-expired: a downstream write fails with
				// context.DeadlineExceeded. The error is logged, the cache is not
				// updated, and the leaf stays at v1. Replaying the hub event after
				// clearing the error converges the leaf to v2.
				if scenario == "write-deadline-expired" {
					client.failWriteOnceFor = "leaf/settings"
					client.failWriteErr = context.DeadlineExceeded
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v1", version("leaf"), "a deadline-exceeded write must leave the leaf at v1")
					cachedLeaf := w.metadataCache[leaf.GetUID()]
					require.Equal(t, reportutils.CalculateResourceHash(*leaf), cachedLeaf.Hash, "the leaf cache entry must be unchanged after a deadline-exceeded write")
					// Clear the error (one-shot already consumed) and replay the hub event.
					client.failWriteOnceFor = ""
					client.failWriteErr = nil
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("leaf"), "replaying the hub event must propagate the accepted hub state to the leaf")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// list-cancelled: the downstream list for the hub's clones is
				// blocked on context cancellation. The seed v2 update is delivered,
				// the seed-hop list succeeds (hub reaches v2), but the hub-hop
				// list waits for ctx.Done(). The hub stays at v2 (accepted), leaf
				// stays at v1, no leaf watcher writes occur, and the cache entries
				// are unchanged (hub hash is v2, leaf hash is v1). When the block is
				// cleared and the hub event is replayed, the hub-hop list succeeds
				// and the leaf reaches v2.
				if scenario == "list-cancelled" {
					// Block the hub-hop list (source UID = hub)
					client.listBlockForUID = &listBlockForUIDConfig{uid: types.UID("uid-hub")}
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					// Hub write is expected (seed-hop succeeded), but no leaf write
					for _, wr := range client.writes {
						require.False(t, strings.HasPrefix(wr.key, "leaf/"), "a cancelled hub-hop list must not cause leaf writes")
					}
					require.Equal(t, "v2", version("hub"), "the hub update is applied (seed-hop list succeeded)")
					require.Equal(t, "v1", version("leaf"), "a cancelled hub-hop list must leave the leaf unchanged")
					// cache entries must have hub at v2 hash, leaf at v1 hash
					cachedHub := w.metadataCache[hub.GetUID()]
					cachedLeaf := w.metadataCache[leaf.GetUID()]
					require.Equal(t, reportutils.CalculateResourceHash(*client.objects["hub/settings"]), cachedHub.Hash, "hub cache entry must be v2 hash")
					require.Equal(t, reportutils.CalculateResourceHash(*leaf), cachedLeaf.Hash, "leaf cache entry must be unchanged v1 hash")
					// Clear the block and replay the hub event.
					client.listBlockForUID = nil
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("leaf"), "replaying the hub event must propagate the accepted hub state to the leaf")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// ssa-foreign-annotation-no-churn: after the chain converges with an
				// owned annotation present, add a foreign annotation directly to the
				// live leaf (no watch event) AND set managedFields with a generate
				// apply entry listing ONLY the owned annotation key. Re-deliver the
				// hub's accepted state; SSA must skip the write (zero watcher writes),
				// the leaf stays at v2, and the foreign annotation remains. Non-SSA
				// replaces the object, so a write occurs and the foreign annotation
				// is wiped (pins existing non-SSA semantic). Phase 3: change the
				// OWNED annotation's value on the source, deliver, drain, assert the
				// leaf carries the new value (the escape does not swallow real changes).
				if scenario == "ssa-foreign-annotation-no-churn" {
					// Phase 1: converge with an owned annotation on the seed.
					seedV2 := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(seedV2.Object, "v2", "data", "version"))
					require.NoError(t, unstructured.SetNestedField(seedV2.Object, "yes", "metadata", "annotations", "kyverno.io/owned"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", seedV2.GetNamespace(), seedV2, false)
					require.NoError(t, err)
					drain()
					require.Equal(t, "v2", version("hub"), "phase 1: the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "phase 1: an accepted hub update must propagate to the second policy's clone")
					require.Equal(t, "yes", getAnnotation("leaf", "kyverno.io/owned"), "phase 1: leaf must have the owned annotation")
					client.writes = nil // convergence complete
					// Phase 2: add a foreign annotation DIRECTLY to the live leaf and
					// set managedFields with a generate apply entry listing ONLY the
					// owned annotation key. The foreign key must NOT be listed.
					leafObj := client.objects["leaf/settings"]
					require.NotNil(t, leafObj, "the leaf must exist after convergence")
					leafObj.SetAnnotations(map[string]string{
						"kyverno.io/owned":    "yes",
						"example.com/foreign": "keep-me",
					})
					// Set managedFields with a generate apply entry that lists only
					// the owned annotation key (kyverno.io/owned) in f:metadata/f:annotations.
					leafObj.SetManagedFields([]metav1.ManagedFieldsEntry{
						{
							Manager:     "kyverno-generate",
							Operation:   metav1.ManagedFieldsOperationApply,
							Subresource: "",
							FieldsType:  "FieldsV1",
							FieldsV1: &metav1.FieldsV1{
								Raw: []byte(`{"f:metadata":{"f:annotations":{"f:kyverno.io/owned":{}}}}`),
							},
						},
					})
					// Re-deliver the hub's current accepted state via handleUpdate.
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					if ssa {
						// SSA: zero watcher writes, leaf stays at v2, foreign annotation remains.
						require.Empty(t, client.writes, "phase 2 SSA: re-delivering converged hub state must cause no watcher writes")
						require.Equal(t, "v2", version("leaf"), "phase 2 SSA: leaf must stay at v2")
						require.Equal(t, "keep-me", getAnnotation("leaf", "example.com/foreign"), "phase 2 SSA: foreign annotation must remain")
						require.Equal(t, "yes", getAnnotation("leaf", "kyverno.io/owned"), "phase 2 SSA: owned annotation must remain intact")
					} else {
						// Non-SSA: the full update REPLACES the object by design, so a
						// foreign annotation is wiped — assert a leaf write occurs and
						// the leaf is at v2 (pins the existing non-SSA semantic).
						leafWrites := 0
						for _, wr := range client.writes {
							if strings.HasPrefix(wr.key, "leaf/") {
								leafWrites++
							}
						}
						require.Greater(t, leafWrites, 0, "phase 2 non-SSA: a leaf write must occur (full object replacement)")
						require.Equal(t, "v2", version("leaf"), "phase 2 non-SSA: leaf must be at v2")
					}
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					// Phase 3: change the OWNED annotation's value on the source (seed),
					// deliver, drain, assert the leaf carries the new value.
					// Use the current seed from client.objects to avoid stale resourceVersion.
					seedV3 := client.objects["seed/settings"].DeepCopy()
					require.NoError(t, unstructured.SetNestedField(seedV3.Object, "v2", "data", "version"))
					require.NoError(t, unstructured.SetNestedField(seedV3.Object, "changed", "metadata", "annotations", "kyverno.io/owned"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", seedV3.GetNamespace(), seedV3, false)
					require.NoError(t, err)
					client.writes = nil // count only phase 3 writes
					drain()
					require.Equal(t, "changed", getAnnotation("leaf", "kyverno.io/owned"), "phase 3: leaf must carry the new owned annotation value")
					require.Equal(t, "v2", version("leaf"), "phase 3: leaf content must be at v2")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// ssa-tampered-owned-label: after the chain converges under SSA,
				// tamper a generate-owned label directly on the live leaf (no watch
				// event). Re-delivering the hub's accepted state must NOT skip the
				// write and must repair the label to the cached desired value.
				if scenario == "ssa-tampered-owned-label" {
					if !ssa {
						return
					}
					seedV2 := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(seedV2.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", seedV2.GetNamespace(), seedV2, false)
					require.NoError(t, err)
					drain()
					require.Equal(t, "v2", version("leaf"), "phase 1: leaf must converge to v2")
					client.writes = nil

					leafObj := client.objects["leaf/settings"]
					require.NotNil(t, leafObj, "the leaf must exist after convergence")
					labels := leafObj.GetLabels()
					require.Equal(t, kyverno.ValueKyvernoApp, labels[kyverno.LabelAppManagedBy])
					labels[kyverno.LabelAppManagedBy] = "tampered"
					leafObj.SetLabels(labels)
					leafObj.SetManagedFields([]metav1.ManagedFieldsEntry{
						{
							Manager:     "kyverno-generate",
							Operation:   metav1.ManagedFieldsOperationApply,
							Subresource: "",
							FieldsType:  "FieldsV1",
							FieldsV1: &metav1.FieldsV1{
								Raw: []byte(`{"f:metadata":{"f:labels":{"f:app.kubernetes.io/managed-by":{},"f:generate.kyverno.io/source-uid":{}}}}`),
							},
						},
					})

					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()

					leafWrites := 0
					for _, wr := range client.writes {
						if strings.HasPrefix(wr.key, "leaf/") {
							leafWrites++
						}
					}
					require.Greater(t, leafWrites, 0, "tampered owned label must trigger a repair write, not skip via SSA escape")
					require.Equal(t, kyverno.ValueKyvernoApp, client.objects["leaf/settings"].GetLabels()[kyverno.LabelAppManagedBy], "repair write must restore cached desired label value")

					// Re-delivering hub state after repair must not churn.
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Empty(t, client.writes, "after repair, re-delivering hub state must cause no watcher writes")
					return
				}
				// downstream-write-error: a downstream write fails after the hub
				// reaches v2. The error is logged, the cache is not updated, and the
				// leaf stays at v1. Replaying the hub event after clearing the error
				// (one-shot already consumed) converges the leaf to v2.
				if scenario == "downstream-write-error" {
					client.failWriteOnceFor = "leaf/settings"
					client.failWriteErr = fmt.Errorf("transient write failure")
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v1", version("leaf"), "a failed downstream write must leave the leaf at v1")
					// The leaf's cache entry must be unchanged (still the v1 hash).
					cachedLeaf := w.metadataCache[leaf.GetUID()]
					require.Equal(t, reportutils.CalculateResourceHash(*leaf), cachedLeaf.Hash, "the leaf cache entry must be unchanged after a failed write")
					// No v2 leaf write was recorded.
					for _, wr := range client.writes {
						require.False(t, strings.HasPrefix(wr.key, "leaf/") && wr.version == "v2", "no v2 leaf write may be recorded after a failed write")
					}
					// Clear the error (one-shot already consumed) and replay the hub event.
					client.failWriteOnceFor = ""
					client.failWriteErr = nil
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("leaf"), "replaying the hub event must propagate the accepted hub state to the leaf")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// live-drift-repaired: converge the chain to v2, then tamper the leaf's
				// live data DIRECTLY in client.objects (set data.version to "tampered",
				// do NOT queue any watch event — this models a missed watch event).
				// Re-deliver the hub's current accepted state via wm.handleUpdate, drain,
				// and assert the leaf is repaired to v2 and a leaf write occurred.
				if scenario == "live-drift-repaired" {
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					// Tamper the leaf's live data directly (no watch event queued).
					leafObj := client.objects["leaf/settings"]
					require.NotNil(t, leafObj, "the leaf must exist after convergence")
					require.NoError(t, unstructured.SetNestedField(leafObj.Object, "tampered", "data", "version"))
					client.writes = nil // count only writes from the repair
					// Re-deliver the hub's current accepted state.
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("leaf"), "the leaf must be repaired to v2 after live drift is detected")
					leafWrites := 0
					for _, wr := range client.writes {
						if strings.HasPrefix(wr.key, "leaf/") {
							leafWrites++
							require.Equal(t, "v2", wr.version, "the repair write must carry the trusted v2 value")
						}
					}
					require.Greater(t, leafWrites, 0, "a leaf write must occur to repair the live drift")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// no-cached-downstream: a source update that no cached downstream
				// clones from must not issue the cluster-wide downstream list or any
				// writes. Only the leaf is cached, and it clones from the hub, not
				// from the seed being updated.
				if scenario == "no-cached-downstream" {
					// single-hop shape: only the leaf is cached; the hub is not tracked
					delete(w.metadataCache, hub.GetUID())
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil
					client.listCalls = 0
					drain()
					require.Equal(t, 0, client.listCalls, "no cached downstream clones from the seed, so no downstream list may be issued")
					require.Empty(t, client.writes, "no cached downstream clones from the seed, so no watcher writes may occur")
					require.Equal(t, "v1", version("hub"), "the hub must stay at v1 when nothing caches it as a downstream")
					require.Equal(t, "v1", version("leaf"), "the leaf must stay at v1")
					require.Equal(t, "v2", version("seed"), "the seed update itself is applied")
					t.Logf("hub=%s leaf=%s listCalls=%d watcherWrites=%v", version("hub"), version("leaf"), client.listCalls, client.writes)
					return
				}
				// owner-reference-only-change-cross-namespace: per #18979, owner references
				// must not cross namespaces (seed -> hub -> leaf are in distinct namespaces).
				// After an owner-reference-only change on the hub, downstreamOwnerReferences
				// returns the leaf's existing owner references unchanged, so the new refs
				// check must cause no spurious write and no cross-namespace owner leak in
				// either SSA mode. Same-namespace propagation is covered by TestDownstreamUpToDate.
				if scenario == "owner-reference-only-change-cross-namespace" {
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
					client.writes = nil // convergence complete; count only writes from the owner-reference change
					hubObj := client.objects["hub/settings"]
					require.NotNil(t, hubObj, "the hub must exist after convergence")
					hubObj.SetOwnerReferences([]metav1.OwnerReference{{Name: "hub-owner", APIVersion: "v1", Kind: "ConfigMap", UID: "uid-hub-owner"}})
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", hubObj.GetNamespace(), hubObj, false)
					require.NoError(t, err)
					client.writes = nil // do not count the direct owner-reference write on the hub
					drain()
					require.Empty(t, client.writes, "cross-namespace owner-reference-only change must cause zero watcher writes")
					require.Empty(t, client.objects["leaf/settings"].GetOwnerReferences(), "leaf must keep its existing owner references (none) across namespaces")
					require.Equal(t, "v2", version("leaf"), "leaf must stay at v2")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// write-deadline-after-persist: the leaf write persists (object stored,
				// resourceVersion bumped, event queued) and then reports
				// context.DeadlineExceeded. The cache is not updated, so the queued leaf
				// event arrives while the cache still holds v1, is treated as drift, and
				// is reverted to v1. Clearing the error and replaying the hub event
				// recovers and converges the leaf to v2.
				if scenario == "write-deadline-after-persist" {
					client.failWriteCommitThenFor = "leaf/settings"
					client.failWriteCommitThenErr = context.DeadlineExceeded
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v2", version("hub"), "the first hop must succeed")
					// the committed-then-errored leaf write is recorded (storage acknowledged v2),
					// then the leaf's own event arrives while the cache still holds v1, is treated
					// as drift, and is reverted to the trusted v1 value
					require.Equal(t, "v1", version("leaf"), "commit-then-error: leaf reverts to trusted v1 once its own event is handled")
					var leafVersions []string
					for _, wr := range client.writes {
						if strings.HasPrefix(wr.key, "leaf/") {
							leafVersions = append(leafVersions, wr.version)
						}
					}
					require.Equal(t, []string{"v2", "v1"}, leafVersions, "commit-then-error: the committed v2 write is recorded, then the drift revert writes v1")
					cachedLeaf := w.metadataCache[leaf.GetUID()]
					require.Equal(t, reportutils.CalculateResourceHash(*leaf), cachedLeaf.Hash, "the leaf cache entry must be unchanged after commit-then-error")
					// recovery: clear the error and replay the accepted hub state
					client.failWriteCommitThenFor = ""
					client.failWriteCommitThenErr = nil
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					drain()
					require.Equal(t, "v2", version("leaf"), "replaying the hub event after commit-then-error must converge the leaf to v2")
					t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
					return
				}
				// self-reference: a policy clones seed/settings onto itself (target
				// namespace == source namespace). The object is both the clone source and
				// a tracked downstream of its own policy, so a direct edit is drift
				// reverted (the trusted cached state wins) and must not feed back into
				// itself as a source.
				if scenario == "self-reference" {
					downstream := seed.DeepCopy()
					downstream.SetLabels(map[string]string{
						common.GenerateSourceUIDLabel: string(seed.GetUID()),
						kyverno.LabelAppManagedBy:     kyverno.ValueKyvernoApp,
					})
					client.objects["seed/settings"] = downstream
					w.metadataCache[seed.GetUID()] = cached(downstream)
					changed := seed.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v1", version("seed"), "a self-referential downstream edit must be reverted to the trusted state")
					require.Less(t, len(client.events), 10, "the self-reference must converge within the drain cap (no feedback loop)")
					require.Equal(t, string(seed.GetUID()), client.objects["seed/settings"].GetLabels()[common.GenerateSourceUIDLabel], "the source-uid tracking label must be unchanged")
					require.Equal(t, kyverno.ValueKyvernoApp, client.objects["seed/settings"].GetLabels()[kyverno.LabelAppManagedBy], "the managed-by tracking label must be unchanged")
					// Assert that every watcher write during drift correction carries the trusted v1 value
					for _, wr := range client.writes {
						require.Equal(t, "v1", wr.version, "every watcher write must carry the trusted v1 value, not the unauthorized v2")
					}
					client.writes = nil
					wm.handleUpdate(client.objects["seed/settings"].DeepCopy(), gvr)
					drain()
					require.Empty(t, client.writes, "re-delivering converged self-referential state must cause no watcher writes")
					t.Logf("seed=%s watcherWrites=%v", version("seed"), client.writes)
					return
				}
				// two-policy-cycle: seed-to-hub (hub is P1's downstream,
				// source-uid=seed UID) plus hub-to-seed (seed is P2's downstream,
				// source-uid=hub UID). Both objects are tracked downstreams and clone
				// sources for each other. A direct seed edit is reverted by drift
				// control and must NOT propagate around the cycle.
				if scenario == "two-policy-cycle" {
					hubCycle := hub.DeepCopy()
					hubCycle.SetLabels(map[string]string{
						common.GenerateSourceUIDLabel: string(seed.GetUID()),
						kyverno.LabelAppManagedBy:     kyverno.ValueKyvernoApp,
					})
					seedCycle := seed.DeepCopy()
					seedCycle.SetLabels(map[string]string{
						common.GenerateSourceUIDLabel: string(hub.GetUID()),
						kyverno.LabelAppManagedBy:     kyverno.ValueKyvernoApp,
					})
					client.objects["hub/settings"] = hubCycle
					client.objects["seed/settings"] = seedCycle
					w.metadataCache[hub.GetUID()] = cached(hubCycle)
					w.metadataCache[seed.GetUID()] = cached(seedCycle)
					changed := seedCycle.DeepCopy()
					require.NoError(t, unstructured.SetNestedField(changed.Object, "v2", "data", "version"))
					_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
					require.NoError(t, err)
					client.writes = nil // count only watcher writes
					drain()
					require.Equal(t, "v1", version("seed"), "the seed update must be reverted (drift control wins in the cycle)")
					require.Equal(t, "v1", version("hub"), "the hub must stay at v1 (no propagation around the cycle)")
					require.Less(t, len(client.events), 10, "the two-policy cycle must converge within the drain cap (no feedback loop)")
					require.Equal(t, string(seed.GetUID()), client.objects["hub/settings"].GetLabels()[common.GenerateSourceUIDLabel], "the hub's source-uid tracking label must be unchanged")
					require.Equal(t, string(hub.GetUID()), client.objects["seed/settings"].GetLabels()[common.GenerateSourceUIDLabel], "the seed's source-uid tracking label must be unchanged")
					require.Equal(t, kyverno.ValueKyvernoApp, client.objects["seed/settings"].GetLabels()[kyverno.LabelAppManagedBy], "the managed-by tracking label must be unchanged")
					// Assert that every watcher write during drift correction carries the trusted v1 value
					for _, wr := range client.writes {
						require.Equal(t, "v1", wr.version, "every watcher write must carry the trusted v1 value, not the unauthorized v2")
					}
					client.writes = nil
					wm.handleUpdate(client.objects["hub/settings"].DeepCopy(), gvr)
					wm.handleUpdate(client.objects["seed/settings"].DeepCopy(), gvr)
					drain()
					require.Empty(t, client.writes, "re-delivering converged cycle state must cause no watcher writes")
					t.Logf("hub=%s seed=%s watcherWrites=%v", version("hub"), version("seed"), client.writes)
					return
				}
				require.NoError(t, unstructured.SetNestedField(changed.Object, value, "data", "version"))
				_, err = client.UpdateResource(ctx, "v1", "ConfigMap", changed.GetNamespace(), changed, false)
				require.NoError(t, err)
				client.writes = nil // count only watcher writes
				drain()
				t.Logf("hub=%s leaf=%s watcherWrites=%v", version("hub"), version("leaf"), client.writes)
				if scenario == "tamper-control" {
					require.Equal(t, "v1", version("hub"), "P1 must continue reverting unauthorized hub edits")
					require.Equal(t, "v1", version("leaf"), "tampered content must not reach P2's leaf")
					for _, wr := range client.writes {
						if strings.HasPrefix(wr.key, "leaf/") {
							require.Equal(t, "v1", wr.version, "a write to P2's leaf must carry the trusted v1 value")
						}
					}
					return
				}
				require.Equal(t, "v2", version("hub"), "the first hop must succeed")
				require.Equal(t, "v2", version("leaf"), "an accepted hub update must propagate to the second policy's clone")
			})
		}
	}
}

func TestChainedClonePolicyManifests(t *testing.T) {
	for _, stage := range []struct{ name, source, target string }{
		{"seed-to-hub", "seed", "hub"},
		{"hub-to-leaf", "hub", "leaf"},
	} {
		t.Run(stage.name, func(t *testing.T) {
			manifest := fmt.Sprintf(`apiVersion: policies.kyverno.io/v1
kind: GeneratingPolicy
metadata:
  name: %s
spec:
  evaluation:
    synchronize:
      enabled: true
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["namespaces"]
    objectSelector:
      matchLabels:
        clone-stage: %s
  variables:
    - name: source
      expression: resource.Get("v1", "configmaps", "%s", "settings")
  generate:
    - expression: generator.Apply(object.metadata.name, [variables.source])
`, stage.name, stage.target, stage.source)
			var policy policiesv1beta1.GeneratingPolicy
			require.NoError(t, yaml.Unmarshal([]byte(manifest), &policy))
			_, err := gpolvalidation.Validate(&policy)
			require.NoError(t, err, "the reproduction manifests must pass Kyverno CEL policy validation")
		})
	}
}
