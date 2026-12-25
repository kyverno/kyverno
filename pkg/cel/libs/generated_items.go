package libs

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// generatedItems returns the resources a generate expression produced: the items of a List, or
// the resource itself. Items of a List that omit apiVersion inherit it from the list. The item
// kind is not inferred from the list kind: a CRD can declare a custom listKind unrelated to its
// kind (and another kind's default list kind can collide with it), so guessing from the list kind
// can check or create the wrong resource. Items must carry their kind.
func generatedItems(resource *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	if !resource.IsList() {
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
