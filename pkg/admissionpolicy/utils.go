package admissionpolicy

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
)

type MutatingAdmissionPolicyVersion string

const (
	MutatingAdmissionPolicyVersionV1       MutatingAdmissionPolicyVersion = "v1"
	MutatingAdmissionPolicyVersionV1alpha1 MutatingAdmissionPolicyVersion = "v1alpha1"
	MutatingAdmissionPolicyVersionV1beta1  MutatingAdmissionPolicyVersion = "v1beta1"
)

var mutatingAdmissionPolicyVersions = []MutatingAdmissionPolicyVersion{
	MutatingAdmissionPolicyVersionV1,
	MutatingAdmissionPolicyVersionV1beta1,
	MutatingAdmissionPolicyVersionV1alpha1,
}

var (
	errMutatingAdmissionPolicyNotRegistered = fmt.Errorf("mutating admission policy API is not registered")
	errNoParamsFound                        = errors.New("no params found")
)

func hasPermissions(resource schema.GroupVersionResource, s checker.AuthChecker) bool {
	can, err := checker.Check(context.TODO(), s, resource.Group, resource.Version, resource.Resource, "", "", "create", "update", "list", "delete")
	if err != nil {
		return false
	}
	return can
}

// HasValidatingAdmissionPolicyPermission check if the admission controller has the required permissions to generate
// Kubernetes ValidatingAdmissionPolicy
func HasValidatingAdmissionPolicyPermission(s checker.AuthChecker) bool {
	gvr := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	return hasPermissions(gvr, s)
}

// HasValidatingAdmissionPolicyBindingPermission check if the admission controller has the required permissions to generate
// Kubernetes ValidatingAdmissionPolicyBinding
func HasValidatingAdmissionPolicyBindingPermission(s checker.AuthChecker) bool {
	gvr := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
	return hasPermissions(gvr, s)
}

// HasMutatingAdmissionPolicyPermission checks whether the admission controller can manage
// MutatingAdmissionPolicies in any supported API version.
func HasMutatingAdmissionPolicyPermission(s checker.AuthChecker) bool {
	for _, version := range mutatingAdmissionPolicyVersions {
		if HasMutatingAdmissionPolicyPermissionForVersion(version, s) {
			return true
		}
	}
	return false
}

// HasMutatingAdmissionPolicyBindingPermission checks whether the admission controller can manage
// MutatingAdmissionPolicyBindings in any supported API version.
func HasMutatingAdmissionPolicyBindingPermission(s checker.AuthChecker) bool {
	for _, version := range mutatingAdmissionPolicyVersions {
		if HasMutatingAdmissionPolicyBindingPermissionForVersion(version, s) {
			return true
		}
	}
	return false
}

func HasMutatingAdmissionPolicyPermissionForVersion(version MutatingAdmissionPolicyVersion, s checker.AuthChecker) bool {
	gvr := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: string(version), Resource: "mutatingadmissionpolicies"}
	return hasPermissions(gvr, s)
}

func HasMutatingAdmissionPolicyBindingPermissionForVersion(version MutatingAdmissionPolicyVersion, s checker.AuthChecker) bool {
	gvr := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: string(version), Resource: "mutatingadmissionpolicybindings"}
	return hasPermissions(gvr, s)
}

func isRegistered(kubeClient kubernetes.Interface, group, version string, resources ...string) (bool, error) {
	resourceList, err := kubeClient.Discovery().ServerResourcesForGroupVersion(schema.GroupVersion{Group: group, Version: version}.String())
	if err != nil {
		return false, err
	}
	available := make([]string, 0, len(resourceList.APIResources))
	for _, resource := range resourceList.APIResources {
		available = append(available, resource.Name)
	}
	for _, resource := range resources {
		if !slices.Contains(available, resource) {
			return false, nil
		}
	}
	return true, nil
}

