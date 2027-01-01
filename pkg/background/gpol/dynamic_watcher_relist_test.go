package gpol

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/kyverno/kyverno/api/kyverno"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var networkPolicyGVR = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}

// dynamicWatchClient serves the dynamic interface from a fake and records writes like MockClient.
type dynamicWatchClient struct {
	MockClient
	dynamic dynamic.Interface
}

func (c *dynamicWatchClient) GetDynamicInterface() dynamic.Interface {
	return c.dynamic
}

// apiServerStub serves the list and watch calls of one resource like an API
// server whose watch history begins at historyStart.
type apiServerStub struct {
	mu              sync.Mutex
	gvr             schema.GroupVersionResource
	listKind        string
	objects         map[types.UID]*unstructured.Unstructured
	resourceVersion int
	historyStart    int
	expireAsError   bool
	lists           []string
	watches         []string
	expired         int
	open            *watch.FakeWatcher
}

func newAPIServerStub(gvr schema.GroupVersionResource, listKind string, resourceVersion, historyStart int, objects ...*unstructured.Unstructured) *apiServerStub {
	s := &apiServerStub{
		gvr:             gvr,
		listKind:        listKind,
		objects:         make(map[types.UID]*unstructured.Unstructured, len(objects)),
		resourceVersion: resourceVersion,
		historyStart:    historyStart,
	}
	for _, obj := range objects {
		s.objects[obj.GetUID()] = obj.DeepCopy()
	}
	return s
}

func (s *apiServerStub) dynamicClient() dynamic.Interface {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{s.gvr: s.listKind})
	dyn.PrependReactor("list", s.gvr.Resource, s.list)
	dyn.PrependWatchReactor(s.gvr.Resource, s.watch)
	return dyn
}

func (s *apiServerStub) list(clienttesting.Action) (bool, runtime.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resourceVersion := strconv.Itoa(s.resourceVersion)
	s.lists = append(s.lists, resourceVersion)
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(s.gvr.GroupVersion().String())
	list.SetKind(s.listKind)
	list.SetResourceVersion(resourceVersion)
	for _, obj := range s.objects {
		list.Items = append(list.Items, *obj.DeepCopy())
	}
	return true, list, nil
}

func (s *apiServerStub) watch(action clienttesting.Action) (bool, watch.Interface, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from := action.(clienttesting.WatchActionImpl).GetWatchRestrictions().ResourceVersion
	s.watches = append(s.watches, from)
	if resourceVersion, err := strconv.Atoi(from); err != nil || resourceVersion < s.historyStart {
		s.expired++
		message := fmt.Sprintf("too old resource version: %s (%d)", from, s.historyStart)
		if s.expireAsError {
			return true, nil, apierrors.NewResourceExpired(message)
		}
		expired := watch.NewFakeWithChanSize(1, false)
		expired.Error(&metav1.Status{Status: metav1.StatusFailure, Code: http.StatusGone, Reason: metav1.StatusReasonExpired, Message: message})
		return true, expired, nil
	}
	s.open = watch.NewFakeWithChanSize(10, false)
	return true, s.open, nil
}

func (s *apiServerStub) watching() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open != nil
}

func (s *apiServerStub) calls() (lists, watches []string, expired int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lists...), append([]string(nil), s.watches...), s.expired
}

func (s *apiServerStub) lastWatchFrom(resourceVersion string) func() bool {
	return func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.open != nil && len(s.watches) > 0 && s.watches[len(s.watches)-1] == resourceVersion
	}
}

// changeWhileDisconnected drops the open watch, applies change and trims the
// history past it, so the watcher can only catch up by listing again.
func (s *apiServerStub) changeWhileDisconnected(change func(objects map[types.UID]*unstructured.Unstructured)) {
	s.mu.Lock()
	open := s.open
	s.open = nil
	change(s.objects)
	s.resourceVersion += 100
	s.historyStart = s.resourceVersion
	s.mu.Unlock()
	open.Stop()
}

// trimHistory moves time on: the stored resource versions fall out of the history.
func (s *apiServerStub) trimHistory() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceVersion += 100
	s.historyStart = s.resourceVersion
}

func (s *apiServerStub) modify(obj *unstructured.Unstructured) {
	s.mu.Lock()
	open := s.open
	s.mu.Unlock()
	open.Modify(obj)
}

func generatedNetworkPolicy(namespace string, uid types.UID, resourceVersion string) *unstructured.Unstructured {
	np := makeUnstructured(resourceVersion, "networking.k8s.io", "v1", "NetworkPolicy", "default-deny", namespace, uid, map[string]string{
		kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
		common.GeneratePolicyLabel:     "test-policy",
		common.GenerateTriggerUIDLabel: "trigger-uid",
	})
	_ = unstructured.SetNestedStringSlice(np.Object, []string{"Ingress", "Egress"}, "spec", "policyTypes")
	return np
}

func newNetworkPolicyWatchManager(client dclient.Interface) *WatchManager {
	return &WatchManager{
		log:    logging.WithName("test"),
		client: client,
		restMapper: &mockRESTMapper{fn: func(schema.GroupKind, string) (*meta.RESTMapping, error) {
			return &meta.RESTMapping{Resource: networkPolicyGVR}, nil
		}},
		dynamicWatchers: make(map[schema.GroupVersionResource]*watcher),
		policyRefs:      make(map[string][]schema.GroupVersionResource),
		refCount:        make(map[schema.GroupVersionResource]int),
	}
}

