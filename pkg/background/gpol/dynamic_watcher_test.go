package gpol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kyverno/kyverno/api/kyverno"

	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/logging"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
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
	"k8s.io/client-go/kubernetes"
	eventsv1 "k8s.io/client-go/kubernetes/typed/events/v1"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

type mockRESTMapper struct {
	fn func(gk schema.GroupKind, version string) (*meta.RESTMapping, error)
}

func (m *mockRESTMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if m.fn != nil {
		return m.fn(gk, versions[0])
	}
	return nil, errors.New("rest-mapping-error")
}
func (m *mockRESTMapper) KindFor(res schema.GroupVersionResource) (schema.GroupVersionKind, error) {
	return schema.GroupVersionKind{}, nil
}
func (m *mockRESTMapper) KindsFor(res schema.GroupVersionResource) ([]schema.GroupVersionKind, error) {
	return nil, nil
}
func (m *mockRESTMapper) ResourceFor(input schema.GroupVersionResource) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{}, nil
}
func (m *mockRESTMapper) ResourcesFor(input schema.GroupVersionResource) ([]schema.GroupVersionResource, error) {
	return []schema.GroupVersionResource{}, nil
}
func (m *mockRESTMapper) RESTMappings(gk schema.GroupKind, versions ...string) ([]*meta.RESTMapping, error) {
	return nil, nil
}
func (m *mockRESTMapper) ResourceSingularizer(resource string) (string, error) {
	return "", nil
}

type MockClient struct {
	deleted  []string
	created  []string
	updated  []string
	err      error
	deleteFn func(ctx context.Context, apiVersion, kind, namespace, name string, dryRun bool, options metav1.DeleteOptions) error
	createFn func(ctx context.Context, apiVersion, kind, namespace string, obj interface{}, dryRun bool) (*unstructured.Unstructured, error)
	getFn    func(ctx context.Context, apiVersion, kind, namespace, name string) (*unstructured.Unstructured, error)
	updateFn func(obj interface{})
	applied  []string
	applyFn  func(fieldManager string, obj interface{})
	// applyReturns, when set, is what ApplyResource returns.
	applyReturns *unstructured.Unstructured
	// listItems, when set, is returned by ListResource instead of the default single empty item.
	listItems []unstructured.Unstructured
}

func (m *MockClient) GetKubeClient() kubernetes.Interface {
	return &kubernetes.Clientset{}
}
func (m *MockClient) GetEventsInterface() eventsv1.EventsV1Interface {
	return nil
}
func (m *MockClient) GetDynamicInterface() dynamic.Interface {
	return dynamic.New(&rest.RESTClient{})
}
func (m *MockClient) Discovery() dclient.IDiscovery {
	return dclient.NewEmptyFakeClient().Discovery()
}
func (m *MockClient) SetDiscovery(discoverClient dclient.IDiscovery) {
}
func (m *MockClient) RawAbsPath(ctx context.Context, path string, method string, dataReader io.Reader) ([]byte, error) {
	return nil, nil
}
func (m *MockClient) GetResource(ctx context.Context, apiVersion string, kind string, namespace, name string, subresources ...string) (*unstructured.Unstructured, error) {
	if m.getFn != nil {
		return m.getFn(ctx, apiVersion, kind, namespace, name)
	}
	return nil, nil
}
func (m *MockClient) PatchResource(ctx context.Context, apiVersion string, kind string, namespace, name string, path []byte) (*unstructured.Unstructured, error) {
	return nil, nil
}
func (m *MockClient) ListResource(ctx context.Context, apiVersion string, kind string, namespace string, lselector *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.listItems != nil {
		return &unstructured.UnstructuredList{Items: m.listItems}, nil
	}
	item := makeUnstructured("", "", "", "", "", "", "", nil)
	return &unstructured.UnstructuredList{
		Items: []unstructured.Unstructured{
			*item,
		},
	}, nil
}
func (m *MockClient) DeleteResource(ctx context.Context, apiVersion string, kind string, namespace, name string, dryRun bool, options metav1.DeleteOptions) error {
	if m.deleteFn != nil {
		return m.deleteFn(ctx, apiVersion, kind, namespace, name, dryRun, options)
	}
	m.deleted = append(m.deleted, fmt.Sprintf("%s/%s/%s", kind, namespace, name))
	return m.err
}
func (m *MockClient) CreateResource(ctx context.Context, apiVersion string, kind string, namespace string, obj interface{}, dryRun bool) (*unstructured.Unstructured, error) {
	m.created = append(m.created, fmt.Sprintf("%s/%s", kind, namespace))
	if m.createFn != nil {
		return m.createFn(ctx, apiVersion, kind, namespace, obj, dryRun)
	}
	return nil, nil
}
func (m *MockClient) UpdateResource(ctx context.Context, apiVersion string, kind string, namespace string, obj interface{}, dryRun bool, subresource ...string) (*unstructured.Unstructured, error) {
	if m.updateFn != nil {
		m.updateFn(obj)
	}
	if m.err != nil {
		return nil, m.err
	}
	m.updated = append(m.updated, fmt.Sprintf("%s/%s", kind, namespace))
	return makeUnstructured("", "", "", "", "", "", "", nil), nil
}
func (m *MockClient) UpdateStatusResource(ctx context.Context, apiVersion string, kind string, namespace string, obj interface{}, dryRun bool) (*unstructured.Unstructured, error) {
	return nil, nil
}
func (m *MockClient) ApplyResource(ctx context.Context, apiVersion string, kind string, namespace, name string, obj interface{}, dryRun bool, fieldManager string, subresources ...string) (*unstructured.Unstructured, error) {
	m.applied = append(m.applied, fmt.Sprintf("%s/%s/%s", kind, namespace, name))
	if m.applyFn != nil {
		m.applyFn(fieldManager, obj)
	}
	if m.err != nil {
		return nil, m.err
	}
	return m.applyReturns, nil
}
func (m *MockClient) ApplyStatusResource(ctx context.Context, apiVersion string, kind string, namespace, name string, obj interface{}, dryRun bool, fieldManager string) (*unstructured.Unstructured, error) {
	return nil, nil
}

var (
	gvr  = schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res"}
	gvr1 = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "pods"}
)

func makeUnstructured(res, group, version, kind, name, ns string, uid types.UID, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: version, Kind: kind})
	u.SetName(name)
	u.SetNamespace(ns)
	if res != "" {
		u.SetResourceVersion(res)
	}
	u.SetUID(uid)
	u.SetLabels(labels)
	return u
}

func TestNewWatchManager(t *testing.T) {
	client := dclient.NewEmptyFakeClient()
	log := logging.WithName("test-logging")
	wm := NewWatchManager(log, client)
	assert.NotNil(t, &wm)
}

func TestSyncWatchers(t *testing.T) {
	tests := []struct {
		name               string
		polName            string
		setupWM            func() *WatchManager
		generatedResources []*unstructured.Unstructured
		wantErr            bool
		assert             func(*testing.T, *WatchManager)
	}{
		{
			name:    "RESTMapping error",
			polName: "p1",
			setupWM: func() *WatchManager {
				return &WatchManager{
					log:    logging.WithName("test"),
					client: &MockClient{},
					restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
						return nil, errors.New("map err")
					}},
				}
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            true,
		},
		{
			name: "Watcher already exist path",
			setupWM: func() *WatchManager {
				existing := &watcher{
					watcher:       watch.MockWatcher{StopFunc: func() {}},
					metadataCache: map[types.UID]Resource{},
				}
				return &WatchManager{
					log:    logging.WithName("test"),
					client: &MockClient{},
					restMapper: &mockRESTMapper{fn: func(_ schema.GroupKind, _ string) (*meta.RESTMapping, error) {
						return &meta.RESTMapping{Resource: gvr}, nil
					}},
					dynamicWatchers: map[schema.GroupVersionResource]*watcher{
						gvr: existing,
					},
					policyRefs: make(map[string][]schema.GroupVersionResource),
					refCount:   make(map[schema.GroupVersionResource]int),
				}
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            false,
		},
		{
			name:    "refreshes invalidated cache entry",
			polName: "p1",
			setupWM: func() *WatchManager {
				resource := makeUnstructured("1", "g", "v1", "Kind", "n", "ns", "uid1", nil)
				return &WatchManager{
					log:    logging.WithName("test"),
					client: &MockClient{},
					restMapper: &mockRESTMapper{fn: func(_ schema.GroupKind, _ string) (*meta.RESTMapping, error) {
						return &meta.RESTMapping{Resource: gvr}, nil
					}},
					dynamicWatchers: map[schema.GroupVersionResource]*watcher{
						gvr: {
							watcher: watch.MockWatcher{StopFunc: func() {}},
							metadataCache: map[types.UID]Resource{
								resource.GetUID(): {
									Name:      resource.GetName(),
									Namespace: resource.GetNamespace(),
									Hash:      "",
									Data:      resource,
								},
							},
						},
					},
					policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr}},
					refCount:   map[schema.GroupVersionResource]int{gvr: 1},
				}
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("2", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            false,
			assert: func(t *testing.T, wm *WatchManager) {
				cached := wm.dynamicWatchers[gvr].metadataCache["uid1"]
				assert.NotEmpty(t, cached.Hash)
			},
		},
		{
			name: "startWatcher error",
			setupWM: func() *WatchManager {
				wm := &WatchManager{
					log:    logging.WithName("test"),
					client: &MockClient{},
					restMapper: &mockRESTMapper{fn: func(_ schema.GroupKind, _ string) (*meta.RESTMapping, error) {
						return &meta.RESTMapping{Resource: gvr}, nil
					}},
					dynamicWatchers: make(map[schema.GroupVersionResource]*watcher),
					policyRefs:      make(map[string][]schema.GroupVersionResource),
					refCount:        make(map[schema.GroupVersionResource]int),
				}
				return wm
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            true,
		},
		{
			name:    "startWatcher success",
			polName: "pol1",
			setupWM: func() *WatchManager {
				return &WatchManager{
					log:    logging.WithName("test"),
					client: dclient.NewEmptyFakeClient(),
					restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
						return &meta.RESTMapping{Resource: gvr1}, nil
					}},
					dynamicWatchers: make(map[schema.GroupVersionResource]*watcher),
					policyRefs: map[string][]schema.GroupVersionResource{
						"pol1": {gvr1},
					},
					refCount: make(map[schema.GroupVersionResource]int),
				}
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("1", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            false,
		},
		{
			name:    "remove old watcher and delete resources",
			polName: "pol1",
			setupWM: func() *WatchManager {
				existing := &watcher{
					watcher: watch.MockWatcher{
						StopFunc: func() {
						},
						ResultChanFunc: func() <-chan watch.Event {
							return nil
						},
					},
					metadataCache: map[types.UID]Resource{
						"uid": {
							Name:      "res-test",
							Namespace: "isolated-ns",
							Hash:      "something",
							Labels:    map[string]string{common.GeneratePolicyLabel: "pol1"},
							Data:      makeUnstructured("1", "", "v1", "Pod", "res-test", "isolated-ns", "uid1", map[string]string{common.GeneratePolicyLabel: "pol1"}),
						},
					}}
				return &WatchManager{
					log: logging.WithName("test"),
					client: &MockClient{
						deleteFn: func(ctx context.Context, apiVersion, kind, namespace, name string, dryRun bool, options metav1.DeleteOptions) error {
							// Mock delete operation - no logging needed for test mock
							return nil
						},
					},
					restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
						return &meta.RESTMapping{Resource: gvr1}, nil
					}},
					dynamicWatchers: map[schema.GroupVersionResource]*watcher{
						gvr:  existing,
						gvr1: existing,
					},
					policyRefs: map[string][]schema.GroupVersionResource{
						"pol1": {gvr},
					},
					refCount: map[schema.GroupVersionResource]int{
						gvr1: 1,
					},
				}
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("1", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            false,
		},
		{
			name:    "error while removing old watcher and delete resources",
			polName: "pol1",
			setupWM: func() *WatchManager {
				existing := &watcher{
					watcher: watch.MockWatcher{
						StopFunc: func() {
						},
						ResultChanFunc: func() <-chan watch.Event {
							return nil
						},
					},
					metadataCache: map[types.UID]Resource{
						"uid": {
							Name:      "res-test",
							Namespace: "isolated-ns",
							Hash:      "something",
							Labels:    map[string]string{common.GeneratePolicyLabel: "pol1"},
							Data:      makeUnstructured("1", "", "v1", "Pod", "res-test", "isolated-ns", "uid1", map[string]string{common.GeneratePolicyLabel: "pol1"}),
						},
					}}
				return &WatchManager{
					log: logging.WithName("test"),
					client: &MockClient{
						err: errors.New("error while deleting old resources"),
					},
					restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
						return &meta.RESTMapping{Resource: gvr1}, nil
					}},
					dynamicWatchers: map[schema.GroupVersionResource]*watcher{
						gvr:  existing,
						gvr1: existing,
					},
					policyRefs: map[string][]schema.GroupVersionResource{
						"pol1": {gvr},
					},
					refCount: map[schema.GroupVersionResource]int{
						gvr1: 1,
					},
				}
			},
			generatedResources: []*unstructured.Unstructured{makeUnstructured("1", "g", "v1", "Kind", "n", "ns", "uid1", nil)},
			wantErr:            false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wm := tc.setupWM()
			err := wm.SyncWatchers(tc.polName, nil, tc.generatedResources, false)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if tc.assert != nil {
				tc.assert(t, wm)
			}
		})
	}
}

func TestSyncWatchers_StaleRefCountRemovedWhenWatcherMissing(t *testing.T) {
	oldGVR := schema.GroupVersionResource{Group: "old", Version: "v1", Resource: "res"}
	wm := &WatchManager{
		log:             logging.WithName("test"),
		client:          &MockClient{},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{},
		policyRefs:      map[string][]schema.GroupVersionResource{"pol1": {oldGVR}},
		refCount:        map[schema.GroupVersionResource]int{oldGVR: 1},
	}

	err := wm.SyncWatchers("pol1", nil, nil, false)
	require.NoError(t, err)
	_, exists := wm.refCount[oldGVR]
	assert.False(t, exists)
}

// TestSyncWatchers_GVRDropIsTriggerScoped is a regression test for #16759:
// when a trigger's evaluation no longer generates resources of a GVR, only
// the downstream resources generated for THAT trigger may be deleted.
// Resources generated by the same policy for other triggers must survive,
// along with their watcher, ref count and policy reference.
func TestSyncWatchers_GVRDropIsTriggerScoped(t *testing.T) {
	cmGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secretGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	triggerA := &kyverno.ResourceSpec{UID: "uid-trigger-a"}

	cmA := makeUnstructured("1", "", "v1", "ConfigMap", "cm-a", "ns-a", "uid-cm-a", map[string]string{
		common.GeneratePolicyLabel:     "p1",
		common.GenerateTriggerUIDLabel: "uid-trigger-a",
	})
	cmB := makeUnstructured("1", "", "v1", "ConfigMap", "cm-b", "ns-b", "uid-cm-b", map[string]string{
		common.GeneratePolicyLabel:     "p1",
		common.GenerateTriggerUIDLabel: "uid-trigger-b",
	})
	client := &MockClient{}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: client,
		restMapper: &mockRESTMapper{fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
			if gk.Kind == "Secret" {
				return &meta.RESTMapping{Resource: secretGVR}, nil
			}
			return &meta.RESTMapping{Resource: cmGVR}, nil
		}},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			cmGVR: {
				watcher: watch.NewFake(),
				metadataCache: map[types.UID]Resource{
					cmA.GetUID(): {Name: "cm-a", Namespace: "ns-a", Labels: cmA.GetLabels(), Data: cmA},
					cmB.GetUID(): {Name: "cm-b", Namespace: "ns-b", Labels: cmB.GetLabels(), Data: cmB},
				},
			},
			// pre-seeded so SyncWatchers reuses it instead of starting a real watcher
			secretGVR: {
				watcher:       watch.NewFake(),
				metadataCache: map[types.UID]Resource{},
			},
		},
		policyRefs: map[string][]schema.GroupVersionResource{"p1": {cmGVR}},
		refCount:   map[schema.GroupVersionResource]int{cmGVR: 1, secretGVR: 1},
	}

	// trigger A's evaluation now generates a Secret instead of a ConfigMap
	secretA := makeUnstructured("1", "", "v1", "Secret", "sec-a", "ns-a", "uid-sec-a", map[string]string{
		common.GeneratePolicyLabel:     "p1",
		common.GenerateTriggerUIDLabel: "uid-trigger-a",
	})
	err := wm.SyncWatchers("p1", triggerA, []*unstructured.Unstructured{secretA}, false)
	require.NoError(t, err)

	// only trigger A's stale ConfigMap is deleted
	assert.Equal(t, []string{"ConfigMap/ns-a/cm-a"}, client.deleted)
	// trigger B's ConfigMap survives, together with the watcher and its bookkeeping
	cmWatcher, exists := wm.dynamicWatchers[cmGVR]
	require.True(t, exists, "configmaps watcher must be kept while trigger B still owns resources")
	_, cmBCached := cmWatcher.metadataCache[cmB.GetUID()]
	assert.True(t, cmBCached, "trigger B's ConfigMap must remain cached")
	assert.Equal(t, 1, wm.refCount[cmGVR])
	assert.ElementsMatch(t, []schema.GroupVersionResource{cmGVR, secretGVR}, wm.policyRefs["p1"])

	// once trigger B's resources are gone too, dropping the GVR stops the watcher
	wm.DeleteDownstreams("p1", &kyverno.ResourceSpec{UID: "uid-trigger-b"})
	err = wm.SyncWatchers("p1", triggerA, []*unstructured.Unstructured{secretA}, false)
	require.NoError(t, err)
	_, exists = wm.dynamicWatchers[cmGVR]
	assert.False(t, exists, "configmaps watcher must be stopped once no resources of the policy remain")
	_, exists = wm.refCount[cmGVR]
	assert.False(t, exists)
	assert.ElementsMatch(t, []schema.GroupVersionResource{secretGVR}, wm.policyRefs["p1"])
}

func TestWatchManager_GetDownstreams(t *testing.T) {
	type mockWatcher struct {
		metadataCache map[types.UID]Resource
	}
	makeCached := func(obj *unstructured.Unstructured) Resource {
		return Resource{
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
			Labels:    obj.GetLabels(),
			Hash:      "kept",
			Data:      obj,
		}
	}

	gvr1 := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res1"}
	gvr2 := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res2"}

	tests := []struct {
		name       string
		policyName string
		policyRefs map[string][]schema.GroupVersionResource
		dynamicW   map[schema.GroupVersionResource]*mockWatcher
		wantKinds  []string
	}{
		{
			name:       "no watchers for policy",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{},
			dynamicW:   map[schema.GroupVersionResource]*mockWatcher{},
			wantKinds:  nil,
		},
		{
			name:       "watcher missing in dynamicWatchers",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW:   map[schema.GroupVersionResource]*mockWatcher{},
			wantKinds:  nil,
		},
		{
			name:       "resource without matching label",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW: map[schema.GroupVersionResource]*mockWatcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "ConfigMap", "res1", "ns1", "uid1", map[string]string{"foo": "bar"})),
				}},
			},
			wantKinds: nil,
		},
		{
			name:       "single matching resource",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW: map[schema.GroupVersionResource]*mockWatcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Deployment", "res1", "ns1", "uid1", map[string]string{common.GeneratePolicyLabel: "p1"})),
				}},
			},
			wantKinds: []string{"Deployment"},
		},
		{
			name:       "multiple matching resources from one watcher",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW: map[schema.GroupVersionResource]*mockWatcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{common.GeneratePolicyLabel: "p1"})),
					"uid2": makeCached(makeUnstructured("", "apps", "v1", "Service", "res2", "ns1", "uid2", map[string]string{common.GeneratePolicyLabel: "p1"})),
				}},
			},
			wantKinds: []string{"Pod", "Service"},
		},
		{
			name:       "multiple watchers with matches in both",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1, gvr2}},
			dynamicW: map[schema.GroupVersionResource]*mockWatcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{common.GeneratePolicyLabel: "p1"})),
				}},
				gvr2: {metadataCache: map[types.UID]Resource{
					"uid2": makeCached(makeUnstructured("", "apps", "v1", "ConfigMap", "res2", "ns1", "uid1", map[string]string{common.GeneratePolicyLabel: "p1"})),
				}},
			},
			wantKinds: []string{"Pod", "ConfigMap"},
		},
		{
			name:       "mixed matches and non-matches",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW: map[schema.GroupVersionResource]*mockWatcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{"foo": "bar"})),
					"uid2": makeCached(makeUnstructured("", "apps", "v1", "Service", "res2", "ns1", "uid1", map[string]string{common.GeneratePolicyLabel: "p1"})),
				}},
			},
			wantKinds: []string{"Service"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dynamicWatchers := map[schema.GroupVersionResource]*watcher{}
			for gvr, mw := range tt.dynamicW {
				dynamicWatchers[gvr] = &watcher{
					metadataCache: mw.metadataCache,
				}
			}

			wm := &WatchManager{
				policyRefs:      tt.policyRefs,
				dynamicWatchers: dynamicWatchers,
				log:             logging.WithName("test"),
			}

			got := wm.GetDownstreams(tt.policyName)
			var kinds []string
			for _, obj := range got {
				kinds = append(kinds, obj.GetKind())
			}

			assert.ElementsMatch(t, tt.wantKinds, kinds)
		})
	}
}

