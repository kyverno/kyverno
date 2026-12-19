package gpol

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/julienschmidt/httprouter"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/kyverno/kyverno/pkg/webhooks/updaterequest"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	rules "k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
)

type handler struct {
	urGenerator                  updaterequest.Generator
	gpolLister                   policiesv1beta1listers.GeneratingPolicyLister
	ngpolLister                  policiesv1beta1listers.NamespacedGeneratingPolicyLister
	backgroundServiceAccountName string
}

func New(
	urGenerator updaterequest.Generator,
	gpolLister policiesv1beta1listers.GeneratingPolicyLister,
	ngpolLister policiesv1beta1listers.NamespacedGeneratingPolicyLister,
	backgroundServiceAccountName string,
) *handler {
	return &handler{
		urGenerator:                  urGenerator,
		gpolLister:                   gpolLister,
		ngpolLister:                  ngpolLister,
		backgroundServiceAccountName: backgroundServiceAccountName,
	}
}

func isNoOpUpdate(operation admissionv1.Operation, trigger, oldTrigger unstructured.Unstructured) bool {
	if operation != admissionv1.Update || trigger.Object == nil || oldTrigger.Object == nil {
		return false
	}
	return apiequality.Semantic.DeepEqual(
		withoutBookkeepingMetadata(trigger.Object),
		withoutBookkeepingMetadata(oldTrigger.Object),
	)
}

// withoutBookkeepingMetadata returns a shallow copy of object without the server-managed
// metadata fields that the API server may rewrite before admission. Everything else is
// compared as-is so any real trigger change still produces an UpdateRequest.
func withoutBookkeepingMetadata(object map[string]interface{}) map[string]interface{} {
	normalized := maps.Clone(object)
	metadata, ok := normalized["metadata"].(map[string]interface{})
	if !ok {
		return normalized
	}
	metadata = maps.Clone(metadata)
	delete(metadata, "resourceVersion")
	delete(metadata, "managedFields")
	normalized["metadata"] = metadata
	return normalized
}

// policyMayEvaluateUpdate reports whether a resource rule allows UPDATE for the
// request's resource. Such policies must still receive the admission request because
// their match conditions or CEL expressions can depend on request context and metadata
// normalized away above.
func policyMayEvaluateUpdate(spec policiesv1beta1.GeneratingPolicySpec, request admissionv1.AdmissionRequest) bool {
	if spec.MatchConstraints == nil || len(spec.MatchConstraints.ResourceRules) == 0 {
		return true
	}
	attr := admission.NewAttributesRecord(
		nil,
		nil,
		schema.GroupVersionKind(request.Kind),
		request.Namespace,
		request.Name,
		schema.GroupVersionResource(request.Resource),
		request.SubResource,
		admission.Update,
		nil,
		false,
		nil,
	)
	for _, rule := range spec.MatchConstraints.ResourceRules {
		matcher := rules.Matcher{Rule: rule.RuleWithOperations, Attr: attr}
		if matcher.Matches() {
			return true
		}
	}
	return false
}

func (h *handler) Generate(ctx context.Context, logger logr.Logger, request handlers.AdmissionRequest, _ string, _ time.Time) handlers.AdmissionResponse {
	// Skip background generation for dry-run requests to honor the SideEffects: NoneOnDryRun contract.
	if admissionutils.IsDryRun(request.AdmissionRequest) {
		return admissionutils.Response(request.UID, nil)
	}

	var policies []string
	if params := httprouter.ParamsFromContext(ctx); params != nil {
		if params := strings.Split(strings.TrimLeft(params.ByName("policies"), "/"), "/"); len(params) != 0 {
			policies = params
		}
	}

	go h.generatePolicies(ctx, logger, request, policies)

	return admissionutils.Response(request.UID, nil)
}

