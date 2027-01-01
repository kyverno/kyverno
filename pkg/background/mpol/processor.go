package mpol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/ext/wildcard"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/breaker"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	event "github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/policy"
	"github.com/kyverno/kyverno/pkg/toggle"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	utilsslices "github.com/kyverno/kyverno/pkg/utils/slices"
	webhookutils "github.com/kyverno/kyverno/pkg/webhooks/utils"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"go.uber.org/multierr"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/cel/lazy"
)

type processor struct {
	kyvernoClient versioned.Interface
	client        dclient.Interface

	engine        mpolengine.Engine
	mapper        meta.RESTMapper
	context       libs.Context
	statusControl common.StatusControlInterface
	configuration config.Configuration

	eventGen event.Interface
}

type gvkItem struct {
	gvk            schema.GroupVersionKind
	parentResource schema.GroupVersionResource
	subresource    string
	resourceNames  []string
	// namespaced is the kind's REST scope, resolved once in collectGVK. Scope is the only
	// thing that decides whether a list may span the cluster; a kind's name cannot.
	namespaced bool
}

type resolvedTarget struct {
	object         unstructured.Unstructured
	parentResource schema.GroupVersionResource
	subresource    string
}

func NewProcessor(client dclient.Interface,
	kyvernoClient versioned.Interface,
	mpolEngine mpolengine.Engine,
	mapper meta.RESTMapper,
	context libs.Context,
	statusControl common.StatusControlInterface,
	eventGen event.Interface,
	configuration config.Configuration,
) *processor {
	return &processor{
		client:        client,
		kyvernoClient: kyvernoClient,
		engine:        mpolEngine,
		mapper:        mapper,
		context:       context,
		statusControl: statusControl,
		eventGen:      eventGen,
		configuration: configuration,
	}
}