func TestDeleteDownstreams(t *testing.T) {
	makeCached := func(obj *unstructured.Unstructured, labels map[string]string) Resource {
		obj.SetLabels(labels)
		return Resource{
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
			Labels:    labels,
			Data:      obj,
		}
	}

	gvr1 := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res1"}
	triggerUID := types.UID("trigger-123")

	tests := []struct {
		name           string
		policyName     string
		policyRefs     map[string][]schema.GroupVersionResource
		dynamicW       map[schema.GroupVersionResource]*watcher
		trigger        *kyverno.ResourceSpec
		clientErr      error
		wantDeleted    []string
		wantCacheSizes map[schema.GroupVersionResource]int
	}{
		{
			name:           "no watchers for policy",
			policyName:     "p1",
			policyRefs:     map[string][]schema.GroupVersionResource{},
			dynamicW:       map[schema.GroupVersionResource]*watcher{},
			wantDeleted:    nil,
			wantCacheSizes: map[schema.GroupVersionResource]int{},
		},
		{
			name:           "watcher missing in dynamicWatchers",
			policyName:     "p1",
			policyRefs:     map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW:       map[schema.GroupVersionResource]*watcher{},
			wantDeleted:    nil,
			wantCacheSizes: map[schema.GroupVersionResource]int{},
		},
		{
			name:       "no matching label",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{"foo": "bar"}), map[string]string{"foo": "bar"}),
				}},
			},
			wantDeleted:    nil,
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
		{
			name:       "trigger UID does not match",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			trigger:    &kyverno.ResourceSpec{UID: triggerUID},
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{
						common.GeneratePolicyLabel:     "p1",
						common.GenerateTriggerUIDLabel: "other-uid",
					}), map[string]string{
						common.GeneratePolicyLabel:     "p1",
						common.GenerateTriggerUIDLabel: "other-uid",
					}),
				}},
			},
			wantDeleted:    nil,
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
		{
			name:       "trigger is nil deletes all matching",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{
						common.GeneratePolicyLabel: "p1",
					}), map[string]string{
						common.GeneratePolicyLabel: "p1",
					}),
				}},
			},
			wantDeleted:    []string{"Pod/ns1/res1"},
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 0},
		},
		{
			name:       "trigger UID matches deletes only those",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			trigger:    &kyverno.ResourceSpec{UID: triggerUID},
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{
						common.GeneratePolicyLabel:     "p1",
						common.GenerateTriggerUIDLabel: string(triggerUID),
					}), map[string]string{
						common.GeneratePolicyLabel:     "p1",
						common.GenerateTriggerUIDLabel: string(triggerUID),
					}),
					"uid2": makeCached(makeUnstructured("", "apps", "v1", "Service", "res2", "ns1", "uid2", map[string]string{
						common.GeneratePolicyLabel:     "p1",
						common.GenerateTriggerUIDLabel: "other-uid",
					}), map[string]string{
						common.GeneratePolicyLabel:     "p1",
						common.GenerateTriggerUIDLabel: "other-uid",
					}),
				}},
			},
			wantDeleted:    []string{"Pod/ns1/res1"},
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
		{
			name:       "delete error keeps resource in cache",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			clientErr:  fmt.Errorf("delete failed"),
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{
						common.GeneratePolicyLabel: "p1",
					}), map[string]string{
						common.GeneratePolicyLabel: "p1",
					}),
				}},
			},
			wantDeleted:    []string{"Pod/ns1/res1"},
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
		{
			name:       "not found drops the cache entry",
			policyName: "p1",
			policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
			clientErr:  apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "res1"),
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "apps", "v1", "Pod", "res1", "ns1", "uid1", map[string]string{
						common.GeneratePolicyLabel: "p1",
					}), map[string]string{
						common.GeneratePolicyLabel: "p1",
					}),
				}},
			},
			wantDeleted:    []string{"Pod/ns1/res1"},
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &MockClient{err: tt.clientErr}
			wm := &WatchManager{
				policyRefs:      tt.policyRefs,
				dynamicWatchers: tt.dynamicW,
				client:          client,
				log:             logging.WithName("test"),
			}

			wm.DeleteDownstreams(tt.policyName, tt.trigger)

			assert.ElementsMatch(t, tt.wantDeleted, client.deleted)
			for gvr, wantSize := range tt.wantCacheSizes {
				assert.Equal(t, wantSize, len(wm.dynamicWatchers[gvr].metadataCache))
			}
		})
	}
}

func TestCleanupStaleDownstreams(t *testing.T) {
	makeCached := func(obj *unstructured.Unstructured, labels map[string]string) Resource {
		obj.SetLabels(labels)
		return Resource{
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
			Labels:    labels,
			Data:      obj,
		}
	}

	gvr1 := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	triggerUID := types.UID("trigger-123")
	managedLabels := map[string]string{
		common.GeneratePolicyLabel:     "p1",
		common.GenerateTriggerUIDLabel: string(triggerUID),
	}
	otherTriggerLabels := map[string]string{
		common.GeneratePolicyLabel:     "p1",
		common.GenerateTriggerUIDLabel: "other-uid",
	}

	tests := []struct {
		name           string
		desired        []*unstructured.Unstructured
		dynamicW       map[schema.GroupVersionResource]*watcher
		wantDeleted    []string
		wantCacheSizes map[schema.GroupVersionResource]int
	}{
		{
			name:    "still desired resource is kept",
			desired: []*unstructured.Unstructured{makeUnstructured("", "", "v1", "ConfigMap", "cm1", "ns1", "uid1", managedLabels)},
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "", "v1", "ConfigMap", "cm1", "ns1", "uid1", managedLabels), managedLabels),
				}},
			},
			wantDeleted:    nil,
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
		{
			name:    "empty desired set deletes trigger downstreams only",
			desired: nil,
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "", "v1", "ConfigMap", "cm1", "ns1", "uid1", managedLabels), managedLabels),
					"uid2": makeCached(makeUnstructured("", "", "v1", "ConfigMap", "cm2", "ns2", "uid2", otherTriggerLabels), otherTriggerLabels),
				}},
			},
			wantDeleted:    []string{"ConfigMap/ns1/cm1"},
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
		{
			name:    "renamed downstream deletes stale one",
			desired: []*unstructured.Unstructured{makeUnstructured("", "", "v1", "ConfigMap", "cm-new", "ns1", "uid-new", managedLabels)},
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "", "v1", "ConfigMap", "cm-old", "ns1", "uid1", managedLabels), managedLabels),
				}},
			},
			wantDeleted:    []string{"ConfigMap/ns1/cm-old"},
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 0},
		},
		{
			name:    "unmanaged resource is not deleted",
			desired: nil,
			dynamicW: map[schema.GroupVersionResource]*watcher{
				gvr1: {metadataCache: map[types.UID]Resource{
					"uid1": makeCached(makeUnstructured("", "", "v1", "ConfigMap", "cm1", "ns1", "uid1", map[string]string{"foo": "bar"}), map[string]string{"foo": "bar"}),
				}},
			},
			wantDeleted:    nil,
			wantCacheSizes: map[schema.GroupVersionResource]int{gvr1: 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &MockClient{}
			wm := &WatchManager{
				policyRefs:      map[string][]schema.GroupVersionResource{"p1": {gvr1}},
				dynamicWatchers: tt.dynamicW,
				client:          client,
				log:             logging.WithName("test"),
			}

			wm.CleanupStaleDownstreams("p1", &kyverno.ResourceSpec{UID: triggerUID}, tt.desired)

			assert.ElementsMatch(t, tt.wantDeleted, client.deleted)
			for gvr, wantSize := range tt.wantCacheSizes {
				assert.Equal(t, wantSize, len(wm.dynamicWatchers[gvr].metadataCache))
			}
		})
	}
}

func TestCleanupStaleDownstreams_NotFoundDropsCache(t *testing.T) {
	gvr1 := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	labels := map[string]string{
		common.GeneratePolicyLabel:     "p1",
		common.GenerateTriggerUIDLabel: "trigger-123",
	}
	obj := makeUnstructured("", "", "v1", "ConfigMap", "cm-old", "ns1", "uid1", labels)
	wm := &WatchManager{
		log: logging.WithName("test"),
		client: &MockClient{
			err: apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, "cm-old"),
		},
		policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr1: {metadataCache: map[types.UID]Resource{
				"uid1": {
					Name:      obj.GetName(),
					Namespace: obj.GetNamespace(),
					Labels:    labels,
					Data:      obj,
				},
			}},
		},
	}

	wm.CleanupStaleDownstreams("p1", &kyverno.ResourceSpec{UID: "trigger-123"}, nil)

	assert.Empty(t, wm.dynamicWatchers[gvr1].metadataCache)
}

func TestGetDownstreamsSkipsEmptyHash(t *testing.T) {
	gvr1 := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res1"}
	labels := map[string]string{common.GeneratePolicyLabel: "p1"}
	live := makeUnstructured("", "apps", "v1", "Pod", "live", "ns1", "uid1", labels)
	retired := makeUnstructured("", "apps", "v1", "Pod", "retired", "ns1", "uid2", labels)
	wm := &WatchManager{
		log:        logging.WithName("test"),
		policyRefs: map[string][]schema.GroupVersionResource{"p1": {gvr1}},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr1: {metadataCache: map[types.UID]Resource{
				"uid1": {Name: live.GetName(), Namespace: live.GetNamespace(), Labels: labels, Hash: "kept", Data: live},
				"uid2": {Name: retired.GetName(), Namespace: retired.GetNamespace(), Labels: labels, Hash: "", Data: retired},
			}},
		},
	}

	got := wm.GetDownstreams("p1")
	require.Len(t, got, 1)
	assert.Equal(t, "live", got[0].GetName())
}

func TestRemoveWatchersForPolicy(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

	type fields struct {
		client          *MockClient
		dynamicWatchers map[schema.GroupVersionResource]*watcher
		policyRefs      map[string][]schema.GroupVersionResource
		refCount        map[schema.GroupVersionResource]int
	}
	type args struct {
		policyName       string
		deleteDownstream bool
	}
	tests := []struct {
		name          string
		fields        fields
		args          args
		wantDeleted   []string
		wantCacheSize int
	}{
		{
			name: "policy not found",
			fields: fields{
				client:          &MockClient{},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{},
				policyRefs:      map[string][]schema.GroupVersionResource{},
				refCount:        map[schema.GroupVersionResource]int{},
			},
			args: args{"pol1", true},
		},
		{
			name: "watcher missing",
			fields: fields{
				client:          &MockClient{},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{},
				policyRefs:      map[string][]schema.GroupVersionResource{"pol1": {gvr}},
				refCount:        map[schema.GroupVersionResource]int{},
			},
			args: args{"pol1", true},
		},
		{
			name: "delete downstream when deleteDownstream = true",
			fields: fields{
				client: &MockClient{},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{
					gvr: {
						metadataCache: map[types.UID]Resource{
							"uid1": {
								Name:      "res-test",
								Namespace: "isolated-ns",
								Labels:    map[string]string{common.GeneratePolicyLabel: "pol1"},
								Data:      makeUnstructured("1", "", "v1", "Pod", "res-test", "isolated-ns", "uid1", map[string]string{common.GeneratePolicyLabel: "pol1"}),
							},
						},
						watcher: watch.MockWatcher{
							StopFunc: func() {},
						},
					},
				},
				policyRefs: map[string][]schema.GroupVersionResource{"pol1": {gvr}},
				refCount:   map[schema.GroupVersionResource]int{gvr: 1},
			},
			args:          args{"pol1", true},
			wantDeleted:   []string{"Pod/isolated-ns/res-test"},
			wantCacheSize: 0,
		},
		{
			name: "skip delete when deleteDownstream = false",
			fields: fields{
				client: &MockClient{},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{
					gvr: {
						metadataCache: map[types.UID]Resource{
							"uid1": {
								Name:      "res-test",
								Namespace: "isolated-ns",
								Labels:    map[string]string{common.GeneratePolicyLabel: "pol1"},
								Data:      makeUnstructured("1", "", "v1", "Pod", "res-test", "isolated-ns", "uid1", nil),
							},
						},
						watcher: watch.MockWatcher{
							StopFunc: func() {},
						},
					},
				},
				policyRefs: map[string][]schema.GroupVersionResource{"pol1": {gvr}},
				refCount:   map[schema.GroupVersionResource]int{gvr: 1},
			},
			args:          args{"pol1", false},
			wantDeleted:   nil,
			wantCacheSize: 0,
		},
		{
			name: "skip delete when GenerateSourceUIDLabel present",
			fields: fields{
				client: &MockClient{},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{
					gvr: {
						metadataCache: map[types.UID]Resource{
							"uid1": {
								Name:      "res-test",
								Namespace: "isolated-ns",
								Labels: map[string]string{
									common.GeneratePolicyLabel:    "pol1",
									common.GenerateSourceUIDLabel: "src-uid",
								},
								Data: makeUnstructured("1", "", "v1", "Pod", "res-test", "isolated-ns", "uid1", nil),
							},
						},
						watcher: watch.MockWatcher{
							StopFunc: func() {},
						},
					},
				},
				policyRefs: map[string][]schema.GroupVersionResource{"pol1": {gvr}},
				refCount:   map[schema.GroupVersionResource]int{gvr: 1},
			},
			args:          args{"pol1", true},
			wantDeleted:   nil,
			wantCacheSize: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wm := &WatchManager{
				log:             logging.WithName("test"),
				client:          tt.fields.client,
				dynamicWatchers: tt.fields.dynamicWatchers,
				policyRefs:      tt.fields.policyRefs,
				refCount:        tt.fields.refCount,
			}

			wm.RemoveWatchersForPolicy(tt.args.policyName, tt.args.deleteDownstream)

			assert.Equal(t, tt.wantDeleted, tt.fields.client.deleted, "deleted resources mismatch")

			for _, watcher := range wm.dynamicWatchers {
				assert.Equal(t, tt.wantCacheSize, len(watcher.metadataCache), "metadataCache size mismatch")
			}
		})
	}
}

func TestRemoveWatchersForPolicy_StaleRefCountRemovedWhenWatcherMissing(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	wm := &WatchManager{
		log:             logging.WithName("test"),
		client:          &MockClient{},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{},
		policyRefs:      map[string][]schema.GroupVersionResource{"pol1": {gvr}},
		refCount:        map[schema.GroupVersionResource]int{gvr: 1},
	}

	wm.RemoveWatchersForPolicy("pol1", true)

	_, refExists := wm.refCount[gvr]
	assert.False(t, refExists)
	_, policyRefExists := wm.policyRefs["pol1"]
	assert.False(t, policyRefExists)
}

type mockStopper struct {
	stopped bool
}

func (m *mockStopper) Stop() {
	m.stopped = true
}
func (m *mockStopper) ResultChan() <-chan watch.Event {
	return nil
}

func TestStopWatchers(t *testing.T) {
	wm := &WatchManager{
		lock:            sync.Mutex{},
		dynamicWatchers: make(map[schema.GroupVersionResource]*watcher),
		policyRefs:      make(map[string][]schema.GroupVersionResource),
		refCount:        make(map[schema.GroupVersionResource]int),
	}

	gvr1 := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	mock1 := &mockStopper{}
	wm.dynamicWatchers[gvr1] = &watcher{watcher: mock1}
	wm.policyRefs["policy1"] = []schema.GroupVersionResource{gvr1}
	wm.refCount[gvr1] = 1

	gvr2 := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	mock2 := &mockStopper{}
	wm.dynamicWatchers[gvr2] = &watcher{watcher: mock2}
	wm.policyRefs["policy2"] = []schema.GroupVersionResource{gvr2}
	wm.refCount[gvr2] = 2

	wm.StopWatchers()

	assert.True(t, mock1.stopped, "Expected watcher for %v to be stopped", gvr1)
	assert.True(t, mock2.stopped, "Expected watcher for %v to be stopped", gvr2)

	assert.Empty(t, wm.dynamicWatchers, "Expected dynamicWatchers to be empty")
	assert.Empty(t, wm.policyRefs, "Expected policyRefs to be empty")
	assert.Empty(t, wm.refCount, "Expected refCount to be empty")
}

func TestHandleDelete_SourceDeleted(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "networkpolicies"}

	makeSource := func(uid, name, ns string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("v1")
		u.SetKind("Namespace")
		u.SetUID(types.UID(uid))
		u.SetName(name)
		u.SetNamespace(ns)
		// No kyverno managed-by label — this is a source resource.
		return u
	}

	makeDownstream := func(uid, name, ns, sourceUID string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("networking.k8s.io/v1")
		u.SetKind("NetworkPolicy")
		u.SetUID(types.UID(uid))
		u.SetName(name)
		u.SetNamespace(ns)
		u.SetLabels(map[string]string{common.GenerateSourceUIDLabel: sourceUID})
		return u
	}

	tests := []struct {
		name          string
		deleteErr     error
		wantCacheSize int
	}{
		{
			name:          "delete succeeds: downstream removed from cache",
			deleteErr:     nil,
			wantCacheSize: 0,
		},
		{
			name:          "delete fails: downstream must remain in cache",
			deleteErr:     fmt.Errorf("permission denied"),
			wantCacheSize: 1,
		},
		{
			name:          "delete not found: downstream removed from cache",
			deleteErr:     apierrors.NewNotFound(schema.GroupResource{Resource: "networkpolicies"}, "np-default"),
			wantCacheSize: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			downstream := makeDownstream("down-uid", "np-default", "default", "src-uid")

			mockClient := &MockClient{
				err: tt.deleteErr,
				// ListResource returns the downstream so handleDelete can find it.
				// The mock ListResource always returns a fixed item; override here
				// to return our downstream.
			}
			// Override ListResource to return the downstream keyed by source UID.
			_ = mockClient

			// Build a WatchManager whose watcher for gvr tracks the downstream.
			w := &watcher{
				metadataCache: map[types.UID]Resource{
					"down-uid": {
						Name:      downstream.GetName(),
						Namespace: downstream.GetNamespace(),
						Labels:    downstream.GetLabels(),
						Data:      downstream,
					},
				},
			}

			// We need ListResource to return our downstream. The default MockClient
			// always returns a single blank item, which won't match "down-uid" in the
			// cache check. Use a custom deleteFn-style mock for the list instead by
			// constructing a specialised client inline.
			type listAndDeleteClient struct {
				MockClient
				listFn func() (*unstructured.UnstructuredList, error)
			}

			specialClient := &MockClient{
				deleteFn: func(ctx context.Context, apiVersion, kind, namespace, name string, dryRun bool, options metav1.DeleteOptions) error {
					return tt.deleteErr
				},
			}
			// Patch ListResource on the WatchManager directly using a closure client.
			_ = specialClient

			// Use a simpler approach: build the WatchManager and call handleDelete
			// with a pre-seeded metadataCache that already contains the downstream.
			// handleDelete's source path calls ListResource to find downstreams; we
			// need the list to return "down-uid". The default MockClient.ListResource
			// returns a blank Unstructured (empty UID), so the cache lookup at line
			// 490 returns !exists → the downstream is skipped.
			//
			// To exercise the delete path, use a MockClient whose ListResource returns
			// the real downstream object.
			realClient := &struct {
				MockClient
			}{}
			realClient.MockClient = MockClient{
				deleteFn: func(ctx context.Context, apiVersion, kind, namespace, name string, dryRun bool, options metav1.DeleteOptions) error {
					return tt.deleteErr
				},
			}

			wm := &WatchManager{
				log:    logging.WithName("test"),
				client: &realClient.MockClient,
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{
					gvr: w,
				},
			}

			// Override ListResource to return the downstream so that handleDelete
			// finds it and attempts to delete it. We achieve this by seeding the
			// mock's return value via a custom listFn wrapper. Since MockClient
			// does not support per-call list overrides, we test handleDelete directly
			// with a MockClient that returns our downstream from ListResource by
			// temporarily replacing the client on the WatchManager.
			listClient := &fullMockClient{
				listResult: &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*downstream}},
				deleteErr:  tt.deleteErr,
			}
			wm.client = listClient

			src := makeSource("src-uid", "prod-ns", "")
			wm.handleDelete(src, gvr)

			assert.Equal(t, tt.wantCacheSize, len(w.metadataCache),
				"metadataCache size after handleDelete with deleteErr=%v", tt.deleteErr)
		})
	}
}

func TestHandleDelete_InvalidatedDownstreamDoesNotRecreate(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	labels := map[string]string{kyverno.LabelAppManagedBy: kyverno.ValueKyvernoApp}
	downstream := makeUnstructured("1", "", "v1", "ConfigMap", "test-cm", "default", "downstream-uid", labels)
	client := &MockClient{}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: client,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {
				metadataCache: map[types.UID]Resource{
					downstream.GetUID(): {
						Name:      downstream.GetName(),
						Namespace: downstream.GetNamespace(),
						Labels:    downstream.GetLabels(),
						Data:      downstream,
					},
				},
			},
		},
	}

	wm.handleDelete(downstream, gvr)

	assert.Empty(t, client.created)
}

// TestHandleDelete_DownstreamRecreatedAfterRepeatedDeletions is the regression test
// for https://github.com/kyverno/kyverno/issues/17265: the metadata cache is keyed by
// UID, and the API server assigns a fresh UID every time the downstream is recreated.
// If the cache entry is not re-registered under the new UID after a recreation, the
// second user deletion looks up the new UID, misses the cache, and the resource is
// never recreated again.
func TestHandleDelete_DownstreamRecreatedAfterRepeatedDeletions(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	labels := map[string]string{
		kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
		common.GeneratePolicyLabel:     "test-policy",
		common.GenerateTriggerUIDLabel: "trigger-uid",
	}
	downstream := makeUnstructured("1", "", "v1", "ConfigMap", "test-cm", "default", "uid-1", labels)

	newWatchManager := func(client dclient.Interface, cache map[types.UID]Resource) *WatchManager {
		return &WatchManager{
			log:    logging.WithName("test"),
			client: client,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				gvr: {metadataCache: cache},
			},
		}
	}
	seedCache := func() map[types.UID]Resource {
		return map[types.UID]Resource{
			downstream.GetUID(): {
				Name:      downstream.GetName(),
				Namespace: downstream.GetNamespace(),
				Labels:    downstream.GetLabels(),
				Hash:      reportutils.CalculateResourceHash(*downstream),
				Data:      downstream,
			},
		}
	}

	t.Run("cache is re-keyed to the new UID and every deletion is reverted", func(t *testing.T) {
		uidCounter := 1
		client := &MockClient{
			createFn: func(_ context.Context, _, _, _ string, obj interface{}, _ bool) (*unstructured.Unstructured, error) {
				// mimic the API server assigning a fresh UID on each creation
				uidCounter++
				created := obj.(*unstructured.Unstructured).DeepCopy()
				created.SetUID(types.UID(fmt.Sprintf("uid-%d", uidCounter)))
				return created, nil
			},
		}
		wm := newWatchManager(client, seedCache())
		cache := wm.dynamicWatchers[gvr].metadataCache

		// 1st user deletion: the downstream is recreated with a new UID (uid-2)
		wm.handleDelete(downstream, gvr)
		assert.Len(t, client.created, 1)
		assert.NotContains(t, cache, types.UID("uid-1"), "stale UID must be dropped from the cache")
		require.Contains(t, cache, types.UID("uid-2"), "cache must be re-keyed to the recreated resource UID")
		assert.Equal(t, "test-cm", cache["uid-2"].Name)

		// 2nd user deletion: the watch delivers the delete event for the
		// recreated resource (uid-2); it must be recreated again
		recreated := downstream.DeepCopy()
		recreated.SetUID("uid-2")
		wm.handleDelete(recreated, gvr)
		assert.Len(t, client.created, 2, "the downstream must be recreated after every deletion")
		assert.NotContains(t, cache, types.UID("uid-2"))
		assert.Contains(t, cache, types.UID("uid-3"))
	})

	t.Run("create failure keeps the cache entry under the old UID", func(t *testing.T) {
		client := &MockClient{
			createFn: func(_ context.Context, _, _, _ string, _ interface{}, _ bool) (*unstructured.Unstructured, error) {
				return nil, fmt.Errorf("api server unavailable")
			},
		}
		wm := newWatchManager(client, seedCache())
		cache := wm.dynamicWatchers[gvr].metadataCache

		wm.handleDelete(downstream, gvr)
		assert.Contains(t, cache, types.UID("uid-1"), "cache entry must be kept when recreation fails")
	})

	t.Run("missing namespace drops the cache entry", func(t *testing.T) {
		client := &MockClient{
			createFn: func(_ context.Context, _, _, _ string, _ interface{}, _ bool) (*unstructured.Unstructured, error) {
				return nil, fmt.Errorf("namespace is gone")
			},
			getFn: func(_ context.Context, _, kind, _, name string) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
			},
		}
		wm := newWatchManager(client, seedCache())
		cache := wm.dynamicWatchers[gvr].metadataCache

		wm.handleDelete(downstream, gvr)
		assert.NotContains(t, cache, types.UID("uid-1"))
	})

	t.Run("cluster scoped create failure keeps the cache entry", func(t *testing.T) {
		cluster := downstream.DeepCopy()
		cluster.SetNamespace("")
		client := &MockClient{
			createFn: func(_ context.Context, _, _, _ string, _ interface{}, _ bool) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "default")
			},
		}
		cache := map[types.UID]Resource{
			cluster.GetUID(): {
				Name:      cluster.GetName(),
				Namespace: "",
				Labels:    cluster.GetLabels(),
				Hash:      reportutils.CalculateResourceHash(*cluster),
				Data:      cluster,
			},
		}
		wm := newWatchManager(client, cache)

		wm.handleDelete(cluster, gvr)
		assert.Contains(t, wm.dynamicWatchers[gvr].metadataCache, cluster.GetUID())
	})

	t.Run("nil created object keeps the cache entry under the old UID", func(t *testing.T) {
		client := &MockClient{}
		wm := newWatchManager(client, seedCache())
		cache := wm.dynamicWatchers[gvr].metadataCache

		wm.handleDelete(downstream, gvr)
		assert.Len(t, client.created, 1)
		assert.Contains(t, cache, types.UID("uid-1"))
	})
}

