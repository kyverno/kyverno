package common

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/log"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/resource"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	utils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

var errOpenResourceFile = errors.New("open resource file")

type resourceTypeInfo struct {
	gvkMap         map[schema.GroupVersionKind]bool
	subresourceMap map[subresourceKey]v1alpha1.Subresource
}

// subresourceKey distinguishes endpoints that return the same GVK, such as status and resize or different parents' scale endpoints.
type subresourceKey struct {
	schema.GroupVersionKind
	parent schema.GroupVersionResource
	name   string
}

// ResourceRequestInfo identifies a discovered subresource endpoint independently of its response object.
type ResourceRequestInfo struct {
	ParentKind     schema.GroupVersionKind
	ParentResource schema.GroupVersionResource
	Subresource    string
}

type ResourceFetcher struct {
	RequestInfo          map[*unstructured.Unstructured]ResourceRequestInfo
	Out                  io.Writer
	WarningOut           io.Writer
	Policies             []engineapi.GenericPolicy
	ResourcePaths        []string
	Client               dclient.Interface
	Cluster              bool
	Namespace            string
	PolicyReport         bool
	ClusterWideResources bool
	ResourceOptions      loader.ResourceOptions
	ShowPerformance      bool
}

// GetResources gets matched resources by the given policies
// The resources are fetched from:
// - local paths, if given
// - the k8s cluster, if given
func (rf *ResourceFetcher) GetResources() ([]*unstructured.Unstructured, error) {
	resources := make([]*unstructured.Unstructured, 0)
	var err error

	if rf.Cluster && rf.Client != nil {
		resources, err = rf.getFromCluster()
		if err != nil {
			return resources, err
		}
	} else if len(rf.ResourcePaths) > 0 {
		resources, err = rf.getFromLocalFiles()
		if err != nil {
			return resources, err
		}
	}
	return resources, err
}

func (rf *ResourceFetcher) getFromLocalFiles() ([]*unstructured.Unstructured, error) {
	resources := make([]*unstructured.Unstructured, 0)
	for _, path := range rf.ResourcePaths {
		resourceBytes, err := resource.GetFileBytes(path)
		if err != nil {
			if rf.PolicyReport {
				log.Log.V(3).Info(fmt.Sprintf("failed to load resources: %s.", path), "error", err)
			} else {
				fmt.Fprintf(rf.Out, "\n----------------------------------------------------------------------\nfailed to load resources: %s. \nerror: %s\n----------------------------------------------------------------------\n", path, err)
			}
			continue
		}

		getResources, err := resource.GetUnstructuredResources(resourceBytes)
		if err != nil {
			return nil, err
		}

		resources = append(resources, getResources...)
	}
	return resources, nil
}

