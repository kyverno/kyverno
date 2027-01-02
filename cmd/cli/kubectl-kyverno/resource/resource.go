package resource

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/source"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/utils"
	yamlutils "github.com/kyverno/kyverno/ext/yaml"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/scheme"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/yaml"
)

func GetUnstructuredResources(resourceBytes []byte) ([]*unstructured.Unstructured, error) {
	return getUnstructuredResources(resourceBytes, true)
}

// GetUnstructuredParameterResources parses YAML documents for admission policy parameters.
// Unlike GetUnstructuredResources, it only defaults an omitted metadata.namespace to "default"
// when the resource kind is known to be namespaced, leaving cluster-scoped and unknown custom
// resource kinds unnamespaced.
func GetUnstructuredParameterResources(resourceBytes []byte) ([]*unstructured.Unstructured, error) {
	return getUnstructuredResources(resourceBytes, false)
}

func getUnstructuredResources(resourceBytes []byte, defaultUnknownNamespace bool) ([]*unstructured.Unstructured, error) {
	documents, err := yamlutils.SplitDocuments(resourceBytes)
	if err != nil {
		return nil, err
	}
	resources := make([]*unstructured.Unstructured, 0, len(documents))
	for _, document := range documents {
		resource, err := yamlToUnstructured(document, defaultUnknownNamespace)
		if err != nil {
			return nil, err
		}
		expanded, err := expandIfListWithOptions(resource, defaultUnknownNamespace)
		if err != nil {
			return nil, err
		}
		resources = append(resources, expanded...)
	}
	return resources, nil
}

func FlattenResources(resources []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	var results []*unstructured.Unstructured
	for _, r := range resources {
		expanded, err := ExpandIfList(r)
		if err != nil {
			return nil, err
		}
		results = append(results, expanded...)
	}
	return results, nil
}

func isListResource(res *unstructured.Unstructured) bool {
	if res == nil {
		return false
	}
	kind := res.GetKind()
	if kind == "List" {
		return true
	}
	if !strings.HasSuffix(kind, "List") {
		return false
	}

	gvk := res.GroupVersionKind()
	if kubescheme.Scheme.Recognizes(gvk) {
		obj, err := kubescheme.Scheme.New(gvk)
		if err == nil && meta.IsListType(obj) {
			return true
		}
	}

	if isKnownResourceKind(res.GetAPIVersion(), kind) {
		return false
	}

	baseKind := strings.TrimSuffix(kind, "List")
	if isKnownResourceKind(res.GetAPIVersion(), baseKind) {
		return true
	}

	return false
}

func ExpandIfList(res *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	return expandIfListWithOptions(res, true)
}

func expandIfListWithOptions(res *unstructured.Unstructured, defaultUnknownNamespace bool) ([]*unstructured.Unstructured, error) {
	if res == nil {
		return nil, nil
	}
	if isListResource(res) {
		if res.IsList() {
			list, err := res.ToList()
			if err != nil {
				return nil, err
			}
			var results []*unstructured.Unstructured
			for i := range list.Items {
				item := &list.Items[i]
				if strings.HasSuffix(res.GetKind(), "List") && res.GetKind() != "List" {
					if item.GetKind() == "" {
						item.SetKind(strings.TrimSuffix(res.GetKind(), "List"))
					}
					if item.GetAPIVersion() == "" {
						item.SetAPIVersion(res.GetAPIVersion())
					}
				}
				if item.GetNamespace() == "" && shouldDefaultNamespace(item.GetAPIVersion(), item.GetKind(), defaultUnknownNamespace) {
					if res.GetNamespace() != "" {
						item.SetNamespace(res.GetNamespace())
					} else {
						item.SetNamespace("default")
					}
				}
				normalizeNilMaps(item.Object)
				expanded, err := expandIfListWithOptions(item, defaultUnknownNamespace)
				if err != nil {
					return nil, err
				}
				results = append(results, expanded...)
			}
			return results, nil
		}
		return nil, nil
	}
	return []*unstructured.Unstructured{res}, nil
}

func expandIfList(res *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	return ExpandIfList(res)
}

func YamlToUnstructured(resourceYaml []byte) (*unstructured.Unstructured, error) {
	return yamlToUnstructured(resourceYaml, true)
}

func yamlToUnstructured(resourceYaml []byte, defaultUnknownNamespace bool) (*unstructured.Unstructured, error) {
	decode := scheme.Codecs.UniversalDeserializer().Decode
	_, metaData, decodeErr := decode(resourceYaml, nil, nil)
	if decodeErr != nil {
		if !strings.Contains(decodeErr.Error(), "no kind") {
			return nil, decodeErr
		}
	}
	resourceJSON, err := yaml.YAMLToJSON(resourceYaml)
	if err != nil {
		return nil, err
	}
	resource, err := kubeutils.BytesToUnstructured(resourceJSON)
	if err != nil {
		return nil, err
	}
	if decodeErr == nil {
		resource.SetGroupVersionKind(*metaData)
	}
	if resource.GetNamespace() == "" && shouldDefaultNamespace(resource.GetAPIVersion(), resource.GetKind(), defaultUnknownNamespace) {
		resource.SetNamespace("default")
	}
	// Normalize nil map fields to empty maps
	// This handles cases where YAML has keys without values (e.g., "annotations:")
	// which are technically invalid but generated by some Helm charts
	normalizeNilMaps(resource.Object)
	return resource, nil
}