// fullMockClient is a purpose-built mock that allows controlling both
// ListResource and DeleteResource return values independently.
type fullMockClient struct {
	MockClient
	listResult *unstructured.UnstructuredList
	deleteErr  error
}

func (f *fullMockClient) ListResource(_ context.Context, _, _, _ string, _ *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	return f.listResult, nil
}

func (f *fullMockClient) DeleteResource(_ context.Context, _, _, _, _ string, _ bool, _ metav1.DeleteOptions) error {
	return f.deleteErr
}

func TestHandleAdd(t *testing.T) {
	tests := []struct {
		name    string
		objName string
		gvr     schema.GroupVersionResource
		wantMsg string
	}{
		{
			name:    "simple add",
			objName: "test-object",
			gvr:     schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			wantMsg: "Resource added name=test-object",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wm := &WatchManager{
				log: logging.GlobalLogger(),
			}

			obj := &unstructured.Unstructured{}
			obj.SetName(tt.objName)

			wm.handleAdd(obj, tt.gvr)
		})
	}
}

func TestHandleUpdate(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

	makeObj := func(uid, name, ns string, labels map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("v1")
		u.SetKind("Pod")
		u.SetUID(types.UID(uid))
		u.SetName(name)
		u.SetNamespace(ns)
		u.SetLabels(labels)
		return u
	}

	t.Run("source object updates downstream", func(t *testing.T) {
		mockClient := &MockClient{}
		downstream := makeObj("down-uid", "down-pod", "default", map[string]string{common.GenerateSourceUIDLabel: "src-uid"})

		wm := &WatchManager{
			client: mockClient,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				gvr: {metadataCache: map[types.UID]Resource{
					"down-uid": {
						Name:      downstream.GetName(),
						Namespace: downstream.GetNamespace(),
						Labels:    downstream.GetLabels(),
					},
				}},
			},
		}

		src := makeObj("src-uid", "src-pod", "default", nil)
		wm.handleUpdate(src, gvr)
	})

	t.Run("downstream changed by user gets reverted", func(t *testing.T) {
		mockClient := &MockClient{}
		downstream := makeObj("down-uid", "down-pod", "default", nil)
		hashOld := reportutils.CalculateResourceHash(*downstream)
		downstreamModified := downstream.DeepCopy()
		downstreamModified.SetAnnotations(map[string]string{"changed": "true"})

		wm := &WatchManager{
			client: mockClient,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				gvr: {metadataCache: map[types.UID]Resource{
					"down-uid": {
						Name:      downstream.GetName(),
						Namespace: downstream.GetNamespace(),
						Labels:    downstream.GetLabels(),
						Hash:      hashOld,
						Data:      downstream,
					},
				}},
			},
		}

		wm.handleUpdate(downstreamModified, gvr)
	})

	t.Run("object not in watchers - no action", func(t *testing.T) {
		mockClient := &MockClient{}
		wm := &WatchManager{
			client:          mockClient,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{},
		}

		obj := makeObj("uid", "pod", "default", nil)
		wm.handleUpdate(obj, gvr)
	})

	t.Run("invalidated downstream does not revert", func(t *testing.T) {
		policyName := "test-policy"
		labels := map[string]string{
			kyverno.LabelAppManagedBy:  kyverno.ValueKyvernoApp,
			common.GeneratePolicyLabel: policyName,
		}
		old := makeObj("down-uid", "down-pod", "default", labels)
		old.Object["data"] = map[string]any{"value": "old"}
		updated := old.DeepCopy()
		updated.Object["data"] = map[string]any{"value": "new"}
		client := &MockClient{}
		wm := &WatchManager{
			client: client,
			policyRefs: map[string][]schema.GroupVersionResource{
				policyName: {gvr},
			},
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				gvr: {
					metadataCache: map[types.UID]Resource{
						old.GetUID(): {
							Name:      old.GetName(),
							Namespace: old.GetNamespace(),
							Labels:    old.GetLabels(),
							Hash:      reportutils.CalculateResourceHash(*old),
							Data:      old,
						},
					},
				},
			},
		}

		wm.InvalidateDownstreams(policyName, nil)
		wm.handleUpdate(updated, gvr)
		assert.Empty(t, client.updated)
	})

	// The write ProcessUR makes to a downstream lands before SyncWatchers can
	// refresh the cache with its hash, so a watch event for that write can reach
	// handleUpdate while the cache is stale. BeginGenerate marks that window so
	// the mismatch is not reverted as a user edit.
	newWM := func(policyName string, triggerUID types.UID) (*WatchManager, *MockClient, *unstructured.Unstructured) {
		labels := map[string]string{
			common.GeneratePolicyLabel:     policyName,
			common.GenerateTriggerUIDLabel: string(triggerUID),
		}
		cached := makeObj("down-uid", "down-pod", "default", labels)
		client := &MockClient{}
		wm := &WatchManager{
			log:    logging.WithName("test"),
			client: client,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				gvr: {metadataCache: map[types.UID]Resource{
					"down-uid": {Name: cached.GetName(), Namespace: cached.GetNamespace(), Labels: labels, Hash: reportutils.CalculateResourceHash(*cached), Data: cached},
				}},
			},
		}
		return wm, client, cached
	}
	withAnnotation := func(obj *unstructured.Unstructured, key, value string) *unstructured.Unstructured {
		out := obj.DeepCopy()
		out.SetAnnotations(map[string]string{key: value})
		return out
	}
	// refreshCache mimics SyncWatchers recording obj as the desired state.
	refreshCache := func(wm *WatchManager, obj *unstructured.Unstructured) {
		wm.lock.Lock()
		defer wm.lock.Unlock()
		entry := wm.dynamicWatchers[gvr].metadataCache[obj.GetUID()]
		entry.Hash = reportutils.CalculateResourceHash(*obj)
		entry.Data = obj
		wm.dynamicWatchers[gvr].metadataCache[obj.GetUID()] = entry
	}

	t.Run("in-flight generate write is not reverted", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")
		own := withAnnotation(cached, "tier", "free")

		end := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		wm.handleUpdate(own, gvr)
		assert.Empty(t, client.updated, "a write Kyverno is still making for this trigger must not be reverted")
		refreshCache(wm, own)
		end()
		assert.Empty(t, client.updated, "the write is now the cached state, there is nothing to revert")
	})

	t.Run("edit made while a generate write is in flight is reverted when it ends", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")
		own := withAnnotation(cached, "tier", "free")
		edited := withAnnotation(cached, "tier", "premium")

		end := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		wm.handleUpdate(own, gvr)
		wm.handleUpdate(edited, gvr)
		assert.Empty(t, client.updated, "nothing is reverted while the write is in flight")
		refreshCache(wm, own)
		end()
		assert.Len(t, client.updated, 1, "the edit skipped inside the window must be reverted when it closes")
	})

	t.Run("only the latest event skipped in the window is checked", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")
		own := withAnnotation(cached, "tier", "free")
		edited := withAnnotation(cached, "tier", "premium")

		end := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		wm.handleUpdate(edited, gvr)
		wm.handleUpdate(own, gvr)
		refreshCache(wm, own)
		end()
		assert.Empty(t, client.updated, "the edit was undone before the window closed")
	})

	t.Run("skipped event is dropped when its cache entry is gone at the end", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")

		end := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		wm.handleUpdate(withAnnotation(cached, "tier", "premium"), gvr)
		wm.lock.Lock()
		delete(wm.dynamicWatchers[gvr].metadataCache, "down-uid")
		wm.lock.Unlock()
		end()
		assert.Empty(t, client.updated)
	})

	t.Run("revert still applies once the generate write completes", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")

		end := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		end()
		wm.handleUpdate(withAnnotation(cached, "tampered", "true"), gvr)
		assert.NotEmpty(t, client.updated, "once the generate write is no longer in flight, real drift must still be reverted")
	})

	t.Run("a write in flight for another trigger does not suppress the revert", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")

		end := wm.BeginGenerate("generate-secret", "trigger-uid-2")
		wm.handleUpdate(withAnnotation(cached, "tampered", "true"), gvr)
		end()
		assert.NotEmpty(t, client.updated)
	})

	t.Run("BeginGenerate ref-counts overlapping writes for the same trigger", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")
		tampered := withAnnotation(cached, "tampered", "true")

		end1 := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		end2 := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		end1()
		wm.handleUpdate(tampered, gvr)
		assert.Empty(t, client.updated, "still in flight: one BeginGenerate call is still outstanding")
		end2()
		assert.Len(t, client.updated, 1, "both calls have ended: the skipped edit is reverted")
		wm.handleUpdate(tampered, gvr)
		assert.Len(t, client.updated, 2, "no longer in flight: drift is reverted immediately")
	})

	t.Run("ending a generate window twice does not end an overlapping one", func(t *testing.T) {
		wm, client, cached := newWM("generate-secret", "trigger-uid-1")

		end1 := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		end2 := wm.BeginGenerate("generate-secret", "trigger-uid-1")
		end1()
		end1()
		wm.handleUpdate(withAnnotation(cached, "tampered", "true"), gvr)
		assert.Empty(t, client.updated, "the second window is still open")
		end2()
	})
}

func TestWatchManager_CacheIntegrity(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

	makeObj := func(uid, name, ns, rv string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("v1")
		u.SetKind("ConfigMap")
		u.SetUID(types.UID(uid))
		u.SetName(name)
		u.SetNamespace(ns)
		u.SetResourceVersion(rv)
		u.SetCreationTimestamp(metav1.Now())
		return u
	}

	tests := []struct {
		name     string
		testFunc func(t *testing.T, wm *WatchManager, gvr schema.GroupVersionResource, cachedObj *unstructured.Unstructured, modifiedObj *unstructured.Unstructured)
	}{
		{
			name: "handleUpdate must not mutate cached object",
			testFunc: func(t *testing.T, wm *WatchManager, gvr schema.GroupVersionResource, cachedObj *unstructured.Unstructured, modifiedObj *unstructured.Unstructured) {
				wm.handleUpdate(modifiedObj, gvr)
			},
		},
		{
			name: "handleDelete must not mutate cached object",
			testFunc: func(t *testing.T, wm *WatchManager, gvr schema.GroupVersionResource, cachedObj *unstructured.Unstructured, modifiedObj *unstructured.Unstructured) {
				deletedObj := cachedObj.DeepCopy()
				deletedObj.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "kyverno"})
				wm.handleDelete(deletedObj, gvr)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalUID := types.UID("original-uid-12345")
			originalRV := "12345"
			cachedObj := makeObj(string(originalUID), "test-cm", "default", originalRV)
			originalHash := reportutils.CalculateResourceHash(*cachedObj)

			wm := &WatchManager{
				log:    logging.WithName("test"),
				client: &MockClient{},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{
					gvr: {
						metadataCache: map[types.UID]Resource{
							originalUID: {
								Name:      cachedObj.GetName(),
								Namespace: cachedObj.GetNamespace(),
								Labels:    cachedObj.GetLabels(),
								Hash:      originalHash,
								Data:      cachedObj,
							},
						},
					},
				},
			}

			modifiedObj := cachedObj.DeepCopy()
			modifiedObj.SetAnnotations(map[string]string{"modified": "true"})

			tt.testFunc(t, wm, gvr, cachedObj, modifiedObj)

			cached, exists := wm.dynamicWatchers[gvr].metadataCache[originalUID]
			assert.True(t, exists, "cached resource should still exist in map")
			assert.Equal(t, originalUID, cached.Data.GetUID(), "cached UID must not be mutated")
			assert.Equal(t, originalRV, cached.Data.GetResourceVersion(), "cached ResourceVersion must not be mutated")
			ts := cached.Data.GetCreationTimestamp()
			assert.False(t, ts.IsZero(), "cached CreationTimestamp must not be zeroed")
		})
	}
}

func TestWatcherCleanup_DeadWatcherMarkedStoppedOnExit(t *testing.T) {
	testGVR := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res"}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: dclient.NewEmptyFakeClient(),
		restMapper: &mockRESTMapper{
			fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
				return &meta.RESTMapping{Resource: testGVR}, nil
			},
		},
		dynamicWatchers: make(map[schema.GroupVersionResource]*watcher),
		policyRefs:      make(map[string][]schema.GroupVersionResource),
		refCount:        make(map[schema.GroupVersionResource]int),
	}

	resource := makeUnstructured("1", "g", "v1", "Kind", "n", "ns", "uid1", nil)
	err := wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{resource}, false)
	require.NoError(t, err)

	wm.lock.Lock()
	w, exists := wm.dynamicWatchers[testGVR]
	wm.lock.Unlock()
	require.True(t, exists)

	w.watcher.Stop()

	require.Eventually(t, func() bool {
		wm.lock.Lock()
		defer wm.lock.Unlock()
		existing, stillExists := wm.dynamicWatchers[testGVR]
		return stillExists && existing.watcher == nil
	}, 2*time.Second, 10*time.Millisecond)
}

func TestWatcherCleanup_RestartPreservesMetadataCache(t *testing.T) {
	testGVR := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "res"}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: dclient.NewEmptyFakeClient(),
		restMapper: &mockRESTMapper{
			fn: func(gk schema.GroupKind, version string) (*meta.RESTMapping, error) {
				return &meta.RESTMapping{Resource: testGVR}, nil
			},
		},
		dynamicWatchers: make(map[schema.GroupVersionResource]*watcher),
		policyRefs:      make(map[string][]schema.GroupVersionResource),
		refCount:        make(map[schema.GroupVersionResource]int),
	}

	first := makeUnstructured("1", "g", "v1", "Kind", "n1", "ns", "uid1", nil)
	err := wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{first}, false)
	require.NoError(t, err)

	wm.lock.Lock()
	w := wm.dynamicWatchers[testGVR]
	wm.lock.Unlock()
	require.NotNil(t, w)
	w.watcher.Stop()

	require.Eventually(t, func() bool {
		wm.lock.Lock()
		defer wm.lock.Unlock()
		existing, ok := wm.dynamicWatchers[testGVR]
		return ok && existing.watcher == nil
	}, 2*time.Second, 10*time.Millisecond)

	second := makeUnstructured("2", "g", "v1", "Kind", "n2", "ns", "uid2", nil)
	err = wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{second}, false)
	require.NoError(t, err)

	wm.lock.Lock()
	defer wm.lock.Unlock()
	restarted := wm.dynamicWatchers[testGVR]
	require.NotNil(t, restarted)
	require.NotNil(t, restarted.watcher)
	_, hasFirst := restarted.metadataCache["uid1"]
	_, hasSecond := restarted.metadataCache["uid2"]
	assert.True(t, hasFirst)
	assert.True(t, hasSecond)
}

// Labels copied from a genuine downstream do not register a different UID in
// the CEL controller's cache. Only controller-generated objects can be reverted.
func TestHandleDownstreamEvent_RequiresRegisteredUID(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"update", "delete"} {
		for _, registered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/registered=%t", operation, registered), func(t *testing.T) {
				t.Parallel()
				gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
				labels := map[string]string{
					kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:     "test-policy",
					common.GenerateTriggerUIDLabel: "trigger-uid",
				}
				genuine := makeUnstructured("1", "", "v1", "ConfigMap", "generated", "tenant", "generated-uid", labels)
				genuine.Object["data"] = map[string]any{"value": "original"}
				client := &MockClient{}
				wm := &WatchManager{
					log:    logging.WithName("test"),
					client: client,
					dynamicWatchers: map[schema.GroupVersionResource]*watcher{
						gvr: {metadataCache: map[types.UID]Resource{
							genuine.GetUID(): {
								Name:      genuine.GetName(),
								Namespace: genuine.GetNamespace(),
								Labels:    genuine.GetLabels(),
								Hash:      reportutils.CalculateResourceHash(*genuine),
								Data:      genuine,
							},
						}},
					},
				}
				event := genuine.DeepCopy()
				if !registered {
					// A replacement with the same name, namespace and labels has a
					// different UID from the registered downstream.
					event.SetUID("replacement-uid")
				}
				if operation == "update" {
					event.Object["data"] = map[string]any{"value": "changed"}
					wm.handleUpdate(event, gvr)
				} else {
					wm.handleDelete(event, gvr)
				}

				if registered && operation == "update" {
					assert.Len(t, client.updated, 1, "genuine downstream edits must be reverted")
				} else {
					assert.Empty(t, client.updated)
				}
				if registered && operation == "delete" {
					assert.Len(t, client.created, 1, "genuine downstream deletions must be reverted")
				} else {
					assert.Empty(t, client.created)
				}
				assert.Empty(t, client.deleted)
				assert.NotContains(t, wm.dynamicWatchers[gvr].metadataCache, types.UID("replacement-uid"))
			})
		}
	}
}

type downstreamListClient struct {
	MockClient
	downstream unstructured.Unstructured
}

func (c *downstreamListClient) ListResource(context.Context, string, string, string, *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{c.downstream}}, nil
}

func TestHandleSourceEvent_RequiresRegisteredDownstreamUID(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"update", "delete"} {
		for _, tt := range []struct {
			name      string
			cachedUID types.UID
		}{
			{name: "absent"},
			{name: "replacement", cachedUID: "old-downstream-uid"},
			{name: "registered", cachedUID: "downstream-uid"},
		} {
			t.Run(fmt.Sprintf("%s/%s", operation, tt.name), func(t *testing.T) {
				t.Parallel()
				gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
				source := makeUnstructured("1", "", "v1", "ConfigMap", "source", "tenant", "source-uid", nil)
				source.Object["data"] = map[string]any{"value": "source"}
				downstream := makeUnstructured("2", "", "v1", "ConfigMap", "generated", "tenant", "downstream-uid", map[string]string{
					kyverno.LabelAppManagedBy:     kyverno.ValueKyvernoApp,
					common.GeneratePolicyLabel:    "test-policy",
					common.GenerateSourceUIDLabel: string(source.GetUID()),
				})
				client := &downstreamListClient{downstream: *downstream}
				metadataCache := map[types.UID]Resource{}
				if tt.cachedUID != "" {
					cached := downstream.DeepCopy()
					cached.SetUID(tt.cachedUID)
					metadataCache[tt.cachedUID] = Resource{
						Name:      cached.GetName(),
						Namespace: cached.GetNamespace(),
						Labels:    cached.GetLabels(),
						Data:      cached,
					}
				}
				wm := &WatchManager{
					log:    logging.WithName("test"),
					client: client,
					dynamicWatchers: map[schema.GroupVersionResource]*watcher{
						gvr: {metadataCache: metadataCache},
					},
				}

				if operation == "update" {
					wm.handleUpdate(source, gvr)
				} else {
					wm.handleDelete(source, gvr)
				}

				if tt.cachedUID == downstream.GetUID() && operation == "update" {
					assert.Len(t, client.updated, 1)
				} else {
					assert.Empty(t, client.updated)
				}
				if tt.cachedUID == downstream.GetUID() && operation == "delete" {
					assert.Len(t, client.deleted, 1)
				} else {
					assert.Empty(t, client.deleted)
				}
				assert.Empty(t, client.created)
			})
		}
	}
}

// TestHandleUpdate_DriftRevert_PreservesResourceVersion is the regression test for the
// CustomResource sync bug: when a user tampers with a generated downstream, the revert must reuse
// the live object's resourceVersion rather than clearing it. Kubernetes accepts a blind (no
// resourceVersion) update for most built-in resources, but rejects it for CustomResources
// ("metadata.resourceVersion: must be specified for an update"), so clearing it silently broke sync
// for every CRD downstream (e.g. a Kai Scheduler Queue). The cached copy carries an older
// resourceVersion, so the fix uses the resourceVersion from the current watch event.
func TestHandleUpdate_DriftRevert_PreservesResourceVersion(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "scheduling.run.ai", Version: "v2", Resource: "queues"}
	labels := map[string]string{common.GeneratePolicyLabel: "generate-user-namespace-resources"}
	// The cached downstream (what sync restores to) carries the resourceVersion from when it was synced.
	cached := makeUnstructured("100", "scheduling.run.ai", "v2", "Queue", "alice", "", "queue-uid", labels)
	cachedHash := reportutils.CalculateResourceHash(*cached)

	var captured *unstructured.Unstructured
	mc := &MockClient{updateFn: func(obj interface{}) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			captured = u
		}
	}}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {metadataCache: map[types.UID]Resource{
				"queue-uid": {Name: "alice", Labels: labels, Hash: cachedHash, Data: cached},
			}},
		},
	}

	// The user tampers with the live downstream: same UID, a newer resourceVersion, and a spec change
	// (extra annotation) so the hash differs from the cache and a revert is triggered.
	live := cached.DeepCopy()
	live.SetResourceVersion("205")
	live.SetAnnotations(map[string]string{"tampered": "true"})
	wm.handleUpdate(live, gvr)

	require.NotNil(t, captured, "the revert must call UpdateResource")
	assert.Equal(t, "205", captured.GetResourceVersion(),
		"revert must use the live object's resourceVersion (CRD updates reject an empty one)")
}

