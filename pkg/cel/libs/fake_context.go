package libs

import (
	"fmt"
	"maps"
	"slices"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type FakeContextProvider struct {
	resources          map[string]map[string]map[string]*unstructured.Unstructured
	images             map[string]map[string]any
	globalReferences   map[string]any
	httpMocks          map[string]interface{}
	restMapper         meta.RESTMapper
	generatedResources []*unstructured.Unstructured
	policyName         string
	policyNamespace    string
	triggerName        string
	triggerNamespace   string
	triggerAPIVersion  string
	triggerGroup       string
	triggerKind        string
	triggerUID         string
	restoreCache       bool
	useServerSideApply bool
}

func NewFakeContextProvider() *FakeContextProvider {
	return &FakeContextProvider{
		resources:        map[string]map[string]map[string]*unstructured.Unstructured{},
		images:           map[string]map[string]any{},
		globalReferences: map[string]any{},
	}
}

func (cp *FakeContextProvider) AddImageData(image string, data map[string]any) {
	cp.images[image] = data
}

func (cp *FakeContextProvider) AddResource(gvr schema.GroupVersionResource, obj runtime.Object) error {
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return err
	}
	resource := &unstructured.Unstructured{Object: object}
	resources := cp.resources[gvr.String()]
	if resources == nil {
		resources = map[string]map[string]*unstructured.Unstructured{}
		cp.resources[gvr.String()] = resources
	}
	namespace := resources[resource.GetNamespace()]
	if namespace == nil {
		namespace = map[string]*unstructured.Unstructured{}
		resources[resource.GetNamespace()] = namespace
	}
	namespace[resource.GetName()] = resource
	return nil
}

func (cp *FakeContextProvider) AddGlobalReference(name string, data any) {
	if cp.globalReferences == nil {
		cp.globalReferences = map[string]any{}
	}
	cp.globalReferences[name] = data
}

func (cp *FakeContextProvider) SetHTTPMocks(mocks map[string]interface{}) {
	cp.httpMocks = mocks
}

func (cp *FakeContextProvider) GetHTTPMocks() map[string]interface{} {
	return cp.httpMocks
}

func (cp *FakeContextProvider) GetGlobalReference(name, projection string) (any, error) {
	data, ok := cp.globalReferences[name]
	if !ok {
		return nil, nil
	}
	// When a projection is requested, look it up inside the stored data map.
	// This mirrors the real contextProvider.GetGlobalReference which calls
	// storeEntry.Get(projection) and returns only the projection value.
	if projection != "" {
		if m, ok := data.(map[string]interface{}); ok {
			if v, found := m[projection]; found {
				return v, nil
			}
			return nil, fmt.Errorf("projection %q not found in global context entry %q", projection, name)
		}
		return nil, fmt.Errorf("projection %q not found in global context entry %q: stored value is not an object", projection, name)
	}
	return data, nil
}

func (cp *FakeContextProvider) GetImageData(image string, _ []remote.Option) (map[string]any, error) {
	if cp.images == nil {
		return nil, fmt.Errorf("image data not found in the context")
	}
	if _, found := cp.images[image]; !found {
		return nil, fmt.Errorf("image data for %s not found in the context", image)
	}
	return cp.images[image], nil
}

func (cp *FakeContextProvider) ToGVR(apiVersion, kind string) (*schema.GroupVersionResource, error) {
	panic("not implemented")
}

func (cp *FakeContextProvider) ListResources(apiVersion, resource, namespace string, labels map[string]string) (*unstructured.UnstructuredList, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, err
	}
	gvr := gv.WithResource(resource)
	resources := cp.resources[gvr.String()]
	if resources == nil {
		return nil, kerrors.NewBadRequest(fmt.Sprintf("%s resource not found", gvr.GroupResource()))
	}
	selector := k8slabels.SelectorFromSet(labels)
	out := unstructured.UnstructuredList{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "List",
	}}
	appendBucket := func(bucket map[string]*unstructured.Unstructured) {
		// Sort keys so offline CEL indexing (e.g. items[0]) is deterministic.
		for _, name := range slices.Sorted(maps.Keys(bucket)) {
			obj := bucket[name]
			if selector.Matches(k8slabels.Set(obj.GetLabels())) {
				out.Items = append(out.Items, *obj)
			}
		}
	}
	if namespace != "" {
		appendBucket(resources[namespace])
	} else {
		for _, ns := range slices.Sorted(maps.Keys(resources)) {
			appendBucket(resources[ns])
		}
	}
	return &out, nil
}

func (cp *FakeContextProvider) GetResource(apiVersion, resource, namespace, name string) (*unstructured.Unstructured, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, err
	}
	gvr := gv.WithResource(resource)
	resources := cp.resources[gvr.String()]
	if resources == nil {
		return nil, kerrors.NewNotFound(gvr.GroupResource(), name)
	}
	namespaced := resources[namespace]
	if namespaced == nil {
		return nil, kerrors.NewNotFound(gvr.GroupResource(), name)
	}
	resourced := namespaced[name]
	if resourced == nil {
		return nil, kerrors.NewNotFound(gvr.GroupResource(), name)
	}
	return resourced, nil
}