// getFromCluster fetches resources from the cluster.
// It will first extract the matched resources from the policies.
// Then it will fetch the resources from the cluster.
func (rf *ResourceFetcher) getFromCluster() ([]*unstructured.Unstructured, error) {
	resources := make([]*unstructured.Unstructured, 0)
	info := &resourceTypeInfo{
		gvkMap:         make(map[schema.GroupVersionKind]bool),
		subresourceMap: make(map[subresourceKey]v1alpha1.Subresource),
	}
	// extract the matched resources from the policies.
	if err := rf.extractResourcesFromPolicies(info); err != nil {
		return nil, err
	}
	resourceMap := make(map[string]*unstructured.Unstructured)
	var preloadedParents map[schema.GroupVersionKind][]unstructured.Unstructured
	// Load ordinary resources concurrently even when subresources also match.
	// The concurrent loader accepts GVKs only and cannot address subresource endpoints.
	if rf.ResourceOptions.Concurrency > 1 && len(info.gvkMap) > 0 {
		log.Log.V(3).Info("Loading resources concurrently", "count", len(info.gvkMap))
		// Convert gvkMaps to slice
		gvks := make([]schema.GroupVersionKind, 0, len(info.gvkMap))
		for gvk := range info.gvkMap {
			gvks = append(gvks, gvk)
		}
		opts := rf.ResourceOptions
		opts.Namespace = rf.Namespace
		opts.ResourceTypes = gvks
		resourceList, err := loader.LoadResourcesConcurrent(rf.Policies, rf.Client, opts, rf.ShowPerformance)
		if err != nil {
			return nil, err
		}
		if len(info.subresourceMap) > 0 {
			preloadedParents = make(map[schema.GroupVersionKind][]unstructured.Unstructured, len(info.gvkMap))
			for gvk := range info.gvkMap {
				preloadedParents[gvk] = []unstructured.Unstructured{}
			}
		}
		for _, resource := range resourceList {
			gvk := resource.GroupVersionKind()
			key := fmt.Sprintf("%s::%s::%s", gvk, resource.GetNamespace(), resource.GetName())
			copied := resource.DeepCopy()
			if preloadedParents != nil {
				if _, exists := resourceMap[key]; !exists {
					preloadedParents[gvk] = append(preloadedParents[gvk], *copied)
				}
			}
			resourceMap[key] = copied
		}
		// Only subresources remain for the sequential loader. Keep their endpoint
		// identities separate when merging with the concurrently loaded parents.
		info = &resourceTypeInfo{subresourceMap: info.subresourceMap}
	}
	if len(info.gvkMap) > 0 || len(info.subresourceMap) > 0 {
		start := time.Now()
		log.Log.V(3).Info("Loading resources sequentially...")
		sequentialResources, err := rf.listResourcesWithPreloaded(context.Background(), info, preloadedParents)
		if err != nil {
			return nil, err
		}
		for key, resource := range sequentialResources {
			resourceMap[key] = resource
		}
		log.Log.V(3).Info("Loaded resources in", "duration", time.Since(start))
	}
	if len(rf.ResourcePaths) == 0 {
		for _, rr := range resourceMap {
			resources = append(resources, rr)
		}
	} else {
		for _, resourcePath := range rf.ResourcePaths {
			lenOfResource := len(resources)
			baseName := filepath.Base(resourcePath)
			nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
			for rn, rr := range resourceMap {
				s := strings.Split(rn, "::")
				name := s[len(s)-1]
				if name == resourcePath || name == baseName || name == nameNoExt || rr.GetName() == resourcePath || rr.GetName() == baseName || rr.GetName() == nameNoExt {
					resources = append(resources, rr)
				}
			}
			if lenOfResource >= len(resources) {
				if rf.PolicyReport {
					log.Log.V(3).Info(fmt.Sprintf("%s not found in cluster", resourcePath))
				} else {
					fmt.Fprintf(rf.Out, "\n----------------------------------------------------------------------\nresource %s not found in cluster\n----------------------------------------------------------------------\n", resourcePath)
				}
				return nil, fmt.Errorf("%s not found in cluster", resourcePath)
			}
		}
	}
	return resources, nil
}

func (rf *ResourceFetcher) extractResourcesFromPolicies(info *resourceTypeInfo) error {
	for _, policy := range rf.Policies {
		var matchResources *admissionregistrationv1.MatchResources
		if vap := policy.AsValidatingAdmissionPolicy(); vap != nil {
			matchResources = vap.GetDefinition().Spec.MatchConstraints
		} else if vp := policy.AsValidatingPolicy(); vp != nil {
			matchResources = vp.Spec.MatchConstraints
		} else if nvp := policy.AsNamespacedValidatingPolicy(); nvp != nil {
			matchResources = nvp.Spec.MatchConstraints
		} else if ivp := policy.AsImageValidatingPolicy(); ivp != nil {
			matchResources = ivp.Spec.MatchConstraints
		} else if nivp := policy.AsNamespacedImageValidatingPolicy(); nivp != nil {
			matchResources = nivp.Spec.MatchConstraints
		} else if dp := policy.AsDeletingPolicy(); dp != nil {
			matchResources = dp.GetDeletingPolicySpec().MatchConstraints
		} else if mapPolicy := policy.AsMutatingAdmissionPolicy(); mapPolicy != nil {
			converted := admissionpolicy.ConvertMatchResources(mapPolicy.GetDefinition().Spec.MatchConstraints)
			matchResources = converted
		} else if gpol := policy.AsGeneratingPolicy(); gpol != nil {
			matchResources = gpol.Spec.MatchConstraints
		} else if ngpol := policy.AsNamespacedGeneratingPolicy(); ngpol != nil {
			matchResources = ngpol.Spec.MatchConstraints
		} else if mp := policy.AsMutatingPolicy(); mp != nil {
			matchResources = mp.Spec.MatchConstraints
		} else if nmp := policy.AsNamespacedMutatingPolicy(); nmp != nil {
			matchResources = nmp.Spec.MatchConstraints
		}
		if err := rf.getKindsFromPolicy(matchResources, info); err != nil {
			return fmt.Errorf("extract resource types for policy %s: %w", policy.GetName(), err)
		}
	}
	return nil
}