// PreferredMutatingAdmissionPolicyVersion compares the kyverno-supported list of MAP versions to the cluster's versions
// and returns the latest available one
func PreferredMutatingAdmissionPolicyVersion(kubeClient kubernetes.Interface) (MutatingAdmissionPolicyVersion, error) {
	for _, version := range mutatingAdmissionPolicyVersions {
		registered, err := isRegistered(
			kubeClient,
			"admissionregistration.k8s.io",
			string(version),
			"mutatingadmissionpolicies",
			"mutatingadmissionpolicybindings",
		)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return "", err
			}
			continue
		}
		if registered {
			return version, nil
		}
	}
	return "", errMutatingAdmissionPolicyNotRegistered
}

// IsMutatingAdmissionPolicyRegistered checks if MutatingAdmissionPolicies are registered in the API Server.
// It checks supported versions in preference order: v1, then v1beta1, then v1alpha1.
func IsMutatingAdmissionPolicyRegistered(kubeClient kubernetes.Interface) (bool, error) {
	_, err := PreferredMutatingAdmissionPolicyVersion(kubeClient)
	if err != nil {
		return false, err
	}
	return true, nil
}

// IsValidatingAdmissionPolicyRegistered checks if ValidatingAdmissionPolicies are registered in the API Server.
// It checks for v1 only since callers wire v1 informers.
func IsValidatingAdmissionPolicyRegistered(kubeClient kubernetes.Interface) (bool, error) {
	registered, err := isRegistered(kubeClient, "admissionregistration.k8s.io", "v1", "validatingadmissionpolicies", "validatingadmissionpolicybindings")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if registered {
		return true, nil
	}
	return false, nil
}

func buildSyntheticNamespace(namespaceName string, namespaceSelectorMap map[string]map[string]string) *corev1.Namespace {
	nsLabels := make(map[string]string, len(namespaceSelectorMap[namespaceName])+1)
	for k, v := range namespaceSelectorMap[namespaceName] {
		nsLabels[k] = v
	}
	if _, exists := nsLabels[corev1.LabelMetadataName]; !exists {
		nsLabels[corev1.LabelMetadataName] = namespaceName
	}
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   namespaceName,
			Labels: nsLabels,
		},
	}
}

func resolveOfflineNamespace(namespaceName string, namespaceSelectorMap map[string]map[string]string, client dclient.Interface) *corev1.Namespace {
	var resolved *corev1.Namespace
	if client != nil {
		var dynErr error
		dyn := client.GetDynamicInterface()
		if dyn != nil {
			gvr := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
			var u *unstructured.Unstructured
			u, dynErr = dyn.Resource(gvr).Get(context.TODO(), namespaceName, metav1.GetOptions{})
			if dynErr == nil && u != nil {
				var ns corev1.Namespace
				if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &ns); err == nil {
					resolved = &ns
				}
			}
		}
		if resolved == nil && (dyn == nil || apierrors.IsNotFound(dynErr)) {
			if kubeClient := client.GetKubeClient(); kubeClient != nil {
				if ns, err := kubeClient.CoreV1().Namespaces().Get(context.TODO(), namespaceName, metav1.GetOptions{}); err == nil && ns != nil {
					resolved = ns.DeepCopy()
				}
			}
		}
	}
	if resolved == nil {
		return buildSyntheticNamespace(namespaceName, namespaceSelectorMap)
	}
	if resolved.Name == "" {
		resolved.Name = namespaceName
	}
	mergedLabels := make(map[string]string, len(resolved.Labels)+len(namespaceSelectorMap[namespaceName])+1)
	for k, v := range resolved.Labels {
		mergedLabels[k] = v
	}
	for k, v := range namespaceSelectorMap[namespaceName] {
		mergedLabels[k] = v
	}
	if _, exists := mergedLabels[corev1.LabelMetadataName]; !exists {
		mergedLabels[corev1.LabelMetadataName] = namespaceName
	}
	resolved.Labels = mergedLabels
	return resolved
}

func failurePolicyResponse(policyName string, ruleType engineapi.RuleType, failurePolicy *admissionregistrationv1.FailurePolicyType, msg string) *engineapi.RuleResponse {
	if failurePolicy != nil && *failurePolicy == admissionregistrationv1.Ignore {
		return engineapi.RuleSkip(policyName, ruleType, msg, nil)
	}
	return engineapi.RuleError(policyName, ruleType, msg, nil, nil)
}