// TestHandleUpdate_SourcePropagation_PreservesDownstreamResourceVersion is the regression test for the
// same bug on the source-change propagation path: when the source changes, each downstream is updated,
// and that update must carry the downstream's current resourceVersion. Otherwise propagation to a CRD
// downstream fails the same way the drift revert did.
func TestHandleUpdate_SourcePropagation_PreservesDownstreamResourceVersion(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "scheduling.run.ai", Version: "v2", Resource: "queues"}
	// The source object is not in the metadata cache, which routes handleUpdate to the propagation path.
	src := makeUnstructured("500", "scheduling.run.ai", "v2", "Queue", "source-queue", "", "src-uid", nil)
	src.SetAnnotations(map[string]string{"tier": "free"})
	// The current downstream, returned by the List, carries its own resourceVersion.
	ds := makeUnstructured("305", "scheduling.run.ai", "v2", "Queue", "alice", "", "ds-uid",
		map[string]string{common.GenerateSourceUIDLabel: "src-uid"})

	var captured *unstructured.Unstructured
	mc := &MockClient{
		updateFn:  func(obj interface{}) { captured, _ = obj.(*unstructured.Unstructured) },
		listItems: []unstructured.Unstructured{*ds},
	}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {metadataCache: map[types.UID]Resource{
				"ds-uid": {Name: "alice", Labels: ds.GetLabels(), Hash: "stale", Data: ds},
			}},
		},
	}

	wm.handleUpdate(src, gvr)

	require.NotNil(t, captured, "propagation must call UpdateResource on the downstream")
	assert.Equal(t, "305", captured.GetResourceVersion(),
		"propagation must set the downstream's current resourceVersion (CRD updates reject an empty one)")
}

// usageDownstream returns a generated Crossplane Usage the way Kyverno caches it: its own labels and
// spec, plus server-set metadata. A cache refreshed from the live object after a restart can also
// hold what another controller added, so it carries Crossplane's finalizer too.
func usageDownstream() *unstructured.Unstructured {
	labels := map[string]string{
		common.GeneratePolicyLabel:     "crossplane-usage-deletion-protection",
		common.GenerateTriggerUIDLabel: "xr-uid",
	}
	u := makeUnstructured("100", "protection.crossplane.io", "v1beta1", "Usage", "block-deletion-xr", "dev", "usage-uid", labels)
	_ = unstructured.SetNestedField(u.Object, "protected", "spec", "reason")
	_ = unstructured.SetNestedField(u.Object, "True", "status", "ready")
	u.SetFinalizers([]string{"usage.apiextensions.crossplane.io"})
	u.SetAnnotations(map[string]string{"crossplane.io/usage-details": "protected"})
	u.SetManagedFields([]metav1.ManagedFieldsEntry{
		managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply,
			`{"f:metadata":{"f:labels":{"f:generate.kyverno.io/policy-name":{},"f:generate.kyverno.io/trigger-uid":{}}},"f:spec":{"f:reason":{}}}`),
		managedFieldsEntry("crossplane", metav1.ManagedFieldsOperationUpdate,
			`{"f:metadata":{"f:annotations":{".":{},"f:crossplane.io/usage-details":{}},"f:finalizers":{"v:\"usage.apiextensions.crossplane.io\"":{}}}}`),
	})
	return u
}

func managedFieldsEntry(manager string, operation metav1.ManagedFieldsOperationType, fields string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{Manager: manager, Operation: operation, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(fields)}}
}

func newRevertTestWatchManager(cached *unstructured.Unstructured, mc *MockClient, serverSideApply bool) (*WatchManager, schema.GroupVersionResource) {
	gvr := schema.GroupVersionResource{Group: "protection.crossplane.io", Version: "v1beta1", Resource: "usages"}
	return &WatchManager{
		log:    logging.WithName("test"),
		client: mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {metadataCache: map[types.UID]Resource{
				cached.GetUID(): {
					Name:            cached.GetName(),
					Namespace:       cached.GetNamespace(),
					Labels:          cached.GetLabels(),
					Hash:            reportutils.CalculateResourceHash(*cached),
					Data:            cached,
					ServerSideApply: serverSideApply,
				},
			}},
		},
	}, gvr
}

// tamperedUsage is the live Usage after Crossplane added its annotation and a user changed the
// generated spec, added a label and set an owner reference.
func tamperedUsage(cached *unstructured.Unstructured) *unstructured.Unstructured {
	live := cached.DeepCopy()
	live.SetResourceVersion("205")
	live.SetAnnotations(map[string]string{"crossplane.io/usage-details": "protected"})
	_ = unstructured.SetNestedField(live.Object, "hacked", "spec", "reason")
	labels := live.GetLabels()
	labels["team"] = "payments"
	live.SetLabels(labels)
	live.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner-uid"}})
	return live
}

// TestRevertDownstream_RestoresExactlyWhatWasGenerated pins the default revert: everything the
// drift check covers (the spec, labels and annotations) goes back to exactly what the policy
// generated, so a label or annotation someone added is removed again. Finalizers and owner
// references are outside the drift check and belong to whoever set them, so the revert keeps the
// live ones instead of dropping them, and it carries the live resourceVersion.
func TestRevertDownstream_RestoresExactlyWhatWasGenerated(t *testing.T) {
	// a freshly generated Usage, before Crossplane added anything
	cached := usageDownstream()
	cached.SetFinalizers(nil)
	cached.SetAnnotations(nil)
	var captured *unstructured.Unstructured
	mc := &MockClient{updateFn: func(obj interface{}) { captured, _ = obj.(*unstructured.Unstructured) }}
	wm, gvr := newRevertTestWatchManager(cached, mc, false)

	live := tamperedUsage(cached)
	live.SetFinalizers([]string{"usage.apiextensions.crossplane.io"})
	wm.handleUpdate(live, gvr)

	require.NotNil(t, captured, "the revert must update the downstream")
	assert.Empty(t, mc.applied, "the default revert does not use server-side apply")
	reason, _, _ := unstructured.NestedString(captured.Object, "spec", "reason")
	assert.Equal(t, "protected", reason, "the generated spec is restored")
	assert.NotContains(t, captured.GetLabels(), "team", "a label someone added is removed")
	assert.Empty(t, captured.GetAnnotations(), "an annotation someone added is removed")
	assert.Equal(t, live.GetFinalizers(), captured.GetFinalizers(), "the live finalizers are kept")
	assert.Equal(t, live.GetOwnerReferences(), captured.GetOwnerReferences(), "the live owner references are kept")
	assert.Equal(t, "205", captured.GetResourceVersion(), "the update carries the live resourceVersion")
}

// TestRevertDownstream_ServerSideApplyLeavesOtherOwnersAlone covers a policy with
// useServerSideApply. The revert applies what the policy generated as the generate field manager,
// so it only takes back the fields the policy set and leaves what other controllers own alone,
// which is what keeps it from fighting a controller like Crossplane over its annotation. The apply
// configuration must not carry server-set metadata, status, finalizers or owner references: owning
// a finalizer would make Kyverno put it back while its controller tries to remove it.
func TestRevertDownstream_ServerSideApplyLeavesOtherOwnersAlone(t *testing.T) {
	cached := usageDownstream()
	var applied *unstructured.Unstructured
	var manager string
	mc := &MockClient{applyFn: func(fieldManager string, obj interface{}) {
		manager = fieldManager
		applied, _ = obj.(*unstructured.Unstructured)
	}}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)

	wm.handleUpdate(tamperedUsage(cached), gvr)

	assert.Empty(t, mc.updated, "a policy using server-side apply must not revert with a full update")
	require.NotNil(t, applied, "the revert must apply the generated state")
	assert.Equal(t, "generate", manager, "the same field manager that generated the resource")
	reason, _, _ := unstructured.NestedString(applied.Object, "spec", "reason")
	assert.Equal(t, "protected", reason, "the generated spec is applied")
	assert.Equal(t, cached.GetLabels(), applied.GetLabels(), "the labels the policy applied")
	assert.Empty(t, applied.GetAnnotations(), "Crossplane's annotation is in the cached copy but Kyverno never applied it")
	assert.Equal(t, "block-deletion-xr", applied.GetName())
	assert.Equal(t, "dev", applied.GetNamespace())
	assert.Empty(t, applied.GetFinalizers(), "finalizers are not part of the apply configuration")
	assert.Empty(t, applied.GetOwnerReferences(), "owner references are not part of the apply configuration")
	assert.Empty(t, applied.GetResourceVersion())
	assert.Empty(t, applied.GetUID())
	assert.Empty(t, applied.GetManagedFields())
	_, hasStatus := applied.Object["status"]
	assert.False(t, hasStatus, "status is not part of the apply configuration")
}

// TestHandleUpdate_SourcePropagation_ServerSideApply covers the other write sync makes: when the
// source changes, a downstream of a policy with useServerSideApply is updated by applying the new
// content rather than replacing the object.
func TestHandleUpdate_SourcePropagation_ServerSideApply(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "scheduling.run.ai", Version: "v2", Resource: "queues"}
	src := makeUnstructured("500", "scheduling.run.ai", "v2", "Queue", "source-queue", "", "src-uid", nil)
	src.SetAnnotations(map[string]string{"tier": "free"})
	ds := makeUnstructured("305", "scheduling.run.ai", "v2", "Queue", "alice", "", "ds-uid",
		map[string]string{common.GenerateSourceUIDLabel: "src-uid"})
	// an owner reference Kyverno applied to the downstream, and a finalizer another controller added
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: "alice", UID: "ns-uid"}
	ds.SetOwnerReferences([]metav1.OwnerReference{owner})
	ds.SetFinalizers([]string{"example.com/other-controller"})
	ds.SetLabels(map[string]string{common.GenerateSourceUIDLabel: "src-uid", "team": "payments"})
	ds.SetManagedFields([]metav1.ManagedFieldsEntry{
		managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply,
			`{"f:metadata":{"f:labels":{"f:generate.kyverno.io/source-uid":{}},"f:ownerReferences":{"k:{\"uid\":\"ns-uid\"}":{}}}}`),
	})

	// what the server returns: the propagated content, with another controller's annotation kept
	returned := ds.DeepCopy()
	returned.SetAnnotations(map[string]string{"tier": "free", "example.com/other": "x"})

	var applied *unstructured.Unstructured
	mc := &MockClient{
		applyFn:      func(_ string, obj interface{}) { applied, _ = obj.(*unstructured.Unstructured) },
		applyReturns: returned,
		listItems:    []unstructured.Unstructured{*ds},
	}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {metadataCache: map[types.UID]Resource{
				"ds-uid": {Name: "alice", Labels: ds.GetLabels(), Hash: "stale", Data: ds, ServerSideApply: true},
			}},
		},
	}

	wm.handleUpdate(src, gvr)

	assert.Empty(t, mc.updated, "propagation for a server-side apply policy must not replace the object")
	require.NotNil(t, applied, "propagation must apply the new content")
	assert.Equal(t, "alice", applied.GetName())
	assert.Equal(t, "free", applied.GetAnnotations()["tier"])
	assert.Equal(t, []metav1.OwnerReference{owner}, applied.GetOwnerReferences(), "the owner reference Kyverno applied is kept")
	assert.Empty(t, applied.GetFinalizers(), "another controller's finalizer is not taken over")
	assert.Equal(t, map[string]string{common.GenerateSourceUIDLabel: "src-uid"}, applied.GetLabels(), "another controller's label is not taken over")
	entry := wm.dynamicWatchers[gvr].metadataCache["ds-uid"]
	assert.Equal(t, reportutils.CalculateResourceHash(*returned), entry.Hash, "the cache tracks the object the apply returned")
	assert.Equal(t, "free", entry.Data.GetAnnotations()["tier"], "the desired content is the propagated source content")
	assert.NotContains(t, entry.Data.GetAnnotations(), "example.com/other")
	assert.Empty(t, applied.GetResourceVersion())
	assert.Empty(t, applied.GetUID())
}

// TestSyncWatchers_RecordsServerSideApply checks the setting reaches the cache entries the reverts
// read it from.
func TestSyncWatchers_RecordsServerSideApply(t *testing.T) {
	queues := schema.GroupVersionResource{Group: "scheduling.run.ai", Version: "v2", Resource: "queues"}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: &MockClient{},
		restMapper: &mockRESTMapper{fn: func(_ schema.GroupKind, _ string) (*meta.RESTMapping, error) {
			return &meta.RESTMapping{Resource: queues}, nil
		}},
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			queues: {
				watcher:       watch.MockWatcher{StopFunc: func() {}, ResultChanFunc: func() <-chan watch.Event { return nil }},
				metadataCache: map[types.UID]Resource{},
			},
		},
		policyRefs: map[string][]schema.GroupVersionResource{},
		refCount:   map[schema.GroupVersionResource]int{},
	}
	queue := makeUnstructured("1", "scheduling.run.ai", "v2", "Queue", "alice", "", "q-uid",
		map[string]string{common.GeneratePolicyLabel: "pol"})

	require.NoError(t, wm.SyncWatchers("pol", nil, []*unstructured.Unstructured{queue}, true))

	assert.True(t, wm.dynamicWatchers[queues].metadataCache["q-uid"].ServerSideApply)
}

// TestRevertDownstream_ServerSideApplyKeepsWhatThePolicySet covers owner references and finalizers
// the policy itself generates. Server-side apply removes a field its manager applied before and
// leaves out now, so the revert must keep applying them, while still leaving out the finalizer
// Crossplane added.
func TestRevertDownstream_ServerSideApplyKeepsWhatThePolicySet(t *testing.T) {
	cached := usageDownstream()
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "11111111-2222-3333-4444-555555555555"}
	cached.SetOwnerReferences([]metav1.OwnerReference{owner})
	cached.SetFinalizers([]string{"example.com/policy-finalizer", "usage.apiextensions.crossplane.io"})
	cached.SetManagedFields([]metav1.ManagedFieldsEntry{
		managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply,
			`{"f:metadata":{"f:finalizers":{"v:\"example.com/policy-finalizer\"":{}},"f:labels":{"f:generate.kyverno.io/policy-name":{}},"f:ownerReferences":{"k:{\"uid\":\"11111111-2222-3333-4444-555555555555\"}":{}}},"f:spec":{"f:reason":{}}}`),
		managedFieldsEntry("crossplane", metav1.ManagedFieldsOperationUpdate,
			`{"f:metadata":{"f:annotations":{"f:crossplane.io/usage-details":{}},"f:finalizers":{"v:\"usage.apiextensions.crossplane.io\"":{}}}}`),
	})
	var applied *unstructured.Unstructured
	mc := &MockClient{applyFn: func(_ string, obj interface{}) { applied, _ = obj.(*unstructured.Unstructured) }}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)

	wm.handleUpdate(tamperedUsage(cached), gvr)

	require.NotNil(t, applied)
	assert.Equal(t, []metav1.OwnerReference{owner}, applied.GetOwnerReferences(), "the owner reference the policy set is kept")
	assert.Equal(t, []string{"example.com/policy-finalizer"}, applied.GetFinalizers(), "only the finalizer the policy set")
	assert.Equal(t, map[string]string{common.GeneratePolicyLabel: "crossplane-usage-deletion-protection"}, applied.GetLabels(),
		"only the labels the policy applied")
	assert.Empty(t, applied.GetAnnotations())
}

// TestRevertDownstream_ServerSideApplyWithoutApplyRecord covers a downstream with no record of a
// server-side apply by Kyverno, e.g. one created before the policy switched to server-side apply.
// Kyverno owns no finalizers or owner references on it, so it applies none, and applying none
// removes nothing.
func TestRevertDownstream_ServerSideApplyWithoutApplyRecord(t *testing.T) {
	cached := usageDownstream()
	cached.SetManagedFields(nil)
	cached.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner-uid"}})
	kyvernoLabels := cached.GetLabels()
	labels := cached.GetLabels()
	labels["team"] = "payments"
	cached.SetLabels(labels)
	var applied *unstructured.Unstructured
	mc := &MockClient{applyFn: func(_ string, obj interface{}) { applied, _ = obj.(*unstructured.Unstructured) }}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)

	wm.handleUpdate(tamperedUsage(cached), gvr)

	require.NotNil(t, applied)
	assert.Equal(t, kyvernoLabels, applied.GetLabels(), "only the labels Kyverno puts on every generated resource")
	assert.Empty(t, applied.GetAnnotations(), "annotations in the cached copy may belong to another controller")
	assert.Empty(t, applied.GetOwnerReferences())
	assert.Empty(t, applied.GetFinalizers())
}

// TestRevertDownstream_ServerSideApplyAfterPropagation covers a revert after a source change was
// propagated. The cache then holds the propagated content, which has no managedFields, while the
// live object still records what Kyverno applied. The revert must read ownership from the live
// object, so it keeps the finalizer Kyverno applied and leaves another team's label alone.
func TestRevertDownstream_ServerSideApplyAfterPropagation(t *testing.T) {
	cached := usageDownstream()
	cached.SetManagedFields(nil)
	cached.SetFinalizers(nil)
	cached.SetAnnotations(nil)
	labels := cached.GetLabels()
	labels["team"] = "other-team"
	cached.SetLabels(labels)

	live := cached.DeepCopy()
	live.SetResourceVersion("205")
	_ = unstructured.SetNestedField(live.Object, "hacked", "spec", "reason")
	live.SetFinalizers([]string{"example.com/policy-finalizer", "example.com/other-controller"})
	live.SetManagedFields([]metav1.ManagedFieldsEntry{
		managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply,
			`{"f:metadata":{"f:finalizers":{"v:\"example.com/policy-finalizer\"":{}},"f:labels":{"f:generate.kyverno.io/policy-name":{},"f:generate.kyverno.io/trigger-uid":{}}},"f:spec":{"f:reason":{}}}`),
		managedFieldsEntry("other-team", metav1.ManagedFieldsOperationUpdate,
			`{"f:metadata":{"f:finalizers":{"v:\"example.com/other-controller\"":{}},"f:labels":{"f:team":{}}}}`),
	})
	var applied *unstructured.Unstructured
	mc := &MockClient{applyFn: func(_ string, obj interface{}) { applied, _ = obj.(*unstructured.Unstructured) }}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)

	wm.handleUpdate(live, gvr)

	require.NotNil(t, applied)
	reason, _, _ := unstructured.NestedString(applied.Object, "spec", "reason")
	assert.Equal(t, "protected", reason)
	assert.Equal(t, []string{"example.com/policy-finalizer"}, applied.GetFinalizers(), "the finalizer Kyverno applied is kept")
	assert.NotContains(t, applied.GetLabels(), "team", "another team's label is not taken over")
	assert.Equal(t, "crossplane-usage-deletion-protection", applied.GetLabels()[common.GeneratePolicyLabel])
}

// TestHandleDelete_ServerSideApplyRecreatesWithApply covers a deleted downstream of a policy using
// server-side apply: it is recreated by applying what Kyverno generated, so the new object carries
// Kyverno's apply record like the original, and the cache follows it to its new UID.
func TestHandleDelete_ServerSideApplyRecreatesWithApply(t *testing.T) {
	cached := usageDownstream()
	cached.SetLabels(map[string]string{
		kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
		common.GeneratePolicyLabel:     "crossplane-usage-deletion-protection",
		common.GenerateTriggerUIDLabel: "xr-uid",
	})
	cached.SetManagedFields([]metav1.ManagedFieldsEntry{
		managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply,
			`{"f:metadata":{"f:labels":{"f:app.kubernetes.io/managed-by":{},"f:generate.kyverno.io/policy-name":{},"f:generate.kyverno.io/trigger-uid":{}}},"f:spec":{"f:reason":{}}}`),
	})
	recreated := cached.DeepCopy()
	recreated.SetUID("usage-uid-2")
	var applied *unstructured.Unstructured
	mc := &MockClient{
		applyFn:      func(_ string, obj interface{}) { applied, _ = obj.(*unstructured.Unstructured) },
		applyReturns: recreated,
	}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)

	wm.handleDelete(cached.DeepCopy(), gvr)

	assert.Empty(t, mc.created, "a server-side apply policy recreates with apply")
	require.NotNil(t, applied)
	reason, _, _ := unstructured.NestedString(applied.Object, "spec", "reason")
	assert.Equal(t, "protected", reason)
	assert.Empty(t, applied.GetAnnotations(), "Crossplane's annotation in the cached copy is not applied")
	assert.Empty(t, applied.GetFinalizers(), "Crossplane's finalizer in the cached copy is not applied")
	_, stillOld := wm.dynamicWatchers[gvr].metadataCache[cached.GetUID()]
	_, followsNew := wm.dynamicWatchers[gvr].metadataCache["usage-uid-2"]
	assert.False(t, stillOld)
	assert.True(t, followsNew, "the cache entry moves to the recreated object's UID")
}

// TestRevertDownstream_ServerSideApplyRefreshesCachedHash covers what happens after an apply that
// left another controller's metadata in place: the cache has to track the object as the server
// returned it, otherwise that metadata keeps looking like drift and every later event applies
// again. The desired content stays what the policy generated.
func TestRevertDownstream_ServerSideApplyRefreshesCachedHash(t *testing.T) {
	cached := usageDownstream()
	cached.SetFinalizers(nil)
	cached.SetAnnotations(nil)
	live := cached.DeepCopy()
	live.SetResourceVersion("205")
	live.SetFinalizers([]string{"usage.apiextensions.crossplane.io"})
	live.SetAnnotations(map[string]string{"crossplane.io/usage-details": "protected"})
	mc := &MockClient{applyReturns: live}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)

	wm.handleUpdate(live, gvr)
	require.Len(t, mc.applied, 1, "Crossplane's annotation differs from the cached hash, so the first event applies")
	entry := wm.dynamicWatchers[gvr].metadataCache[cached.GetUID()]
	assert.Equal(t, reportutils.CalculateResourceHash(*live), entry.Hash, "the cache tracks the object the apply returned")
	assert.Empty(t, entry.Data.GetAnnotations(), "the desired content is still what the policy generated")

	wm.handleUpdate(live, gvr)
	assert.Len(t, mc.applied, 1, "the same object again is not drift")
}

// TestAppliedByGenerate reads the apply record only from a server-side apply entry of the
// generate field manager on the main resource.
func TestAppliedByGenerate(t *testing.T) {
	owned := `{"f:metadata":{"f:labels":{"f:team":{}},"f:annotations":{"f:note":{}},"f:finalizers":{"v:\"example.com/f\"":{}},"f:ownerReferences":{"k:{\"uid\":\"u1\"}":{}}}}`
	tests := []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		wantOK  bool
	}{
		{name: "apply entry of the generate manager", entries: []metav1.ManagedFieldsEntry{managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply, owned)}, wantOK: true},
		{name: "update entry of the generate manager is ignored", entries: []metav1.ManagedFieldsEntry{managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationUpdate, owned)}},
		{name: "entry of another manager is ignored", entries: []metav1.ManagedFieldsEntry{managedFieldsEntry("crossplane", metav1.ManagedFieldsOperationApply, owned)}},
		{name: "status subresource entry is ignored", entries: func() []metav1.ManagedFieldsEntry {
			e := managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply, owned)
			e.Subresource = "status"
			return []metav1.ManagedFieldsEntry{e}
		}()},
		{name: "malformed fields are no record", entries: []metav1.ManagedFieldsEntry{managedFieldsEntry("kyverno-generate", metav1.ManagedFieldsOperationApply, `{"f:metadata":`)}},
		{name: "no managed fields", entries: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := makeUnstructured("1", "", "v1", "ConfigMap", "cm", "ns", "uid", map[string]string{"team": "a"})
			obj.SetManagedFields(tt.entries)
			applied, ok := appliedByGenerate(obj)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.True(t, applied.labels["team"])
			assert.True(t, applied.annotations["note"])
			assert.True(t, applied.finalizers["example.com/f"])
			assert.True(t, applied.ownerUIDs["u1"])
		})
	}
}