// getKindsFromPolicy will return the kinds from the following policies match block:
// 1. K8s ValidatingAdmissionPolicy
// 2. K8s MutatingAdmissionPolicy
// 3. ValidatingPolicy
func (rf *ResourceFetcher) getKindsFromPolicy(
	matchResources *admissionregistrationv1.MatchResources,
	info *resourceTypeInfo,
) error {
	if matchResources == nil {
		return nil
	}
	// The deferred REST mapper can turn partial discovery errors into no-match errors.
	if disco := rf.Client.Discovery(); disco != nil && disco.CachedDiscoveryInterface() != nil {
		_, served, err := disco.CachedDiscoveryInterface().ServerGroupsAndResources()
		if err != nil {
			if len(served) == 0 {
				return fmt.Errorf("discover API resources: %w", err)
			}
			if err := rf.handlePartialDiscovery(matchResources.ResourceRules, err); err != nil {
				return err
			}
		}
		exact, err := rf.addWildcardResources(matchResources.ResourceRules, served, info)
		if err != nil {
			return err
		}
		matchResources = &admissionregistrationv1.MatchResources{ResourceRules: exact}
	}
	restMapper, err := utils.GetRESTMapper(rf.Client)
	if err != nil {
		return fmt.Errorf("get resource mapper: %w", err)
	}
	kinds, err := admissionpolicy.GetKindsWithError(matchResources, restMapper)
	if err != nil {
		return err
	}
	for _, kind := range kinds {
		if err := rf.addToresourceTypeInfo(kind, info); err != nil {
			return err
		}
	}
	return nil
}

func matchesAdmissionSelector(pattern, value string) bool {
	return pattern == "*" || pattern == value
}

func (rf *ResourceFetcher) handlePartialDiscovery(rules []admissionregistrationv1.NamedRuleWithOperations, err error) error {
	failed, partial := discovery.GroupDiscoveryFailedErrorGroups(err)
	if !partial {
		return fmt.Errorf("discover API resources: %w", err)
	}
	var skipped []error
	for gv, cause := range failed {
		if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
			return fmt.Errorf("discover API resources for %s: %w", gv, cause)
		}
		matched := false
		for _, rule := range rules {
			for _, group := range rule.APIGroups {
				for _, version := range rule.APIVersions {
					if !matchesAdmissionSelector(group, gv.Group) || !matchesAdmissionSelector(version, gv.Version) {
						continue
					}
					if !rf.ResourceOptions.ContinueOnError || (group == gv.Group && version == gv.Version) {
						return fmt.Errorf("discover API resources for %s: %w", gv, cause)
					}
					matched = true
				}
			}
		}
		if matched {
			skipped = append(skipped, fmt.Errorf("%s: %w", gv, cause))
		}
	}
	if len(skipped) != 0 {
		warningOut := rf.WarningOut
		if warningOut == nil {
			warningOut = rf.Out
		}
		if warningOut != nil {
			fmt.Fprintf(warningOut, "Warning: cluster scan is incomplete because discovery failed for wildcard-selected APIs: %v\n", errors.Join(skipped...))
		}
	}
	return nil
}

type indexedSubresource struct {
	name     string
	resource metav1.APIResource
}

type indexedParent struct {
	gv           schema.GroupVersion
	resource     metav1.APIResource
	subresources []indexedSubresource
}