func (p *processor) Process(ur *kyvernov2.UpdateRequest) error {
	// A shared CEL cost budget for every target this mutate-existing UpdateRequest
	// evaluates below (requestbudget.Charge, wired through program.go's ContextEval);
	// Process has no caller-supplied ctx to build on, unlike the admission path.
	// EnsureBackground, not Ensure: this runs under the background-controller pod, whose
	// chart memory limit is a third of the admission controller's (requestbudget's own
	// comment on backgroundBudget).
	ctx, _ := requestbudget.EnsureBackground(context.TODO())
	var (
		err      error
		failures []error
		targets  []resolvedTarget
	)

	if ur.Spec.Policy == "" {
		return updateURStatus(p.statusControl, *ur, fmt.Errorf("update request %s has empty policy key", ur.GetName()), nil)
	}

	mpol, err := p.GetPolicy(ur)
	if mpol == nil {
		return err
	}
	// the policy can move to another controller, such as Kyverno Authz, after the request was created;
	// complete the request so it isn't retried against a policy the engine no longer compiles
	if !celpolicies.IsKyvernoOwned(mpol.GetSpec()) {
		logger.V(2).Info("skipping update request for a mutating policy owned by another controller", "ur", ur.GetName(), "policy", ur.Spec.GetPolicyKey())
		return updateURStatus(p.statusControl, *ur, nil, nil)
	}
	// Legacy bare-name keys only resolve to a namespaced policy here; retire them like namespaced keys.
	if mpol.GetNamespace() != "" && !toggle.EnableNamespacedPolicies.Enabled() {
		return updateURStatus(p.statusControl, *ur, nil, nil)
	}
	// The request for a new policy can arrive before the engine has compiled that policy; return an
	// error so it is retried with backoff, since evaluating now would match nothing and complete it
	// silently. The lookup also matches bare names, so check the compiled policy is this one.
	key := mpolengine.PolicyKey(mpol)
	if compiled, err := p.engine.GetCompiledPolicy(key); err != nil || (compiled.Policy != nil && mpolengine.PolicyKey(compiled.Policy) != key) {
		return fmt.Errorf("mutating policy %s is not compiled yet", key)
	}

	isExpressionTarget := mpol.GetTargetMatchConstraints().Expression != ""
	liveTrigger, liveAR, err := p.resolveTriggerForTargets(ctx, ur, !isExpressionTarget)
	if err != nil {
		return p.failTriggerResolution(ur, err)
	}

	targetConstraints := mpol.GetMatchConstraints()
	if len(mpol.GetTargetMatchConstraints().ResourceRules) != 0 && mpol.GetTargetMatchConstraints().Expression == "" {
		targetConstraints = mpol.GetTargetMatchConstraints().MatchResources
	}

	if mpol.GetTargetMatchConstraints().Expression == "" {
		results, err := collectGVK(p.client, p.mapper, targetConstraints, mpol.GetNamespace())
		if err != nil {
			failures = append(failures, fmt.Errorf("failed to resolve target resources for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
		}
		list := make([]resolvedTarget, 0)
		// results maps every selected namespace to the same gvkItem set, so a cluster-scoped
		// kind would otherwise be listed once per namespace and yield duplicate targets.
		listedClusterWide := sets.New[*gvkItem]()
		for ns, gvks := range results {
			for r := range gvks {
				// listNS, not ns: ns is the range variable, and assigning to it would leak a
				// cluster-wide listing to every later kind in the same set.
				listNS := ns
				if !r.namespaced || ns == "*" {
					listNS = ""
				}
				if !r.namespaced {
					if listedClusterWide.Has(r) {
						continue
					}
					listedClusterWide.Insert(r)
				}

				resources, err := p.client.ListResource(context.TODO(), r.gvk.GroupVersion().String(), r.gvk.Kind, listNS, targetConstraints.ObjectSelector)
				if err != nil {
					failures = append(failures, fmt.Errorf("failed to fetch targets %s for mpol %s: %v", r.gvk.String(), ur.Spec.GetPolicyKey(), err))
					continue
				}

				if len(r.resourceNames) > 0 {
					resources.Items = utilsslices.Filter(resources.Items, func(u unstructured.Unstructured) bool {
						return slices.Contains(r.resourceNames, u.GetName())
					})
				}
				for _, resource := range resources.Items {
					list = append(list, resolvedTarget{
						object:         resource,
						parentResource: r.parentResource,
						subresource:    r.subresource,
					})
				}
			}
		}
		targets = list
	} else {
		var objects *unstructured.UnstructuredList
		// ctx, not context.TODO(): the target expression is CEL and must charge the
		// request budget established above.
		objects, err = p.getTargetsFromExpressionWithTrigger(ctx, ur, mpol, liveTrigger, liveAR)
		if err != nil {
			return updateURStatus(p.statusControl, *ur, err, nil)
		}
		if objects != nil {
			for _, object := range objects.Items {
				parentResource, subresource, scope, err := p.resolveTargetRoute(object, mpol.GetTargetMatchConstraints().MatchResources)
				if err != nil {
					failures = append(failures, fmt.Errorf("failed to resolve target route for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
					continue
				}
				if mpolNamespace := mpol.GetNamespace(); mpolNamespace != "" {
					if scope != meta.RESTScopeNameNamespace {
						failures = append(failures, fmt.Errorf("target %s %s is cluster-scoped, which is not permitted for namespaced mpol %s", object.GetKind(), object.GetName(), ur.Spec.GetPolicyKey()))
						continue
					}
					if object.GetNamespace() != mpolNamespace {
						failures = append(failures, fmt.Errorf("target %s/%s/%s is outside policy namespace %s for mpol %s", object.GetNamespace(), object.GetKind(), object.GetName(), mpolNamespace, ur.Spec.GetPolicyKey()))
						continue
					}
				}
				targets = append(targets, resolvedTarget{object: object, parentResource: parentResource, subresource: subresource})
			}
		}
	}

	// One checkpoint for every resolution arm above: a namespaced policy may only ever act on
	// targets in its own namespace. Each arm also confines as it resolves; this is the backstop
	// that stops the write if a future arm forgets to, but it cannot undo a read that already
	// happened, so it does not make the per-arm guards optional. It is a namespace check only:
	// a CEL-constructed target can be cluster-scoped while self-reporting the policy namespace,
	// and the expression arm's REST-scope check is what rejects that.
	if policyNamespace := mpol.GetNamespace(); policyNamespace != "" {
		confined := make([]resolvedTarget, 0, len(targets))
		for _, target := range targets {
			if target.object.GetNamespace() != policyNamespace {
				failures = append(failures, fmt.Errorf("target %s %s/%s is outside policy namespace %s for mpol %s",
					target.object.GetKind(), target.object.GetNamespace(), target.object.GetName(), policyNamespace, ur.Spec.GetPolicyKey()))
				continue
			}
			confined = append(confined, target)
		}
		targets = confined
	}

	if len(targets) == 0 {
		return updateURStatus(p.statusControl, *ur, multierr.Combine(failures...), nil)
	}

	// Derive policyName and scopePredicate from the resolved mpol object rather than from the
	// UR key. New URs store the stable policy key (namespace/name) for NamespacedMutatingPolicies,
	// but URs created by older versions may still carry the bare policy name; deriving scope from
	// the resolved policy keeps both compatible.
	policyName := mpol.GetName()
	scopePredicate := mpolengine.ClusteredPolicy()
	if ns := mpol.GetNamespace(); ns != "" {
		scopePredicate = mpolengine.NamespacedPolicy(ns)
	}
	// Exclusions come from whichever constraints describe the targets. Without a
	// separate target definition, that includes matchConstraints.
	tc := mpol.GetTargetMatchConstraints()
	excludes := tc.ExcludeResourceRules
	if len(tc.ResourceRules) == 0 && tc.Expression == "" {
		excludes = slices.Concat(mpol.GetMatchConstraints().ExcludeResourceRules, excludes)
	}
	for _, target := range targets {
		object := &target.object
		if p.configuration != nil && p.configuration.ToFilter(object.GroupVersionKind(), target.subresource, object.GetNamespace(), object.GetName()) {
			logger.V(4).Info("target resource is filtered out by resource filters", "kind", object.GetKind(), "namespace", object.GetNamespace(), "name", object.GetName(), "mpol", ur.Spec.GetPolicyKey())
			continue
		}
		// IsExcluded ignores operations; admission.Update only completes the attributes
		attr := admission.NewAttributesRecord(object, nil, object.GroupVersionKind(), object.GetNamespace(), object.GetName(),
			target.parentResource, target.subresource, admission.Update, nil, false, nil)
		excluded, err := matching.IsExcluded(excludes, attr)
		if err != nil {
			failures = append(failures, fmt.Errorf("failed to check exclusions for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}
		if excluded {
			continue
		}
		evaluate := func(object *unstructured.Unstructured) (mpolengine.EngineResponse, error) {
			// Build the AdmissionRequest for this target. For background-only scans there is no
			// real admission request, so we construct a synthetic one from the target resource.
			// Operation is Update (background scans mutate already-existing resources).
			// Object.Raw, Kind, Resource, Namespace and Name are populated so that request.*
			// CEL variables (request.object, request.namespace, etc.) reflect the actual target.
			ar := liveAR
			if ar == nil {
				raw, err := json.Marshal(object.Object)
				if err != nil {
					return mpolengine.EngineResponse{}, fmt.Errorf("failed to marshal target object: %w", err)
				}
				gvk := object.GroupVersionKind()
				ar = &admissionv1.AdmissionRequest{
					Operation: admissionv1.Update,
					Kind: metav1.GroupVersionKind{
						Group:   gvk.Group,
						Version: gvk.Version,
						Kind:    gvk.Kind,
					},
					Resource: metav1.GroupVersionResource{
						Group:    target.parentResource.Group,
						Version:  target.parentResource.Version,
						Resource: target.parentResource.Resource,
					},
					SubResource: target.subresource,
					Namespace:   object.GetNamespace(),
					Name:        object.GetName(),
					Object:      runtime.RawExtension{Raw: raw},
				}
			}

			attr := admission.NewAttributesRecord(
				object,
				nil,
				object.GroupVersionKind(),
				object.GetNamespace(),
				object.GetName(),
				target.parentResource,
				target.subresource,
				admission.Operation(ar.Operation),
				nil,
				false,
				admissionpolicy.NewUser(ar.UserInfo),
			)
			return p.engine.Evaluate(ctx, attr, *ar, mpolengine.And(mpolengine.MatchNames(policyName), scopePredicate))
		}

		response, err := evaluate(object)
		if err != nil {
			failures = append(failures, fmt.Errorf("failed to evaluate mpol %s: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}
		// Surface evaluation Error/Fail the same way GeneratingPolicy background does
		// (https://github.com/kyverno/kyverno/issues/16983 / #17061). Without this, a
		// mutateExisting UR can report Completed when no patch was applied.
		for _, pol := range response.Policies {
			for _, rule := range pol.Rules {
				if rule.Status() == engineapi.RuleStatusError || rule.Status() == engineapi.RuleStatusFail {
					err := fmt.Errorf(
						"mpol %s rule %s %s: %s",
						ur.Spec.GetPolicyKey(),
						rule.Name(),
						rule.Status(),
						rule.Message(),
					)
					logger.Error(err, "failed to evaluate mpol rule", "mpol", ur.Spec.GetPolicyKey(), "rule", rule.Name(), "status", rule.Status())
					failures = append(failures, err)
				}
			}
		}
		if response.PatchedResource != nil {
			// Skip no-op updates: policy events and periodic background scans re-evaluate
			// targets that may already be in the desired state. Reports/events are still
			// generated so the evaluation result remains observable.
			if apiequality.Semantic.DeepEqual(response.PatchedResource.Object, object.Object) {
				if err := p.audit(object, &response); err != nil {
					logger.Error(err, "failed to create reports for mpol", "mpol", ur.Spec.GetPolicyKey())
				}
				continue
			}
			listedResourceVersion := object.GetResourceVersion()
			object, err = p.client.GetResource(context.TODO(), object.GetAPIVersion(), object.GetKind(), object.GetNamespace(), object.GetName())
			if err != nil {
				// The target may have been deleted between resolution and update
				// (e.g. a self-mutation target deleted after triggering); don't fail the UR.
				if apierrors.IsNotFound(err) {
					continue
				}
				failures = append(failures, fmt.Errorf("failed to refresh target resource for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
				continue
			}
			// The patch above was computed from the listed copy of the target; if the target has
			// changed since, re-apply the policy to the live object so that change is not overwritten.
			if object.GetResourceVersion() != listedResourceVersion {
				response, err = evaluate(object)
				if err != nil {
					failures = append(failures, fmt.Errorf("failed to evaluate mpol %s: %v", ur.Spec.GetPolicyKey(), err))
					continue
				}
				if response.PatchedResource == nil {
					continue
				}
				if apiequality.Semantic.DeepEqual(response.PatchedResource.Object, object.Object) {
					if err := p.audit(object, &response); err != nil {
						logger.Error(err, "failed to create reports for mpol", "mpol", ur.Spec.GetPolicyKey())
					}
					continue
				}
			}
			new := response.PatchedResource
			// The mutation itself must not redirect the write to a different object than the
			// one that was resolved, confined, and just re-fetched: patching identifying fields
			// (namespace/kind/apiVersion/name) would otherwise let a mutation escape the
			// confinement above via the write path instead of the read/resolve path.
			if new.GetAPIVersion() != object.GetAPIVersion() || new.GetKind() != object.GetKind() ||
				new.GetNamespace() != object.GetNamespace() || new.GetName() != object.GetName() {
				failures = append(failures, fmt.Errorf("mutation for mpol %s changed the target's identity from %s/%s %s/%s to %s/%s %s/%s, which is not permitted",
					ur.Spec.GetPolicyKey(),
					object.GetAPIVersion(), object.GetKind(), object.GetNamespace(), object.GetName(),
					new.GetAPIVersion(), new.GetKind(), new.GetNamespace(), new.GetName()))
				continue
			}
			new.SetResourceVersion(object.GetResourceVersion())
			subresources := []string{}
			if target.subresource != "" {
				subresources = append(subresources, target.subresource)
			}
			if _, err := p.client.UpdateResource(context.TODO(), new.GetAPIVersion(), new.GetKind(), new.GetNamespace(), new.Object, false, subresources...); err != nil {
				// The target may have been deleted between the re-fetch and the update; don't fail the UR.
				if apierrors.IsNotFound(err) {
					continue
				}
				failures = append(failures, fmt.Errorf("failed to update target resource for mpol %s: %v", ur.Spec.GetPolicyKey(), err))
				continue
			}

			err := p.audit(object, &response)
			if err != nil {
				logger.Error(err, "failed to create reports for mpol", "mpol", ur.Spec.GetPolicyKey())
			}
		}
	}
	return updateURStatus(p.statusControl, *ur, multierr.Combine(failures...), nil)
}

func (p *processor) resolveTargetRoute(object unstructured.Unstructured, constraints admissionregistrationv1.MatchResources) (schema.GroupVersionResource, string, meta.RESTScopeName, error) {
	mapping, err := p.mapper.RESTMapping(object.GroupVersionKind().GroupKind(), object.GroupVersionKind().Version)
	if err != nil {
		return schema.GroupVersionResource{}, "", "", err
	}
	for _, rule := range constraints.ResourceRules {
		for _, group := range rule.APIGroups {
			if !wildcard.Match(group, mapping.Resource.Group) {
				continue
			}
			for _, version := range rule.APIVersions {
				if !wildcard.Match(version, mapping.Resource.Version) {
					continue
				}
				for _, resource := range rule.Resources {
					parts := strings.SplitN(resource, "/", 2)
					if wildcard.Match(parts[0], mapping.Resource.Resource) {
						if len(parts) == 2 && parts[1] != "" {
							// policy-author-controlled, and becomes a raw path segment for UpdateResource
							if err := dclient.ValidatePathSegment("subresource", parts[1]); err != nil {
								return schema.GroupVersionResource{}, "", "", fmt.Errorf("invalid target resource %q: %w", resource, err)
							}
							return mapping.Resource, parts[1], mapping.Scope.Name(), nil
						}
						return mapping.Resource, "", mapping.Scope.Name(), nil
					}
				}
			}
		}
	}
	return mapping.Resource, "", mapping.Scope.Name(), nil
}

func (p *processor) audit(object *unstructured.Unstructured, response *mpolengine.EngineResponse) error {
	allEngineResponses := make([]engineapi.EngineResponse, 0, len(response.Policies))
	reportableEngineResponses := make([]engineapi.EngineResponse, 0, len(response.Policies))
	for _, r := range response.Policies {
		engineResponse := engineapi.EngineResponse{
			Resource: *response.Resource,
			PolicyResponse: engineapi.PolicyResponse{
				Rules: r.Rules,
			},
		}
		engineResponse = engineResponse.WithPolicy(engineapi.NewMutatingPolicyFromLike(r.Policy))
		allEngineResponses = append(allEngineResponses, engineResponse)
		if reportutils.IsPolicyReportable(r.Policy) {
			reportableEngineResponses = append(reportableEngineResponses, engineResponse)
		}
	}

	events := webhookutils.GenerateEvents(allEngineResponses, false)
	p.eventGen.Add(events...)

	if !reportutils.ReportingCfg.MutateExistingReportsEnabled() {
		return nil
	}
	if object.GetName() == "" || object.GetUID() == "" {
		return nil
	}

	// Skip report creation for subresources (e.g., pods/exec) as they have empty name/UID.
	// Subresources don't have their own resources in Kubernetes, so reports cannot be created for them.
	if object.GetName() == "" {
		return nil
	}

	report := reportutils.BuildMutateExistingReport(object.GetNamespace(), object.GroupVersionKind(), object.GetName(), object.GetUID(), reportableEngineResponses...)
	if len(report.GetResults()) > 0 {
		err := breaker.GetReportsBreaker().Do(context.TODO(), func(ctx context.Context) error {
			_, err := reportutils.CreateEphemeralReport(ctx, report, p.kyvernoClient)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func collectGVK(client dclient.Interface, mapper meta.RESTMapper, m admissionregistrationv1.MatchResources, ns string) (map[string]sets.Set[*gvkItem], error) {
	result := make(map[string]sets.Set[*gvkItem])

	var errs []error
	gvkSet := sets.New[*gvkItem]()
	for _, rule := range m.ResourceRules {
		for _, group := range rule.APIGroups {
			for _, version := range rule.APIVersions {
				for _, resource := range rule.Resources {
					baseResource := resource
					if strings.Contains(resource, "/") {
						baseResource = strings.Split(resource, "/")[0]
					}
					gvr := schema.GroupVersionResource{
						Group:    group,
						Version:  version,
						Resource: baseResource,
					}
					// Resource rules are a group x version x resource cross-product, so most
					// KindFor misses are legitimate non-combinations. Reporting each one would
					// be noise; an empty result for the whole rule set is reported below.
					gvk, err := mapper.KindFor(gvr)
					if err != nil {
						continue
					}
					// Without a REST mapping the scope is unknown, and an unknown scope must
					// never be treated as safe to list cluster-wide.
					mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
					if err != nil {
						errs = append(errs, fmt.Errorf("cannot resolve the REST scope of target kind %s", gvk.String()))
						continue
					}
					namespaced := mapping.Scope.Name() == meta.RESTScopeNameNamespace
					if ns != "" && !namespaced {
						errs = append(errs, fmt.Errorf("target kind %s is cluster-scoped, which is not permitted for a namespaced policy", gvk.String()))
						continue
					}
					subresource := ""
					if parts := strings.SplitN(resource, "/", 2); len(parts) == 2 && parts[1] != "" {
						// policy-author-controlled, and becomes a raw path segment for UpdateResource
						if err := dclient.ValidatePathSegment("subresource", parts[1]); err != nil {
							errs = append(errs, fmt.Errorf("invalid target resource %q: %w", resource, err))
							continue
						}
						subresource = parts[1]
					}
					gvkSet.Insert(&gvkItem{gvk: gvk, parentResource: gvr, subresource: subresource, resourceNames: rule.ResourceNames, namespaced: namespaced})
				}
			}
		}
	}

	if len(m.ResourceRules) > 0 && gvkSet.Len() == 0 {
		errs = append(errs, errors.New("no target kinds could be resolved from the policy's resource rules"))
	}

	if ns != "" {
		namespace, err := client.GetResource(context.TODO(), "v1", "Namespace", "", ns)
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot resolve the policy's own namespace %s: %v", ns, err))
			return result, multierr.Combine(errs...)
		}
		result[namespace.GetName()] = gvkSet
		return result, multierr.Combine(errs...)
	} else if m.NamespaceSelector != nil {
		namespaces, err := client.ListResource(context.TODO(), "v1", "Namespace", "", m.NamespaceSelector)
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot resolve the policy's namespace selector: %v", err))
			return result, multierr.Combine(errs...)
		}

		for _, ns := range namespaces.Items {
			result[ns.GetName()] = gvkSet
		}
	} else {
		result["*"] = gvkSet
	}
	return result, multierr.Combine(errs...)
}

// triggerNotVerifiedRetryLimit gives slow admission chains ~39s (under
// defaultRetryBackoff capped at 10s) for a trigger to persist before the UR is dropped.
const triggerNotVerifiedRetryLimit = 8

// triggerNotVerifiedError marks errors where the live trigger resource cannot yet be
// confirmed as persisted (e.g., slow admission after mutating-webhook UR creation,
// unadvanced resourceVersion on UPDATE, or unconfirmed DELETE).
type triggerNotVerifiedError struct {
	err error
}

func (e *triggerNotVerifiedError) Error() string {
	return e.err.Error()
}

func (e *triggerNotVerifiedError) Unwrap() error {
	return e.err
}

func (p *processor) failTriggerResolution(ur *kyvernov2.UpdateRequest, err error) error {
	var notVerified *triggerNotVerifiedError
	var retryLimit int
	switch {
	case apierrors.IsForbidden(err):
		retryLimit = common.DefaultURRetryLimit
	case errors.As(err, &notVerified):
		retryLimit = triggerNotVerifiedRetryLimit
	default:
		return updateURStatus(p.statusControl, *ur, err, nil)
	}
	if rlsc, ok := p.statusControl.(common.RetryLimitStatusControlInterface); ok {
		deleted, _, statusErr := rlsc.FailedWithRetryLimit(ur.GetName(), err.Error(), nil, retryLimit)
		if deleted && p.eventGen != nil {
			p.eventGen.Add(event.NewFailedEvent(err, ur.Spec.GetPolicyKey(), "", event.MutateExistingController, triggerSpecFromUR(ur)))
		}
		return statusErr
	}
	return updateURStatus(p.statusControl, *ur, err, nil)
}

func triggerSpecFromUR(ur *kyvernov2.UpdateRequest) kyverno.ResourceSpec {
	if spec := ur.Spec.GetResource(); spec.Kind != "" && spec.Name != "" {
		return spec
	}
	if ar := ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest; ar != nil && ar.Kind.Kind != "" && ar.Name != "" {
		apiVersion := ar.Kind.Version
		if ar.Kind.Group != "" {
			apiVersion = ar.Kind.Group + "/" + ar.Kind.Version
		}
		spec := kyverno.ResourceSpec{
			APIVersion: apiVersion,
			Kind:       ar.Kind.Kind,
			Namespace:  ar.Namespace,
			Name:       ar.Name,
		}
		// Never use ar.UID here: it identifies the admission request, not the object.
		raw := ar.Object.Raw
		op := ar.Operation
		if op == "" {
			op = ur.Spec.Context.AdmissionRequestInfo.Operation
		}
		if op == admissionv1.Delete {
			raw = ar.OldObject.Raw
		}
		if len(raw) > 0 {
			var obj unstructured.Unstructured
			if err := json.Unmarshal(raw, &obj); err == nil {
				spec.UID = obj.GetUID()
			}
		}
		return spec
	}
	return kyverno.ResourceSpec{
		APIVersion: kyvernov2.SchemeGroupVersion.String(),
		Kind:       "UpdateRequest",
		Namespace:  ur.GetNamespace(),
		Name:       ur.GetName(),
		UID:        ur.GetUID(),
	}
}

func updateURStatus(statusControl common.StatusControlInterface, ur kyvernov2.UpdateRequest, err error, genResources []kyverno.ResourceSpec) error {
	if err != nil {
		if _, err := statusControl.Failed(ur.GetName(), err.Error(), genResources); err != nil {
			return err
		}
	} else {
		if _, err := statusControl.Success(ur.GetName(), genResources); err != nil {
			return err
		}
	}
	return nil
}

func (p *processor) GetPolicy(ur *kyvernov2.UpdateRequest) (v1beta1.MutatingPolicyLike, error) {
	var mpol v1beta1.MutatingPolicyLike
	var err error

	failures := make([]error, 0, 1)

	name, ns := policy.ParsePolicyKey(ur.Spec.Policy)
	if ns != "" {
		// Namespaced policy: go directly to NamespacedMutatingPolicy lookup.
		mpol, err = p.kyvernoClient.PoliciesV1beta1().NamespacedMutatingPolicies(ns).Get(context.TODO(), name, metav1.GetOptions{})
		if err == nil {
			return mpol, nil
		}
	} else {
		// Cluster-scoped policy: try MutatingPolicy first.
		mpol, err = p.kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(context.TODO(), name, metav1.GetOptions{})
		if err == nil {
			return mpol, nil
		}
		// Fallback: CELMutate URs created by older versions use the bare policy name
		// (new URs store namespace/name for namespaced policies).
		// Since NamespacedMutatingPolicies only match resources in their own namespace,
		// the admission request's namespace equals the policy's namespace.
		if ar := ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest; ar != nil && ar.Namespace != "" {
			nmpol, nerr := p.kyvernoClient.PoliciesV1beta1().NamespacedMutatingPolicies(ar.Namespace).Get(context.TODO(), name, metav1.GetOptions{})
			if nerr == nil {
				return nmpol, nil
			}
			err = multierr.Combine(err, nerr)
		}
	}

	failures = append(failures, fmt.Errorf("failed to fetch mpol %s: %v", ur.Spec.GetPolicyKey(), err))
	return nil, updateURStatus(p.statusControl, *ur, multierr.Combine(failures...), nil)
}

// resolveTrigger verifies that an admission-triggered UpdateRequest corresponds to a
// persisted cluster state change (live object matching UID and advanced resourceVersion
// for UPDATE, live existence by name for named CREATE, or confirmed deletion for DELETE)
// and returns an AdmissionRequest whose Object reflects the live object rather than the
// potentially rejected admission payload.
//
// Expression targets fail closed for generateName CREATE requests that lack both name
// and UID (matching pre-PR behavior). Static targets may call resolveTriggerForTargets
// with allowUnverifiedGenerateName=true to preserve compatibility until UR creation moves
// to the validating phase (https://github.com/kyverno/kyverno/issues/19445).
//
// Known gap: because CELMutate UpdateRequests are created in the mutating admission phase
// (rather than the validating phase), a named CREATE has no UID yet and is matched by
// name only, and a static-target generateName CREATE still falls back to the admission
// payload. Moving UR creation to the validating phase is tracked in #19445.
func (p *processor) resolveTrigger(ctx context.Context, ur *kyvernov2.UpdateRequest) (*unstructured.Unstructured, *admissionv1.AdmissionRequest, error) {
	return p.resolveTriggerForTargets(ctx, ur, false)
}

func (p *processor) resolveTriggerForTargets(ctx context.Context, ur *kyvernov2.UpdateRequest, allowUnverifiedGenerateName bool) (*unstructured.Unstructured, *admissionv1.AdmissionRequest, error) {
	baseAR := ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest
	if baseAR == nil {
		return nil, nil, nil
	}

	op := baseAR.Operation
	if op == "" {
		op = ur.Spec.Context.AdmissionRequestInfo.Operation
	}

	raw := baseAR.Object.Raw
	if op == admissionv1.Delete {
		raw = baseAR.OldObject.Raw
	}
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("invalid update request passed, the fields needed to extract resource data are nil")
	}

	var urResource unstructured.Unstructured
	if err := json.Unmarshal(raw, &urResource); err != nil {
		return nil, nil, err
	}

	if op == admissionv1.Delete {
		// Verify the deletion was actually persisted: if the live object still exists
		// with the same UID and is not terminating, the delete request was rejected
		// downstream and mutation must not proceed.
		namespace := urResource.GetNamespace()
		if urResource.GetKind() == "Namespace" {
			namespace = ""
		}
		live, err := p.client.GetResource(ctx, urResource.GetAPIVersion(), urResource.GetKind(), namespace, urResource.GetName())
		if err != nil && !apierrors.IsNotFound(err) {
			wrapped := fmt.Errorf("failed to verify deletion of trigger resource %s/%s %s/%s with uid %s: %w",
				urResource.GetAPIVersion(), urResource.GetKind(), urResource.GetNamespace(), urResource.GetName(), urResource.GetUID(), err)
			if apierrors.IsForbidden(err) {
				return nil, nil, wrapped
			}
			return nil, nil, &triggerNotVerifiedError{err: wrapped}
		}
		if live != nil && live.GetUID() == urResource.GetUID() && live.GetDeletionTimestamp() == nil {
			return nil, nil, &triggerNotVerifiedError{err: fmt.Errorf("trigger resource %s/%s %s/%s with uid %s still exists in the cluster, the delete request may have been rejected by the API server",
				urResource.GetAPIVersion(), urResource.GetKind(), urResource.GetNamespace(), urResource.GetName(), urResource.GetUID())}
		}
		liveAR := *baseAR
		if liveAR.Operation == "" {
			liveAR.Operation = op
		}
		return &urResource, &liveAR, nil
	}

	// Subresource requests (e.g. deployments/scale) carry the subresource payload
	// (autoscaling/v1 Scale) in Object.Raw rather than the parent resource.
	if baseAR.SubResource != "" {
		liveTrigger, err := p.getSubresourceTrigger(ctx, baseAR, &urResource)
		if err != nil {
			return nil, nil, err
		}
		if err := verifyUpdatePersisted(op, baseAR.OldObject.Raw, liveTrigger); err != nil {
			return nil, nil, err
		}
		return buildLiveTriggerResult(baseAR, op, liveTrigger)
	}

	if urResource.GetUID() == "" && urResource.GetName() == "" {
		if op == admissionv1.Create && urResource.GetGenerateName() != "" {
			if allowUnverifiedGenerateName {
				// A generateName CREATE in a mutating webhook has neither name nor UID;
				// preserve pre-existing evaluation behavior for static targets until #19445.
				liveAR := *baseAR
				if liveAR.Operation == "" {
					liveAR.Operation = op
				}
				return &urResource, &liveAR, nil
			}
			return nil, nil, fmt.Errorf("trigger resource %s/%s uses generateName without name or uid; cannot verify live state for target expression",
				urResource.GetAPIVersion(), urResource.GetKind())
		}
		return nil, nil, fmt.Errorf("trigger resource %s/%s has neither name nor uid; cannot verify live state",
			urResource.GetAPIVersion(), urResource.GetKind())
	}

	triggerSpec := kyverno.ResourceSpec{
		APIVersion: urResource.GetAPIVersion(),
		Kind:       urResource.GetKind(),
		Namespace:  urResource.GetNamespace(),
		Name:       urResource.GetName(),
		UID:        urResource.GetUID(),
	}
	liveTrigger, err := common.GetResource(p.client, triggerSpec, ur.Spec, logger)
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, nil, err
		}
		return nil, nil, &triggerNotVerifiedError{err: err}
	}
	if err := verifyUpdatePersisted(op, baseAR.OldObject.Raw, liveTrigger); err != nil {
		return nil, nil, err
	}
	return buildLiveTriggerResult(baseAR, op, liveTrigger)
}

func (p *processor) getSubresourceTrigger(ctx context.Context, baseAR *admissionv1.AdmissionRequest, urResource *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if p.mapper == nil || baseAR.Resource.Resource == "" || baseAR.Name == "" {
		return nil, fmt.Errorf("cannot resolve subresource trigger: admission request is missing resource mapping or name")
	}
	gvr := schema.GroupVersionResource{
		Group:    baseAR.Resource.Group,
		Version:  baseAR.Resource.Version,
		Resource: baseAR.Resource.Resource,
	}
	gvk, err := p.mapper.KindFor(gvr)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve subresource trigger %s/%s: %w", gvr.GroupVersion().String(), gvr.Resource, err)
	}
	live, err := p.client.GetResource(ctx, gvk.GroupVersion().String(), gvk.Kind, baseAR.Namespace, baseAR.Name, baseAR.SubResource)
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, err
		}
		return nil, &triggerNotVerifiedError{err: err}
	}
	if urUID := urResource.GetUID(); urUID != "" && live.GetUID() != urUID {
		return nil, &triggerNotVerifiedError{err: fmt.Errorf("trigger subresource %s/%s %s/%s/%s with uid %s not found in the cluster",
			gvk.GroupVersion().String(), gvk.Kind, baseAR.Namespace, baseAR.Name, baseAR.SubResource, urUID)}
	}
	return live, nil
}

// verifyUpdatePersisted confirms an admission UPDATE actually persisted by checking that
// the live resourceVersion has advanced past OldObject's resourceVersion. When OldObject
// is absent (e.g. background-scan URs from newCELMutateURForTrigger), no RV check applies.
func verifyUpdatePersisted(op admissionv1.Operation, oldRaw []byte, liveTrigger *unstructured.Unstructured) error {
	if op != admissionv1.Update || len(oldRaw) == 0 {
		return nil
	}
	var oldResource unstructured.Unstructured
	if err := json.Unmarshal(oldRaw, &oldResource); err != nil {
		return err
	}
	if oldRV := oldResource.GetResourceVersion(); oldRV != "" && liveTrigger.GetResourceVersion() == oldRV {
		return &triggerNotVerifiedError{err: fmt.Errorf("live trigger resource %s/%s %s/%s still has pre-update resourceVersion %s, the update request may have been rejected or not yet persisted",
			liveTrigger.GetAPIVersion(), liveTrigger.GetKind(), liveTrigger.GetNamespace(), liveTrigger.GetName(), oldRV)}
	}
	return nil
}

func buildLiveTriggerResult(baseAR *admissionv1.AdmissionRequest, op admissionv1.Operation, liveTrigger *unstructured.Unstructured) (*unstructured.Unstructured, *admissionv1.AdmissionRequest, error) {
	liveRaw, err := json.Marshal(liveTrigger.Object)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal live trigger object: %w", err)
	}
	liveAR := *baseAR
	if liveAR.Operation == "" {
		liveAR.Operation = op
	}
	liveAR.Object = runtime.RawExtension{Raw: liveRaw}
	if liveAR.Name == "" {
		liveAR.Name = liveTrigger.GetName()
	}
	return liveTrigger, &liveAR, nil
}

func (p *processor) getTargetsFromExpression(ctx context.Context, ur *kyvernov2.UpdateRequest, mpol v1beta1.MutatingPolicyLike) (*unstructured.UnstructuredList, error) {
	originalObj, ar, err := p.resolveTrigger(ctx, ur)
	if err != nil {
		return nil, err
	}
	return p.getTargetsFromExpressionWithTrigger(ctx, ur, mpol, originalObj, ar)
}

func (p *processor) getTargetsFromExpressionWithTrigger(ctx context.Context, _ *kyvernov2.UpdateRequest, mpol v1beta1.MutatingPolicyLike, originalObj *unstructured.Unstructured, ar *admissionv1.AdmissionRequest) (*unstructured.UnstructuredList, error) {
	if ar == nil || originalObj == nil {
		return nil, fmt.Errorf("invalid update request passed, the fields needed to extract resource data are nil")
	}
	pol, err := p.engine.GetCompiledPolicy(mpolengine.PolicyKey(mpol))
	if err != nil {
		return nil, err
	}
	// the trigger GVR is informational on the attributes record; tolerate
	// environments where the trigger kind is not registered in the mapper
	var triggerResource schema.GroupVersionResource
	if mapping, err := p.mapper.RESTMapping(originalObj.GroupVersionKind().GroupKind(), originalObj.GroupVersionKind().Version); err == nil {
		triggerResource = mapping.Resource
	}
	attr := admission.NewAttributesRecord(
		originalObj,
		nil,
		originalObj.GroupVersionKind(),
		originalObj.GetNamespace(),
		originalObj.GetName(),
		triggerResource,
		ar.SubResource,
		admission.Operation(ar.Operation),
		nil,
		false,
		admissionpolicy.NewUser(ar.UserInfo),
	)
	// Single-shot: each UpdateRequest resolves to exactly one mpol (GetPolicy
	// above), so there is no per-loop hoist benefit here - nil lets
	// MatchesConditions build the request map locally.
	if !pol.CompiledPolicy.MatchesConditions(ctx, attr, ar, nil, nil, p.context) {
		return nil, nil
	}
	unstructuredResources, err := pol.CompiledPolicy.EvaluateTargetExpression(ctx, attr, ar, nil, p.context)
	if err != nil {
		return nil, err
	}
	if unstructuredResources == nil {
		// fall back to runtime compilation when the compiled policy does not carry
		// a target expression program, preserving the previous evaluation behavior
		if expr := mpol.GetTargetMatchConstraints().Expression; expr != "" {
			data := map[string]any{compiler.ObjectKey: originalObj.Object}
			vars := lazy.NewMapValue(compiler.VariablesType)
			data[compiler.VariablesKey] = vars
			for name, variable := range pol.CompiledPolicy.GetCompiledVariables() {
				vars.Append(name, func(*lazy.MapValue) ref.Val {
					out, _, err := variable.ContextEval(ctx, data)
					// A budget refusal arrives together with a usable value (the counter is
					// charged after evaluation), so it must win over the value, as the
					// vpol/mpol/dpol/gpol compiler closures do.
					if compiler.IsResourceError(err) {
						return types.WrapErr(err)
					}
					if out != nil {
						return out
					}
					if err != nil {
						return types.WrapErr(err)
					}
					return nil
				})
			}
			unstructuredResources, err = p.getResourcesFromExpression(ctx, expr, mpol.GetNamespace(), data)
			if err != nil {
				return nil, err
			}
		}
		if unstructuredResources == nil {
			return nil, nil
		}
	}

	targets := &unstructured.UnstructuredList{}

	if items, ok := unstructuredResources["items"].([]interface{}); ok {
		if len(items) == 0 {
			return nil, nil
		}

		for _, o := range items {
			m, ok := o.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("item is not a valid Kubernetes object: %#v", o)
			}

			targets.Items = append(targets.Items, unstructured.Unstructured{Object: m})
		}
		return targets, nil
	}

	targets.Items = append(targets.Items, unstructured.Unstructured{Object: unstructuredResources})
	return targets, nil
}

func (p *processor) getResourcesFromExpression(ctx context.Context, expr, policyNs string, data map[string]interface{}) (map[string]interface{}, error) {
	libsCtx := libs.GetLibsCtx()
	e, err := BuildMpolTargetEvalEnv(libsCtx, policyNs)
	if err != nil {
		return nil, err
	}

	ast, issues := e.Compile(expr)
	if err := issues.Err(); err != nil {
		return nil, field.Invalid(nil, expr, err.Error())
	}
	if !ast.OutputType().IsExactType(types.NewMapType(types.StringType, types.AnyType)) {
		return nil, field.Invalid(nil, expr, "output type of the target selector expression must be a map")
	}
	prog, err := compiler.NewProgram(e, ast)
	if err != nil {
		return nil, err
	}
	libs.BindRequestContext(ctx, libsCtx, data)
	out, _, err := prog.ContextEval(ctx, data)
	if err != nil {
		return nil, err
	}
	unstructuredResources, err := utils.ConvertToNative[map[string]interface{}](out)
	if err != nil {
		return nil, err
	}
	return unstructuredResources, nil
}
