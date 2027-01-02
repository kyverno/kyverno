package common

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/log"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/resource"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/source"
	crdscheme "github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/utils/scheme"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	apiv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/restmapper"
)

// GetResourceAccordingToResourcePath - get resources according to the resource path
func GetResourceAccordingToResourcePath(
	out io.Writer,
	fs billy.Filesystem,
	resourcePaths []string,
	cluster bool,
	policies []engineapi.GenericPolicy,
	dClient dclient.Interface,
	namespace string,
	policyReport bool,
	clusterWideResources bool,
	policyResourcePath string,
	resourceOptions loader.ResourceOptions,
	showPerformance bool,
) (resources []*unstructured.Unstructured, err error) {
	return getResourcesAccordingToResourcePath(out, fs, resourcePaths, cluster, policies, dClient, namespace, policyReport, clusterWideResources, policyResourcePath, resourceOptions, showPerformance, false)
}

// GetParameterResourcesAccordingToResourcePath loads admission policy parameter resources
// without injecting a default namespace into kinds whose scope is unknown.
func GetParameterResourcesAccordingToResourcePath(
	out io.Writer,
	fs billy.Filesystem,
	resourcePaths []string,
	cluster bool,
	policies []engineapi.GenericPolicy,
	dClient dclient.Interface,
	namespace string,
	policyReport bool,
	clusterWideResources bool,
	policyResourcePath string,
	resourceOptions loader.ResourceOptions,
	showPerformance bool,
) (resources []*unstructured.Unstructured, err error) {
	return getResourcesAccordingToResourcePath(out, fs, resourcePaths, cluster, policies, dClient, namespace, policyReport, clusterWideResources, policyResourcePath, resourceOptions, showPerformance, true)
}

