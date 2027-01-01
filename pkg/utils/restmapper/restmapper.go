package restmapper

import (
	"strings"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery/cached/memory"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/restmapper"
)

// NewDiscoveryRESTMapper builds a mapper like client-go's discovery REST mapper, but does not let
// an inferred <Kind>List alias for one resource overwrite an explicit kind mapping in the same
// group version. Without this guard, defining both a namespaced Cat (whose alias is CatList) and
// an explicit cluster-scoped CatList makes the alias's namespaced scope win depending on order.
func NewDiscoveryRESTMapper(groupResources []*restmapper.APIGroupResources) meta.RESTMapper {
	return &discoveryRESTMapper{
		RESTMapper: newDiscoveryRESTMapper(groupResources, false),
		explicit:   newDiscoveryRESTMapper(groupResources, true),
	}
}

type discoveryRESTMapper struct {
	meta.RESTMapper
	explicit meta.RESTMapper
}

// ExplicitRESTMapping resolves only kinds that were explicitly discovered, ignoring inferred
// <Kind>List aliases. Scope checks use this so an undiscovered FooList cannot inherit Foo's scope.
func (m *discoveryRESTMapper) ExplicitRESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	return m.explicit.RESTMapping(gk, versions...)
}

func newDiscoveryRESTMapper(groupResources []*restmapper.APIGroupResources, explicitOnly bool) meta.RESTMapper {
	var unionMapper []*meta.DefaultRESTMapper
	groupPriority := make([]string, 0, len(groupResources))
	resourcePriority := []schema.GroupVersionResource{{Group: "", Version: "v1", Resource: meta.AnyResource}}
	kindPriority := []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: meta.AnyKind}}

	for _, group := range groupResources {
		groupPriority = append(groupPriority, group.Group.Name)

		if len(group.Group.PreferredVersion.Version) != 0 {
			preferred := group.Group.PreferredVersion.Version
			if _, ok := group.VersionedResources[preferred]; ok {
				resourcePriority = append(resourcePriority, schema.GroupVersionResource{
					Group:    group.Group.Name,
					Version:  group.Group.PreferredVersion.Version,
					Resource: meta.AnyResource,
				})
				kindPriority = append(kindPriority, schema.GroupVersionKind{
					Group:   group.Group.Name,
					Version: group.Group.PreferredVersion.Version,
					Kind:    meta.AnyKind,
				})
			}
		}

		for _, discoveryVersion := range group.Group.Versions {
			resources, ok := group.VersionedResources[discoveryVersion.Version]
			if !ok {
				continue
			}

			if discoveryVersion.Version != group.Group.PreferredVersion.Version {
				resourcePriority = append(resourcePriority, schema.GroupVersionResource{
					Group:    group.Group.Name,
					Version:  discoveryVersion.Version,
					Resource: meta.AnyResource,
				})
				kindPriority = append(kindPriority, schema.GroupVersionKind{
					Group:   group.Group.Name,
					Version: discoveryVersion.Version,
					Kind:    meta.AnyKind,
				})
			}

			gv := schema.GroupVersion{Group: group.Group.Name, Version: discoveryVersion.Version}
			versionMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
			explicitKinds := make(map[string]struct{})
			for _, resource := range resources {
				if strings.Contains(resource.Name, "/") {
					continue
				}
				explicitKinds[resource.Kind] = struct{}{}
			}

			for _, resource := range resources {
				scope := meta.RESTScopeNamespace
				if !resource.Namespaced {
					scope = meta.RESTScopeRoot
				}
				if strings.Contains(resource.Name, "/") {
					continue
				}

				plural := gv.WithResource(resource.Name)
				singular := gv.WithResource(resource.SingularName)
				if len(resource.SingularName) == 0 {
					_, singular = meta.UnsafeGuessKindToResource(gv.WithKind(resource.Kind))
				}

				versionMapper.AddSpecific(gv.WithKind(strings.ToLower(resource.Kind)), plural, singular, scope)
				versionMapper.AddSpecific(gv.WithKind(resource.Kind), plural, singular, scope)
				if !explicitOnly {
					if _, explicit := explicitKinds[resource.Kind+"List"]; !explicit {
						versionMapper.Add(gv.WithKind(resource.Kind+"List"), scope)
					}
				}
			}
			if !explicitOnly {
				if _, explicit := explicitKinds["List"]; !explicit {
					versionMapper.Add(gv.WithKind("List"), meta.RESTScopeRoot)
				}
			}
			unionMapper = append(unionMapper, versionMapper)
		}
	}

	for _, group := range groupPriority {
		resourcePriority = append(resourcePriority, schema.GroupVersionResource{
			Group:    group,
			Version:  meta.AnyVersion,
			Resource: meta.AnyResource,
		})
		kindPriority = append(kindPriority, schema.GroupVersionKind{
			Group:   group,
			Version: meta.AnyVersion,
			Kind:    meta.AnyKind,
		})
	}

	multiMapper := make(meta.MultiRESTMapper, len(unionMapper))
	for i, mapper := range unionMapper {
		multiMapper[i] = mapper
	}
	return &meta.PriorityRESTMapper{
		Delegate:         multiMapper,
		ResourcePriority: resourcePriority,
		KindPriority:     kindPriority,
	}
}

func GetRESTMapper(client dclient.Interface) (meta.RESTMapper, error) {
	if client != nil && client.Discovery() != nil && client.Discovery().RESTMapper() != nil {
		return client.Discovery().RESTMapper(), nil
	}

	var restMapper meta.RESTMapper

	// check that it is not a fake client
	isFake := false
	if client != nil {
		if kc := client.GetKubeClient(); kc == nil {
			isFake = true
		} else if _, ok := kc.(*kubefake.Clientset); ok {
			isFake = true
		}
	}

	if client != nil && !isFake {
		dc := client.GetKubeClient().Discovery()
		cachedDiscovery := memory.NewMemCacheClient(dc)
		restMapper = restmapper.NewDeferredDiscoveryRESTMapper(cachedDiscovery)
	} else {
		baseResources, err := data.APIGroupResources()
		if err != nil {
			return nil, err
		}
		var suppliedResources []*restmapper.APIGroupResources
		if processor := data.GetProcessor(); processor != nil {
			suppliedResources = processor.GetResourceGroups()
		}
		restMapper = NewDiscoveryRESTMapper(data.MergeAPIGroupResources(baseResources, suppliedResources))
	}
	return restMapper, nil
}