// TestRevertDownstream_ServerSideApplyErrorKeepsCache covers a failed apply: the cache must stay
// as it was, so the next event still sees the drift and retries the revert.
func TestRevertDownstream_ServerSideApplyErrorKeepsCache(t *testing.T) {
	cached := usageDownstream()
	// what a successful apply would return, so a refresh on failure would show in the hash
	mc := &MockClient{err: errors.New("apply failed"), applyReturns: tamperedUsage(cached)}
	wm, gvr := newRevertTestWatchManager(cached, mc, true)
	before := wm.dynamicWatchers[gvr].metadataCache[cached.GetUID()]

	wm.handleUpdate(tamperedUsage(cached), gvr)

	require.Len(t, mc.applied, 1, "the revert was attempted")
	assert.Equal(t, before, wm.dynamicWatchers[gvr].metadataCache[cached.GetUID()])
}

// TestHandleUpdate_SourcePropagationErrorKeepsCache covers a failed propagation: the downstream's
// cache entry must not be replaced with content that was never written.
func TestHandleUpdate_SourcePropagationErrorKeepsCache(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "scheduling.run.ai", Version: "v2", Resource: "queues"}
	src := makeUnstructured("500", "scheduling.run.ai", "v2", "Queue", "source-queue", "", "src-uid", nil)
	src.SetAnnotations(map[string]string{"tier": "free"})
	ds := makeUnstructured("305", "scheduling.run.ai", "v2", "Queue", "alice", "", "ds-uid",
		map[string]string{common.GenerateSourceUIDLabel: "src-uid"})
	entry := Resource{Name: "alice", Labels: ds.GetLabels(), Hash: "before", Data: ds, ServerSideApply: true}
	mc := &MockClient{listItems: []unstructured.Unstructured{*ds}}
	mc.applyFn = func(string, interface{}) { mc.err = errors.New("apply failed") }
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {metadataCache: map[types.UID]Resource{"ds-uid": entry}},
		},
	}

	wm.handleUpdate(src, gvr)

	require.Len(t, mc.applied, 1)
	assert.Equal(t, entry, wm.dynamicWatchers[gvr].metadataCache["ds-uid"])
}

func TestDownstreamOwnerReferences(t *testing.T) {
	srcOwner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "src-owner-uid"}
	dsOwner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "ds-owner", UID: "ds-owner-uid"}
	tests := []struct {
		name         string
		sourceNS     string
		sourceRefs   []metav1.OwnerReference
		downstreamNS string
		dsRefs       []metav1.OwnerReference
		want         []metav1.OwnerReference
	}{
		{name: "cross namespace drops the source's references", sourceNS: "source", sourceRefs: []metav1.OwnerReference{srcOwner}, downstreamNS: "target", want: nil},
		{name: "cross namespace keeps the downstream's references", sourceNS: "source", sourceRefs: []metav1.OwnerReference{srcOwner}, downstreamNS: "target", dsRefs: []metav1.OwnerReference{dsOwner}, want: []metav1.OwnerReference{dsOwner}},
		{name: "same namespace carries the source's references", sourceNS: "shared", sourceRefs: []metav1.OwnerReference{srcOwner}, downstreamNS: "shared", want: []metav1.OwnerReference{srcOwner}},
		{name: "same namespace merges both", sourceNS: "shared", sourceRefs: []metav1.OwnerReference{srcOwner}, downstreamNS: "shared", dsRefs: []metav1.OwnerReference{dsOwner}, want: []metav1.OwnerReference{dsOwner, srcOwner}},
		{name: "same namespace does not duplicate a shared owner", sourceNS: "shared", sourceRefs: []metav1.OwnerReference{srcOwner}, downstreamNS: "shared", dsRefs: []metav1.OwnerReference{srcOwner}, want: []metav1.OwnerReference{srcOwner}},
		{name: "cluster-scoped source carries the source's references", sourceRefs: []metav1.OwnerReference{srcOwner}, want: []metav1.OwnerReference{srcOwner}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := makeUnstructured("", "", "v1", "Secret", "credentials", tt.sourceNS, "src-uid", nil)
			src.SetOwnerReferences(tt.sourceRefs)
			ds := makeUnstructured("", "", "v1", "Secret", "credentials", tt.downstreamNS, "ds-uid", nil)
			ds.SetOwnerReferences(tt.dsRefs)
			assert.Equal(t, tt.want, downstreamOwnerReferences(src, ds))
		})
	}
}

// TestHandleUpdate_SourcePropagation_OwnerReferences is the regression test for
// https://github.com/kyverno/kyverno/issues/18671: propagating a changed source must not carry its
// namespaced owner into another namespace, where the garbage collector would delete the downstream.
// The cached copy is checked too, since a deleted downstream is recreated from it.
func TestHandleUpdate_SourcePropagation_OwnerReferences(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	srcOwner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "src-owner-uid"}
	dsOwner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "ds-owner", UID: "ds-owner-uid"}
	src := makeUnstructured("500", "", "v1", "Secret", "credentials", "source", "src-uid", nil)
	src.SetOwnerReferences([]metav1.OwnerReference{srcOwner})
	src.Object["data"] = map[string]interface{}{"foo": "YWZ0ZXIh"}
	labels := map[string]string{common.GenerateSourceUIDLabel: "src-uid"}
	// The same-namespace downstream is listed first, so a source shared between downstreams
	// would carry its owner into the cross-namespace one.
	sameNS := makeUnstructured("305", "", "v1", "Secret", "credentials-copy", "source", "same-uid", labels)
	crossNS := makeUnstructured("306", "", "v1", "Secret", "credentials", "target", "cross-uid", labels)
	crossNS.SetOwnerReferences([]metav1.OwnerReference{dsOwner})

	captured := map[string]*unstructured.Unstructured{}
	mc := &MockClient{
		updateFn: func(obj interface{}) {
			u := obj.(*unstructured.Unstructured)
			captured[u.GetNamespace()] = u.DeepCopy()
		},
		listItems: []unstructured.Unstructured{*sameNS, *crossNS},
	}
	wm := &WatchManager{
		log:    logging.WithName("test"),
		client: mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{
			gvr: {metadataCache: map[types.UID]Resource{
				"same-uid":  {Name: "credentials-copy", Namespace: "source", Labels: labels, Hash: "stale", Data: sameNS},
				"cross-uid": {Name: "credentials", Namespace: "target", Labels: labels, Hash: "stale", Data: crossNS},
			}},
		},
	}

	wm.handleUpdate(src, gvr)

	require.Len(t, captured, 2)
	assert.Equal(t, []metav1.OwnerReference{srcOwner}, captured["source"].GetOwnerReferences(),
		"a same-namespace downstream carries the source's owner")
	assert.Equal(t, []metav1.OwnerReference{dsOwner}, captured["target"].GetOwnerReferences(),
		"a cross-namespace downstream keeps only its own owner")
	assert.Equal(t, map[string]interface{}{"foo": "YWZ0ZXIh"}, captured["target"].Object["data"],
		"the source's content is still propagated")
	// The cache holds the copy a deleted downstream is recreated from. Check both entries, since a
	// copy shared between downstreams would leave the first entry with the last one's metadata.
	cache := wm.dynamicWatchers[gvr].metadataCache
	sameCached, crossCached := cache["same-uid"].Data, cache["cross-uid"].Data
	require.NotNil(t, sameCached)
	require.NotNil(t, crossCached)
	assert.Equal(t, "credentials-copy", sameCached.GetName())
	assert.Equal(t, "source", sameCached.GetNamespace())
	assert.Equal(t, []metav1.OwnerReference{srcOwner}, sameCached.GetOwnerReferences(),
		"the cached same-namespace copy carries the source's owner")
	assert.Equal(t, "credentials", crossCached.GetName())
	assert.Equal(t, "target", crossCached.GetNamespace())
	assert.Equal(t, []metav1.OwnerReference{dsOwner}, crossCached.GetOwnerReferences(),
		"the cached cross-namespace copy has no source owner")
	assert.Equal(t, []metav1.OwnerReference{srcOwner}, src.GetOwnerReferences(), "the watched source is not modified")

	// Mutating one cached copy must not reach the other copy or the source.
	sameCached.SetOwnerReferences(nil)
	sameCached.Object["data"].(map[string]interface{})["foo"] = "changed"
	assert.Equal(t, []metav1.OwnerReference{dsOwner}, crossCached.GetOwnerReferences())
	assert.Equal(t, map[string]interface{}{"foo": "YWZ0ZXIh"}, crossCached.Object["data"])
	assert.Equal(t, []metav1.OwnerReference{srcOwner}, src.GetOwnerReferences())
	assert.Equal(t, map[string]interface{}{"foo": "YWZ0ZXIh"}, src.Object["data"])
}

// clonedConfigMap returns a ConfigMap clone of repro-src/ca the way it looks in namespace ns
// after Kyverno generated it. Each clone carries its own trigger label, so a clone restored
// with another clone's metadata is told apart by its labels as well as its namespace.
func clonedConfigMap(ns string, uid types.UID, value string) *unstructured.Unstructured {
	labels := map[string]string{
		kyverno.LabelAppManagedBy:      kyverno.ValueKyvernoApp,
		common.GenerateSourceUIDLabel:  "src-uid",
		common.GeneratePolicyLabel:     "repro-clone",
		common.GenerateTriggerUIDLabel: ns + "-uid",
	}
	u := makeUnstructured("100", "", "v1", "ConfigMap", "ca", ns, uid, labels)
	u.Object["data"] = map[string]interface{}{"ca.crt": value}
	return u
}

var cloneNamespaces = []string{"a-target", "b-target", "c-target"}

// propagatedClones sets up three synchronized clones of repro-src/ca, updates the source to v2
// and returns the watch manager after the update was propagated. Every write the mock client
// receives is recorded in writes, as a copy taken at the time of the call.
func propagatedClones(t *testing.T, serverSideApply bool) (*WatchManager, schema.GroupVersionResource, *MockClient, *[]*unstructured.Unstructured) {
	t.Helper()
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	cache := map[types.UID]Resource{}
	var listed []unstructured.Unstructured
	for _, ns := range cloneNamespaces {
		ds := clonedConfigMap(ns, types.UID(ns+"-clone-uid"), "v1")
		listed = append(listed, *ds)
		cache[ds.GetUID()] = Resource{
			Name:            ds.GetName(),
			Namespace:       ds.GetNamespace(),
			Labels:          ds.GetLabels(),
			Hash:            reportutils.CalculateResourceHash(*ds),
			Data:            ds.DeepCopy(),
			ServerSideApply: serverSideApply,
		}
	}
	writes := &[]*unstructured.Unstructured{}
	record := func(obj interface{}) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			*writes = append(*writes, u.DeepCopy())
		}
	}
	mc := &MockClient{
		listItems: listed,
		updateFn:  record,
		applyFn:   func(_ string, obj interface{}) { record(obj) },
		createFn: func(_ context.Context, _, _, _ string, obj interface{}, _ bool) (*unstructured.Unstructured, error) {
			record(obj)
			return nil, nil
		},
	}
	wm := &WatchManager{
		log:             logging.WithName("test"),
		client:          mc,
		dynamicWatchers: map[schema.GroupVersionResource]*watcher{gvr: {metadataCache: cache}},
	}

	src := makeUnstructured("500", "", "v1", "ConfigMap", "ca", "repro-src", "src-uid", nil)
	src.Object["data"] = map[string]interface{}{"ca.crt": "v2"}
	wm.handleUpdate(src, gvr)

	// precondition: the update reached every clone
	var written []string
	for _, w := range *writes {
		written = append(written, w.GetNamespace())
		value, _, _ := unstructured.NestedString(w.Object, "data", "ca.crt")
		require.Equal(t, "v2", value, "%s gets the updated source content", w.GetNamespace())
	}
	require.ElementsMatch(t, cloneNamespaces, written, "the source update is propagated to every clone")

	*writes = nil
	mc.applied, mc.created, mc.updated = nil, nil, nil
	return wm, gvr, mc, writes
}

// TestHandleUpdate_SourcePropagation_EveryDownstreamSelfHeals is the regression test for
// https://github.com/kyverno/kyverno/issues/18487. After a source update is propagated to several
// downstreams, each downstream's cache entry holds its own desired state, so a deleted downstream
// is recreated in its own namespace and a modified one is reverted in place.
func TestHandleUpdate_SourcePropagation_EveryDownstreamSelfHeals(t *testing.T) {
	for _, serverSideApply := range []bool{false, true} {
		t.Run(fmt.Sprintf("serverSideApply=%t", serverSideApply), func(t *testing.T) {
			t.Run("each cache entry holds its own downstream", func(t *testing.T) {
				wm, gvr, _, _ := propagatedClones(t, serverSideApply)
				cache := wm.dynamicWatchers[gvr].metadataCache
				for _, ns := range cloneNamespaces {
					expected := clonedConfigMap(ns, "", "v2")
					entry := cache[types.UID(ns+"-clone-uid")]
					require.NotNil(t, entry.Data)
					assert.Equal(t, ns, entry.Data.GetNamespace(), "the cached desired state of %s is its own", ns)
					assert.Equal(t, expected.GetLabels(), entry.Data.GetLabels(), "the cached desired state of %s keeps its own labels", ns)
					value, _, _ := unstructured.NestedString(entry.Data.Object, "data", "ca.crt")
					assert.Equal(t, "v2", value)
				}
			})

			t.Run("deleted clone is recreated in its own namespace", func(t *testing.T) {
				wm, gvr, mc, writes := propagatedClones(t, serverSideApply)

				wm.handleDelete(clonedConfigMap("a-target", "a-target-clone-uid", "v2"), gvr)

				require.Len(t, *writes, 1, "the deleted clone is recreated")
				recreated := (*writes)[0]
				assert.Equal(t, "a-target", recreated.GetNamespace())
				assert.Equal(t, "ca", recreated.GetName())
				assert.Equal(t, "a-target-uid", recreated.GetLabels()[common.GenerateTriggerUIDLabel])
				value, _, _ := unstructured.NestedString(recreated.Object, "data", "ca.crt")
				assert.Equal(t, "v2", value)
				if serverSideApply {
					assert.Equal(t, []string{"ConfigMap/a-target/ca"}, mc.applied)
					assert.Empty(t, mc.created)
				} else {
					assert.Equal(t, []string{"ConfigMap/a-target"}, mc.created)
					assert.Empty(t, mc.applied)
				}
			})

			t.Run("modified clone is reverted in place", func(t *testing.T) {
				wm, gvr, mc, writes := propagatedClones(t, serverSideApply)

				tampered := clonedConfigMap("b-target", "b-target-clone-uid", "tampered")
				tampered.SetResourceVersion("900")
				wm.handleUpdate(tampered, gvr)

				require.Len(t, *writes, 1, "the modified clone is reverted")
				reverted := (*writes)[0]
				assert.Equal(t, "b-target", reverted.GetNamespace())
				assert.Equal(t, "ca", reverted.GetName())
				assert.Equal(t, "b-target-uid", reverted.GetLabels()[common.GenerateTriggerUIDLabel])
				value, _, _ := unstructured.NestedString(reverted.Object, "data", "ca.crt")
				assert.Equal(t, "v2", value)
				if serverSideApply {
					assert.Equal(t, []string{"ConfigMap/b-target/ca"}, mc.applied)
					assert.Empty(t, mc.updated)
				} else {
					assert.Equal(t, []string{"ConfigMap/b-target"}, mc.updated)
					assert.Empty(t, mc.applied)
					assert.Equal(t, "900", reverted.GetResourceVersion(), "the revert carries the live resourceVersion")
				}
			})
		})
	}
}

func TestWatchManager_WatchedSourcesLifecycleAndEvents(t *testing.T) {
	t.Parallel()

	secretGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	nsKey := sourceWatchKey{GVR: secretGVR, Namespace: "source-ns"}
	triggerA := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "target-ns-1", UID: "uid-ns-1"}
	triggerB := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "target-ns-2", UID: "uid-ns-2"}

	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		secretGVR: "SecretList",
	})
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR}))

	wm := NewWatchManager(logging.WithName("test"), fakeClient)
	wm.sourceRetryInterval = 10 * time.Millisecond
	t.Cleanup(wm.Shutdown)

	var (
		mu       sync.Mutex
		requeued map[string][]kyverno.ResourceSpec
	)
	wm.SetRequeueTriggerFunc(func(_ context.Context, policyKey string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
		mu.Lock()
		defer mu.Unlock()
		if requeued == nil {
			requeued = map[string][]kyverno.ResourceSpec{}
		}
		requeued[policyKey] = append(requeued[policyKey], triggers...)
		return nil, nil
	})
	takeRequeued := func() map[string][]kyverno.ResourceSpec {
		mu.Lock()
		defer mu.Unlock()
		out := requeued
		requeued = nil
		return out
	}

	// Register triggerA with BOTH a named Get and a labeled List on the same GVR/namespace:
	// a single Added event matching both must enqueue triggerA at most once (deduplicated),
	// and a later List selector exit must NOT be hidden by the still-matching named Get.
	require.NoError(t, wm.SyncSourceWatchers("combo-pol", &triggerA, []libs.WatchedSource{
		{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "source-secret",
			Found:     false,
		},
		{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Selector:  map[string]string{"sync": "true"},
			Found:     false,
		},
	}))
	require.NoError(t, wm.SyncSourceWatchers("list-pol", &triggerB, []libs.WatchedSource{{
		GVR:       secretGVR,
		Namespace: "source-ns",
		Selector:  map[string]string{"sync": "true"},
		Found:     false,
	}}))

	wm.lock.Lock()
	assert.Equal(t, 2, wm.sourceRefCount[nsKey], "one namespace-scoped source ref per policy")
	sw := wm.sourceWatchers[nsKey]
	wm.lock.Unlock()
	require.NotNil(t, sw)

	// Kyverno-managed downstream objects must never fire source requeue on handleSourceAdd.
	kyvernoManaged := makeUnstructured("1", "", "v1", "Secret", "source-secret", "source-ns", "uid-kyverno", map[string]string{
		kyverno.LabelAppManagedBy: kyverno.ValueKyvernoApp,
		"sync":                    "true",
	})
	wm.handleSourceAdd(sw, nsKey, kyvernoManaged)
	assert.Empty(t, takeRequeued())

	// Adding source-secret WITH sync=true matches both WatchedSources of combo-pol,
	// yet combo-pol must receive triggerA only ONCE (no duplicate RuleContexts).
	srcBoth := makeUnstructured("2", "", "v1", "Secret", "source-secret", "source-ns", "uid-src-1", map[string]string{
		"sync": "true",
	})
	wm.handleSourceAdd(sw, nsKey, srcBoth)
	got := takeRequeued()
	require.Len(t, got, 2)
	assert.Equal(t, []kyverno.ResourceSpec{triggerA}, got["combo-pol"], "must deduplicate trigger across multiple matching selectors")
	assert.Equal(t, []kyverno.ResourceSpec{triggerB}, got["list-pol"])

	// Removing sync=true from source-secret exits the List selector while the named Get still matches:
	// BOTH combo-pol and list-pol must be requeued (matching Get must NOT hide List selector exit).
	srcLostLabel := makeUnstructured("3", "", "v1", "Secret", "source-secret", "source-ns", "uid-src-1", map[string]string{})
	wm.handleSourceUpdate(sw, nsKey, srcLostLabel)
	got = takeRequeued()
	require.Len(t, got, 2)
	assert.Equal(t, []kyverno.ResourceSpec{triggerA}, got["combo-pol"])
	assert.Equal(t, []kyverno.ResourceSpec{triggerB}, got["list-pol"])

	// Re-adding sync=true enters the List selector again and requeues both policies.
	srcRegainedLabel := makeUnstructured("4", "", "v1", "Secret", "source-secret", "source-ns", "uid-src-1", map[string]string{
		"sync": "true",
	})
	wm.handleSourceUpdate(sw, nsKey, srcRegainedLabel)
	got = takeRequeued()
	require.Len(t, got, 2)

	// DeleteDownstreams keeps triggerA's source registration intact (for non-matching re-evaluations),
	// whereas RemoveTriggerSources drops triggerA's source ref while list-pol keeps the watcher running.
	wm.DeleteDownstreams("combo-pol", &triggerA)
	wm.lock.Lock()
	assert.Equal(t, 2, wm.sourceRefCount[nsKey], "DeleteDownstreams must retain source registrations")
	wm.lock.Unlock()

	wm.RemoveTriggerSources("combo-pol", &triggerA)
	wm.lock.Lock()
	assert.Equal(t, 1, wm.sourceRefCount[nsKey])
	wm.lock.Unlock()
	assert.False(t, sw.isStopped())

	// Removing list-pol releases the final ref and stops the namespace-scoped source watcher.
	wm.RemoveWatchersForPolicy("list-pol", true)
	wm.lock.Lock()
	assert.Zero(t, wm.sourceRefCount[nsKey])
	wm.lock.Unlock()
	assert.True(t, sw.isStopped())
}

