package data

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/restmapper"
)

// MergeAPIGroupResources combines API group resource mappings from sources in order. Entries from
// later sources override earlier entries with the same group, version and resource name, while
// groups and versions are combined so multiple CRDs in one group produce one mapping. This keeps
// caller-supplied CRDs authoritative and avoids duplicate mappings for a group/version/kind.
func MergeAPIGroupResources(sources ...[]*restmapper.APIGroupResources) []*restmapper.APIGroupResources {
	groups := make([]*restmapper.APIGroupResources, 0)
	byName := map[string]*restmapper.APIGroupResources{}
	resourceIndex := map[string]map[string]map[string]int{}

	add := func(entry *restmapper.APIGroupResources) {
		if entry == nil {
			return
		}
		name := entry.Group.Name
		merged, ok := byName[name]
		if !ok {
			merged = &restmapper.APIGroupResources{
				Group:              metav1.APIGroup{Name: name},
				VersionedResources: map[string][]metav1.APIResource{},
			}
			byName[name] = merged
			groups = append(groups, merged)
			resourceIndex[name] = map[string]map[string]int{}
		}

		seenVersions := map[string]bool{}
		for _, version := range merged.Group.Versions {
			seenVersions[version.Version] = true
		}
		for _, version := range entry.Group.Versions {
			if !seenVersions[version.Version] {
				merged.Group.Versions = append(merged.Group.Versions, version)
				seenVersions[version.Version] = true
			}
		}
		if entry.Group.PreferredVersion.Version != "" {
			merged.Group.PreferredVersion = entry.Group.PreferredVersion
		}

		for version, resources := range entry.VersionedResources {
			index, ok := resourceIndex[name][version]
			if !ok {
				index = map[string]int{}
				resourceIndex[name][version] = index
			}
			existing := merged.VersionedResources[version]
			for _, resource := range resources {
				if i, exists := index[resource.Name]; exists {
					existing[i] = resource
					continue
				}
				index[resource.Name] = len(existing)
				existing = append(existing, resource)
			}
			merged.VersionedResources[version] = existing
		}
	}

	for _, source := range sources {
		for _, entry := range source {
			add(entry)
		}
	}
	return groups
}