func (cp *FakeContextProvider) PostResource(string, string, string, map[string]any) (*unstructured.Unstructured, error) {
	panic("not implemented")
}

// SetRESTMapper supplies the mapper used to tell namespaced resources from cluster-scoped ones,
// mirroring the check the real contextProvider enforces. Offline callers (the CLI) build one from
// the bundled API resources.
func (cp *FakeContextProvider) SetRESTMapper(restMapper meta.RESTMapper) {
	cp.restMapper = restMapper
}

type explicitKindRESTMapper interface {
	ExplicitRESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error)
}

// restMappingForScope resolves a kind's scope using explicit discovery kinds when the mapper
// supports it, so an inferred <Kind>List alias cannot stand in for an undiscovered kind.
func restMappingForScope(mapper meta.RESTMapper, gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if explicit, ok := mapper.(explicitKindRESTMapper); ok {
		return explicit.ExplicitRESTMapping(gk, versions...)
	}
	return mapper.RESTMapping(gk, versions...)
}

// isNamespacedResource reports whether the generated resource is namespaced. When the offline
// RESTMapper cannot resolve its scope, it returns an error instead of assuming namespaced:
// assuming namespaced would let a namespaced policy generate a cluster-scoped resource that live
// discovery would reject.
func (cp *FakeContextProvider) isNamespacedResource(apiVersion, kind string) (bool, error) {
	if cp.restMapper == nil {
		return true, nil
	}
	if apiVersion == "" || kind == "" {
		return false, indeterminateScopeError(apiVersion, kind, nil)
	}
	groupVersion, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return false, indeterminateScopeError(apiVersion, kind, err)
	}
	r, err := restMappingForScope(cp.restMapper, schema.GroupKind{Group: groupVersion.Group, Kind: kind}, groupVersion.Version)
	if err != nil || r.Scope == nil {
		return false, indeterminateScopeError(apiVersion, kind, err)
	}
	return r.Scope.Name() == meta.RESTScopeNameNamespace, nil
}

func indeterminateScopeError(apiVersion, kind string, cause error) error {
	resource := kind
	if apiVersion != "" {
		if resource != "" {
			resource = apiVersion + "/" + resource
		} else {
			resource = apiVersion
		}
	}
	if cause != nil {
		return fmt.Errorf("unable to determine scope of generated resource %s: %w; provide its CRD with --crd-paths (apply) or clusterResources (test)", resource, cause)
	}
	return fmt.Errorf("unable to determine scope of generated resource %s: no REST mapping in offline discovery; provide its CRD with --crd-paths (apply) or clusterResources (test)", resource)
}

func (cp *FakeContextProvider) GenerateResources(namespace string, dataList []map[string]any) error {
	for _, data := range dataList {
		resource := &unstructured.Unstructured{Object: data}

		items, err := generatedItems(resource, explicitKindChecker(cp.restMapper))
		if err != nil {
			return err
		}

		for _, item := range items {
			namespaced, err := cp.isNamespacedResource(item.GetAPIVersion(), item.GetKind())
			if err != nil {
				return err
			}
			targetNamespace := namespace
			if !namespaced {
				// A non-empty namespace means the call is scoped to a single namespace, which
				// for a namespaced policy is its own namespace (enforced in the generator lib).
				// Cluster-scoped resources have no namespace, so generating one would escape
				// that scope. Reject it the same way the real contextProvider does instead of
				// letting an offline test pass for a generation the cluster would deny.
				if namespace != "" && cp.policyNamespace != "" {
					return fmt.Errorf("cross-scope generation denied: a policy scoped to namespace %q cannot generate cluster-scoped resource %s/%s", namespace, item.GetAPIVersion(), item.GetKind())
				}
				targetNamespace = ""
			}
			item.SetNamespace(targetNamespace)
			cp.generatedResources = append(cp.generatedResources, item)
		}
	}
	return nil
}

func (cp *FakeContextProvider) GetGeneratedResources() []*unstructured.Unstructured {
	return cp.generatedResources
}

func (cp *FakeContextProvider) ClearGeneratedResources() {
	cp.generatedResources = make([]*unstructured.Unstructured, 0)
}

func (cp *FakeContextProvider) SetGenerateContext(polName, policyNamespace, triggerName, triggerNamespace, triggerAPIVersion, triggerGroup, triggerKind, triggerUID string, restoreCache, useServerSideApply bool) {
	cp.policyName = polName
	cp.policyNamespace = policyNamespace
	cp.triggerName = triggerName
	cp.triggerNamespace = triggerNamespace
	cp.triggerAPIVersion = triggerAPIVersion
	cp.triggerGroup = triggerGroup
	cp.triggerKind = triggerKind
	cp.triggerUID = triggerUID
	cp.restoreCache = restoreCache
	cp.useServerSideApply = useServerSideApply
}

func (f *FakeContextProvider) Clone() Context {
	// Returns a shallow copy. Maps, clients, and other referenced mutable state remain shared.
	// Only the copied top-level struct fields and the per-worker generatedResources list are isolated here.
	clone := *f

	// generatedResources is per-evaluation state. Ensure each worker starts with a clean slate.
	clone.generatedResources = make([]*unstructured.Unstructured, 0)

	return &clone
}
