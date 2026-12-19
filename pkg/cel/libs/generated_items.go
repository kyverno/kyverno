package libs

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// generatedItems returns the resources a generate expression produced: the items of a List, or
// the resource itself. Items of a typed list (for example NamespaceList) that omit apiVersion or
// kind inherit them from the list, so scope checks see the item's actual type. An item kind is
// only inferred when the list kind follows <kind>List and the kind resolves through the mapper;
// a custom listKind (CRD spec.names.listKind) cannot be mapped back to its kind safely, so a list
// with untyped items is rejected instead of being rewritten with a guessed kind.
func generatedItems(resource *unstructured.Unstructured, mapper meta.RESTMapper) ([]*unstructured.Unstructured, error) {
	if !resource.IsList() {
		return []*unstructured.Unstructured{resource}, nil
	}
	resourceList, err := resource.ToList()
	if err != nil {
		return nil, err
	}
	apiVersion := resource.GetAPIVersion()
	listKind := resource.GetKind()
	itemKind := listItemKind(apiVersion, listKind, mapper)
	items := make([]*unstructured.Unstructured, 0, len(resourceList.Items))
	for i := range resourceList.Items {
		item := &resourceList.Items[i]
		if item.GetAPIVersion() == "" && apiVersion != "" {
			item.SetAPIVersion(apiVersion)
		}
		if item.GetKind() == "" {
			if itemKind == "" {
				return nil, fmt.Errorf("unable to determine item kind for list %s/%s; set kind on the list items or its listKind to <kind>List", apiVersion, listKind)
			}
			item.SetKind(itemKind)
		}
		items = append(items, item)
	}
	return items, nil
}

func listItemKind(apiVersion, listKind string, mapper meta.RESTMapper) string {
	if listKind == "" || listKind == "List" || !strings.HasSuffix(listKind, "List") {
		return ""
	}
	candidate := strings.TrimSuffix(listKind, "List")
	if candidate == "" {
		return ""
	}
	if mapper == nil {
		return candidate
	}
	groupVersion, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return ""
	}
	if _, err := mapper.RESTMapping(schema.GroupKind{Group: groupVersion.Group, Kind: candidate}, groupVersion.Version); err != nil {
		return ""
	}
	return candidate
}
