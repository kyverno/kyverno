package libs

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// generatedItems returns the resources a generate expression produced: the items of a confirmed
// List wrapper, or the resource itself. unstructured.IsList treats any object with a top-level
// items array as a list, so a resource is expanded only when it is an explicitly discovered list
// wrapper (generic List or <Kind>List for an explicitly discovered Kind). Explicitly discovered
// kinds, including *List kinds, and undiscovered objects are preserved as single resources so
// ordinary fields are not dropped and the scope check still runs. Items of a typed List that omit
// apiVersion inherit it from the list; generic-list items keep their own metadata. The item kind
// is not inferred from the list kind: a CRD can declare a custom listKind unrelated to its kind
// (and another kind's default list kind can collide with it), so guessing from the list kind can
// check or create the wrong resource. Items must carry their kind.
func generatedItems(resource *unstructured.Unstructured, isExplicitKind func(apiVersion, kind string) bool) ([]*unstructured.Unstructured, error) {
	if !isListWrapper(resource, isExplicitKind) {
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

func isListWrapper(resource *unstructured.Unstructured, isExplicitKind func(apiVersion, kind string) bool) bool {
	if !resource.IsList() {
		return false
	}
	apiVersion := resource.GetAPIVersion()
	kind := resource.GetKind()
	if isExplicitKind != nil && isExplicitKind(apiVersion, kind) {
		return false
	}
	if kind == "List" {
		return true
	}
	if !strings.HasSuffix(kind, "List") {
		return false
	}
	baseKind := strings.TrimSuffix(kind, "List")
	return baseKind != "" && isExplicitKind != nil && isExplicitKind(apiVersion, baseKind)
}

func explicitKindChecker(mapper meta.RESTMapper) func(apiVersion, kind string) bool {
	return func(apiVersion, kind string) bool {
		return isExplicitDiscoveredKind(mapper, apiVersion, kind)
	}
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
