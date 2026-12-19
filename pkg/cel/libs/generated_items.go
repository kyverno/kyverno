package libs

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// generatedItems returns the resources a generate expression produced: the items of a List, or
// the resource itself. Items of a typed list (for example NamespaceList) that omit apiVersion or
// kind inherit them from the list, so scope checks see the item's actual type.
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
	itemKind := ""
	if listKind != "List" && strings.HasSuffix(listKind, "List") {
		itemKind = strings.TrimSuffix(listKind, "List")
	}
	items := make([]*unstructured.Unstructured, 0, len(resourceList.Items))
	for i := range resourceList.Items {
		item := &resourceList.Items[i]
		if item.GetAPIVersion() == "" && apiVersion != "" {
			item.SetAPIVersion(apiVersion)
		}
		if item.GetKind() == "" && itemKind != "" {
			item.SetKind(itemKind)
		}
		items = append(items, item)
	}
	return items, nil
}