func getResourcesAccordingToResourcePath(
	out io.Writer,
	fs billy.Filesystem,
	resourcePaths []string,
	cluster bool,
	policies []engineapi.GenericPolicy,
	dClient dclient.Interface,
	namespace string,
	policyReport bool,
	clusterWideResources bool,
	policyResourcePath string,
	resourceOptions loader.ResourceOptions,
	showPerformance bool,
	preserveUnknownNamespace bool,
) (resources []*unstructured.Unstructured, err error) {
	if fs != nil {
		resources, err = getResourcesWithTest(out, fs, resourcePaths, policyResourcePath, preserveUnknownNamespace)
		if err != nil {
			return nil, fmt.Errorf("failed to extract the resources (%w)", err)
		}
	} else if preserveUnknownNamespace {
		seenPaths := make(map[string]struct{}, len(resourcePaths))
		stdinRead := false
		fetchPath := func(p string) ([]*unstructured.Unstructured, error) {
			key := p
			if !source.IsHttp(p) {
				if abs, err := filepath.Abs(p); err == nil {
					key = abs
				} else {
					key = filepath.Clean(p)
				}
			}
			if _, exists := seenPaths[key]; exists {
				return nil, nil
			}
			seenPaths[key] = struct{}{}
			var fetched []*unstructured.Unstructured
			if clusterWideResources {
				fetcher := &ResourceFetcher{
					Out:                      out,
					Policies:                 policies,
					ResourcePaths:            []string{p},
					Client:                   dClient,
					Cluster:                  cluster,
					Namespace:                "",
					PolicyReport:             policyReport,
					ClusterWideResources:     clusterWideResources,
					ResourceOptions:          resourceOptions,
					ShowPerformance:          showPerformance,
					PreserveUnknownNamespace: true,
				}
				clusterResources, err := fetcher.GetResources()
				if err != nil {
					return nil, err
				}
				fetched = append(fetched, clusterResources...)
				if namespace == "" {
					return fetched, nil
				}
			}
			fetcher := &ResourceFetcher{
				Out:                      out,
				Policies:                 policies,
				ResourcePaths:            []string{p},
				Client:                   dClient,
				Cluster:                  cluster,
				Namespace:                namespace,
				PolicyReport:             policyReport,
				ClusterWideResources:     false,
				ResourceOptions:          resourceOptions,
				ShowPerformance:          showPerformance,
				PreserveUnknownNamespace: true,
			}
			namespaceResources, err := fetcher.GetResources()
			if err != nil {
				return nil, err
			}
			return append(fetched, namespaceResources...), nil
		}
		for _, p := range resourcePaths {
			if source.IsStdin(p) {
				if stdinRead {
					continue
				}
				stdinRead = true
				yamlBytes, err := io.ReadAll(os.Stdin)
				if err != nil {
					return nil, fmt.Errorf("failed to read parameter resources from stdin (%w)", err)
				}
				parsed, err := resource.GetUnstructuredParameterResources(yamlBytes)
				if err != nil {
					return nil, fmt.Errorf("failed to extract the resources (%w)", err)
				}
				resources = append(resources, parsed...)
				continue
			}
			if source.IsHttp(p) {
				fetched, err := fetchPath(p)
				if err != nil {
					return nil, err
				}
				resources = append(resources, fetched...)
				continue
			}
			fileDesc, err := os.Stat(p)
			if err != nil {
				return nil, err
			}
			if fileDesc.IsDir() {
				files, err := os.ReadDir(p)
				if err != nil {
					return nil, fmt.Errorf("failed to parse %v (%w)", p, err)
				}
				for _, file := range files {
					if file.IsDir() {
						continue
					}
					ext := filepath.Ext(file.Name())
					if ext == ".yaml" || ext == ".yml" {
						fetched, err := fetchPath(filepath.Join(p, file.Name()))
						if err != nil {
							return nil, err
						}
						resources = append(resources, fetched...)
					}
				}
				continue
			}
			fetched, err := fetchPath(p)
			if err != nil {
				return nil, err
			}
			resources = append(resources, fetched...)
		}
	} else {
		if len(resourcePaths) > 0 && resourcePaths[0] == "-" {
			if source.IsStdin(resourcePaths[0]) {
				resourceStr := ""
				scanner := bufio.NewScanner(os.Stdin)
				for scanner.Scan() {
					resourceStr = resourceStr + scanner.Text() + "\n"
				}
				if err := scanner.Err(); err != nil {
					return nil, fmt.Errorf("failed to read resources from stdin (%w)", err)
				}

				yamlBytes := []byte(resourceStr)
				resources, err = resource.GetUnstructuredResources(yamlBytes)
				if err != nil {
					return nil, fmt.Errorf("failed to extract the resources (%w)", err)
				}
			}
		} else {
			if len(resourcePaths) > 0 {
				fileDesc, err := os.Stat(resourcePaths[0])
				if err != nil {
					return nil, err
				}
				if fileDesc.IsDir() {
					files, err := os.ReadDir(resourcePaths[0])
					if err != nil {
						return nil, fmt.Errorf("failed to parse %v (%w)", resourcePaths[0], err)
					}
					listOfFiles := make([]string, 0)
					for _, file := range files {
						ext := filepath.Ext(file.Name())
						if ext == ".yaml" || ext == ".yml" {
							listOfFiles = append(listOfFiles, filepath.Join(resourcePaths[0], file.Name()))
						}
					}
					resourcePaths = listOfFiles
				}
			}
			if clusterWideResources {
				fetcher := &ResourceFetcher{
					Out:                  out,
					Policies:             policies,
					ResourcePaths:        resourcePaths,
					Client:               dClient,
					Cluster:              cluster,
					Namespace:            "",
					PolicyReport:         policyReport,
					ClusterWideResources: clusterWideResources,
					ResourceOptions:      resourceOptions,
					ShowPerformance:      showPerformance,
				}
				resources, err := fetcher.GetResources()
				if err != nil {
					return resources, err
				}
				if namespace == "" {
					return resources, nil
				}
			}
			fetcher := &ResourceFetcher{
				Out:                  out,
				Policies:             policies,
				ResourcePaths:        resourcePaths,
				Client:               dClient,
				Cluster:              cluster,
				Namespace:            namespace,
				PolicyReport:         policyReport,
				ClusterWideResources: false,
				ResourceOptions:      resourceOptions,
				ShowPerformance:      showPerformance,
			}
			namespaceResources, err := fetcher.GetResources()
			if err != nil {
				return resources, err
			}
			resources = append(resources, namespaceResources...)
		}
	}
	if preserveUnknownNamespace {
		return DeduplicateParameterResources(resources)
	}
	return resources, err
}

type parameterResourceKey struct {
	gvk       schema.GroupVersionKind
	namespace string
	name      string
}

