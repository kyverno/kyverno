package gpol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/kyverno/kyverno/api/kyverno"
	v1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/logging"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	eventsv1 "k8s.io/client-go/kubernetes/typed/events/v1"
	"k8s.io/client-go/rest"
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
	updateFn func(obj interface{})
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
	return nil, nil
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
			err := wm.SyncWatchers(tc.polName, nil, tc.generatedResources)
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

	err := wm.SyncWatchers("pol1", nil, nil)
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
	triggerA := &v1.ResourceSpec{UID: "uid-trigger-a"}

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
	err := wm.SyncWatchers("p1", triggerA, []*unstructured.Unstructured{secretA})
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
	wm.DeleteDownstreams("p1", &v1.ResourceSpec{UID: "uid-trigger-b"})
	err = wm.SyncWatchers("p1", triggerA, []*unstructured.Unstructured{secretA})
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
		trigger        *v1.ResourceSpec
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
			trigger:    &v1.ResourceSpec{UID: triggerUID},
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
			trigger:    &v1.ResourceSpec{UID: triggerUID},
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

			wm.CleanupStaleDownstreams("p1", &v1.ResourceSpec{UID: triggerUID}, tt.desired)

			assert.ElementsMatch(t, tt.wantDeleted, client.deleted)
			for gvr, wantSize := range tt.wantCacheSizes {
				assert.Equal(t, wantSize, len(wm.dynamicWatchers[gvr].metadataCache))
			}
		})
	}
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
	err := wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{resource})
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
	err := wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{first})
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
	err = wm.SyncWatchers("test-policy", nil, []*unstructured.Unstructured{second})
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
func propagatedClones(t *testing.T) (*WatchManager, schema.GroupVersionResource, *MockClient, *[]*unstructured.Unstructured) {
	t.Helper()
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	cache := map[types.UID]Resource{}
	var listed []unstructured.Unstructured
	for _, ns := range cloneNamespaces {
		ds := clonedConfigMap(ns, types.UID(ns+"-clone-uid"), "v1")
		listed = append(listed, *ds)
		cache[ds.GetUID()] = Resource{
			Name:      ds.GetName(),
			Namespace: ds.GetNamespace(),
			Labels:    ds.GetLabels(),
			Hash:      reportutils.CalculateResourceHash(*ds),
			Data:      ds.DeepCopy(),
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
	mc.created, mc.updated = nil, nil
	return wm, gvr, mc, writes
}

// TestHandleUpdate_SourcePropagation_EveryDownstreamSelfHeals is the regression test for
// https://github.com/kyverno/kyverno/issues/18487. After a source update is propagated to several
// downstreams, each downstream's cache entry holds its own desired state, so a deleted downstream
// is recreated in its own namespace and a modified one is reverted in place.
func TestHandleUpdate_SourcePropagation_EveryDownstreamSelfHeals(t *testing.T) {
	{
		{
			t.Run("each cache entry holds its own downstream", func(t *testing.T) {
				wm, gvr, _, _ := propagatedClones(t)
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
				wm, gvr, mc, writes := propagatedClones(t)

				wm.handleDelete(clonedConfigMap("a-target", "a-target-clone-uid", "v2"), gvr)

				require.Len(t, *writes, 1, "the deleted clone is recreated")
				recreated := (*writes)[0]
				assert.Equal(t, "a-target", recreated.GetNamespace())
				assert.Equal(t, "ca", recreated.GetName())
				assert.Equal(t, "a-target-uid", recreated.GetLabels()[common.GenerateTriggerUIDLabel])
				value, _, _ := unstructured.NestedString(recreated.Object, "data", "ca.crt")
				assert.Equal(t, "v2", value)
				assert.Equal(t, []string{"ConfigMap/a-target"}, mc.created)
			})

			t.Run("modified clone is reverted in place", func(t *testing.T) {
				wm, gvr, mc, writes := propagatedClones(t)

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
				assert.Equal(t, []string{"ConfigMap/b-target"}, mc.updated)
			})
		}
	}
}