func TestWatcher_RelistsAndKeepsWatchingAfterResourceVersionExpired(t *testing.T) {
	tests := []struct {
		name          string
		expireAsError bool
	}{
		{name: "410 sent as a watch event"},
		{name: "410 returned by the watch call", expireAsError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			generated := generatedNetworkPolicy("ns", "uid-np", "1025")
			server := newAPIServerStub(networkPolicyGVR, "NetworkPolicyList", 2000, 1000, generated)
			server.expireAsError = tt.expireAsError
			client := &dynamicWatchClient{dynamic: server.dynamicClient()}
			wm := newNetworkPolicyWatchManager(client)
			t.Cleanup(wm.StopWatchers)

			require.NoError(t, wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{generated}, false))
			require.Eventually(t, server.watching, 5*time.Second, 10*time.Millisecond, "the watcher must start watching")

			server.changeWhileDisconnected(func(map[types.UID]*unstructured.Unstructured) {})
			require.Eventually(t, server.lastWatchFrom("2100"), 10*time.Second, 10*time.Millisecond, "after a 410 the watcher must list again and watch from the new list")

			edited := generated.DeepCopy()
			edited.SetResourceVersion("2101")
			require.NoError(t, unstructured.SetNestedStringSlice(edited.Object, []string{"Ingress"}, "spec", "policyTypes"))
			server.modify(edited)

			require.Eventually(t, func() bool {
				wm.lock.Lock()
				defer wm.lock.Unlock()
				return len(client.updated) == 1
			}, 5*time.Second, 10*time.Millisecond, "an edit after the new list must reach the handler and be reverted")

			wm.lock.Lock()
			defer wm.lock.Unlock()
			assert.NotNil(t, wm.dynamicWatchers[networkPolicyGVR].watcher, "the watcher must still be running")
		})
	}
}

func TestWatcher_RepairsDownstreamsChangedWhileDisconnected(t *testing.T) {
	edited := generatedNetworkPolicy("edit", "uid-edit", "1025")
	deleted := generatedNetworkPolicy("delete", "uid-delete", "1030")
	// The stored resource versions are still in the history, so only the disconnect is tested here.
	server := newAPIServerStub(networkPolicyGVR, "NetworkPolicyList", 2000, 1000, edited, deleted)
	client := &dynamicWatchClient{dynamic: server.dynamicClient()}
	wm := newNetworkPolicyWatchManager(client)
	t.Cleanup(wm.StopWatchers)

	require.NoError(t, wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{edited, deleted}, false))
	require.Eventually(t, server.watching, 5*time.Second, 10*time.Millisecond, "the watcher must start watching")

	server.changeWhileDisconnected(func(objects map[types.UID]*unstructured.Unstructured) {
		live := objects["uid-edit"]
		live.SetResourceVersion("2050")
		_ = unstructured.SetNestedStringSlice(live.Object, []string{"Ingress"}, "spec", "policyTypes")
		delete(objects, "uid-delete")
	})

	require.Eventually(t, func() bool {
		wm.lock.Lock()
		defer wm.lock.Unlock()
		return len(client.updated) > 0 && len(client.created) > 0
	}, 10*time.Second, 10*time.Millisecond, "what changed while the watch was disconnected must be repaired after the 410")
	require.Eventually(t, server.lastWatchFrom("2100"), 5*time.Second, 10*time.Millisecond, "the watch must continue from the new list")

	wm.lock.Lock()
	defer wm.lock.Unlock()
	assert.Equal(t, []string{"NetworkPolicy/edit"}, client.updated, "the downstream edited while disconnected must be reverted")
	assert.Equal(t, []string{"NetworkPolicy/delete"}, client.created, "the downstream deleted while disconnected must be recreated")
}

func TestWatcher_StartsAndRestartsFromAFreshList(t *testing.T) {
	generated := generatedNetworkPolicy("ns", "uid-np", "1025")
	// The history begins after the stored resource version, as for a downstream that has been quiet for a while.
	server := newAPIServerStub(networkPolicyGVR, "NetworkPolicyList", 2000, 2000, generated)
	client := &dynamicWatchClient{dynamic: server.dynamicClient()}
	wm := newNetworkPolicyWatchManager(client)
	t.Cleanup(wm.StopWatchers)

	require.NoError(t, wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{generated}, false))
	require.Eventually(t, server.watching, 5*time.Second, 10*time.Millisecond, "the watcher must start watching")
	lists, watches, expired := server.calls()
	assert.Equal(t, []string{"2000"}, lists, "the start must list once")
	assert.Equal(t, []string{"2000"}, watches, "the start must watch from the list, not from the stored resource version")
	assert.Zero(t, expired, "the start must not hit a 410")

	wm.lock.Lock()
	stop := wm.dynamicWatchers[networkPolicyGVR].watcher
	wm.lock.Unlock()
	stop.Stop()
	require.Eventually(t, func() bool {
		wm.lock.Lock()
		defer wm.lock.Unlock()
		return wm.dynamicWatchers[networkPolicyGVR].watcher == nil
	}, 5*time.Second, 10*time.Millisecond, "the watcher must stop")

	server.trimHistory()
	require.NoError(t, wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{generated}, false))
	require.Eventually(t, server.lastWatchFrom("2100"), 5*time.Second, 10*time.Millisecond, "the restart must watch from a new list")
	lists, watches, expired = server.calls()
	assert.Equal(t, []string{"2000", "2100"}, lists, "the restart must list again")
	assert.Equal(t, []string{"2000", "2100"}, watches, "the restart must watch from the new list, not from the stored resource version")
	assert.Zero(t, expired, "the restart must not hit a 410")
}