// DeduplicateParameterResources validates and deduplicates admission policy parameter resources.
// Identical duplicate objects are collapsed, while unnamed parameter objects or conflicting
// definitions with the same (GVK, namespace, name) return an error.
func DeduplicateParameterResources(resources []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	seen := make(map[parameterResourceKey]*unstructured.Unstructured, len(resources))
	unique := make([]*unstructured.Unstructured, 0, len(resources))
	for _, r := range resources {
		if r == nil {
			continue
		}
		if r.GetName() == "" {
			return nil, fmt.Errorf("parameter resource %s is missing metadata.name", r.GroupVersionKind().String())
		}
		key := parameterResourceKey{
			gvk:       r.GroupVersionKind(),
			namespace: r.GetNamespace(),
			name:      r.GetName(),
		}
		if prev, exists := seen[key]; exists {
			if equality.Semantic.DeepEqual(prev.Object, r.Object) {
				continue
			}
			id := key.name
			if key.namespace != "" {
				id = key.namespace + "/" + key.name
			}
			return nil, fmt.Errorf("conflicting duplicate parameter resource %s %s", key.gvk.String(), id)
		}
		seen[key] = r
		unique = append(unique, r)
	}
	return unique, nil
}

func GetGitBranchOrPolicyPaths(gitBranch, repoURL string, policyPaths ...string) (string, string) {
	var gitPathToYamls string
	if gitBranch == "" {
		gitPathToYamls = "/"
		if string(policyPaths[0][len(policyPaths[0])-1]) == "/" {
			gitBranch = strings.ReplaceAll(policyPaths[0], repoURL+"/", "")
		} else {
			gitBranch = strings.ReplaceAll(policyPaths[0], repoURL, "")
		}
		if gitBranch == "" {
			gitBranch = "main"
		} else if string(gitBranch[0]) == "/" {
			gitBranch = gitBranch[1:]
		}
		return gitBranch, gitPathToYamls
	}
	if string(policyPaths[0][len(policyPaths[0])-1]) == "/" {
		gitPathToYamls = strings.ReplaceAll(policyPaths[0], repoURL+"/", "/")
	} else {
		gitPathToYamls = strings.ReplaceAll(policyPaths[0], repoURL, "/")
	}
	return gitBranch, gitPathToYamls
}

// ReadFile reads a file from either a billy.Filesystem or the local filesystem.
func ReadFile(f billy.Filesystem, filepath string) ([]byte, error) {
	if f != nil {
		file, err := f.Open(filepath)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return io.ReadAll(file)
	}
	return os.ReadFile(filepath)
}

// LoadYAML loads a YAML file and unmarshals it into a value of type T.
// T must be a pointer type that can be unmarshaled from YAML.
func LoadYAML[T any](f billy.Filesystem, filepath string, newInstance func() T) (T, error) {
	var zero T
	yamlBytes, err := ReadFile(f, filepath)
	if err != nil {
		return zero, err
	}
	vals := newInstance()
	if err := yaml.UnmarshalStrict(yamlBytes, vals); err != nil {
		return zero, err
	}
	return vals, nil
}

func LoadCrdsFromPath(path string) error {
	return LoadCrdsFromPaths([]string{path})
}

// LoadCrdsFromPaths loads CRDs from all given paths and registers them together so
// earlier CRD files are not overwritten by later ones.
func LoadCrdsFromPaths(paths []string) error {
	var crds []*apiv1.CustomResourceDefinition
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		absPath, err := getCrdFilePath(path)
		if err != nil {
			return err
		}
		fileCRDs, err := readCRDsFromFile(absPath)
		if err != nil {
			return err
		}
		crds = append(crds, fileCRDs...)
	}

	return RegisterCRDs(crds)
}

func RegisterCRDs(crds []*apiv1.CustomResourceDefinition) error {
	apiGroupResources := make([]*restmapper.APIGroupResources, 0, len(crds))
	for _, crd := range crds {
		apiGroupResources = append(apiGroupResources, apiGroupResourcesFromCRD(crd))
	}

	return addResourceGroups(apiGroupResources)
}

func getCrdFilePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("path is empty")
	}

	if path[len(path)-1] == '/' {
		path = path[:len(path)-1]
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path: %w", err)
	}

	ext := filepath.Ext(absPath)
	if ext != ".yaml" && ext != ".yml" {
		return "", fmt.Errorf("CRD file must have .yaml or .yml extension: %s", absPath)
	}
	if _, err := os.Stat(absPath); os.IsNotExist(err) {
		return "", fmt.Errorf("CRD file does not exist at path: %s", absPath)
	}
	return absPath, nil
}

func readCRDsFromFile(path string) ([]*apiv1.CustomResourceDefinition, error) {
	content, err := os.ReadFile(path) // #nosec G304
	if err != nil {
		return nil, err
	}
	return ReadCRDsFromBytes(path, content)
}