func parameterNotFoundResponse(policyName string, ruleType engineapi.RuleType, action *admissionregistrationv1.ParameterNotFoundActionType, failurePolicy *admissionregistrationv1.FailurePolicyType) *engineapi.RuleResponse {
	if action != nil && *action == admissionregistrationv1.AllowAction {
		return engineapi.RulePass(policyName, ruleType, "no parameters matched and parameterNotFoundAction is Allow", nil)
	}
	if failurePolicy != nil && *failurePolicy == admissionregistrationv1.Ignore {
		return engineapi.RuleSkip(policyName, ruleType, "no parameters matched and failurePolicy is Ignore", nil)
	}
	return engineapi.RuleError(policyName, ruleType, "no parameters matched for policy binding with Deny parameterNotFoundAction", nil, nil)
}

func offlineParamScope(paramKind *admissionregistrationv1.ParamKind) (isNamespaced, scopeKnown bool) {
	if paramKind == nil {
		return false, false
	}
	mapper, err := restmapperutils.GetRESTMapper(nil)
	if err != nil {
		return false, false
	}
	gvk := schema.FromAPIVersionAndKind(paramKind.APIVersion, paramKind.Kind)
	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, false
	}
	return mapping.Scope.Name() == meta.RESTScopeNameNamespace, true
}

func matchOfflineParams(
	params []runtime.Object,
	paramKind *admissionregistrationv1.ParamKind,
	ref *admissionregistrationv1.ParamRef,
	targetNamespace string,
	isNamespaced, scopeKnown bool,
) (runtime.Object, error) {
	if ref == nil {
		return nil, nil
	}
	if ref.Name != "" && ref.Selector != nil {
		return nil, fmt.Errorf("paramRef cannot specify both name and selector")
	}
	if ref.Name == "" && ref.Selector == nil {
		return nil, fmt.Errorf("paramRef must specify either name or selector")
	}
	if scopeKnown {
		if !isNamespaced && ref.Namespace != "" {
			return nil, fmt.Errorf("paramRef.namespace must not be provided for a cluster-scoped paramKind")
		}
		if isNamespaced && ref.Namespace == "" && targetNamespace == "" {
			return nil, fmt.Errorf("can't use namespaced paramRef to match cluster-scoped resources")
		}
	}
	var selector labels.Selector
	if ref.Selector != nil {
		var err error
		selector, err = metav1.LabelSelectorAsSelector(ref.Selector)
		if err != nil {
			return nil, fmt.Errorf("invalid paramRef selector: %w", err)
		}
	}

	paramList := &unstructured.UnstructuredList{}
	for _, param := range params {
		if param == nil {
			continue
		}
		unstructuredMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(param)
		if err != nil {
			continue
		}
		obj := &unstructured.Unstructured{Object: unstructuredMap}
		if matchesOfflineParamCandidate(obj, paramKind, ref, selector, targetNamespace, isNamespaced, scopeKnown) {
			// if there is no selector, the binding will match the first resource only. match the first resource and exit
			if ref.Selector == nil {
				return obj, nil
			}
			paramList.Items = append(paramList.Items, *obj)
		}
	}
	// Match processVAPWithClient/processMAPWithClient and Kubernetes single-param CEL semantics:
	// pass a single selector match directly as the parameter object, and keep an UnstructuredList
	// only when multiple parameters match for compatibility with existing params.items policies.
	if len(paramList.Items) == 1 {
		return &paramList.Items[0], nil
	}
	if len(paramList.Items) > 1 {
		return paramList, nil
	}
	return nil, nil
}