func indexServedResources(served []*metav1.APIResourceList) ([]*indexedParent, error) {
	type parentKey struct {
		gv   schema.GroupVersion
		name string
	}
	parentsByKey := make(map[parentKey]*indexedParent)
	subsByKey := make(map[parentKey][]indexedSubresource)
	parents := make([]*indexedParent, 0)

	for _, list := range served {
		if list == nil {
			continue
		}
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			return nil, fmt.Errorf("parse discovered group/version %q: %w", list.GroupVersion, err)
		}
		for _, candidate := range list.APIResources {
			if parentName, subName, hasSub := strings.Cut(candidate.Name, "/"); hasSub {
				key := parentKey{gv: gv, name: parentName}
				subsByKey[key] = append(subsByKey[key], indexedSubresource{
					name:     subName,
					resource: candidate,
				})
				continue
			}
			key := parentKey{gv: gv, name: candidate.Name}
			if _, exists := parentsByKey[key]; !exists {
				parent := &indexedParent{
					gv:       gv,
					resource: candidate,
				}
				parentsByKey[key] = parent
				parents = append(parents, parent)
			}
		}
	}

	for key, subs := range subsByKey {
		if parent := parentsByKey[key]; parent != nil {
			parent.subresources = append(parent.subresources, subs...)
		}
	}
	return parents, nil
}

// Resolve wildcard selectors using the served endpoints. The REST mapper
// requires concrete names and treats an empty group as unspecified.
func (rf *ResourceFetcher) addWildcardResources(rules []admissionregistrationv1.NamedRuleWithOperations, served []*metav1.APIResourceList, info *resourceTypeInfo) ([]admissionregistrationv1.NamedRuleWithOperations, error) {
	if info.gvkMap == nil {
		info.gvkMap = make(map[schema.GroupVersionKind]bool)
	}
	if info.subresourceMap == nil {
		info.subresourceMap = make(map[subresourceKey]v1alpha1.Subresource)
	}
	var exact []admissionregistrationv1.NamedRuleWithOperations
	var parents []*indexedParent
	indexed := false

	for _, rule := range rules {
		for _, group := range rule.APIGroups {
			for _, version := range rule.APIVersions {
				for _, resource := range rule.Resources {
					parent, subresource, _ := strings.Cut(resource, "/")
					if group != "*" && version != "*" && parent != "*" && subresource != "*" {
						exact = append(exact, admissionregistrationv1.NamedRuleWithOperations{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Rule: admissionregistrationv1.Rule{APIGroups: []string{group}, APIVersions: []string{version}, Resources: []string{resource}},
							},
						})
						continue
					}
					if !indexed {
						var err error
						parents, err = indexServedResources(served)
						if err != nil {
							return nil, err
						}
						indexed = true
					}
					for _, entry := range parents {
						if !matchesAdmissionSelector(group, entry.gv.Group) ||
							!matchesAdmissionSelector(version, entry.gv.Version) ||
							!matchesAdmissionSelector(parent, entry.resource.Name) {
							continue
						}
						if subresource == "" || subresource == "*" {
							if (!rf.ClusterWideResources || !entry.resource.Namespaced) &&
								(len(entry.resource.Verbs) == 0 || slices.Contains(entry.resource.Verbs, "list")) {
								info.gvkMap[entry.gv.WithKind(entry.resource.Kind)] = true
							}
						}
						if subresource != "" {
							for _, child := range entry.subresources {
								if rf.ClusterWideResources && child.resource.Namespaced {
									continue
								}
								if !matchesAdmissionSelector(subresource, child.name) {
									continue
								}
								if !isObjectSubresource(entry.gv.Group, entry.resource.Name, child.name, child.resource) {
									continue
								}
								subGVK := schema.GroupVersionKind{
									Group:   child.resource.Group,
									Version: child.resource.Version,
									Kind:    child.resource.Kind,
								}
								// Discovery can omit a subresource's group and version when it inherits them from its parent.
								if subGVK.Group == "" {
									subGVK.Group = entry.gv.Group
								}
								if subGVK.Version == "" {
									subGVK.Version = entry.gv.Version
								}
								parentGVR := entry.gv.WithResource(entry.resource.Name)
								key := subresourceKey{
									GroupVersionKind: subGVK,
									parent:           parentGVR,
									name:             child.name,
								}
								info.subresourceMap[key] = v1alpha1.Subresource{
									Subresource: child.resource,
									ParentResource: metav1.APIResource{
										Group:   entry.gv.Group,
										Version: entry.gv.Version,
										Kind:    entry.resource.Kind,
										Name:    entry.resource.Name,
									},
								}
							}
						}
					}
				}
			}
		}
	}
	return exact, nil
}