func (h *handler) generatePolicies(ctx context.Context, logger logr.Logger, request handlers.AdmissionRequest, policies []string) {
	admissionRequest := request.AdmissionRequest
	isBackgroundRequest := h.backgroundServiceAccountName != "" && request.UserInfo.Username == h.backgroundServiceAccountName
	userInfo := kyvernov2.RequestInfo{
		AdmissionUserInfo: *request.UserInfo.DeepCopy(),
		Roles:             request.Roles,
		ClusterRoles:      request.ClusterRoles,
	}
	for _, policy := range policies {
		needPolicy := isBackgroundRequest || request.Operation != admissionv1.Create
		var gpol *policiesv1beta1.GeneratingPolicy
		if needPolicy {
			var err error
			gpol, err = h.gpolLister.Get(policy)
			if err != nil {
				logger.Error(err, "failed to get generating policy", "policy", policy)
				continue
			}
			if isBackgroundRequest && skipBackgroundRequests(gpol) {
				logger.V(4).Info("skipping background request for generating policy", "policy", policy)
				continue
			}
		}
		trigger, oldTrigger, err := admissionutils.ExtractResources(nil, admissionRequest)
		if err != nil {
			logger.Error(err, "failed to extract resources from admission request")
			break
		}
		noOpUpdate := isNoOpUpdate(request.Operation, trigger, oldTrigger)
		if trigger.Object == nil {
			trigger = oldTrigger
		}
		triggerSpec := kyverno.ResourceSpec{
			APIVersion: trigger.GetAPIVersion(),
			Kind:       trigger.GetKind(),
			Namespace:  trigger.GetNamespace(),
			Name:       trigger.GetName(),
			UID:        trigger.GetUID(),
		}
		if request.Operation == admissionv1.Delete {
			// in case of delete operation, if the policy matches the delete operation, we need to fire the generation
			// otherwise, we need to delete the downstream resources
			deleteDownstream := true
			for _, rule := range gpol.Spec.MatchConstraints.ResourceRules {
				for _, op := range rule.Operations {
					if op == admissionregistrationv1.Delete {
						deleteDownstream = false
						break
					}
				}
			}
			if deleteDownstream {
				// delete downstream on trigger deletion in case synchronization is enabled
				if gpol.Spec.SynchronizationEnabled() {
					logger.V(4).Info("creating the UR to delete downstream on trigger's deletion", "operation", request.Operation, "policy", policy, "trigger", triggerSpec.String())
					urSpec := buildURSpecNew(kyvernov2.CELGenerate, policy, triggerSpec, true, false)
					urSpec.Context = buildURContext(admissionRequest, userInfo)
					if err := h.urGenerator.Apply(ctx, urSpec); err != nil {
						logger.Error(err, "failed to create update request for generate policy", "policy", policy)
					} else {
						logger.V(4).Info("update request created for generate policy", "policy", policy)
					}
				}
			} else {
				// fire generation on trigger deletion
				logger.V(4).Info("creating the UR to generate downstream on trigger's deletion", "operation", request.Operation, "policy", policy, "trigger", triggerSpec.String())
				urSpec := buildURSpecNew(kyvernov2.CELGenerate, policy, triggerSpec, false, false)
				urSpec.Context = buildURContext(admissionRequest, userInfo)
				if err := h.urGenerator.Apply(ctx, urSpec); err != nil {
					logger.Error(err, "failed to create update request for generate policy", "policy", policy)
				} else {
					logger.V(4).Info("update request created for generate policy", "policy", policy)
				}
			}
		} else {
			synchronize := false
			if request.Operation == admissionv1.Update {
				synchronize = gpol.Spec.SynchronizationEnabled()
			}
			if synchronize && !policyMayEvaluateUpdate(gpol.Spec, admissionRequest) && noOpUpdate {
				logger.V(4).Info("skipping no-op trigger update, object unchanged", "policy", policy, "trigger", triggerSpec.String())
				continue
			}
			logger.V(4).Info("creating the UR to generate downstream on trigger's operation", "operation", request.Operation, "policy", policy, "synchronize", synchronize)
			urSpec := buildURSpecNew(kyvernov2.CELGenerate, policy, triggerSpec, false, synchronize)
			urSpec.Context = buildURContext(admissionRequest, userInfo)
			if err := h.urGenerator.Apply(ctx, urSpec); err != nil {
				logger.Error(err, "failed to create update request for generate policy", "policy", policy)
			} else {
				logger.V(4).Info("update request created for generate policy", "policy", policy)
			}
		}
	}
}

func (h *handler) GenerateNamespaced(ctx context.Context, logger logr.Logger, request handlers.AdmissionRequest, _ string, _ time.Time) handlers.AdmissionResponse {
	if request.Namespace == "" {
		return admissionutils.ResponseSuccess(request.UID)
	}
	// Skip background generation for dry-run requests to honor the SideEffects: NoneOnDryRun contract.
	if admissionutils.IsDryRun(request.AdmissionRequest) {
		return admissionutils.Response(request.UID, nil)
	}
	var policies []string
	if params := httprouter.ParamsFromContext(ctx); params != nil {
		if params := strings.Split(strings.TrimLeft(params.ByName("policies"), "/"), "/"); len(params) != 0 {
			policies = params
		}
	}

	go h.generateNamespacedPolicies(ctx, logger, request, policies, request.Namespace)

	return admissionutils.Response(request.UID, nil)
}

