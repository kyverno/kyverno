package data

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/restmapper"
)

type mergedGroup struct {
	group         metav1.APIGroup
	versionOrder  map[string]struct{}
	resources     map[string]map[string]metav1.APIResource
	resourceOrder map[string][]string
}

// MergeAPIGroupResources combines API group resource mappings from sources in order. Entries from
// later sources override earlier entries with the same group, version and resource name, while
// groups and versions are combined so multiple CRDs in one group produce one mapping. When a later
// source supplies a resource in some versions, earlier mappings of that resource in other versions
// are removed so a supplied CRD replaces the bundled definition rather than leaving stale version
// mappings.
func MergeAPIGroupResources(sources ...[]*restmapper.APIGroupResources) []*restmapper.APIGroupResources {
	groups := make([]string, 0)
	byName := map[string]*mergedGroup{}

	ensureVersion := func(group *mergedGroup, version, groupVersion string) {
		if _, ok := group.versionOrder[version]; ok {
			return
		}
		if groupVersion == "" {
			groupVersion = version
			if group.group.Name != "" {
				groupVersion = group.group.Name + "/" + version
			}
		}
		group.versionOrder[version] = struct{}{}
		group.resources[version] = map[string]metav1.APIResource{}
		group.group.Versions = append(group.group.Versions, metav1.GroupVersionForDiscovery{
			GroupVersion: groupVersion,
			Version:      version,
		})
	}

	add := func(entry *restmapper.APIGroupResources) {
		if entry == nil {
			return
		}
		name := entry.Group.Name
		group, ok := byName[name]
		if !ok {
			group = &mergedGroup{
				group:         metav1.APIGroup{Name: name},
				versionOrder:  map[string]struct{}{},
				resources:     map[string]map[string]metav1.APIResource{},
				resourceOrder: map[string][]string{},
			}
			byName[name] = group
			groups = append(groups, name)
		}

		for _, version := range entry.Group.Versions {
			ensureVersion(group, version.Version, version.GroupVersion)
		}
		for version := range entry.VersionedResources {
			ensureVersion(group, version, "")
		}
		if entry.Group.PreferredVersion.Version != "" {
			group.group.PreferredVersion = entry.Group.PreferredVersion
		}

		// A later source supplying a resource replaces all earlier mappings for that resource and
		// its subresources, including earlier versions the later source does not serve and
		// subresources the replacement no longer defines.
		suppliedVersions := map[string]map[string]struct{}{}
		suppliedParents := map[string]struct{}{}
		for version, resources := range entry.VersionedResources {
			for _, resource := range resources {
				if suppliedVersions[resource.Name] == nil {
					suppliedVersions[resource.Name] = map[string]struct{}{}
				}
				suppliedVersions[resource.Name][version] = struct{}{}
				suppliedParents[parentResourceName(resource.Name)] = struct{}{}
			}
		}
		for version, resources := range group.resources {
			kept := make([]string, 0, len(group.resourceOrder[version]))
			for _, resourceName := range group.resourceOrder[version] {
				if _, overridden := suppliedParents[parentResourceName(resourceName)]; overridden {
					versions, exact := suppliedVersions[resourceName]
					if exact {
						if _, served := versions[version]; served {
							kept = append(kept, resourceName)
							continue
						}
					}
					delete(resources, resourceName)
					continue
				}
				kept = append(kept, resourceName)
			}
			group.resourceOrder[version] = kept
		}

		for version, resources := range entry.VersionedResources {
			for _, resource := range resources {
				if _, exists := group.resources[version][resource.Name]; !exists {
					group.resourceOrder[version] = append(group.resourceOrder[version], resource.Name)
				}
				group.resources[version][resource.Name] = resource
			}
		}
	}

	for _, source := range sources {
		for _, entry := range source {
			add(entry)
		}
	}

	out := make([]*restmapper.APIGroupResources, 0, len(groups))
	for _, name := range groups {
		group := byName[name]
		out = append(out, &restmapper.APIGroupResources{
			Group:              group.group,
			VersionedResources: serializeVersionedResources(group),
		})
	}
	return out
}

func parentResourceName(name string) string {
	if i := strings.IndexByte(name, '/'); i >= 0 {
		return name[:i]
	}
	return name
}

func serializeVersionedResources(group *mergedGroup) map[string][]metav1.APIResource {
	versioned := make(map[string][]metav1.APIResource, len(group.resources))
	for version, resources := range group.resources {
		ordered := make([]metav1.APIResource, 0, len(resources))
		for _, name := range group.resourceOrder[version] {
			if resource, ok := resources[name]; ok {
				ordered = append(ordered, resource)
			}
		}
		versioned[version] = ordered
	}
	return versioned
}