func (rf *ResourceFetcher) addToresourceTypeInfo(
	kind string,
	info *resourceTypeInfo,
) error {
	group, version, kind, subresource := kubeutils.ParseKindSelector(kind)
	return rf.addDiscoveredResource(group, version, kind, subresource, info)
}

func (rf *ResourceFetcher) addDiscoveredResource(group, version, kind, subresource string, info *resourceTypeInfo) error {
	if subresource != "" && subresource != "*" && strings.ContainsAny(subresource, "*?") {
		return nil
	}
	resourceDefs, err := rf.Client.Discovery().FindResources(group, version, kind, subresource)
	if errors.Is(err, dclient.ErrResourceNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("discover resource %s: %w", kind, err)
	}

	for parent, child := range resourceDefs {
		if rf.ClusterWideResources && child.Namespaced {
			continue
		}

		if parent.SubResource == "" {
			if len(child.Verbs) > 0 && !slices.Contains(child.Verbs, "list") {
				continue
			}
			info.gvkMap[parent.GroupVersionKind()] = true
		} else {
			if !isObjectSubresource(parent.Group, parent.Resource, parent.SubResource, child) {
				continue
			}
			subGVK := schema.GroupVersionKind{
				Group:   child.Group,
				Version: child.Version,
				Kind:    child.Kind,
			}
			// Discovery can omit a subresource's group and version when it inherits them from its parent.
			if subGVK.Group == "" {
				subGVK.Group = parent.Group
			}
			if subGVK.Version == "" {
				subGVK.Version = parent.Version
			}
			key := subresourceKey{
				GroupVersionKind: subGVK,
				parent:           parent.GroupVersionResource(),
				name:             parent.SubResource,
			}
			info.subresourceMap[key] = v1alpha1.Subresource{
				Subresource: child,
				ParentResource: metav1.APIResource{
					Group:   parent.Group,
					Version: parent.Version,
					Kind:    parent.Kind,
					Name:    parent.Resource,
				},
			}
		}
	}
	return nil
}

type nonObjectEndpoint struct {
	group       string
	resource    string
	subresource string
}

var knownNonObjectSubresources = map[nonObjectEndpoint]bool{
	{group: "", resource: "pods", subresource: "attach"}:      true,
	{group: "", resource: "pods", subresource: "exec"}:        true,
	{group: "", resource: "pods", subresource: "log"}:         true,
	{group: "", resource: "pods", subresource: "portforward"}: true,
	{group: "", resource: "pods", subresource: "proxy"}:       true,
	{group: "", resource: "nodes", subresource: "proxy"}:      true,
	{group: "", resource: "services", subresource: "proxy"}:   true,
}

func isObjectSubresource(parentGroup, parentResource, subresource string, apiResource metav1.APIResource) bool {
	if knownNonObjectSubresources[nonObjectEndpoint{group: parentGroup, resource: parentResource, subresource: subresource}] {
		return false
	}
	if len(apiResource.Verbs) > 0 && !slices.Contains(apiResource.Verbs, "get") {
		return false
	}
	return true
}

// listResources fetches matched resources sequentially, preserving API groups and subresource identities.
func (rf *ResourceFetcher) listResources(
	ctx context.Context,
	info *resourceTypeInfo,
) (map[string]*unstructured.Unstructured, error) {
	return rf.listResourcesWithPreloaded(ctx, info, nil)
}

