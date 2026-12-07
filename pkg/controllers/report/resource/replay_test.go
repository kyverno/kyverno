package resource

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	clienttesting "k8s.io/client-go/testing"
)

// A watcher restart hands out the resources it already knows as Replayed, not Added, so the
// background controller keeps them on the delayed path.
func TestStartWatcher_RestartReplaysKnownResources(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "ConfigMapList"})
	// the watcher needs a resourceVersion to start from, which the fake clients do not set
	dyn.PrependReactor("list", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "List"}}
		list.SetResourceVersion("1")
		list.Items = []unstructured.Unstructured{{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "cm", "namespace": "default", "uid": "cm-uid"},
		}}}
		return true, list, nil
	})
	meta := metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme())
	meta.PrependReactor("list", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &metav1.List{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}, nil
	})
	dc, err := dclient.NewClient(ctx, dyn, kubefake.NewSimpleClientset(), time.Hour, false, nil)
	require.NoError(t, err)

	var events []EventType
	c := &controller{client: dc, metaClient: meta, dynamicWatchers: map[schema.GroupVersionResource]*watcher{}}
	c.eventHandlers = []EventHandler{func(e EventType, uid types.UID, _ schema.GroupVersionKind, _ Resource) {
		assert.Equal(t, types.UID("cm-uid"), uid)
		events = append(events, e)
	}}
	errChan := make(chan schema.GroupVersionResource, 1)

	w, err := c.startWatcher(ctx, logr.Discard(), gvr, gvk, errChan)
	require.NoError(t, err)
	t.Cleanup(w.watcher.Stop)
	assert.Equal(t, []EventType{Added}, events, "a resource listed for the first time is new")

	c.dynamicWatchers[gvr] = w
	restarted, err := c.startWatcher(ctx, logr.Discard(), gvr, gvk, errChan)
	require.NoError(t, err)
	t.Cleanup(restarted.watcher.Stop)
	assert.Equal(t, []EventType{Added, Replayed}, events, "a restart replays the known resource")
}