func (h *handler) generateNamespacedPolicies(ctx context.Context, logger logr.Logger, request handlers.AdmissionRequest, policies []string, namespace string) {
	admissionRequest := request.AdmissionRequest
	isBackgroundRequest := h.backgroundServiceAccountName != "" && request.UserInfo.Username == h.backgroundServiceAccountName
	userInfo := kyvernov2.RequestInfo{
		AdmissionUserInfo: *request.UserInfo.DeepCopy(),
		Roles:             request.Roles,
		ClusterRoles:      request.ClusterRoles,
	}
	for _, policy := range policies {
		needPolicy := isBackgroundRequest || request.Operation != admissionv1.Create
		var ngpol *policiesv1beta1.NamespacedGeneratingPolicy
		if needPolicy {
			var err error
			ngpol, err = h.ngpolLister.NamespacedGeneratingPolicies(namespace).Get(policy)
			if err != nil {
				logger.Error(err, "failed to get namespaced generating policy", "policy", policy, "namespace", namespace)
				continue
			}
			if isBackgroundRequest && skipBackgroundRequests(ngpol) {
				logger.V(4).Info("skipping background request for namespaced generating policy", "policy", policy, "namespace", namespace)
				continue
			}
		}
		trigger, oldTrigger, err := admissionutils.ExtractResources(nil, admissionRequest)
		if err != nil {
			logger.Error(err, "failed to extract resources from admission request")
			break
		}
		noOpUpdate := isNoOpUpdate(request.Operation, trigger, oldTrigger)
		if trigger.Object == nil {
			trigger = oldTrigger
		}
		triggerSpec := kyverno.ResourceSpec{
			APIVersion: trigger.GetAPIVersion(),
			Kind:       trigger.GetKind(),
			Namespace:  trigger.GetNamespace(),
			Name:       trigger.GetName(),
			UID:        trigger.GetUID(),
		}
		if request.Operation == admissionv1.Delete {
			deleteDownstream := true
			for _, rule := range ngpol.Spec.MatchConstraints.ResourceRules {
				for _, op := range rule.Operations {
					if op == admissionregistrationv1.Delete {
						deleteDownstream = false
						break
					}
				}
			}
			if deleteDownstream {
				if ngpol.Spec.SynchronizationEnabled() {
					logger.V(4).Info("creating the UR to delete downstream on trigger's deletion", "operation", request.Operation, "policy", policy, "namespace", namespace, "trigger", triggerSpec.String())
					policyKey := namespace + "/" + policy
					urSpec := buildURSpecNew(kyvernov2.CELGenerate, policyKey, triggerSpec, true, false)
					urSpec.Context = buildURContext(admissionRequest, userInfo)
					if err := h.urGenerator.Apply(ctx, urSpec); err != nil {
						logger.Error(err, "failed to create update request for namespaced generate policy", "policy", policy)
					} else {
						logger.V(4).Info("update request created for namespaced generate policy", "policy", policy)
					}
				}
			} else {
				logger.V(4).Info("creating the UR to generate downstream on trigger's deletion", "operation", request.Operation, "policy", policy, "namespace", namespace, "trigger", triggerSpec.String())
				policyKey := namespace + "/" + policy
				urSpec := buildURSpecNew(kyvernov2.CELGenerate, policyKey, triggerSpec, false, false)
				urSpec.Context = buildURContext(admissionRequest, userInfo)
				if err := h.urGenerator.Apply(ctx, urSpec); err != nil {
					logger.Error(err, "failed to create update request for namespaced generate policy", "policy", policy)
				} else {
					logger.V(4).Info("update request created for namespaced generate policy", "policy", policy)
				}
			}
		} else {
			synchronize := false
			if request.Operation == admissionv1.Update {
				synchronize = ngpol.Spec.SynchronizationEnabled()
			}
			if synchronize && !policyMayEvaluateUpdate(ngpol.Spec, admissionRequest) && noOpUpdate {
				logger.V(4).Info("skipping no-op trigger update, object unchanged", "policy", policy, "namespace", namespace, "trigger", triggerSpec.String())
				continue
			}
			logger.V(4).Info("creating the UR to generate downstream on trigger's operation", "operation", request.Operation, "policy", policy, "namespace", namespace)
			policyKey := namespace + "/" + policy
			urSpec := buildURSpecNew(kyvernov2.CELGenerate, policyKey, triggerSpec, false, synchronize)
			urSpec.Context = buildURContext(admissionRequest, userInfo)
			if err := h.urGenerator.Apply(ctx, urSpec); err != nil {
				logger.Error(err, "failed to create update request for namespaced generate policy", "policy", policy)
			} else {
				logger.V(4).Info("update request created for namespaced generate policy", "policy", policy)
			}
		}
	}
}

func skipBackgroundRequests(policy policiesv1beta1.GeneratingPolicyLike) bool {
	return policy.GetSpec().SkipBackgroundRequestsEnabled()
}