// ReadCRDsFromBytes decodes all v1 CustomResourceDefinition documents from YAML bytes.
// Non-CRD documents are skipped for mixed-manifest compatibility, while malformed YAML
// or malformed CustomResourceDefinition documents return an error.
func ReadCRDsFromBytes(path string, content []byte) ([]*apiv1.CustomResourceDefinition, error) {
	decoder := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(content)))
	crdscheme.Setup()
	var crds []*apiv1.CustomResourceDefinition

	for {
		doc, err := decoder.Read()
		if err != nil {
			if err == io.EOF {
				return crds, nil
			}
			return nil, err
		}

		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}

		jsonData, err := yaml.ToJSON(doc)
		if err != nil {
			return nil, fmt.Errorf("failed to parse YAML in CRD file %s: %w", path, err)
		}

		var typeMeta metav1.TypeMeta
		if err := json.Unmarshal(jsonData, &typeMeta); err != nil {
			return nil, fmt.Errorf("failed to inspect object in CRD file %s: %w", path, err)
		}
		if typeMeta.Kind != "CustomResourceDefinition" {
			log.Log.V(3).Info("decoded object is not a CRD, skipping", "kind", typeMeta.Kind, "path", path)
			continue
		}

		obj, _, err := crdscheme.Decoder.Decode(jsonData, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to decode CRD in %s: %w", path, err)
		}

		if _, ok := obj.(*apiv1.CustomResourceDefinition); !ok {
			return nil, fmt.Errorf("decoded object in %s is not a v1 CustomResourceDefinition", path)
		}

		crd := &apiv1.CustomResourceDefinition{}
		if err := yaml.UnmarshalStrict(doc, crd); err != nil {
			return nil, fmt.Errorf("failed to decode CRD in %s: %w", path, err)
		}

		crds = append(crds, crd)
	}
}

func apiGroupResourcesFromCRD(crd *apiv1.CustomResourceDefinition) *restmapper.APIGroupResources {
	versionedResources := make(map[string][]metav1.APIResource)
	var preferredVersion string

	// Find preferred version (storage: true)
	for _, v := range crd.Spec.Versions {
		if v.Storage {
			preferredVersion = v.Name
			break
		}
	}

	// For each served version, build resource list (including subresources)
	for _, v := range crd.Spec.Versions {
		if !v.Served {
			continue
		}
		var resources []metav1.APIResource

		// Main resource
		resources = append(resources, metav1.APIResource{
			Name:         crd.Spec.Names.Plural,
			SingularName: crd.Spec.Names.Singular,
			Namespaced:   crd.Spec.Scope == apiv1.NamespaceScoped,
			Kind:         crd.Spec.Names.Kind,
			Verbs:        metav1.Verbs{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
			Group:        crd.Spec.Group,
			Version:      v.Name,
		})

		// Subresources
		if v.Subresources != nil && v.Subresources.Status != nil {
			resources = append(resources, metav1.APIResource{
				Name:         crd.Spec.Names.Plural + "/status",
				SingularName: crd.Spec.Names.Singular,
				Namespaced:   crd.Spec.Scope == apiv1.NamespaceScoped,
				Kind:         crd.Spec.Names.Kind,
				Verbs:        metav1.Verbs{"get", "update", "patch"},
				Group:        crd.Spec.Group,
				Version:      v.Name,
			})
		}
		if v.Subresources != nil && v.Subresources.Scale != nil {
			resources = append(resources, metav1.APIResource{
				Name:         crd.Spec.Names.Plural + "/scale",
				SingularName: crd.Spec.Names.Singular,
				Namespaced:   crd.Spec.Scope == apiv1.NamespaceScoped,
				Kind:         "Scale",
				Verbs:        metav1.Verbs{"get", "update", "patch"},
				Group:        crd.Spec.Group,
				Version:      v.Name,
			})
		}

		versionedResources[v.Name] = resources
	}

	// Build APIGroup
	group := metav1.APIGroup{
		Name:     crd.Spec.Group,
		Versions: []metav1.GroupVersionForDiscovery{},
		PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: crd.Spec.Group + "/" + preferredVersion,
			Version:      preferredVersion,
		},
	}
	for _, v := range crd.Spec.Versions {
		if v.Served {
			group.Versions = append(group.Versions, metav1.GroupVersionForDiscovery{
				GroupVersion: crd.Spec.Group + "/" + v.Name,
				Version:      v.Name,
			})
		}
	}

	return &restmapper.APIGroupResources{
		Group:              group,
		VersionedResources: versionedResources,
	}
}

func addResourceGroups(resources []*restmapper.APIGroupResources) error {
	processor := data.GetProcessor()
	if processor == nil {
		if len(resources) == 0 {
			return nil
		}
		panic("adding resource groups to a nil crd processor. exiting")
	}
	processor.UpdateResourceGroups(resources)
	return nil
}