func TestWatchManager_SourceEdgeCasesAndSelfHealing(t *testing.T) {
	t.Parallel()

	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

	t.Run("shared watcher catch-up and stale-RV catch-up fire outside lock", func(t *testing.T) {
		t.Parallel()
		existingSec := makeUnstructured("15", "", "v1", "Secret", "already-created", "source-ns", "uid-s1", nil)
		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
		}, existingSec)
		require.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR}))

		wm := NewWatchManager(logging.WithName("test"), fakeClient)
		t.Cleanup(wm.Shutdown)

		var (
			mu   sync.Mutex
			hits []types.UID
		)
		wm.SetRequeueTriggerFunc(func(_ context.Context, _ string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			mu.Lock()
			defer mu.Unlock()
			for _, tr := range triggers {
				hits = append(hits, tr.UID)
			}
			return nil, nil
		})

		// Trigger 1 starts the source watcher on source-ns/secrets.
		tr1 := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-1", UID: "uid-1"}
		require.NoError(t, wm.SyncSourceWatchers("pol-a", &tr1, []libs.WatchedSource{{
			GVR:             secretGVR,
			Namespace:       "source-ns",
			Name:            "already-created",
			Found:           true,
			ResourceVersion: "15",
		}}))
		mu.Lock()
		assert.Empty(t, hits, "matching RV 15 needs no catch-up requeue")
		mu.Unlock()

		// Trigger 2 shares the ALREADY-running watcher, observed Found=false before creation -> must catch up!
		tr2 := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-2", UID: "uid-2"}
		require.NoError(t, wm.SyncSourceWatchers("pol-b", &tr2, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "already-created",
			Found:     false,
		}}))
		mu.Lock()
		assert.Equal(t, []types.UID{"uid-2"}, hits, "shared watcher must still catch up missing observation")
		hits = nil
		mu.Unlock()

		// Trigger 3 observed Found=true at stale RV "10", while live object is at RV "15" -> must catch up!
		tr3 := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-3", UID: "uid-3"}
		require.NoError(t, wm.SyncSourceWatchers("pol-c", &tr3, []libs.WatchedSource{{
			GVR:             secretGVR,
			Namespace:       "source-ns",
			Name:            "already-created",
			Found:           true,
			ResourceVersion: "10",
		}}))
		mu.Lock()
		assert.Equal(t, []types.UID{"uid-3"}, hits, "stale RV observation must trigger catch-up requeue")
		mu.Unlock()
	})

	t.Run("failed initial LIST does not fall back to RV 1 and rolls back transactionally", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		dynFake := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
			cmGVR:     "ConfigMapList",
		})
		dynFake.PrependReactor("list", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("apiserver unavailable")
		})
		disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR, cmGVR})
		client := dclient.NewFakeClientWithDisco(dynFake, nil, disco)

		wm := NewWatchManager(logging.WithName("test"), client)
		t.Cleanup(wm.Shutdown)

		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-1", UID: "uid-1"}
		require.NoError(t, wm.SyncSourceWatchers("pol-tx", &tr, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "sec-a",
		}}))

		// Attempt to switch pol-tx from Secret (valid) to ConfigMap (LIST fails):
		// must return an error, register no ConfigMap watcher, and preserve Secret registration!
		err := wm.SyncSourceWatchers("pol-tx", &tr, []libs.WatchedSource{{
			GVR:       cmGVR,
			Namespace: "source-ns",
			Name:      "cm-b",
		}})
		require.Error(t, err)

		wm.lock.Lock()
		secRefs := wm.sourceRefCount[sourceWatchKey{GVR: secretGVR, Namespace: "source-ns"}]
		cmRefs := wm.sourceRefCount[sourceWatchKey{GVR: cmGVR, Namespace: "source-ns"}]
		keptSources := append([]libs.WatchedSource(nil), wm.watchedSources["pol-tx"]["uid-1"].sources...)
		wm.lock.Unlock()

		assert.Equal(t, 1, secRefs)
		assert.Zero(t, cmRefs)
		require.Len(t, keptSources, 1)
		assert.Equal(t, secretGVR, keptSources[0].GVR)
	})

	t.Run("stale eval token does not overwrite newer source set and deselected source update skips clone copy", func(t *testing.T) {
		t.Parallel()
		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
		})
		require.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR}))

		wm := NewWatchManager(logging.WithName("test"), fakeClient)
		t.Cleanup(wm.Shutdown)

		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-1", UID: "uid-1"}
		tokOlder := wm.NextSourceEvalToken("pol-seq", tr.UID)
		tokNewer := wm.NextSourceEvalToken("pol-seq", tr.UID)

		// Newer evaluation commits first with sec-new.
		require.NoError(t, wm.SyncSourceWatchersWithToken("pol-seq", &tr, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "sec-new",
		}}, tokNewer))

		// Older evaluation arriving later must NOT overwrite sec-new with sec-stale.
		require.NoError(t, wm.SyncSourceWatchersWithToken("pol-seq", &tr, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "sec-stale",
		}}, tokOlder))

		wm.lock.Lock()
		committed := append([]libs.WatchedSource(nil), wm.watchedSources["pol-seq"][tr.UID].sources...)
		wm.lock.Unlock()
		require.Len(t, committed, 1)
		assert.Equal(t, "sec-new", committed[0].Name)

		// Verify handleUpdateFromWatcher skips propagating a source revision that lost its List selector label.
		clonedDownstream := makeUnstructured("4", "", "v1", "Secret", "sec-list", "target-ns", "uid-down", map[string]string{
			kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
			common.GeneratePolicyLabel:      "pol-list",
			common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
			common.GenerateTriggerUIDLabel:  string(tr.UID),
			common.GenerateSourceUIDLabel:   "uid-src-list",
		})
		mc := &MockClient{listItems: []unstructured.Unstructured{*clonedDownstream}}
		dw := &watcher{metadataCache: map[types.UID]Resource{
			clonedDownstream.GetUID(): {
				Name:      clonedDownstream.GetName(),
				Namespace: clonedDownstream.GetNamespace(),
				Labels:    clonedDownstream.GetLabels(),
				Hash:      reportutils.CalculateResourceHash(*clonedDownstream),
				Data:      clonedDownstream,
				PolicyKey: "pol-list",
			},
		}}
		wm2 := &WatchManager{
			log:             logging.WithName("test"),
			client:          mc,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{secretGVR: dw},
			watchedSources: map[string]map[types.UID]triggerWatchedSources{
				"pol-list": {
					tr.UID: {
						trigger:             tr,
						complete:            true,
						allowDirectClone:    true,
						expectedDownstreams: 1,
						sources: []libs.WatchedSource{{
							GVR:       secretGVR,
							Namespace: "source-ns",
							Selector:  map[string]string{"sync": "true"},
							Found:     true,
							ItemRVs:   map[types.UID]string{"uid-src-list": "1"},
						}},
					},
				},
			},
		}
		deselectedSrc := makeUnstructured("5", "", "v1", "Secret", "sec-list", "source-ns", "uid-src-list", map[string]string{})
		wm2.handleUpdateFromWatcher(dw, deselectedSrc, secretGVR)
		assert.Empty(t, mc.updated, "must not copy deselected source data onto downstream before cleanup")

		// Shutdown must prevent new downstream watch registrations (#10).
		wm2.Shutdown()
		require.NoError(t, wm2.SyncWatchers("pol-list", &tr, []*unstructured.Unstructured{clonedDownstream}, false))
		wm2.lock.Lock()
		emptyAfterShutdown := len(wm2.dynamicWatchers) == 0 && len(wm2.policyRefs) == 0
		wm2.lock.Unlock()
		assert.True(t, emptyAfterShutdown)
	})

	t.Run("closed source watch stream self-heals and retries unsubmitted requeues", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		dynFake := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
		})
		var (
			watchMu    sync.Mutex
			watches    []*watch.RaceFreeFakeWatcher
			watchCalls atomic.Int32
		)
		dynFake.PrependWatchReactor("secrets", func(action ktesting.Action) (bool, watch.Interface, error) {
			// Verify namespace-local watch scoping (Thread #8)!
			assert.Equal(t, "source-ns", action.GetNamespace())
			fw := watch.NewRaceFreeFake()
			watchMu.Lock()
			watches = append(watches, fw)
			watchMu.Unlock()
			watchCalls.Add(1)
			return true, fw, nil
		})
		disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR})
		client := dclient.NewFakeClientWithDisco(dynFake, nil, disco)

		wm := NewWatchManager(logging.WithName("test"), client)
		wm.sourceRetryInterval = 10 * time.Millisecond
		t.Cleanup(wm.Shutdown)

		var requeueCalls atomic.Int32
		wm.SetRequeueTriggerFunc(func(_ context.Context, _ string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			n := requeueCalls.Add(1)
			if n == 1 {
				// Simulate transient creation failure: return triggers as unsubmitted for backoff retry!
				return triggers, errors.New("transient create failure")
			}
			return nil, nil
		})

		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-1", UID: "uid-1"}
		require.NoError(t, wm.SyncSourceWatchers("pol-heal", &tr, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "rotated-sec",
			Found:     false,
		}}))
		require.Eventually(t, func() bool { return watchCalls.Load() >= 1 }, time.Second, 5*time.Millisecond)

		// Send Gone error to force RetryWatcher to close its ResultChan, simulating an expired RV.
		watchMu.Lock()
		firstWatch := watches[0]
		watchMu.Unlock()
		firstWatch.Error(&metav1.Status{Reason: metav1.StatusReasonExpired, Code: 410})
		firstWatch.Stop()

		// Wait for runSourceWatcher -> reconnectSourceWatcher to establish a fresh watch!
		require.Eventually(t, func() bool { return watchCalls.Load() >= 2 }, 2*time.Second, 10*time.Millisecond)

		// Deliver Added on the reconnected watch -> attempt 1 fails -> backoff retry succeeds on attempt 2!
		watchMu.Lock()
		reconnectedWatch := watches[len(watches)-1]
		watchMu.Unlock()
		reconnectedWatch.Add(makeUnstructured("20", "", "v1", "Secret", "rotated-sec", "source-ns", "uid-rot", nil))

		require.Eventually(t, func() bool { return requeueCalls.Load() >= 2 }, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("retired downstream watcher event is dropped and empty cache skips ListResource", func(t *testing.T) {
		t.Parallel()
		listCalled := false
		mc := &MockClient{listItems: nil}
		counting := &listCountingClient{MockClient: mc, onList: func() { listCalled = true }}

		retired := &watcher{metadataCache: map[types.UID]Resource{}}
		replacement := &watcher{metadataCache: map[types.UID]Resource{}}
		wm := &WatchManager{
			log:    logging.WithName("test"),
			client: counting,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				secretGVR: replacement,
			},
		}

		src := makeUnstructured("5", "", "v1", "Secret", "sec", "ns", "uid-src", nil)
		// 1. Event from retired watcher must be ignored even if replacement had cached clones.
		replacement.metadataCache["uid-clone"] = Resource{Name: "clone", Namespace: "target"}
		wm.handleUpdateFromWatcher(retired, src, secretGVR)
		assert.False(t, listCalled, "retired watcher event must be dropped before ListResource")

		// 2. Active watcher with empty metadataCache must skip ListResource completely.
		replacement.metadataCache = map[types.UID]Resource{}
		wm.handleUpdateFromWatcher(replacement, src, secretGVR)
		assert.False(t, listCalled, "empty metadataCache must skip ListResource")
	})

	t.Run("downstream fast path requires live watcher and complete desired clone set", func(t *testing.T) {
		t.Parallel()
		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "target-ns", UID: "uid-tr-1"}
		key := sourceWatchKey{GVR: secretGVR, Namespace: "source-ns"}
		srcSpec := libs.WatchedSource{
			GVR:             secretGVR,
			Namespace:       "source-ns",
			Name:            "sec-1",
			Found:           true,
			UID:             "uid-sec-1",
			ResourceVersion: "10",
		}
		cloneObj := makeUnstructured("1", "", "v1", "Secret", "sec-1", "target-ns", "uid-clone-1", map[string]string{
			kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
			common.GenerateTriggerUIDLabel:  string(tr.UID),
			common.GenerateSourceUIDLabel:   "uid-sec-1",
			common.GeneratePolicyLabel:      "pol-fast",
			common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
		})
		cloneRes := Resource{
			Name:      "sec-1",
			Namespace: "target-ns",
			PolicyKey: "pol-fast",
			Hash:      "hash-v1",
			Labels:    cloneObj.GetLabels(),
			Data:      cloneObj,
		}

		makeSetup := func(dwWatcher watch.Interface, expectedDownstreams int, liveUID types.UID) (*WatchManager, *sourceWatcher, *atomic.Int32) {
			var requeues atomic.Int32
			sw := &sourceWatcher{
				lastObjects: map[types.UID]sourceObjState{
					"uid-sec-1": {name: "sec-1", namespace: "source-ns", resourceVersion: "10"},
				},
			}
			mc := &MockClient{
				getFn: func(_ context.Context, _, _, namespace, name string) (*unstructured.Unstructured, error) {
					if liveUID != "" && namespace == "target-ns" && name == "sec-1" {
						cp := cloneObj.DeepCopy()
						cp.SetUID(liveUID)
						return cp, nil
					}
					return nil, apierrors.NewNotFound(secretGVR.GroupResource(), name)
				},
			}
			wm := &WatchManager{
				log:    logging.WithName("test"),
				client: mc,
				sourceWatchers: map[sourceWatchKey]*sourceWatcher{
					key: sw,
				},
				watchedSources: map[string]map[types.UID]triggerWatchedSources{
					"pol-fast": {
						tr.UID: {
							trigger:             tr,
							sources:             []libs.WatchedSource{srcSpec},
							commitSeq:           1,
							complete:            true,
							allowDirectClone:    true,
							expectedDownstreams: expectedDownstreams,
						},
					},
				},
				policyRefs: map[string][]schema.GroupVersionResource{
					"pol-fast": {secretGVR},
				},
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{
					secretGVR: {
						watcher: dwWatcher,
						metadataCache: map[types.UID]Resource{
							"uid-clone-1": cloneRes,
						},
					},
				},
				requeueTriggers: func(_ context.Context, _ string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
					requeues.Add(int32(len(triggers)))
					return nil, nil
				},
			}
			t.Cleanup(wm.Shutdown)
			return wm, sw, &requeues
		}

		updatedSrc := makeUnstructured("11", "", "v1", "Secret", "sec-1", "source-ns", "uid-sec-1", nil)

		// Case 1: Cached clone whose downstream watcher is nil MUST requeue the trigger.
		wmNil, swNil, reqNil := makeSetup(nil, 1, "uid-clone-1")
		wmNil.handleSourceUpdate(swNil, key, updatedSrc)
		assert.Equal(t, int32(1), reqNil.Load(), "stopped downstream watcher (nil) must requeue trigger on source RV update")

		// Case 2: Live downstream watcher with complete live desired clone set (matching UID) expects NO requeue.
		wmLive, swLive, reqLive := makeSetup(watch.MockWatcher{StopFunc: func() {}}, 1, "uid-clone-1")
		wmLive.handleSourceUpdate(swLive, key, updatedSrc)
		assert.Zero(t, reqLive.Load(), "live downstream watcher with complete live clone set must skip duplicate requeue")

		// Case 3: Live downstream watcher with missing sibling target (expected 2, cached 1) MUST requeue.
		wmPartial, swPartial, reqPartial := makeSetup(watch.MockWatcher{StopFunc: func() {}}, 2, "uid-clone-1")
		wmPartial.handleSourceUpdate(swPartial, key, updatedSrc)
		assert.Equal(t, int32(1), reqPartial.Load(), "incomplete cached downstream set must requeue trigger so missing target is recreated")

		// Case 4: Live downstream watcher where cached clone was deleted ahead of its watch MUST requeue.
		wmDeletedLive, swDeletedLive, reqDeletedLive := makeSetup(watch.MockWatcher{StopFunc: func() {}}, 1, "")
		wmDeletedLive.handleSourceUpdate(swDeletedLive, key, updatedSrc)
		assert.Equal(t, int32(1), reqDeletedLive.Load(), "stale cache entry whose live clone is already gone must requeue trigger")

		// Case 5: Same-name replacement in target namespace with a DIFFERENT UID MUST requeue!
		wmReplacedUID, swReplacedUID, reqReplacedUID := makeSetup(watch.MockWatcher{StopFunc: func() {}}, 1, "uid-clone-replaced")
		wmReplacedUID.handleSourceUpdate(swReplacedUID, key, updatedSrc)
		assert.Equal(t, int32(1), reqReplacedUID.Load(), "same-name target with mismatched UID must requeue trigger")

		// Case 6: Policy where allowDirectClone is false (e.g. matchConditions or expressions inspect source content) MUST requeue!
		wmNonPure, swNonPure, reqNonPure := makeSetup(watch.MockWatcher{StopFunc: func() {}}, 1, "uid-clone-1")
		entryNonPure := wmNonPure.watchedSources["pol-fast"][tr.UID]
		entryNonPure.allowDirectClone = false
		wmNonPure.watchedSources["pol-fast"][tr.UID] = entryNonPure
		wmNonPure.handleSourceUpdate(swNonPure, key, updatedSrc)
		assert.Equal(t, int32(1), reqNonPure.Load(), "non-pure clone policy must requeue trigger on source update")
	})

	t.Run("multi-list selectors authorize direct clone update via selecting dependency provenance", func(t *testing.T) {
		t.Parallel()
		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "target-ns", UID: "uid-tr-multi"}
		prodClone := makeUnstructured("20", "", "v1", "Secret", "prod-sec", "target-ns", "uid-clone-prod", map[string]string{
			kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
			common.GenerateTriggerUIDLabel:  string(tr.UID),
			common.GenerateSourceUIDLabel:   "uid-src-prod",
			common.GeneratePolicyLabel:      "pol-dual-list",
			common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
		})
		var updatedData string
		mc := &MockClient{
			listItems: []unstructured.Unstructured{*prodClone},
			updateFn: func(obj interface{}) {
				u := obj.(*unstructured.Unstructured)
				val, _, _ := unstructured.NestedString(u.Object, "data", "token")
				updatedData = val
			},
		}
		dw := &watcher{
			watcher: watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{
				prodClone.GetUID(): {
					Name:      prodClone.GetName(),
					Namespace: prodClone.GetNamespace(),
					PolicyKey: "pol-dual-list",
					Hash:      "hash-prod-v1",
					Labels:    prodClone.GetLabels(),
					Data:      prodClone,
				},
			},
		}
		var fallbackRequeues atomic.Int32
		wm := &WatchManager{
			log:    logging.WithName("test"),
			client: mc,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				secretGVR: dw,
			},
			policyRefs: map[string][]schema.GroupVersionResource{
				"pol-dual-list": {secretGVR},
			},
			watchedSources: map[string]map[types.UID]triggerWatchedSources{
				"pol-dual-list": {
					tr.UID: {
						trigger:             tr,
						commitSeq:           1,
						complete:            true,
						allowDirectClone:    true,
						expectedDownstreams: 1,
						sources: []libs.WatchedSource{
							{
								GVR:       secretGVR,
								Namespace: "source-ns",
								Selector:  map[string]string{"env": "prod"},
								Found:     true,
								ItemRVs:   map[types.UID]string{"uid-src-prod": "1"},
							},
							{
								GVR:       secretGVR,
								Namespace: "source-ns",
								Selector:  map[string]string{"env": "dev"},
								Found:     false,
							},
						},
					},
				},
			},
			requeueTriggers: func(_ context.Context, _ string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
				fallbackRequeues.Add(int32(len(triggers)))
				return nil, nil
			},
		}
		t.Cleanup(wm.Shutdown)

		prodUpdated := makeUnstructured("2", "", "v1", "Secret", "prod-sec", "source-ns", "uid-src-prod", map[string]string{"env": "prod"})
		require.NoError(t, unstructured.SetNestedField(prodUpdated.Object, "bmV3LXRva2Vu", "data", "token"))

		// Unrelated env=dev selector must NOT block direct propagation of env=prod clone!
		wm.handleUpdateFromWatcher(dw, prodUpdated, secretGVR)
		assert.Equal(t, "bmV3LXRva2Vu", updatedData, "selecting dependency must authorize direct clone update despite unrelated selector")
		assert.Zero(t, fallbackRequeues.Load())

		// If provenance is unavailable (ItemRVs nil, complete true) and no sourceWatcher is live, handleUpdateFromWatcher must requeue rather than drop!
		updatedData = ""
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:          tr,
			commitSeq:        2,
			complete:         true,
			allowDirectClone: true,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Selector: map[string]string{"env": "prod"}, Found: true},
				{GVR: secretGVR, Namespace: "source-ns", Selector: map[string]string{"env": "dev"}, Found: true},
			},
		}
		wm.handleUpdateFromWatcher(dw, prodUpdated, secretGVR)
		assert.Empty(t, updatedData)
		assert.Equal(t, int32(1), fallbackRequeues.Load(), "missing provenance with mixed selectors must re-evaluate trigger")

		// Partial evaluation (complete == false) where a named Get still carries the UID after the Secret exited
		// the List selector must NOT authorize copying excluded Secret data; it must re-evaluate the trigger!
		deselectedSecret := makeUnstructured("3", "", "v1", "Secret", "prod-sec", "source-ns", "uid-src-prod", map[string]string{})
		require.NoError(t, unstructured.SetNestedField(deselectedSecret.Object, "Zm9yYmlkZGVu", "data", "token"))
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:   tr,
			commitSeq: 3,
			complete:  false,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Name: "prod-sec", Found: true, UID: "uid-src-prod"},
				{GVR: secretGVR, Namespace: "source-ns", Selector: map[string]string{"env": "prod"}, Found: false},
			},
		}
		wm.handleUpdateFromWatcher(dw, deselectedSecret, secretGVR)
		assert.Empty(t, updatedData, "partial evaluation named Get must never authorize copying deselected clone data")
		assert.Equal(t, int32(2), fallbackRequeues.Load(), "partial evaluation entry must re-evaluate trigger")

		// Even on a complete evaluation with allowDirectClone=true, a named Get MUST NOT mask a non-matching sibling List selector!
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:             tr,
			commitSeq:           4,
			complete:            true,
			allowDirectClone:    true,
			expectedDownstreams: 1,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Name: "prod-sec", Found: true, UID: "uid-src-prod"},
				{GVR: secretGVR, Namespace: "source-ns", Selector: map[string]string{"env": "prod"}, Found: true},
			},
		}
		wm.handleUpdateFromWatcher(dw, deselectedSecret, secretGVR)
		assert.Empty(t, updatedData, "matching named Get must not mask non-matching sibling List selector")
		assert.Equal(t, int32(3), fallbackRequeues.Load(), "deselected sibling List selector must re-evaluate trigger")

		// Non-pure clone entry (allowDirectClone == false) must reject direct copy and requeue when no live sourceWatcher exists!
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:             tr,
			commitSeq:           5,
			complete:            true,
			allowDirectClone:    false,
			expectedDownstreams: 1,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Selector: map[string]string{"env": "prod"}, Found: true, ItemRVs: map[types.UID]string{"uid-src-prod": "1"}},
			},
		}
		wm.handleUpdateFromWatcher(dw, prodUpdated, secretGVR)
		assert.Empty(t, updatedData, "allowDirectClone=false must block direct clone propagation")
		assert.Equal(t, int32(4), fallbackRequeues.Load(), "allowDirectClone=false without live sourceWatcher must requeue trigger")

		// Downstream ListResource error in handleUpdateFromWatcher must requeue the affected trigger so clones do not stay stale!
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:             tr,
			commitSeq:           6,
			complete:            true,
			allowDirectClone:    true,
			expectedDownstreams: 1,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Selector: map[string]string{"env": "prod"}, Found: true, ItemRVs: map[types.UID]string{"uid-src-prod": "1"}},
			},
		}
		mc.err = errors.New("simulated downstream list failure")
		wm.handleUpdateFromWatcher(dw, prodUpdated, secretGVR)
		assert.Equal(t, int32(5), fallbackRequeues.Load(), "failed downstream ListResource must requeue trigger")
		mc.err = nil

		// Downstream LIST succeeds but propagateToDownstream (UpdateResource) fails -> must requeue affected trigger and leave cache hash unchanged!
		priorHash := dw.metadataCache[prodClone.GetUID()].Hash
		failUpdateClient := &failingUpdateClient{MockClient: mc}
		wm.client = failUpdateClient
		wm.handleUpdateFromWatcher(dw, prodUpdated, secretGVR)
		assert.Equal(t, int32(6), fallbackRequeues.Load(), "failed downstream propagation must requeue affected trigger")
		assert.Equal(t, priorHash, dw.metadataCache[prodClone.GetUID()].Hash, "failed propagation must leave cached hash unchanged")
		wm.client = mc

		// Cross-GVR cached clone cleanup across reconnect, handleSourceDelete, and named-source catch-up (including DeleteResource failure path and policy scoping)!
		cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		makeCrossCloneRes := func(policyKey, name string, cloneUID, triggerUID, sourceUID types.UID) (*unstructured.Unstructured, Resource) {
			clone := makeUnstructured("30", "", "v1", "ConfigMap", name, "target-ns", cloneUID, map[string]string{
				kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
				common.GenerateTriggerUIDLabel:  string(triggerUID),
				common.GenerateSourceUIDLabel:   string(sourceUID),
				common.GeneratePolicyLabel:      policyKey,
				common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
			})
			return clone, Resource{
				Name:      clone.GetName(),
				Namespace: clone.GetNamespace(),
				PolicyKey: policyKey,
				Hash:      "hash-cm",
				Labels:    clone.GetLabels(),
				Data:      clone,
			}
		}

		// 1. Reconnect cleanup: failure path retains cached clone when DeleteResource errors, retries with backoff + UID precondition without restoring snapshot or sending another source event, and leaves unrelated policy clones untouched!
		wm.sourceRetryInterval = 10 * time.Millisecond
		crossClone, crossRes := makeCrossCloneRes("pol-dual-list", "derived-cm", "uid-cross-cm", tr.UID, "uid-vanished-sec")
		unrelatedClone, unrelatedRes := makeCrossCloneRes("unrelated-pol", "unrelated-cm", "uid-unrelated-cm", "uid-other-tr", "uid-unrelated-sec")
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:   tr,
			commitSeq: 7,
			complete:  true,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Name: "vanished", Found: true, UID: "uid-vanished-sec"},
			},
		}
		wm.dynamicWatchers[cmGVR] = &watcher{
			watcher: watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{
				crossClone.GetUID():     crossRes,
				unrelatedClone.GetUID(): unrelatedRes,
			},
		}
		reconKey := sourceWatchKey{GVR: secretGVR, Namespace: "source-ns"}
		reconSW := &sourceWatcher{
			lastObjects: map[types.UID]sourceObjState{
				"uid-vanished-sec":  {name: "vanished", namespace: "source-ns", resourceVersion: "9"},
				"uid-unrelated-sec": {name: "unrelated-sec", namespace: "source-ns", resourceVersion: "9"},
			},
		}
		wm.sourceWatchers = map[sourceWatchKey]*sourceWatcher{reconKey: reconSW}
		var (
			failReconnectDel atomic.Bool
			retryDelMu       sync.Mutex
			retriedDeleted   []string
			retriedUID       types.UID
		)
		failReconnectDel.Store(true)
		mc.deleteFn = func(_ context.Context, _, kind, namespace, name string, _ bool, options metav1.DeleteOptions) error {
			if failReconnectDel.Load() {
				return errors.New("simulated delete failure")
			}
			retryDelMu.Lock()
			retriedDeleted = append(retriedDeleted, fmt.Sprintf("%s/%s/%s", kind, namespace, name))
			if options.Preconditions != nil && options.Preconditions.UID != nil {
				retriedUID = *options.Preconditions.UID
			}
			retryDelMu.Unlock()
			return nil
		}
		wm.reconcileSourceStateAfterReconnect(reconSW, reconKey, map[types.UID]sourceObjState{})
		wm.lock.Lock()
		_, retainedOnDeleteErr := wm.dynamicWatchers[cmGVR].metadataCache[crossClone.GetUID()]
		wm.lock.Unlock()
		assert.True(t, retainedOnDeleteErr, "failed DeleteResource must retain cached clone for retry")

		// Recover WITHOUT restoring reconSW.lastObjects and WITHOUT sending another source event!
		failReconnectDel.Store(false)
		require.Eventually(t, func() bool {
			wm.lock.Lock()
			_, stillInCache := wm.dynamicWatchers[cmGVR].metadataCache[crossClone.GetUID()]
			pendingCount := len(wm.pendingCloneDeletes)
			wm.lock.Unlock()
			return !stillInCache && pendingCount == 0
		}, time.Second, 5*time.Millisecond, "pending clone delete must retry and clear after transient API failure")
		retryDelMu.Lock()
		assert.Contains(t, retriedDeleted, "ConfigMap/target-ns/derived-cm")
		assert.Equal(t, crossClone.GetUID(), retriedUID, "retry delete must preserve UID precondition")
		assert.NotContains(t, retriedDeleted, "ConfigMap/target-ns/unrelated-cm", "unwatched Secret disappearing from namespace LIST must not delete another policy's clone")
		retryDelMu.Unlock()
		wm.lock.Lock()
		_, unrelatedStillCached := wm.dynamicWatchers[cmGVR].metadataCache[unrelatedClone.GetUID()]
		wm.lock.Unlock()
		assert.True(t, unrelatedStillCached)
		mc.deleteFn = nil

		// 2. handleSourceDelete cleanup: requeues trigger if fast-path delete fails transiently, and deletes only matched watchedSources!
		delSecClone := makeUnstructured("31", "", "v1", "Secret", "del-sec-clone", "target-ns", "uid-del-sec-clone", map[string]string{
			kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
			common.GenerateTriggerUIDLabel:  string(tr.UID),
			common.GenerateSourceUIDLabel:   "uid-fast-del-sec",
			common.GeneratePolicyLabel:      "pol-dual-list",
			common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
		})
		dw.metadataCache[delSecClone.GetUID()] = Resource{
			Name:      delSecClone.GetName(),
			Namespace: delSecClone.GetNamespace(),
			PolicyKey: "pol-dual-list",
			Hash:      "hash-del-sec",
			Labels:    delSecClone.GetLabels(),
			Data:      delSecClone,
		}
		delete(dw.metadataCache, prodClone.GetUID())
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:             tr,
			commitSeq:           8,
			complete:            true,
			allowDirectClone:    true,
			expectedDownstreams: 1,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Name: "fast-del-sec", Found: true, UID: "uid-fast-del-sec"},
			},
		}
		requeuesBeforeFastFail := fallbackRequeues.Load()
		var failFastDel atomic.Bool
		failFastDel.Store(true)
		mc.deleteFn = func(_ context.Context, _, _, _, _ string, _ bool, _ metav1.DeleteOptions) error {
			if failFastDel.Load() {
				return errors.New("simulated fast-path delete failure")
			}
			return nil
		}
		wm.handleSourceDelete(reconSW, reconKey, makeUnstructured("10", "", "v1", "Secret", "fast-del-sec", "source-ns", "uid-fast-del-sec", nil))
		assert.Equal(t, requeuesBeforeFastFail+1, fallbackRequeues.Load(), "failed fast-path clone deletion must not suppress trigger requeue")
		failFastDel.Store(false)
		require.Eventually(t, func() bool {
			wm.lock.Lock()
			_, stillCachedFast := dw.metadataCache[delSecClone.GetUID()]
			wm.lock.Unlock()
			return !stillCachedFast
		}, time.Second, 5*time.Millisecond)
		mc.deleteFn = nil

		delClone, delRes := makeCrossCloneRes("pol-dual-list", "derived-cm", "uid-cross-cm", tr.UID, "uid-deleted-sec")
		wm.watchedSources["pol-dual-list"][tr.UID] = triggerWatchedSources{
			trigger:   tr,
			commitSeq: 9,
			complete:  true,
			sources: []libs.WatchedSource{
				{GVR: secretGVR, Namespace: "source-ns", Name: "deleted-sec", Found: true, UID: "uid-deleted-sec"},
			},
		}
		wm.dynamicWatchers[cmGVR].metadataCache[delClone.GetUID()] = delRes
		mc.deleted = nil
		wm.handleSourceDelete(reconSW, reconKey, makeUnstructured("10", "", "v1", "Secret", "unrelated-sec", "source-ns", "uid-unrelated-sec", nil))
		assert.Empty(t, mc.deleted, "handleSourceDelete for unwatched Secret must not delete another policy's clone")

		deletedSrcObj := makeUnstructured("10", "", "v1", "Secret", "deleted-sec", "source-ns", "uid-deleted-sec", nil)
		wm.handleSourceDelete(reconSW, reconKey, deletedSrcObj)
		assert.Contains(t, mc.deleted, "ConfigMap/target-ns/derived-cm", "handleSourceDelete must delete cross-GVR cached clone")
		_, stillCachedAfterDel := wm.dynamicWatchers[cmGVR].metadataCache[delClone.GetUID()]
		assert.False(t, stillCachedAfterDel)

		// 3. sourceChangedSinceObservationForTrigger catch-up cleanup: transient GET error retains clone; NotFound deletes only matching (policyKey, triggerUID) clone and tests each filter independently!
		catchScheme := runtime.NewScheme()
		catchDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(catchScheme, map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
		})
		var failCatchGet atomic.Bool
		failCatchGet.Store(true)
		catchDyn.PrependReactor("get", "secrets", func(_ ktesting.Action) (bool, runtime.Object, error) {
			if failCatchGet.Load() {
				return true, nil, errors.New("transient apiserver get error")
			}
			return false, nil, nil
		})
		mc.deleted = nil
		wm.client = &dynBackedMockClient{MockClient: mc, dyn: catchDyn}
		catchClone, catchRes := makeCrossCloneRes("pol-dual-list", "derived-cm", "uid-cross-cm", tr.UID, "uid-catchup-sec")
		samePolOtherTrClone, samePolOtherTrRes := makeCrossCloneRes("pol-dual-list", "same-pol-other-tr-cm", "uid-same-pol-other-tr", "uid-other-tr", "uid-catchup-sec")
		otherPolSameTrClone, otherPolSameTrRes := makeCrossCloneRes("other-pol", "other-pol-same-tr-cm", "uid-other-pol-same-tr", tr.UID, "uid-catchup-sec")
		wm.dynamicWatchers[cmGVR].metadataCache[catchClone.GetUID()] = catchRes
		wm.dynamicWatchers[cmGVR].metadataCache[samePolOtherTrClone.GetUID()] = samePolOtherTrRes
		wm.dynamicWatchers[cmGVR].metadataCache[otherPolSameTrClone.GetUID()] = otherPolSameTrRes
		observedSrc := libs.WatchedSource{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "catchup-sec",
			Found:     true,
			UID:       "uid-catchup-sec",
		}

		changed, catchErr := wm.sourceChangedSinceObservationForTrigger(context.Background(), "pol-dual-list", tr.UID, observedSrc)
		require.Error(t, catchErr)
		assert.False(t, changed)
		assert.Empty(t, mc.deleted, "transient catch-up GET error must not delete cached clone")
		_, retainedOnGetErr := wm.dynamicWatchers[cmGVR].metadataCache[catchClone.GetUID()]
		assert.True(t, retainedOnGetErr)

		failCatchGet.Store(false)
		changed, catchErr = wm.sourceChangedSinceObservationForTrigger(context.Background(), "pol-dual-list", tr.UID, observedSrc)
		require.NoError(t, catchErr)
		assert.True(t, changed, "NotFound on previously Found source must report changed")
		assert.Contains(t, mc.deleted, "ConfigMap/target-ns/derived-cm", "NotFound catch-up must delete cross-GVR cached clone for matching trigger")
		assert.NotContains(t, mc.deleted, "ConfigMap/target-ns/same-pol-other-tr-cm", "triggerUID filter must protect another trigger's clone under the same policy")
		assert.NotContains(t, mc.deleted, "ConfigMap/target-ns/other-pol-same-tr-cm", "policyKey filter must protect another policy's clone on the same trigger")
		_, retainedAfterNotFound := wm.dynamicWatchers[cmGVR].metadataCache[catchClone.GetUID()]
		assert.False(t, retainedAfterNotFound)
		_, samePolOtherTrCached := wm.dynamicWatchers[cmGVR].metadataCache[samePolOtherTrClone.GetUID()]
		assert.True(t, samePolOtherTrCached, "same-policy different-trigger control clone must remain cached")
		_, otherPolSameTrCached := wm.dynamicWatchers[cmGVR].metadataCache[otherPolSameTrClone.GetUID()]
		assert.True(t, otherPolSameTrCached, "different-policy same-trigger control clone must remain cached")
		wm.client = mc

		// 4. handleDelete on an isolated WatchManager must NOT recreate a clone whose source-delete cleanup is pending!
		pendMC := &MockClient{}
		pendClone, pendRes := makeCrossCloneRes("pol-dual-list", "pend-del-cm", "uid-pend-del-cm", tr.UID, "uid-pend-src")
		pendWM := &WatchManager{
			log:    logging.WithName("test"),
			client: pendMC,
			dynamicWatchers: map[schema.GroupVersionResource]*watcher{
				cmGVR: {
					watcher:       watch.MockWatcher{StopFunc: func() {}},
					metadataCache: map[types.UID]Resource{pendClone.GetUID(): pendRes},
				},
			},
			pendingCloneDeletes: map[pendingCloneDeleteKey]string{
				{
					gvr:           cmGVR,
					policyKey:     "pol-dual-list",
					triggerUID:    tr.UID,
					sourceUID:     "uid-pend-src",
					downstreamUID: pendClone.GetUID(),
				}: "",
			},
		}
		pendWM.handleDelete(pendClone, cmGVR)
		assert.Empty(t, pendMC.created, "handleDelete must not recreate clone while pending source-delete cleanup owns its deletion")
		assert.Empty(t, pendMC.applied)
		_, pendStillCached := pendWM.dynamicWatchers[cmGVR].metadataCache[pendClone.GetUID()]
		assert.False(t, pendStillCached)
		assert.Empty(t, pendWM.pendingCloneDeletes)

		// 5. Retry conditional DELETE (UID + ResourceVersion):
		//    5a) In-place clone refresh between selection and DELETE returns 409 Conflict -> re-read sees new source-uid and discards stale cleanup!
		refreshClone, refreshRes := makeCrossCloneRes("pol-dual-list", "refresh-cm", "uid-refresh-cm", tr.UID, "uid-src-old")
		wm.dynamicWatchers[cmGVR].metadataCache[refreshClone.GetUID()] = refreshRes
		var (
			failInitialRefreshDel atomic.Bool
			refreshRetryAttempts  atomic.Int32
			sawRVPrecond          atomic.Value
		)
		failInitialRefreshDel.Store(true)
		mc.getFn = func(_ context.Context, _, _, _, name string) (*unstructured.Unstructured, error) {
			if name == "refresh-cm" {
				refreshed := refreshClone.DeepCopy()
				refreshed.SetResourceVersion("31")
				lbls := refreshed.GetLabels()
				lbls[common.GenerateSourceUIDLabel] = "uid-src-new"
				refreshed.SetLabels(lbls)
				return refreshed, nil
			}
			return nil, apierrors.NewNotFound(cmGVR.GroupResource(), name)
		}
		mc.deleteFn = func(_ context.Context, _, _, _, _ string, _ bool, options metav1.DeleteOptions) error {
			if failInitialRefreshDel.Load() {
				return errors.New("initial transient delete error")
			}
			refreshRetryAttempts.Add(1)
			if options.Preconditions != nil && options.Preconditions.ResourceVersion != nil {
				sawRVPrecond.Store(*options.Preconditions.ResourceVersion)
			}
			// Simulate in-place clone refresh updating RV to 31 before retry DELETE lands!
			return apierrors.NewConflict(cmGVR.GroupResource(), "refresh-cm", errors.New("rv conflict"))
		}
		assert.False(t, wm.deleteClonesByPolicyTriggerSourceUID(context.Background(), "pol-dual-list", tr.UID, "uid-src-old"))
		failInitialRefreshDel.Store(false)
		require.Eventually(t, func() bool {
			wm.lock.Lock()
			pendingCount := len(wm.pendingCloneDeletes)
			wm.lock.Unlock()
			return pendingCount == 0
		}, time.Second, 5*time.Millisecond, "stale cleanup must be discarded when conflict re-read observes new source UID")
		assert.Equal(t, "30", sawRVPrecond.Load(), "retry DELETE must include checked ResourceVersion precondition")
		assert.Equal(t, int32(1), refreshRetryAttempts.Load(), "discarded stale cleanup must not issue another DELETE against refreshed clone")

		//    5b) Conflict where live object still carries the SAME deleted source UID records the checked RV in pendingCloneDeletes (without mutating cached desired Data) and retries until deleted!
		bumpClone, bumpRes := makeCrossCloneRes("pol-dual-list", "bump-cm", "uid-bump-cm", tr.UID, "uid-src-bump")
		bumpClone.SetResourceVersion("40")
		require.NoError(t, unstructured.SetNestedField(bumpClone.Object, "desired", "data", "k"))
		bumpRes.Data = bumpClone
		wm.dynamicWatchers[cmGVR].metadataCache[bumpClone.GetUID()] = bumpRes
		var (
			failInitialBumpDel     atomic.Bool
			deletedWithNewRV       atomic.Bool
			cachedDesiredPreserved atomic.Bool
		)
		failInitialBumpDel.Store(true)
		mc.getFn = func(_ context.Context, _, _, _, name string) (*unstructured.Unstructured, error) {
			if name == "bump-cm" {
				bumped := bumpClone.DeepCopy()
				bumped.SetResourceVersion("41")
				_ = unstructured.SetNestedField(bumped.Object, "user-drift", "data", "k")
				return bumped, nil
			}
			return nil, apierrors.NewNotFound(cmGVR.GroupResource(), name)
		}
		mc.deleteFn = func(_ context.Context, _, _, _, _ string, _ bool, options metav1.DeleteOptions) error {
			if failInitialBumpDel.Load() {
				return errors.New("initial transient delete error")
			}
			if options.Preconditions != nil && options.Preconditions.ResourceVersion != nil {
				if *options.Preconditions.ResourceVersion == "40" {
					return apierrors.NewConflict(cmGVR.GroupResource(), "bump-cm", errors.New("rv bumped to 41"))
				}
				if *options.Preconditions.ResourceVersion == "41" {
					wm.lock.Lock()
					val, _, _ := unstructured.NestedString(wm.dynamicWatchers[cmGVR].metadataCache[bumpClone.GetUID()].Data.Object, "data", "k")
					wm.lock.Unlock()
					cachedDesiredPreserved.Store(val == "desired")
					deletedWithNewRV.Store(true)
					return nil
				}
			}
			return errors.New("missing expected RV precondition")
		}
		assert.False(t, wm.deleteClonesByPolicyTriggerSourceUID(context.Background(), "pol-dual-list", tr.UID, "uid-src-bump"))
		failInitialBumpDel.Store(false)
		require.Eventually(t, func() bool {
			wm.lock.Lock()
			_, stillCachedBump := wm.dynamicWatchers[cmGVR].metadataCache[bumpClone.GetUID()]
			pendingCount := len(wm.pendingCloneDeletes)
			wm.lock.Unlock()
			return !stillCachedBump && pendingCount == 0 && deletedWithNewRV.Load()
		}, time.Second, 5*time.Millisecond, "conflict with unchanged source UID must refresh RV and retry deletion")
		assert.True(t, cachedDesiredPreserved.Load(), "conflict re-read must not overwrite cached desired Data")
		mc.deleteFn = nil
		mc.getFn = nil
	})

	t.Run("RemoveTriggerSources invalidates in-flight tokens and failed second pass stops pass-one watchers", func(t *testing.T) {
		t.Parallel()
		scheme := runtime.NewScheme()
		dynFake := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
		})
		dynFake.PrependWatchReactor("secrets", func(_ ktesting.Action) (bool, watch.Interface, error) {
			return true, watch.NewRaceFreeFake(), nil
		})
		disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR})
		client := dclient.NewFakeClientWithDisco(dynFake, nil, disco)

		wm := NewWatchManager(logging.WithName("test"), client)
		t.Cleanup(wm.Shutdown)

		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-1", UID: "uid-tr-rem"}

		// 1. Pre-removal token must be rejected by both SyncSourceWatchersWithToken and AddSourceWatchersWithToken!
		staleToken := wm.NextSourceEvalToken("pol-rem", tr.UID)
		wm.RemoveTriggerSources("pol-rem", &tr)

		srcPass1 := libs.WatchedSource{GVR: secretGVR, Namespace: "ns-pass1", Name: "s1", Found: false}
		require.NoError(t, wm.SyncSourceWatchersWithToken("pol-rem", &tr, []libs.WatchedSource{srcPass1}, staleToken))
		require.NoError(t, wm.AddSourceWatchersWithToken("pol-rem", &tr, []libs.WatchedSource{srcPass1}, staleToken))

		wm.lock.Lock()
		_, resurrected := wm.watchedSources["pol-rem"]
		liveWatchers := len(wm.sourceWatchers)
		wm.lock.Unlock()
		assert.False(t, resurrected, "pre-removal token must not resurrect removed trigger sources")
		assert.Zero(t, liveWatchers, "no source watcher should be started for invalidated pre-removal token")

		// 1b. Newer empty-source evaluation (sources == nil) must tombstone older concurrent tokens so late registration cannot resurrect stale watches!
		olderTok := wm.NextSourceEvalToken("pol-empty-tomb", tr.UID)
		newerEmptyTok := wm.NextSourceEvalToken("pol-empty-tomb", tr.UID)
		require.NoError(t, wm.SyncSourceWatchersWithToken("pol-empty-tomb", &tr, nil, newerEmptyTok))
		require.NoError(t, wm.SyncSourceWatchersWithToken("pol-empty-tomb", &tr, []libs.WatchedSource{srcPass1}, olderTok))
		require.NoError(t, wm.AddSourceWatchersWithToken("pol-empty-tomb", &tr, []libs.WatchedSource{srcPass1}, olderTok))
		wm.lock.Lock()
		_, resurrectedAfterEmpty := wm.watchedSources["pol-empty-tomb"]
		liveAfterEmpty := len(wm.sourceWatchers)
		wm.lock.Unlock()
		assert.False(t, resurrectedAfterEmpty, "older token must not overwrite newer empty-source result")
		assert.Zero(t, liveAfterEmpty)

		// 2. Multi-pass registration failure: pre-seed curEntry with ns-pass2-fail behind a temporarily live
		// watcher that closes right before merge check so pass 1 installs ns-pass1 and pass 2 fails on ns-pass2-fail!
		closedSW := &sourceWatcher{closed: false}
		keyPass2 := sourceWatchKey{GVR: secretGVR, Namespace: "ns-pass2-fail"}
		keyPass1 := sourceWatchKey{GVR: secretGVR, Namespace: "ns-pass1"}
		freshToken := wm.NextSourceEvalToken("pol-multipass", tr.UID)
		wm.lock.Lock()
		wm.sourceWatchers[keyPass2] = closedSW
		wm.watchedSources["pol-multipass"] = map[types.UID]triggerWatchedSources{
			tr.UID: {
				trigger:   tr,
				sources:   []libs.WatchedSource{{GVR: secretGVR, Namespace: "ns-pass2-fail", Name: "s2"}},
				commitSeq: 1,
			},
		}
		wm.lock.Unlock()

		// Mark keyPass2 closed during pass 1's unlocked LIST of ns-pass1 so pass 1 installs ns-pass1 and loops to pass 2!
		var installedPass1SW *sourceWatcher
		dynFake.PrependReactor("list", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
			la := action.(ktesting.ListAction)
			if la.GetNamespace() == "ns-pass1" {
				closedSW.markClosed()
				return false, nil, nil
			}
			if la.GetNamespace() == "ns-pass2-fail" {
				wm.lock.Lock()
				installedPass1SW = wm.sourceWatchers[keyPass1]
				wm.lock.Unlock()
				return true, nil, errors.New("simulated pass-2 list error")
			}
			return false, nil, nil
		})

		err := wm.AddSourceWatchersWithToken("pol-multipass", &tr, []libs.WatchedSource{srcPass1}, freshToken)
		require.Error(t, err)

		require.NotNil(t, installedPass1SW, "pass 1 must have installed a sourceWatcher before pass 2 ran")
		assert.True(t, installedPass1SW.isStopped(), "pass 1 sourceWatcher must be stopped on pass 2 error")
		wm.lock.Lock()
		_, leakedPass1 := wm.sourceWatchers[keyPass1]
		wm.lock.Unlock()
		assert.False(t, leakedPass1, "watcher installed in pass 1 must be stopped and removed when pass 2 fails")
		require.Eventually(t, installedPass1SW.isClosed, time.Second, 5*time.Millisecond, "pass 1 runSourceWatcher goroutine must exit on pass 2 error")
	})

	t.Run("WatchManager retry fallback preserves separate CREATE UPDATE and empty operation batches", func(t *testing.T) {
		t.Parallel()
		wm := NewWatchManager(logging.WithName("test"), dclient.NewEmptyFakeClient())
		wm.sourceRetryInterval = 5 * time.Millisecond
		t.Cleanup(wm.Shutdown)

		type seenBatch struct {
			op   admissionv1.Operation
			uids []types.UID
		}
		var (
			mu      sync.Mutex
			seen    []seenBatch
			blockOp atomic.Bool
		)
		blockOp.Store(true)
		requeueFn := func(ctx context.Context, _ string, triggers []kyverno.ResourceSpec) ([]kyverno.ResourceSpec, error) {
			if blockOp.Load() {
				return triggers, errors.New("temporary failure")
			}
			var uids []types.UID
			for _, tr := range triggers {
				uids = append(uids, tr.UID)
			}
			mu.Lock()
			seen = append(seen, seenBatch{op: SourceEventOperationFromContext(ctx), uids: uids})
			mu.Unlock()
			return nil, nil
		}

		trCreate := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-c", UID: "uid-c"}
		trUpdate := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-u", UID: "uid-u"}
		trEmpty := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-e", UID: "uid-e"}

		wm.dispatchRequeueWithOp(requeueFn, admissionv1.Create, map[string][]kyverno.ResourceSpec{"pol-op": {trCreate}})
		wm.dispatchRequeueWithOp(requeueFn, admissionv1.Update, map[string][]kyverno.ResourceSpec{"pol-op": {trUpdate}})
		wm.dispatchRequeueWithOp(requeueFn, "", map[string][]kyverno.ResourceSpec{"pol-op": {trEmpty}})

		blockOp.Store(false)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(seen) == 3
		}, time.Second, 5*time.Millisecond)

		mu.Lock()
		defer mu.Unlock()
		assert.ElementsMatch(t, []seenBatch{
			{op: admissionv1.Create, uids: []types.UID{"uid-c"}},
			{op: admissionv1.Update, uids: []types.UID{"uid-u"}},
			{op: "", uids: []types.UID{"uid-e"}},
		}, seen)
	})

	t.Run("MarkTriggerSkippedWithToken rejects stale skips and blocks propagation independently of live exception callback", func(t *testing.T) {
		t.Parallel()
		fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			secretGVR: "SecretList",
		})
		require.NoError(t, err)
		fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{secretGVR}))

		wm := NewWatchManager(logging.WithName("test"), fakeClient)
		t.Cleanup(wm.Shutdown)

		tr := kyverno.ResourceSpec{APIVersion: "v1", Kind: "Namespace", Name: "ns-skip", UID: "uid-tr-skip"}
		tokStaleSkip := wm.NextSourceEvalToken("pol-skip-order", tr.UID)
		tokNewerPass := wm.NextSourceEvalToken("pol-skip-order", tr.UID)

		// Newer passing evaluation commits watchedSources first.
		require.NoError(t, wm.SyncSourceWatchersWithState("pol-skip-order", &tr, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "sec-live",
		}}, tokNewerPass, true, true, 1))

		// Older concurrent evaluation returning RuleStatusSkip must NOT remove watchedSources or set skippedTriggers!
		wm.MarkTriggerSkippedWithToken("pol-skip-order", &tr, tokStaleSkip)
		wm.lock.Lock()
		_, stillTracked := wm.watchedSources["pol-skip-order"][tr.UID]
		isSkipped := wm.isTriggerSkippedLocked("pol-skip-order", tr.UID)
		wm.lock.Unlock()
		assert.True(t, stillTracked, "stale skip token must not drop newer source registration")
		assert.False(t, isSkipped, "stale skip token must not mark trigger skipped")

		// Conversely, a current skip token drops watchedSources, marks skipped, and rejects a stale passing commit!
		tokStalePass := wm.NextSourceEvalToken("pol-skip-order", tr.UID)
		tokCurrentSkip := wm.NextSourceEvalToken("pol-skip-order", tr.UID)
		wm.MarkTriggerSkippedWithToken("pol-skip-order", &tr, tokCurrentSkip)
		require.NoError(t, wm.SyncSourceWatchersWithState("pol-skip-order", &tr, []libs.WatchedSource{{
			GVR:       secretGVR,
			Namespace: "source-ns",
			Name:      "sec-resurrect",
		}}, tokStalePass, true, true, 1))
		wm.lock.Lock()
		_, trackedAfterCurrentSkip := wm.watchedSources["pol-skip-order"][tr.UID]
		skippedAfterCurrentSkip := wm.isTriggerSkippedLocked("pol-skip-order", tr.UID)
		wm.lock.Unlock()
		assert.False(t, trackedAfterCurrentSkip, "current skip must remove source registration and reject older pass")
		assert.True(t, skippedAfterCurrentSkip, "current skip marker must remain set")

		// Independent skip-marker watcher test: cached clone, NO tracked sources, and policyHasExceptions returning FALSE.
		makeSkipMarkerFixture := func(withMarker bool) (*MockClient, *WatchManager, *watcher, *unstructured.Unstructured) {
			cloned := makeUnstructured("2", "", "v1", "Secret", "sec-clone", "target-ns", "uid-skip-clone", map[string]string{
				kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
				common.GeneratePolicyLabel:      "pol-marker-only",
				common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
				common.GenerateTriggerUIDLabel:  string(tr.UID),
				common.GenerateSourceUIDLabel:   "uid-marker-src",
			})
			require.NoError(t, unstructured.SetNestedField(cloned.Object, "djE=", "data", "k"))
			mc := &MockClient{listItems: []unstructured.Unstructured{*cloned}}
			dw := &watcher{metadataCache: map[types.UID]Resource{
				cloned.GetUID(): {
					Name:      cloned.GetName(),
					Namespace: cloned.GetNamespace(),
					Labels:    cloned.GetLabels(),
					Hash:      reportutils.CalculateResourceHash(*cloned),
					Data:      cloned,
					PolicyKey: "pol-marker-only",
				},
			}}
			fixtureWM := &WatchManager{
				log:             logging.WithName("test"),
				client:          mc,
				dynamicWatchers: map[schema.GroupVersionResource]*watcher{secretGVR: dw},
				policyHasExceptions: func(string) bool {
					return false
				},
			}
			if withMarker {
				fixtureWM.MarkTriggerSkipped("pol-marker-only", &tr)
			}
			updatedSrc := makeUnstructured("3", "", "v1", "Secret", "sec-src", "source-ns", "uid-marker-src", nil)
			require.NoError(t, unstructured.SetNestedField(updatedSrc.Object, "djI=", "data", "k"))
			return mc, fixtureWM, dw, updatedSrc
		}

		mcSkipped, wmSkipped, dwSkipped, srcSkipped := makeSkipMarkerFixture(true)
		wmSkipped.handleUpdateFromWatcher(dwSkipped, srcSkipped, secretGVR)
		assert.Empty(t, mcSkipped.updated, "skippedTriggers marker alone must block propagation when watchedSources is empty and policyHasExceptions is false")

		mcControl, wmControl, dwControl, srcControl := makeSkipMarkerFixture(false)
		wmControl.handleUpdateFromWatcher(dwControl, srcControl, secretGVR)
		assert.Len(t, mcControl.updated, 1, "identical fixture without skippedTriggers marker must permit propagation")
	})

	t.Run("RemoveWatchersForPolicy drains admitted clone deletes blocks unstarted ones and 409 rechecks live ownership", func(t *testing.T) {
		t.Parallel()
		cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		makeClone := func(policyKey, name string, cloneUID, triggerUID, sourceUID types.UID) (*unstructured.Unstructured, Resource) {
			obj := makeUnstructured("10", "", "v1", "ConfigMap", name, "target-ns", cloneUID, map[string]string{
				kyverno.LabelAppManagedBy:       kyverno.ValueKyvernoApp,
				common.GeneratePolicyLabel:      policyKey,
				common.GeneratePolicyScopeLabel: common.GeneratePolicyScopeCluster,
				common.GenerateTriggerUIDLabel:  string(triggerUID),
				common.GenerateSourceUIDLabel:   string(sourceUID),
			})
			return obj, Resource{
				Name:      obj.GetName(),
				Namespace: obj.GetNamespace(),
				PolicyKey: policyKey,
				Hash:      "h",
				Labels:    obj.GetLabels(),
				Data:      obj,
			}
		}

		// 1. Policy removal drains the 1st already-admitted DELETE and cancels the 2nd unstarted candidate!
		clone1, res1 := makeClone("pol-remove-coord", "clone-1", "uid-clone-1", "uid-tr-1", "uid-del-src")
		clone2, res2 := makeClone("pol-remove-coord", "clone-2", "uid-clone-2", "uid-tr-1", "uid-del-src")
		mcCoord := &MockClient{}
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirstFn := func() {
			releaseFirstOnce.Do(func() { close(releaseFirst) })
		}
		var (
			coordDelMu   sync.Mutex
			coordDeleted []string
		)
		mcCoord.deleteFn = func(_ context.Context, _, _, _, name string, _ bool, _ metav1.DeleteOptions) error {
			coordDelMu.Lock()
			first := len(coordDeleted) == 0
			coordDeleted = append(coordDeleted, name)
			coordDelMu.Unlock()
			if first {
				close(firstStarted)
				<-releaseFirst
			}
			return nil
		}
		wmCoord := NewWatchManager(logging.WithName("test"), mcCoord)
		t.Cleanup(wmCoord.Shutdown)
		t.Cleanup(releaseFirstFn)
		wmCoord.policyRefs["pol-remove-coord"] = []schema.GroupVersionResource{cmGVR}
		wmCoord.refCount[cmGVR] = 1
		wmCoord.dynamicWatchers[cmGVR] = &watcher{
			watcher: watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{
				clone1.GetUID(): res1,
				clone2.GetUID(): res2,
			},
		}

		cleanupDone := make(chan bool, 1)
		go func() {
			cleanupDone <- wmCoord.deleteClonesByPolicyTriggerSourceUID(context.Background(), "pol-remove-coord", "uid-tr-1", "uid-del-src")
		}()
		select {
		case <-firstStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first clone DELETE to start")
		}

		var removeFinished atomic.Bool
		removeDone := make(chan struct{})
		go func() {
			wmCoord.RemoveWatchersForPolicy("pol-remove-coord", false)
			removeFinished.Store(true)
			close(removeDone)
		}()

		// Give RemoveWatchersForPolicy time to clear caches and block waiting on the admitted in-flight DELETE.
		require.Eventually(t, func() bool {
			wmCoord.lock.Lock()
			_, hasRefs := wmCoord.policyRefs["pol-remove-coord"]
			wmCoord.lock.Unlock()
			return !hasRefs
		}, time.Second, 2*time.Millisecond)
		assert.False(t, removeFinished.Load(), "RemoveWatchersForPolicy must wait for already-admitted clone DELETE to finish")

		releaseFirstFn()
		select {
		case <-removeDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for RemoveWatchersForPolicy to drain admitted clone DELETE")
		}
		select {
		case <-cleanupDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for deleteClonesByPolicyTriggerSourceUID to return")
		}

		coordDelMu.Lock()
		gotCoordDeleted := append([]string(nil), coordDeleted...)
		coordDelMu.Unlock()
		assert.Len(t, gotCoordDeleted, 1, "unstarted second clone DELETE must be canceled once RemoveWatchersForPolicy runs")

		// 2. 409 Conflict where live object keeps UID + source-uid but changes trigger-uid (or StopWatchers clears map during GET) must discard cleanup without retrying or panicking!
		reassignedClone, reassignedRes := makeClone("pol-reassigned", "reassigned-cm", "uid-reassigned", "uid-tr-old", "uid-src-shared")
		mcReassign := &MockClient{}
		var reassignDeletes atomic.Int32
		mcReassign.deleteFn = func(_ context.Context, _, _, _, _ string, _ bool, _ metav1.DeleteOptions) error {
			reassignDeletes.Add(1)
			return apierrors.NewConflict(cmGVR.GroupResource(), "reassigned-cm", errors.New("rv conflict"))
		}
		mcReassign.getFn = func(_ context.Context, _, _, _, _ string) (*unstructured.Unstructured, error) {
			live := reassignedClone.DeepCopy()
			live.SetResourceVersion("11")
			lbls := live.GetLabels()
			lbls[common.GenerateTriggerUIDLabel] = "uid-tr-new"
			live.SetLabels(lbls)
			return live, nil
		}
		wmReassign := NewWatchManager(logging.WithName("test"), mcReassign)
		wmReassign.sourceRetryInterval = 5 * time.Millisecond
		t.Cleanup(wmReassign.Shutdown)
		wmReassign.dynamicWatchers[cmGVR] = &watcher{
			watcher:       watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{reassignedClone.GetUID(): reassignedRes},
		}
		assert.True(t, wmReassign.deleteClonesByPolicyTriggerSourceUID(context.Background(), "pol-reassigned", "uid-tr-old", "uid-src-shared"))
		wmReassign.lock.Lock()
		assert.Empty(t, wmReassign.pendingCloneDeletes, "live trigger ownership change on 409 must discard pending cleanup")
		wmReassign.lock.Unlock()
		assert.Equal(t, int32(1), reassignDeletes.Load())

		// 3. StopWatchers clearing pendingCloneDeletes during an in-flight 409 Conflict GET must not nil-map panic!
		stopClone, stopRes := makeClone("pol-stop-409", "stop-409-cm", "uid-stop-409", "uid-tr-stop", "uid-src-stop")
		mcStop := &MockClient{}
		inConflictGet := make(chan struct{})
		releaseConflictGet := make(chan struct{})
		var releaseConflictOnce sync.Once
		releaseConflictGetFn := func() {
			releaseConflictOnce.Do(func() { close(releaseConflictGet) })
		}
		mcStop.deleteFn = func(_ context.Context, _, _, _, _ string, _ bool, _ metav1.DeleteOptions) error {
			return apierrors.NewConflict(cmGVR.GroupResource(), "stop-409-cm", errors.New("rv conflict"))
		}
		mcStop.getFn = func(_ context.Context, _, _, _, _ string) (*unstructured.Unstructured, error) {
			close(inConflictGet)
			<-releaseConflictGet
			live := stopClone.DeepCopy()
			live.SetResourceVersion("12")
			return live, nil
		}
		wmStop := NewWatchManager(logging.WithName("test"), mcStop)
		t.Cleanup(wmStop.Shutdown)
		t.Cleanup(releaseConflictGetFn)
		wmStop.dynamicWatchers[cmGVR] = &watcher{
			watcher:       watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{stopClone.GetUID(): stopRes},
		}
		del409Done := make(chan struct{})
		go func() {
			defer close(del409Done)
			_ = wmStop.deleteClonesByPolicyTriggerSourceUID(context.Background(), "pol-stop-409", "uid-tr-stop", "uid-src-stop")
		}()
		select {
		case <-inConflictGet:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for conflict GET to start")
		}
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			wmStop.StopWatchers()
		}()
		// Allow StopWatchers to clear pendingCloneDeletes and block draining inflightCloneDeletes, then release GET.
		require.Eventually(t, func() bool {
			wmStop.lock.Lock()
			cleared := wmStop.pendingCloneDeletes == nil
			wmStop.lock.Unlock()
			return cleared
		}, time.Second, 2*time.Millisecond)
		releaseConflictGetFn()
		select {
		case <-del409Done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for conflict DELETE attempt to finish")
		}
		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for StopWatchers to return")
		}
		wmStop.lock.Lock()
		assert.Empty(t, wmStop.pendingCloneDeletes)
		wmStop.lock.Unlock()

		// 4. Two concurrent StopWatchers calls must both wait until an in-flight clone DELETE finishes!
		concClone, concRes := makeClone("pol-conc-stop", "conc-stop-cm", "uid-conc-stop", "uid-tr-conc", "uid-src-conc")
		mcConc := &MockClient{}
		inConcDel := make(chan struct{})
		releaseConcDel := make(chan struct{})
		var releaseConcOnce sync.Once
		releaseConcDelFn := func() {
			releaseConcOnce.Do(func() { close(releaseConcDel) })
		}
		mcConc.deleteFn = func(_ context.Context, _, _, _, _ string, _ bool, _ metav1.DeleteOptions) error {
			close(inConcDel)
			<-releaseConcDel
			return nil
		}
		wmConc := NewWatchManager(logging.WithName("test"), mcConc)
		t.Cleanup(wmConc.Shutdown)
		t.Cleanup(releaseConcDelFn)
		drainCh := make(chan int, 4)
		wmConc.onStopWatchersDrain = func(n int) {
			drainCh <- n
		}
		wmConc.dynamicWatchers[cmGVR] = &watcher{
			watcher:       watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{concClone.GetUID(): concRes},
		}
		concDelDone := make(chan struct{})
		go func() {
			defer close(concDelDone)
			_ = wmConc.deleteClonesByPolicyTriggerSourceUID(context.Background(), "pol-conc-stop", "uid-tr-conc", "uid-src-conc")
		}()
		select {
		case <-inConcDel:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for blocked clone DELETE to start")
		}
		var stop1Finished, stop2Finished atomic.Bool
		stop1Done := make(chan struct{})
		stop2Done := make(chan struct{})
		go func() {
			wmConc.StopWatchers()
			stop1Finished.Store(true)
			close(stop1Done)
		}()
		select {
		case n1 := <-drainCh:
			assert.Equal(t, 1, n1, "first StopWatchers must select the blocked clone DELETE channel")
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first StopWatchers drain barrier")
		}
		go func() {
			wmConc.StopWatchers()
			stop2Finished.Store(true)
			close(stop2Done)
		}()
		select {
		case n2 := <-drainCh:
			assert.Equal(t, 1, n2, "second StopWatchers must also select the blocked clone DELETE channel")
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for second StopWatchers drain barrier")
		}
		assert.False(t, stop1Finished.Load(), "first StopWatchers must wait for in-flight clone DELETE")
		assert.False(t, stop2Finished.Load(), "concurrent second StopWatchers must also wait for in-flight clone DELETE")

		releaseConcDelFn()
		for _, ch := range []chan struct{}{stop1Done, stop2Done, concDelDone} {
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for concurrent StopWatchers callers to finish")
			}
		}

		// 5. Multi-item resource.List propagation updates ONLY the clone whose GenerateSourceUIDLabel matches the updated source!
		listClone1, listRes1 := makeClone("pol-list-iso", "list-cm-1", "uid-list-c1", "uid-tr-list", "uid-list-src-1")
		listClone2, listRes2 := makeClone("pol-list-iso", "list-cm-2", "uid-list-c2", "uid-tr-list", "uid-list-src-2")
		listClone3, listRes3 := makeClone("pol-list-iso", "list-cm-3", "uid-list-c3", "uid-tr-list", "uid-list-src-3")
		var (
			updatedNamesMu sync.Mutex
			updatedNames   []string
		)
		mcListIso := &MockClient{
			// Deliberately return all 3 clones so handleUpdateFromWatcher's own source-UID guard is exercised.
			listItems: []unstructured.Unstructured{*listClone1.DeepCopy(), *listClone2.DeepCopy(), *listClone3.DeepCopy()},
			updateFn: func(obj interface{}) {
				u := obj.(*unstructured.Unstructured).DeepCopy()
				updatedNamesMu.Lock()
				updatedNames = append(updatedNames, u.GetName())
				updatedNamesMu.Unlock()
			},
		}
		wmListIso := NewWatchManager(logging.WithName("test"), mcListIso)
		t.Cleanup(wmListIso.Shutdown)
		wmListIso.dynamicWatchers[cmGVR] = &watcher{
			watcher: watch.MockWatcher{StopFunc: func() {}},
			metadataCache: map[types.UID]Resource{
				listClone1.GetUID(): listRes1,
				listClone2.GetUID(): listRes2,
				listClone3.GetUID(): listRes3,
			},
		}
		updatedSrc2 := &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]interface{}{
					"name":            "src-cm-2",
					"namespace":       "src-ns",
					"uid":             "uid-list-src-2",
					"resourceVersion": "55",
				},
				"data": map[string]interface{}{"k": "v2"},
			},
		}
		wmListIso.handleUpdate(updatedSrc2, cmGVR)
		updatedNamesMu.Lock()
		gotUpdatedNames := append([]string(nil), updatedNames...)
		updatedNamesMu.Unlock()
		assert.Equal(t, []string{"list-cm-2"}, gotUpdatedNames, "source update must propagate only to clone matching sourceUID")
	})
}

type listCountingClient struct {
	*MockClient
	onList func()
}

func (c *listCountingClient) ListResource(ctx context.Context, apiVersion, kind, namespace string, lselector *metav1.LabelSelector) (*unstructured.UnstructuredList, error) {
	if c.onList != nil {
		c.onList()
	}
	return c.MockClient.ListResource(ctx, apiVersion, kind, namespace, lselector)
}

type failingUpdateClient struct {
	*MockClient
}

func (c *failingUpdateClient) UpdateResource(_ context.Context, _, _, _ string, _ interface{}, _ bool, _ ...string) (*unstructured.Unstructured, error) {
	return nil, errors.New("simulated downstream update error")
}

type dynBackedMockClient struct {
	*MockClient
	dyn dynamic.Interface
}

func (c *dynBackedMockClient) GetDynamicInterface() dynamic.Interface {
	return c.dyn
}