func shouldDefaultNamespace(apiVersion, kind string, defaultUnknownNamespace bool) bool {
	if defaultUnknownNamespace {
		return !isClusterScopedKind(apiVersion, kind)
	}
	return isKnownNamespacedKind(apiVersion, kind)
}

// DefaultParameterNamespace defaults an omitted metadata.namespace to "default"
// when the resource kind is known to be namespaced, leaving cluster-scoped and
// unknown custom resource kinds unnamespaced.
func DefaultParameterNamespace(res *unstructured.Unstructured) {
	if res == nil || res.GetNamespace() != "" {
		return
	}
	if isKnownNamespacedKind(res.GetAPIVersion(), res.GetKind()) {
		res.SetNamespace("default")
	}
}

// should be able to specify a single resource in a multi yaml file, dont error out when there are multiple resource
func GetResourceFromPath(fs billy.Filesystem, path string, apiVersion, kind, resourceNamespace, resourceName string) (*unstructured.Unstructured, error) {
	var resourceBytes []byte
	if fs == nil {
		data, err := GetFileBytes(path)
		if err != nil {
			return nil, err
		}
		resourceBytes = data
	} else {
		file, err := fs.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			return nil, err
		}
		resourceBytes = data
	}
	resources, err := GetUnstructuredResources(resourceBytes)
	if err != nil {
		return nil, err
	}

	for _, r := range resources {
		name := r.GetName()
		ns := r.GetNamespace()
		apiv := r.GetAPIVersion()
		k := r.GetKind()

		if apiv == apiVersion && k == kind && name == resourceName && ns == resourceNamespace {
			return r, nil
		}
	}
	return nil, fmt.Errorf("resource with name %s not found in manifest", resourceName)
}

var remoteHTTPTimeout = utils.RemoteHTTPTimeout

func GetFileBytes(path string) ([]byte, error) {
	if source.IsHttp(path) {
		// We accept here that a random URL might be called based on user provided input.
		ctx, cancel := context.WithTimeout(context.Background(), remoteHTTPTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to process %v: %w", path, err)
		}
		resp, err := utils.RemoteHTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to process %v: %w", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("failed to fetch resource from %s: HTTP %s", path, resp.Status)
		}
		file, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to process %v: %w", path, err)
		}
		return file, nil
	} else {
		path = filepath.Clean(path)
		// We accept the risk of including a user provided file here.
		file, err := os.ReadFile(path) // #nosec G304
		if err != nil {
			return nil, err
		}
		return file, nil
	}
}

// normalizeNilMaps recursively walks through the object and converts nil values to empty maps
// for known Kubernetes map fields like annotations, labels, etc.
// This is needed because some Helm charts generate YAML with nil map values (e.g., "annotations:")
// which are valid for Kubernetes but can cause issues with pattern matching in policies.
func normalizeNilMaps(obj map[string]interface{}) {
	// List of known Kubernetes fields that should be maps, not nil
	mapFields := map[string]bool{
		"annotations":  true,
		"labels":       true,
		"matchLabels":  true,
		"nodeSelector": true,
		"data":         true,
		"stringData":   true,
	}

	for key, value := range obj {
		// If the value is nil and the key is a known map field, convert to empty map
		if value == nil && mapFields[key] {
			obj[key] = make(map[string]interface{})
			continue
		}

		// Recursively process nested maps
		if nestedMap, ok := value.(map[string]interface{}); ok {
			normalizeNilMaps(nestedMap)
		}

		// Recursively process slices of maps
		if slice, ok := value.([]interface{}); ok {
			for _, item := range slice {
				if itemMap, ok := item.(map[string]interface{}); ok {
					normalizeNilMaps(itemMap)
				}
			}
		}
	}
}

func getAPIGroupResources() []*restmapper.APIGroupResources {
	apiGroupResources, err := data.APIGroupResources()
	if err != nil {
		return nil
	}

	// Clone to avoid mutating the cached slice returned by data.APIGroupResources().
	apiGroupResources = append(apiGroupResources[:0:0], apiGroupResources...)

	if processor := data.GetProcessor(); processor != nil {
		if extra := processor.GetResourceGroups(); len(extra) > 0 {
			apiGroupResources = append(apiGroupResources, extra...)
		}
	}
	return apiGroupResources
}

func isClusterScopedKind(apiVersion, kind string) bool {
	groupName := ""
	if parts := strings.Split(apiVersion, "/"); len(parts) == 2 {
		groupName = parts[0]
	}

	for _, group := range getAPIGroupResources() {
		if groupName != "" && group.Group.Name != groupName {
			continue
		}

		for _, resources := range group.VersionedResources {
			for _, resource := range resources {
				if resource.Kind == kind {
					return !resource.Namespaced
				}
			}
		}
	}

	return false
}

func isKnownNamespacedKind(apiVersion, kind string) bool {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return false
	}

	for _, group := range getAPIGroupResources() {
		if group.Group.Name != gv.Group {
			continue
		}
		for _, res := range group.VersionedResources[gv.Version] {
			if res.Kind == kind {
				return res.Namespaced
			}
		}
	}

	return false
}

func isKnownResourceKind(apiVersion, kind string) bool {
	groupName := ""
	if parts := strings.Split(apiVersion, "/"); len(parts) == 2 {
		groupName = parts[0]
	}

	for _, group := range getAPIGroupResources() {
		if groupName != "" && group.Group.Name != groupName {
			continue
		}

		for _, resources := range group.VersionedResources {
			for _, resource := range resources {
				if resource.Kind == kind {
					return true
				}
			}
		}
	}

	return false
}