func (rf *ResourceFetcher) listResourcesWithPreloaded(
	ctx context.Context,
	info *resourceTypeInfo,
	preloadedParents map[schema.GroupVersionKind][]unstructured.Unstructured,
) (map[string]*unstructured.Unstructured, error) {
	result := make(map[string]*unstructured.Unstructured)
	parentLists := make(map[schema.GroupVersionKind][]unstructured.Unstructured, len(info.gvkMap)+len(preloadedParents))
	for gvk, items := range preloadedParents {
		parentLists[gvk] = items
	}

	// list standard resources
	for gvk := range info.gvkMap {
		requestCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		resourceList, err := rf.Client.ListResource(
			requestCtx,
			gvk.GroupVersion().String(),
			gvk.Kind,
			rf.Namespace,
			nil,
		)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			log.Log.V(3).Info("failed to list resource", "gvk", gvk, "error", err)
			continue
		}
		parentLists[gvk] = resourceList.Items
		for _, resource := range resourceList.Items {
			key := fmt.Sprintf("%s::%s::%s", gvk.String(), resource.GetNamespace(), resource.GetName())
			resource.SetGroupVersionKind(gvk)
			result[key] = resource.DeepCopy()
		}
	}

	// list subresources
	for key, subresource := range info.subresourceMap {
		subGVK := key.GroupVersionKind
		parentGV := schema.GroupVersion{
			Group:   subresource.ParentResource.Group,
			Version: subresource.ParentResource.Version,
		}
		parentGVK := parentGV.WithKind(subresource.ParentResource.Kind)
		parents, cached := parentLists[parentGVK]
		if !cached {
			requestCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			resourceList, err := rf.Client.ListResource(
				requestCtx,
				parentGV.String(),
				subresource.ParentResource.Kind,
				rf.Namespace,
				nil,
			)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				log.Log.V(3).Info("failed to list parent resource", "gv", parentGV, "kind", subresource.ParentResource.Kind, "error", err)
				continue
			}
			parents = resourceList.Items
			parentLists[parentGVK] = parents
		}

		for _, parent := range parents {
			subresourceName := strings.Split(subresource.Subresource.Name, "/")[1]
			requestCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			resource, err := rf.Client.GetResource(
				requestCtx,
				parentGV.String(),
				subresource.ParentResource.Kind,
				parent.GetNamespace(),
				parent.GetName(),
				subresourceName,
			)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				log.Log.V(3).Info("failed to get subresource", "parent", parent.GetName(), "subresource", subresourceName, "error", err)
				continue
			}

			resourceKey := fmt.Sprintf("%s::%s::%s::%s::%s", subGVK.String(), key.parent.String(), subresourceName, resource.GetNamespace(), resource.GetName())
			resource.SetGroupVersionKind(subGVK)
			loaded := resource.DeepCopy()
			result[resourceKey] = loaded
			if rf.RequestInfo != nil {
				rf.RequestInfo[loaded] = ResourceRequestInfo{
					ParentKind:     parentGV.WithKind(subresource.ParentResource.Kind),
					ParentResource: key.parent,
					Subresource:    subresourceName,
				}
			}
		}
	}
	return result, ctx.Err()
}

// GetResourcesWithTest with gets matched resources by the given policies
func GetResourcesWithTest(out io.Writer, fs billy.Filesystem, resourcePaths []string, policyResourcePath string) ([]*unstructured.Unstructured, error) {
	resources := make([]*unstructured.Unstructured, 0)
	if len(resourcePaths) > 0 {
		for _, resourcePath := range resourcePaths {
			var resourceBytes []byte
			var err error
			if fs != nil {
				resourceBytes, err = readResourceBytes(fs, filepath.Join(policyResourcePath, resourcePath))
				if errors.Is(err, errOpenResourceFile) {
					fmt.Fprintf(out, "Unable to open resource file: %s. error: %s", resourcePath, errors.Unwrap(err))
					continue
				}
			} else {
				resourceBytes, err = resource.GetFileBytes(resourcePath)
			}
			if err != nil {
				fmt.Fprintf(out, "\n----------------------------------------------------------------------\nfailed to load resources: %s. \nerror: %s\n----------------------------------------------------------------------\n", resourcePath, err)
				continue
			}

			getResources, err := resource.GetUnstructuredResources(resourceBytes)
			if err != nil {
				return nil, err
			}

			resources = append(resources, getResources...)
		}
	}
	return resources, nil
}

func readResourceBytes(fs billy.Filesystem, path string) ([]byte, error) {
	filep, err := fs.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errOpenResourceFile, err)
	}
	resourceBytes, err := io.ReadAll(filep)
	if closeErr := filep.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return resourceBytes, err
}
