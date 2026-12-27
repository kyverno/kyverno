package libs

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// generatedItems returns the resources a generate expression produced: the items of a List, or
// the resource itself. Explicitly discovered kinds are preserved even if they contain a top-level
// items array; unstructured.IsList treats any object with an items array as a list, which would
// drop an explicitly discovered CRD with an empty items field or split its items. Items of a List
// that omit apiVersion inherit it from typed lists. The item kind is not inferred from the list
// kind: a CRD can declare a custom listKind unrelated to its kind (and another kind's default
// list kind can collide with it), so guessing from the list kind can check or create the wrong
// resource. Items must carry their kind.
func generatedItems(resource *unstructured.Unstructured, mapper meta.RESTMapper) ([]*unstructured.Unstructured, error) {
	if !resource.IsList() || isExplicitDiscoveredKind(mapper, resource.GetAPIVersion(), resource.GetKind()) {
		return []*unstructured.Unstructured{resource}, nil
	}
	resourceList, err := resource.ToList()
	if err != nil {
		return nil, err
	}
	apiVersion := resource.GetAPIVersion()
	listKind := resource.GetKind()
	// A generic List can contain items from other API groups, so only typed lists (whose items
	// share the list's group/version) can pass their apiVersion down.
	inheritAPIVersion := listKind != "List"
	items := make([]*unstructured.Unstructured, 0, len(resourceList.Items))
	for i := range resourceList.Items {
		item := &resourceList.Items[i]
		if inheritAPIVersion && item.GetAPIVersion() == "" && apiVersion != "" {
			item.SetAPIVersion(apiVersion)
		}
		if item.GetKind() == "" {
			return nil, fmt.Errorf("unable to determine item kind for list %s/%s; set kind on each list item", apiVersion, listKind)
		}
		items = append(items, item)
	}
	return items, nil
}

func isExplicitDiscoveredKind(mapper meta.RESTMapper, apiVersion, kind string) bool {
	if mapper == nil || apiVersion == "" || kind == "" {
		return false
	}
	groupVersion, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return false
	}
	gk := schema.GroupKind{Group: groupVersion.Group, Kind: kind}
	if explicit, ok := mapper.(explicitKindRESTMapper); ok {
		_, err := explicit.ExplicitRESTMapping(gk, groupVersion.Version)
		return err == nil
	}
	// client-go only synthesizes <Kind>List aliases, so a resolvable kind that is not itself a
	// list kind is explicit discovery data.
	if strings.HasSuffix(kind, "List") {
		return false
	}
	_, err = mapper.RESTMapping(gk, groupVersion.Version)
	return err == nil
}