func matchesOfflineParamCandidate(
	obj *unstructured.Unstructured,
	paramKind *admissionregistrationv1.ParamKind,
	ref *admissionregistrationv1.ParamRef,
	selector labels.Selector,
	targetNamespace string,
	isNamespaced, scopeKnown bool,
) bool {
	if obj == nil || ref == nil {
		return false
	}
	if paramKind != nil {
		wantGVK := schema.FromAPIVersionAndKind(paramKind.APIVersion, paramKind.Kind)
		if obj.GroupVersionKind() != wantGVK {
			return false
		}
	}
	if ref.Namespace != "" {
		if scopeKnown && !isNamespaced {
			return false
		}
		if obj.GetNamespace() != ref.Namespace {
			return false
		}
	} else if scopeKnown {
		if isNamespaced {
			if targetNamespace == "" || obj.GetNamespace() != targetNamespace {
				return false
			}
		} else if obj.GetNamespace() != "" {
			return false
		}
	} else if obj.GetNamespace() != "" && obj.GetNamespace() != targetNamespace {
		return false
	}
	if selector != nil {
		return selector.Matches(labels.Set(obj.GetLabels()))
	}
	if ref.Name != "" {
		return obj.GetName() == ref.Name
	}
	return false
}

func matchesOfflineParam(
	obj *unstructured.Unstructured,
	paramKind *admissionregistrationv1.ParamKind,
	ref *admissionregistrationv1.ParamRef,
	targetNamespace string,
	isNamespaced, scopeKnown bool,
) bool {
	if obj == nil || ref == nil {
		return false
	}
	var selector labels.Selector
	if ref.Selector != nil {
		var err error
		selector, err = metav1.LabelSelectorAsSelector(ref.Selector)
		if err != nil {
			return false
		}
	}
	return matchesOfflineParamCandidate(obj, paramKind, ref, selector, targetNamespace, isNamespaced, scopeKnown)
}

// Collect params collects parameter resources from a live cluster
func CollectParams(ctx context.Context, client engineapi.Client, paramKind *admissionregistrationv1.ParamKind, paramRef *admissionregistrationv1.ParamRef, namespace string) ([]runtime.Object, error) {
	var params []runtime.Object

	apiVersion := paramKind.APIVersion
	kind := paramKind.Kind
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, fmt.Errorf("can't parse the parameter resource group version")
	}

	// If `paramKind` is cluster-scoped, then paramRef.namespace MUST be unset.
	// If `paramKind` is namespace-scoped, the namespace of the object being evaluated for admission will be used
	// when paramRef.namespace is left unset.
	var paramsNamespace string
	isNamespaced, err := client.IsNamespaced(gv.Group, gv.Version, kind)
	if err != nil {
		return nil, fmt.Errorf("failed to check if resource is namespaced or not (%w)", err)
	}

	// check if `paramKind` is namespace-scoped
	if isNamespaced {
		// set params namespace to the incoming object's namespace by default.
		paramsNamespace = namespace
		if paramRef.Namespace != "" {
			paramsNamespace = paramRef.Namespace
		} else if paramsNamespace == "" {
			return nil, fmt.Errorf("can't use namespaced paramRef to match cluster-scoped resources")
		}
	} else {
		// It isn't allowed to set namespace for cluster-scoped params
		if paramRef.Namespace != "" {
			return nil, fmt.Errorf("paramRef.namespace must not be provided for a cluster-scoped `paramKind`")
		}
	}

	if paramRef.Name != "" {
		param, err := client.GetResource(ctx, apiVersion, kind, paramsNamespace, paramRef.Name, "")
		if err != nil {
			if apierrors.IsNotFound(err) {
				params = nil
			} else {
				return nil, err
			}
		} else {
			return []runtime.Object{param}, nil
		}
	} else if paramRef.Selector != nil {
		paramList, err := client.ListResource(ctx, apiVersion, kind, paramsNamespace, paramRef.Selector)
		if err != nil {
			return nil, err
		}
		for i := range paramList.Items {
			params = append(params, &paramList.Items[i])
		}
	}

	if len(params) == 0 && paramRef.ParameterNotFoundAction != nil && *paramRef.ParameterNotFoundAction == admissionregistrationv1.DenyAction {
		return nil, errNoParamsFound
	}

	return params, nil
}
