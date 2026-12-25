package gpol

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/background/common"
	"github.com/kyverno/kyverno/pkg/breaker"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	gpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	gpolengine "github.com/kyverno/kyverno/pkg/cel/policies/gpol/engine"
	gpoltemplate "github.com/kyverno/kyverno/pkg/cel/policies/gpol/template"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	event "github.com/kyverno/kyverno/pkg/event"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"go.uber.org/multierr"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

// CELGenerateController is used to process URs that are generated as a result of an event from the trigger resource.
type CELGenerateController struct {
	// clients
	client        dclient.Interface
	kyvernoClient versioned.Interface

	// mapper
	restMapper meta.RESTMapper

	context      libs.Context
	engine       gpolengine.Engine
	provider     gpolengine.Provider
	watchManager *WatchManager

	statusControl common.StatusControlInterface
	configuration config.Configuration

	breaker.Breaker

	eventGen event.Interface

	log logr.Logger
}

// NewCELGenerateController creates a new CELGenerateController.
func NewCELGenerateController(
	client dclient.Interface,
	kyvernoClient versioned.Interface,
	context libs.Context,
	engine gpolengine.Engine,
	provider gpolengine.Provider,
	watchManager *WatchManager,
	statusControl common.StatusControlInterface,
	eventGen event.Interface,
	log logr.Logger,
	configuration config.Configuration,
) *CELGenerateController {
	restMapper, err := restmapperutils.GetRESTMapper(client)
	if err != nil || restMapper == nil {
		log.Error(err, "failed to get RESTMapper, falling back to default mapper")
		restMapper = meta.NewDefaultRESTMapper(nil)
	}
	ctrl := &CELGenerateController{
		client:        client,
		kyvernoClient: kyvernoClient,
		restMapper:    restMapper,
		context:       context,
		engine:        engine,
		provider:      provider,
		watchManager:  watchManager,
		statusControl: statusControl,
		eventGen:      eventGen,
		log:           log,
		configuration: configuration,
	}
	ctrl.bindWatchManagerCallbacks()
	return ctrl
}

type exceptionPresenceProvider interface {
	HasExceptions(string) (bool, error)
}

func (c *CELGenerateController) bindWatchManagerCallbacks() {
	if c == nil || c.watchManager == nil || c.provider == nil {
		return
	}
	if checker, ok := c.provider.(exceptionPresenceProvider); ok {
		c.watchManager.ensurePolicyExceptionsCheckFunc(checker.HasExceptions)
		return
	}
	c.watchManager.ensurePolicyExceptionsCheckFunc(func(policyKey string) (bool, error) {
		p, err := c.provider.Get(context.Background(), policyKey)
		if err != nil {
			return false, err
		}
		for _, ex := range p.Exceptions {
			if ex != nil && !ex.IsExpired() {
				return true, nil
			}
		}
		return false, nil
	})
}

func (c *CELGenerateController) ProcessUR(ur *kyvernov2.UpdateRequest) error {
	c.bindWatchManagerCallbacks()
	logger := c.log.WithValues("name", ur.GetName(), "policy", ur.Spec.GetPolicyKey())
	generatedResources := make([]kyverno.ResourceSpec, 0)
	logger.V(2).Info("start processing UR", "ur", ur.Name, "resourceVersion", ur.GetResourceVersion())

	var failures []error
	// One cost budget for the whole update request, established outside the loop. Inside
	// it, every iteration would start from a fresh context and so get its own ceiling,
	// which bounds each rule context rather than the request that contains them.
	ctx, releaseBudget := requestbudget.EnsureBackground(context.TODO())
	defer releaseBudget()
	for i := 0; i < len(ur.Spec.RuleContext); i++ {
		if ur.Spec.RuleContext[i].DeleteDownstream {
			c.watchManager.RemoveTriggerSources(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger)
			c.watchManager.DeleteDownstreams(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger)
			continue
		}
		trigger, err := common.GetTrigger(c.client, ur.Spec, i, c.log)
		if err != nil || trigger == nil {
			if apierrors.IsNotFound(err) || errors.Is(err, common.ErrTriggerNotFound) {
				c.watchManager.RemoveTriggerSources(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger)
			}
			logger.V(4).Info("the trigger resource does not exist or is pending creation")
			failures = append(failures, fmt.Errorf("gpol %s failed: failed to fetch trigger resource: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}
		if c.configuration != nil && c.configuration.ToFilter(trigger.GroupVersionKind(), "", trigger.GetNamespace(), trigger.GetName()) {
			logger.V(4).Info("trigger resource is filtered out by resource filters", "kind", trigger.GetKind(), "namespace", trigger.GetNamespace(), "name", trigger.GetName())
			continue
		}
		workerCtx := c.context.Clone()
		// Do not trust status UIDs in isolation. A historical object can have
		// the same name and trigger labels as a policy in another scope.
		// Verify live UID, trigger and counterpart-policy scope *before*
		// allowing generation to treat an unmarked object as owned.
		verifiedDownstreams, verifyErr := c.retainAcknowledgedDownstreamsChecked(
			ctx, ur, ur.Spec.RuleContext[i].Trigger, nil,
		)
		if verifyErr != nil {
			failures = append(failures, fmt.Errorf("gpol %s failed to verify prior generated ownership: %w", ur.Spec.GetPolicyKey(), verifyErr))
			continue // never reconcile an incomplete, unverified desired set
		}
		verifiedSpecs := make([]kyverno.ResourceSpec, 0, len(verifiedDownstreams))
		for _, downstream := range verifiedDownstreams {
			verifiedSpecs = append(verifiedSpecs, common.ResourceSpecFromUnstructured(*downstream))
		}
		if setter, ok := workerCtx.(interface{ SetAcknowledgedGeneratedResources([]kyverno.ResourceSpec) }); ok {
			setter.SetAcknowledgedGeneratedResources(verifiedSpecs)
		}
		var (
			request    celengine.EngineRequest
			triggerGVR schema.GroupVersionResource
		)
		admissionRequest := ur.Spec.Context.AdmissionRequestInfo.AdmissionRequest
		if admissionRequest == nil {
			gvk := trigger.GroupVersionKind()
			mapping, err := c.restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			if err != nil {
				return fmt.Errorf("failed to map gvk to gvr %s (%v)", gvk, err)
			}
			triggerGVR = mapping.Resource
		}
		policy, err := c.provider.Get(ctx, ur.Spec.GetPolicyKey())
		if err != nil {
			logger.Error(err, "failed to fetch gpol", "gpol", ur.Spec.GetPolicyKey())
			failures = append(failures, fmt.Errorf("gpol %s failed: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}
		var (
			isSync           bool
			matchConstraints *admissionregistrationv1.MatchResources
			policySpec       *policiesv1beta1.GeneratingPolicySpec
		)
		if policy.Policy != nil {
			policySpec = policy.Policy.GetSpec()
			isSync = policySpec.SynchronizationEnabled()
			matchConstraints = policySpec.MatchConstraints
		}
		genNeedsOldObject := policyGenerationNeedsOldObject(policySpec)
		auditNeedsOldObject := policyAuditNeedsOldObject(policySpec)
		var (
			preferredOp             admissionv1.Operation
			op                      admissionv1.Operation
			syntheticAmbiguousMatch bool
		)
		exRefOldObject, exRefRequest := exceptionsRefOldObjectOrRequest(policy.Exceptions)
		matchCondsRefOldObject := (policySpec != nil && slices.ContainsFunc(policySpec.MatchConditions, func(mc admissionregistrationv1.MatchCondition) bool {
			return celExprReferencesOldObject(mc.Expression)
		})) || exRefOldObject
		matchCondsRefRequest := (policySpec != nil && slices.ContainsFunc(policySpec.MatchConditions, func(mc admissionregistrationv1.MatchCondition) bool {
			return celExprHasRootIdent(mc.Expression, "request")
		})) || exRefRequest
		evalPolicy := policy
		if admissionRequest == nil {
			preferredOp = ur.Spec.Context.AdmissionRequestInfo.Operation
			var opAllowed bool
			op, opAllowed = selectBackgroundOperation(matchConstraints, triggerGVR, trigger.GetNamespace(), trigger.GetName(), preferredOp)
			canMatchUpdate := matchConstraints == nil || matchAllowsOperation(matchConstraints, triggerGVR, trigger.GetNamespace(), trigger.GetName(), admissionv1.Update)
			canMatchConnect := matchConstraints == nil || matchAllowsOperation(matchConstraints, triggerGVR, trigger.GetNamespace(), trigger.GetName(), admissionv1.Connect)
			canMatchNonCreate := canMatchUpdate || canMatchConnect
			syncActive := ur.Spec.RuleContext[i].Synchronize || isSync
			syntheticAmbiguousMatch = ((syntheticOpLacksOldObject(op) || (canMatchNonCreate && syncActive)) && matchCondsRefOldObject) ||
				(syncActive && matchCondsRefRequest)
			needsOldObjectSkip := (op == admissionv1.Update && (genNeedsOldObject || auditNeedsOldObject)) ||
				(canMatchUpdate && preferredOp == "" && ur.Spec.RuleContext[i].Synchronize && genNeedsOldObject)
			if !opAllowed || needsOldObjectSkip {
				if isSync {
					skipToken := c.watchManager.NextSourceEvalToken(ur.Spec.GetPolicyKey(), trigger.GetUID())
					if syncErr := c.watchManager.AddSourceWatchersWithToken(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, nil, skipToken); syncErr != nil {
						logger.Error(syncErr, "failed to clear fast-path state on skipped synthetic evaluation", "gpol", ur.Spec.GetPolicyKey())
					}
				} else {
					c.watchManager.RemoveTriggerSources(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger)
				}
				generatedResources = append(generatedResources, verifiedSpecs...)
				logger.V(4).Info("skipping synthetic background evaluation without compatible admission context", "gpol", ur.Spec.GetPolicyKey(), "trigger", ur.Spec.RuleContext[i].Trigger.String())
				continue
			}
			evalPolicy = policyWithSyntheticMatchOperations(policy)
			request = celengine.Request(
				workerCtx,
				trigger.GroupVersionKind(),
				triggerGVR,
				"",
				trigger.GetName(),
				trigger.GetNamespace(),
				op,
				authenticationv1.UserInfo{},
				trigger,
				nil,
				false,
				nil,
			)
		} else {
			request = celengine.RequestFromAdmission(workerCtx, *admissionRequest)
		}
		var sourceToken uint64
		if isSync {
			sourceToken = c.watchManager.NextSourceEvalToken(ur.Spec.GetPolicyKey(), trigger.GetUID())
			if tracker, ok := workerCtx.(libs.SourceTracker); ok {
				tracker.EnableSourceTracking()
			}
		}
		// Covers engine.Handle's write and the SyncWatchers call below that
		// catches the watcher cache up; keyed like the labels the engine stamps.
		endGenerate := c.watchManager.BeginGenerate(ur.Spec.GetPolicyKey(), trigger.GetUID())
		evalCtx, skippedMatchCond := gpolcompiler.WithSkippedMatchConditionRecorder(ctx)
		gpolResponse, err := c.engine.Handle(evalCtx, request, evalPolicy, ur.Spec.RuleContext[i].CacheRestore)
		if err != nil {
			endGenerate()
			logger.Error(err, "failed to generate resources for gpol", "gpol", ur.Spec.GetPolicyKey())
			failures = append(failures, fmt.Errorf("gpol %s failed: %v", ur.Spec.GetPolicyKey(), err))
			continue
		}
		var trackedSources []libs.WatchedSource
		if tracker, ok := workerCtx.(libs.SourceTracker); ok {
			trackedSources = tracker.GetWatchedSources()
		}
		if !isSync {
			c.watchManager.RemoveTriggerSources(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger)
		}
		var reportableEngineResponses []engineapi.EngineResponse
		skippedIdx, hasSkipped := skippedMatchCond()
		for _, res := range gpolResponse.Policies {
			if res.Result == nil {
				if syntheticAmbiguousMatch && !c.isSyntheticNonMatchAuthoritative(ctx, evalPolicy, triggerGVR, trigger, preferredOp, op, matchCondsRefOldObject, matchCondsRefRequest, skippedIdx, hasSkipped, request) {
					if isSync {
						if syncErr := c.watchManager.AddSourceWatchersWithToken(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, trackedSources, sourceToken); syncErr != nil {
							logger.Error(syncErr, "failed to sync source watchers after non-authoritative synthetic non-match", "gpol", ur.Spec.GetPolicyKey())
							failures = append(failures, fmt.Errorf("gpol %s failed to sync source watchers: %w", ur.Spec.GetPolicyKey(), syncErr))
						}
					}
					generatedResources = append(generatedResources, verifiedSpecs...)
					logger.V(4).Info("preserving synchronized downstreams after non-authoritative synthetic non-match", "gpol", ur.Spec.GetPolicyKey(), "trigger", ur.Spec.RuleContext[i].Trigger.String())
					continue
				}
				logger.V(4).Info("no resources generated by gpol", "gpol", ur.Spec.GetPolicyKey(), "policy", res.Policy.GetName())
				if isSync {
					if syncErr := c.watchManager.SyncSourceWatchersWithToken(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, trackedSources, sourceToken); syncErr != nil {
						logger.Error(syncErr, "failed to sync source watchers for non-matching gpol trigger", "gpol", ur.Spec.GetPolicyKey())
						failures = append(failures, fmt.Errorf("gpol %s failed to sync source watchers: %w", ur.Spec.GetPolicyKey(), syncErr))
					}
				}
				if ur.Spec.RuleContext[i].Synchronize {
					// the trigger was updated and no longer matches the policy
					// (match constraints or match conditions), delete the
					// downstream resources previously generated for it.
					logger.V(2).Info("trigger no longer matches the policy, deleting downstream resources", "gpol", ur.Spec.GetPolicyKey(), "trigger", ur.Spec.RuleContext[i].Trigger.String())
					c.watchManager.DeleteDownstreams(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger)
				}
				continue
			}
			engineResponse := engineapi.EngineResponse{
				Resource:       *gpolResponse.Trigger,
				PolicyResponse: engineapi.PolicyResponse{},
			}
			engineResponse.PolicyResponse.Rules = []engineapi.RuleResponse{*res.Result}
			engineResponse = engineResponse.WithPolicy(engineapi.NewGeneratingPolicyFromLike(res.Policy))
			if res.Result.Status() == engineapi.RuleStatusSkip || len(res.Result.Exceptions()) > 0 {
				if isSync {
					expiresAt := matchedFullExceptionsExpiry(res.Result.Exceptions())
					c.watchManager.MarkTriggerSkippedWithTokenAndExpiry(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, sourceToken, expiresAt)
				}
				generatedResources = append(generatedResources, verifiedSpecs...)
				c.eventGen.Add(event.NewPolicyExceptionEvents(engineResponse, *res.Result, event.GeneratePolicyController)...)
			} else if res.Result.Status() == engineapi.RuleStatusError || res.Result.Status() == engineapi.RuleStatusFail {
				// A failed evaluation can still contain acknowledged downstream writes.
				// Report them with the failed UR and register them additively, without
				// treating an incomplete set as a desired set for deletion.
				resourcesToTrack, trackingErr := c.retainAcknowledgedDownstreamsChecked(ctx, ur, ur.Spec.RuleContext[i].Trigger, res.Result.GeneratedResources())
				if trackingErr != nil {
					failures = append(failures, fmt.Errorf("gpol %s failed to verify prior downstream: %w", ur.Spec.GetPolicyKey(), trackingErr))
				}
				for _, resource := range resourcesToTrack {
					generatedResources = append(generatedResources, kyverno.ResourceSpec{
						Kind:       resource.GetKind(),
						APIVersion: resource.GetAPIVersion(),
						Name:       resource.GetName(),
						Namespace:  resource.GetNamespace(),
						UID:        resource.GetUID(),
					})
				}
				if isSync && len(resourcesToTrack) > 0 {
					if err := c.watchManager.AddWatchers(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, resourcesToTrack, policy.Policy.GetSpec().UseServerSideApply); err != nil {
						logger.Error(err, "failed to track partially generated resources", "gpol", ur.Spec.GetPolicyKey())
						failures = append(failures, fmt.Errorf("gpol %s failed to track acknowledged downstreams: %w", ur.Spec.GetPolicyKey(), err))
					}
				}
				if isSync {
					if err := c.watchManager.AddSourceWatchersWithToken(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, trackedSources, sourceToken); err != nil {
						logger.Error(err, "failed to sync source watchers after failed gpol evaluation", "gpol", ur.Spec.GetPolicyKey())
					}
				}
				// surface evaluation/generation errors instead of silently
				// reporting the UR as Completed, so users can diagnose why no
				// resources were generated (https://github.com/kyverno/kyverno/issues/16983)
				err := fmt.Errorf("gpol %s rule %s %s for trigger %s: %s", ur.Spec.GetPolicyKey(), res.Result.Name(), res.Result.Status(), ur.Spec.RuleContext[i].Trigger.String(), res.Result.Message())
				logger.Error(err, "failed to generate resources for gpol", "gpol", ur.Spec.GetPolicyKey(), "rule", res.Result.Name(), "status", res.Result.Status())
				failures = append(failures, err)
			} else {
				resourcesToSync := res.Result.GeneratedResources()
				for _, resource := range resourcesToSync {
					generatedResources = append(generatedResources, kyverno.ResourceSpec{
						Kind:       resource.GetKind(),
						APIVersion: resource.GetAPIVersion(),
						Name:       resource.GetName(),
						Namespace:  resource.GetNamespace(),
						UID:        resource.GetUID(),
					})
				}

				if res.Result.Status() == engineapi.RuleStatusPass && isSync {
					watchersSynced := true
					if !ur.Spec.RuleContext[i].CacheRestore || len(resourcesToSync) > 0 {
						// Synchronous so the watcher cache holds this write's hash before
						// ProcessUR returns.
						if len(resourcesToSync) > 0 {
							if err := c.watchManager.SyncWatchers(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, resourcesToSync, policy.Policy.GetSpec().UseServerSideApply); err != nil {
								logger.Error(err, "failed to sync watchers for generated resources", "gpol", ur.Spec.GetPolicyKey())
								watchersSynced = false
								failures = append(failures, fmt.Errorf("gpol %s failed to sync downstream watchers: %w", ur.Spec.GetPolicyKey(), err))
							} else {
								logger.V(4).Info("synced watchers for generated resources", "gpol", ur.Spec.GetPolicyKey())
							}
						}
						if ur.Spec.RuleContext[i].Synchronize && watchersSynced {
							// Trigger updates reconcile the watcher cache. CREATE retries
							// must use the UID-verified cleanup below instead; a stale cache
							// entry could otherwise delete a same-name replacement.
							c.watchManager.CleanupStaleDownstreams(ur.Spec.GetPolicyKey(), &ur.Spec.RuleContext[i].Trigger, resourcesToSync)
						}
					}
					completeDownstreams := watchersSynced && (!ur.Spec.RuleContext[i].CacheRestore || len(resourcesToSync) > 0)
					allowDirectClone := completeDownstreams && !hasActivePolicyExceptions(policy.Exceptions) && canAllowDirectCloneFastPath(policySpec, c.restMapper, trigger.GetUID(), trackedSources, resourcesToSync)
					if err := c.watchManager.SyncSourceWatchersWithState(
						ur.Spec.GetPolicyKey(),
						&ur.Spec.RuleContext[i].Trigger,
						trackedSources,
						sourceToken,
						completeDownstreams,
						allowDirectClone,
						len(resourcesToSync),
					); err != nil {
						logger.Error(err, "failed to sync source watchers for gpol", "gpol", ur.Spec.GetPolicyKey())
						failures = append(failures, fmt.Errorf("gpol %s failed to sync source watchers: %w", ur.Spec.GetPolicyKey(), err))
					}
				}
				// A fully successful restore can generate zero objects. In that
				// case skip broad cache reconciliation above, but still clean
				// acknowledged obsolete objects using verified UID preconditions.
				if res.Result.Status() == engineapi.RuleStatusPass && isSync && len(ur.Status.GeneratedResources) > 0 {
					pending, err := c.cleanupAcknowledgedAfterRetry(ctx, ur.Spec.GetPolicyKey(), ur.Spec.RuleContext[i].Trigger, ur.Status.GeneratedResources, resourcesToSync)
					generatedResources = append(generatedResources, pending...)
					if err != nil {
						failures = append(failures, fmt.Errorf("gpol %s stale downstream cleanup failed: %w", ur.Spec.GetPolicyKey(), err))
					}
				}
			}
			if err := c.audit(context.TODO(), engineResponse, generatedResources); err != nil {
				logger.Error(err, "failed to audit gpol", "gpol", ur.Spec.GetPolicyKey())
			}
			if len(engineResponse.PolicyResponse.Rules) > 0 &&
				reportutils.IsPolicyReportable(engineapi.NewGeneratingPolicyFromLike(res.Policy)) {
				reportableEngineResponses = append(reportableEngineResponses, engineResponse)
			}
		}
		endGenerate()
		if c.needsReports(*trigger) && len(reportableEngineResponses) > 0 {
			if err := c.createReports(context.TODO(), *trigger, reportableEngineResponses...); err != nil {
				c.log.Error(err, "failed to create report")
			}
		}
	}
	if len(failures) > 0 {
		// A transient read outage must not erase the only durable record of a
		// previously acknowledged write. Preserve its UID in failed status,
		// but never register an unverified object for synchronization/cleanup.
		generatedResources = c.preserveUnverifiedFailedStatus(ctx, ur.Status.GeneratedResources, generatedResources)
	}
	return updateURStatus(c.statusControl, *ur, multierr.Combine(failures...), generatedResources)
}

// matchesAcknowledgedPolicy allows safe recovery of CEL downstreams generated
// before the explicit scope label existed. A legacy object is accepted only
// when the other policy scope has no same-name policy; an ambiguous or failed
// API lookup never authorizes adoption or deletion.
func (c *CELGenerateController) matchesAcknowledgedPolicy(ctx context.Context, labels map[string]string, policyKey string) (bool, error) {
	if matchesPolicyKey(labels, policyKey) {
		return true, nil
	}
	if _, marked := labels[common.GeneratePolicyScopeLabel]; marked {
		return false, nil
	}
	policyNamespace, policyName, err := cache.SplitMetaNamespaceKey(policyKey)
	if err != nil || labels[common.GeneratePolicyLabel] != policyName {
		return false, nil
	}
	if policyNamespace != "" && !common.MatchesPolicyTriggerNamespace(labels, policyNamespace) {
		return false, nil
	}
	counterpartKind := "GeneratingPolicy"
	counterpartNamespace := ""
	if policyNamespace == "" {
		counterpartKind = "NamespacedGeneratingPolicy"
		counterpartNamespace = labels[common.GenerateTriggerNSLabel]
		if counterpartNamespace == "" && labels[common.GenerateTriggerKindLabel] == "Namespace" {
			counterpartNamespace = labels[common.GenerateTriggerNameLabel]
		}
		if counterpartNamespace == "" {
			return false, nil
		}
	}
	_, err = c.client.GetResource(ctx, "policies.kyverno.io/v1", counterpartKind, counterpartNamespace, policyName)
	if apierrors.IsNotFound(err) {
		// Only callers with a UID-qualified identity from the persisted
		// UpdateRequest may use this legacy fallback. Absence of a competing
		// policy alone is not ownership proof.
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify legacy counterpart %s %s/%s: %w", counterpartKind, counterpartNamespace, policyName, err)
	}
	return false, nil
}

// retainAcknowledgedDownstreams preserves the identities recorded by prior
// failed attempts. A retry or cache restore can error before evaluating the
// expression that originally wrote a downstream, but the live object still
// needs synchronization and policy-deletion tracking. Never adopt objects
// which no longer have the expected Kyverno policy/trigger ownership.
// retainAcknowledgedDownstreams is used by existing regression fixtures;
// processing uses the checked variant to surface transient ownership errors.
func (c *CELGenerateController) retainAcknowledgedDownstreams(ctx context.Context, ur *kyvernov2.UpdateRequest, trigger kyverno.ResourceSpec, current []*unstructured.Unstructured) []*unstructured.Unstructured {
	resources, _ := c.retainAcknowledgedDownstreamsChecked(ctx, ur, trigger, current)
	return resources
}

func (c *CELGenerateController) retainAcknowledgedDownstreamsChecked(ctx context.Context, ur *kyvernov2.UpdateRequest, trigger kyverno.ResourceSpec, current []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	if len(ur.Status.GeneratedResources) == 0 {
		return current, nil
	}
	key := func(apiVersion, kind, namespace, name string) string {
		group := apiVersion
		if gv, err := schema.ParseGroupVersion(apiVersion); err == nil {
			group = gv.Group
		}
		return group + "\x00" + kind + "\x00" + namespace + "\x00" + name
	}
	seen := make(map[string]struct{}, len(current)+len(ur.Status.GeneratedResources))
	for _, resource := range current {
		seen[key(resource.GetAPIVersion(), resource.GetKind(), resource.GetNamespace(), resource.GetName())] = struct{}{}
	}
	for _, spec := range ur.Status.GeneratedResources {
		if spec.APIVersion == "" || spec.Kind == "" || spec.Name == "" || spec.UID == "" {
			continue
		}
		identity := key(spec.APIVersion, spec.Kind, spec.Namespace, spec.Name)
		if _, alreadyTracked := seen[identity]; alreadyTracked {
			continue
		}
		resource, err := c.client.GetResource(ctx, spec.APIVersion, spec.Kind, spec.Namespace, spec.Name)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return current, fmt.Errorf("read acknowledged downstream %s/%s: %w", spec.Namespace, spec.Name, err)
		}
		if resource == nil || resource.GetUID() != spec.UID {
			// A same-name replacement must not inherit the old UID's watch.
			// Otherwise a late delete event could recreate the stale object.
			if c.watchManager != nil {
				c.watchManager.ForgetDownstreamUID(ur.Spec.GetPolicyKey(), spec.UID)
			}
			continue // never adopt a same-name replacement
		}
		labels := resource.GetLabels()
		if labels[kyverno.LabelAppManagedBy] != kyverno.ValueKyvernoApp ||
			labels[common.GenerateTriggerUIDLabel] != string(trigger.UID) {
			continue
		}
		owned, ownershipErr := c.matchesAcknowledgedPolicy(ctx, labels, ur.Spec.GetPolicyKey())
		if ownershipErr != nil {
			return current, ownershipErr
		}
		if !owned {
			continue
		}
		current = append(current, resource)
		seen[identity] = struct{}{}
	}
	return current, nil
}

// preserveUnverifiedFailedStatus keeps UID-qualified previous identities only
// when a transient Kubernetes read error prevents verification. A confirmed
// NotFound or a readable replacement is not carried forward. This affects the
// failed UR status only; no unverified object enters the WatchManager cache.
func (c *CELGenerateController) preserveUnverifiedFailedStatus(ctx context.Context, previous, current []kyverno.ResourceSpec) []kyverno.ResourceSpec {
	key := func(spec kyverno.ResourceSpec) string {
		group := spec.APIVersion
		if gv, err := schema.ParseGroupVersion(spec.APIVersion); err == nil {
			group = gv.Group
		}
		return group + "\x00" + spec.Kind + "\x00" + spec.Namespace + "\x00" + spec.Name
	}
	seen := make(map[string]struct{}, len(current)+len(previous))
	for _, spec := range current {
		seen[key(spec)] = struct{}{}
	}
	for _, spec := range previous {
		if spec.APIVersion == "" || spec.Kind == "" || spec.Name == "" || spec.UID == "" {
			continue
		}
		identity := key(spec)
		if _, ok := seen[identity]; ok {
			continue
		}
		resource, err := c.client.GetResource(ctx, spec.APIVersion, spec.Kind, spec.Namespace, spec.Name)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil || (resource != nil && resource.GetUID() == spec.UID) {
			// Keep the durable record, not the unverified live object. A
			// readable replacement with a different UID must never be adopted.
			current = append(current, spec)
			seen[identity] = struct{}{}
		}
	}
	return current
}

// cleanupAcknowledgedAfterRetry handles stale partial writes recorded by the
// failed UpdateRequest even after watcher caches have been lost in a restart.
// Only a live object with the original UID and verified policy/trigger ownership
// may be deleted. DeleteOptions carries a UID precondition to guard races.
// Failed API operations retain their original identity for the next retry.
func (c *CELGenerateController) cleanupAcknowledgedAfterRetry(
	ctx context.Context, policyKey string, trigger kyverno.ResourceSpec,
	previous []kyverno.ResourceSpec, desired []*unstructured.Unstructured,
) ([]kyverno.ResourceSpec, error) {
	key := func(apiVersion, kind, namespace, name string) string {
		group := apiVersion
		if gv, err := schema.ParseGroupVersion(apiVersion); err == nil {
			group = gv.Group
		}
		return group + "\x00" + kind + "\x00" + namespace + "\x00" + name
	}
	wanted := make(map[string]struct{}, len(desired))
	for _, res := range desired {
		wanted[key(res.GetAPIVersion(), res.GetKind(), res.GetNamespace(), res.GetName())] = struct{}{}
	}
	seen := make(map[string]struct{}, len(previous))
	var pending []kyverno.ResourceSpec
	var failures []error
	for _, spec := range previous {
		if spec.APIVersion == "" || spec.Kind == "" || spec.Name == "" || spec.UID == "" {
			continue
		}
		identity := key(spec.APIVersion, spec.Kind, spec.Namespace, spec.Name)
		if _, exists := wanted[identity]; exists {
			continue
		}
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		live, err := c.client.GetResource(ctx, spec.APIVersion, spec.Kind, spec.Namespace, spec.Name)
		if apierrors.IsNotFound(err) {
			if c.watchManager != nil {
				c.watchManager.ForgetDownstreamUID(policyKey, spec.UID)
			}
			continue
		}
		if err != nil {
			pending = append(pending, spec)
			failures = append(failures, fmt.Errorf("read stale downstream %s/%s: %w", spec.Namespace, spec.Name, err))
			continue
		}
		if live == nil || live.GetUID() != spec.UID {
			// The recorded resource no longer exists under its original UID.
			// Evict its watcher identity without touching the live replacement.
			if c.watchManager != nil {
				c.watchManager.ForgetDownstreamUID(policyKey, spec.UID)
			}
			continue
		}
		// UpdateRequest status aggregates acknowledgements from all rule
		// contexts. Only this trigger's live, UID-matched downstreams
		// may be considered stale by this reconciliation pass.
		labels := live.GetLabels()
		if labels[kyverno.LabelAppManagedBy] != kyverno.ValueKyvernoApp ||
			labels[common.GenerateTriggerUIDLabel] != string(trigger.UID) {
			continue
		}
		owned, ownershipErr := c.matchesAcknowledgedPolicy(ctx, labels, policyKey)
		if ownershipErr != nil {
			pending = append(pending, spec)
			failures = append(failures, ownershipErr)
			continue
		}
		if !owned {
			continue
		}
		uid := spec.UID
		// Mark stale before issuing DELETE: an asynchronous delete event must
		// not recreate this now-obsolete object from a still-active cache.
		if c.watchManager != nil {
			c.watchManager.SuppressDownstreamRecreation(policyKey, uid)
		}
		err = c.client.DeleteResource(ctx, spec.APIVersion, spec.Kind, spec.Namespace, spec.Name, false,
			metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) {
			pending = append(pending, spec)
			failures = append(failures, fmt.Errorf("delete stale downstream %s/%s: %w", spec.Namespace, spec.Name, err))
		} else if c.watchManager != nil {
			c.watchManager.ForgetDownstreamUID(policyKey, uid)
		}
	}
	return pending, multierr.Combine(failures...)
}

func (c *CELGenerateController) audit(ctx context.Context, engineResponse engineapi.EngineResponse, generatedResources []kyverno.ResourceSpec) error {
	if engineResponse.IsEmpty() {
		return nil
	}

	// Check if there are any rule results before accessing Rules[0]
	if len(engineResponse.PolicyResponse.Rules) == 0 {
		return nil
	}

	if engineResponse.IsSuccessful() {
		c.eventGen.Add(event.NewBackgroundSuccessEvent(event.GeneratePolicyController, engineResponse.Policy(), generatedResources)...)
		for _, gen := range generatedResources {
			c.eventGen.Add(event.NewResourceGenerationEvent(
				engineResponse.Policy().GetName(),
				engineResponse.PolicyResponse.Rules[0].Name(),
				event.GeneratePolicyController,
				gen))
		}
	}
	if engineResponse.IsFailed() || engineResponse.IsError() {
		trigger := kyverno.ResourceSpec{
			Kind:       engineResponse.Resource.GetKind(),
			APIVersion: engineResponse.Resource.GetAPIVersion(),
			Name:       engineResponse.Resource.GetName(),
			Namespace:  engineResponse.Resource.GetNamespace(),
		}
		c.eventGen.Add(event.NewBackgroundFailedEvent(
			errors.New(engineResponse.PolicyResponse.Rules[0].Message()),
			engineResponse.Policy(),
			engineResponse.PolicyResponse.Rules[0].Name(),
			event.GeneratePolicyController,
			trigger)...)
	}

	return nil
}

func (c *CELGenerateController) createReports(
	ctx context.Context,
	resource unstructured.Unstructured,
	engineResponses ...engineapi.EngineResponse,
) error {
	if resource.GetName() == "" || resource.GetUID() == "" {
		c.log.V(3).Info("skipping report creation for subresource with empty name or uid", "gvk", resource.GroupVersionKind())
		return nil
	}

	report := reportutils.BuildGenerateReport(resource.GetNamespace(), resource.GroupVersionKind(), resource.GetName(), resource.GetUID(), engineResponses...)
	if len(report.GetResults()) > 0 {
		err := breaker.GetReportsBreaker().Do(ctx, func(ctx context.Context) error {
			_, err := reportutils.CreateEphemeralReport(ctx, report, c.kyvernoClient)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *CELGenerateController) needsReports(trigger unstructured.Unstructured) bool {
	if reportutils.ReportingCfg == nil {
		return false
	}
	createReport := reportutils.ReportingCfg.GenerateReportsEnabled()
	if !reportutils.IsGvkSupported(trigger.GroupVersionKind()) {
		createReport = false
	}
	return createReport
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

func canAllowDirectCloneFastPath(
	spec *policiesv1beta1.GeneratingPolicySpec,
	restMapper meta.RESTMapper,
	triggerUID types.UID,
	trackedSources []libs.WatchedSource,
	generatedResources []*unstructured.Unstructured,
) bool {
	if !isPureClonePolicySpec(spec) || restMapper == nil || len(generatedResources) == 0 {
		return false
	}
	observedCounts := make(map[types.UID]int)
	observedSourceGVR := make(map[types.UID]schema.GroupVersionResource)
	for _, src := range trackedSources {
		if src.UID != "" {
			observedCounts[src.UID]++
			observedSourceGVR[src.UID] = src.GVR
		}
		for uid := range src.ItemRVs {
			observedCounts[uid]++
			observedSourceGVR[uid] = src.GVR
		}
	}
	clonedSourceUIDs := make(map[types.UID]struct{}, len(generatedResources))
	for _, res := range generatedResources {
		if res == nil {
			return false
		}
		srcUID := types.UID(res.GetLabels()[common.GenerateSourceUIDLabel])
		if srcUID == "" || srcUID == triggerUID {
			return false
		}
		srcGVR, observed := observedSourceGVR[srcUID]
		if !observed {
			return false
		}
		gvk := res.GroupVersionKind()
		mapping, err := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil || mapping.Resource != srcGVR {
			return false
		}
		clonedSourceUIDs[srcUID] = struct{}{}
	}
	for uid, count := range observedCounts {
		if count > 1 {
			return false
		}
		if _, cloned := clonedSourceUIDs[uid]; !cloned {
			return false
		}
	}
	return true
}

func isPureClonePolicySpec(spec *policiesv1beta1.GeneratingPolicySpec) bool {
	if spec == nil || len(spec.Generation) == 0 || len(spec.AuditAnnotations) > 0 {
		return false
	}
	for _, mc := range spec.MatchConditions {
		if celTokensHaveAnyIdent(scanCELTokens(mc.Expression), "resource", "globalContext", "globalcontext", "http", "image", "imagedata", "namespaceObject", "variables", "request", "oldObject") {
			return false
		}
	}
	sourceVars := make(map[string]struct{})
	stableStringVars := make(map[string]struct{})
	for _, v := range spec.Variables {
		toks := scanCELTokens(v.Expression)
		for srcVar := range sourceVars {
			if count, _ := celTokensVarUsage(toks, srcVar); count > 0 {
				return false
			}
		}
		if celTokensHaveAnyIdent(toks, "resource") {
			if !isSimpleResourceFetchTokens(toks) {
				return false
			}
			sourceVars[v.Name] = struct{}{}
			continue
		}
		if isStableTargetTokenExpr(toks) {
			stableStringVars[v.Name] = struct{}{}
		}
	}
	if len(sourceVars) == 0 {
		return false
	}
	usedInGen := make(map[string]int, len(sourceVars))
	for _, gen := range spec.Generation {
		if gen.Template != nil || gen.Expression == "" {
			return false
		}
		appliedVars, ok := parsePlainGeneratorApplySourceVars(scanCELTokens(gen.Expression), sourceVars, stableStringVars)
		if !ok {
			return false
		}
		for _, vName := range appliedVars {
			usedInGen[vName]++
			if usedInGen[vName] > 1 {
				return false
			}
		}
	}
	for srcVar := range sourceVars {
		if usedInGen[srcVar] != 1 {
			return false
		}
	}
	return true
}

func parsePlainGeneratorApplySourceVars(toks []celToken, sourceVars, stableStringVars map[string]struct{}) ([]string, bool) {
	if len(toks) < 6 ||
		!toks[0].isIdent || toks[0].val != "generator" ||
		toks[1].val != "." ||
		!toks[2].isIdent || (toks[2].val != "Apply" && toks[2].val != "apply") ||
		toks[3].val != "(" || toks[len(toks)-1].val != ")" {
		return nil, false
	}
	args, ok := splitTopLevelCELArgs(toks[4 : len(toks)-1])
	if !ok || (len(args) != 1 && len(args) != 2) {
		return nil, false
	}
	var srcArg []celToken
	if len(args) == 1 {
		srcArg = args[0]
	} else {
		nsArg := args[0]
		if !isStableTargetTokenExpr(nsArg) {
			if _, ok := matchPlainSourceVarTokens(nsArg, stableStringVars); !ok {
				return nil, false
			}
		}
		srcArg = args[1]
	}
	if name, ok := matchPlainSourceVarTokens(srcArg, sourceVars); ok {
		return []string{name}, true
	}
	if len(srcArg) < 5 || srcArg[0].val != "[" || srcArg[len(srcArg)-1].val != "]" {
		return nil, false
	}
	items, ok := splitTopLevelCELArgs(srcArg[1 : len(srcArg)-1])
	if !ok || len(items) == 0 {
		return nil, false
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		name, ok := matchPlainSourceVarTokens(item, sourceVars)
		if !ok {
			return nil, false
		}
		names = append(names, name)
	}
	return names, true
}

func matchPlainSourceVarTokens(toks []celToken, sourceVars map[string]struct{}) (string, bool) {
	if len(toks) != 3 || !toks[0].isIdent || toks[0].val != "variables" || toks[1].val != "." || !toks[2].isIdent {
		return "", false
	}
	if _, exists := sourceVars[toks[2].val]; !exists {
		return "", false
	}
	return toks[2].val, true
}

func splitTopLevelCELArgs(toks []celToken) ([][]celToken, bool) {
	var (
		args  [][]celToken
		depth int
		start int
	)
	for i, tok := range toks {
		if !tok.isIdent {
			switch tok.val {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
				if depth < 0 {
					return nil, false
				}
			case ",":
				if depth == 0 {
					if i == start {
						return nil, false
					}
					args = append(args, toks[start:i])
					start = i + 1
				}
			}
		}
	}
	if depth != 0 {
		return nil, false
	}
	if len(toks) == 0 {
		return nil, true
	}
	if start >= len(toks) {
		return nil, false
	}
	args = append(args, toks[start:])
	return args, true
}

type celToken struct {
	isIdent bool
	val     string
}

func scanCELTokens(expr string) []celToken {
	isIdentStart := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
	}
	isIdentCont := func(b byte) bool {
		return isIdentStart(b) || (b >= '0' && b <= '9')
	}
	var toks []celToken
	for i := 0; i < len(expr); {
		ch := expr[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			i++
			continue
		}
		if ch == '/' && i+1 < len(expr) && expr[i+1] == '/' {
			for i < len(expr) && expr[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			quote := ch
			start := i
			i++
			for i < len(expr) {
				if quote != '`' && expr[i] == '\\' && i+1 < len(expr) {
					i += 2
					continue
				}
				if expr[i] == quote {
					i++
					break
				}
				i++
			}
			toks = append(toks, celToken{val: expr[start:i]})
			continue
		}
		if isIdentStart(ch) {
			start := i
			i++
			for i < len(expr) && isIdentCont(expr[i]) {
				i++
			}
			toks = append(toks, celToken{isIdent: true, val: expr[start:i]})
			continue
		}
		toks = append(toks, celToken{val: string(ch)})
		i++
	}
	return toks
}

func celTokensHaveAnyIdent(toks []celToken, names ...string) bool {
	for _, tok := range toks {
		if tok.isIdent && slices.Contains(names, tok.val) {
			return true
		}
	}
	return false
}

func isSimpleResourceFetchTokens(toks []celToken) bool {
	if len(toks) < 5 || !toks[0].isIdent || toks[0].val != "resource" || toks[1].val != "." || !toks[2].isIdent {
		return false
	}
	switch toks[2].val {
	case "Get", "get", "List", "list":
	default:
		return false
	}
	if toks[3].val != "(" {
		return false
	}
	depth := 0
	closeIdx := -1
	for i := 3; i < len(toks); i++ {
		if !toks[i].isIdent {
			switch toks[i].val {
			case "(":
				depth++
			case ")":
				depth--
				if depth == 0 {
					closeIdx = i
				}
			}
			if closeIdx >= 0 {
				break
			}
		}
	}
	if closeIdx < 0 {
		return false
	}
	args, ok := splitTopLevelCELArgs(toks[4:closeIdx])
	if !ok || len(args) == 0 {
		return false
	}
	for _, arg := range args {
		if !isStableFetchArgTokens(arg) {
			return false
		}
	}
	rem := toks[closeIdx+1:]
	if len(rem) == 0 {
		return true
	}
	isList := toks[2].val == "List" || toks[2].val == "list"
	return isList && len(rem) == 2 && rem[0].val == "." && rem[1].isIdent && rem[1].val == "items"
}

func isCELStringLiteralToken(tok celToken) bool {
	if tok.isIdent || len(tok.val) < 2 {
		return false
	}
	q := tok.val[0]
	return (q == '"' || q == '\'' || q == '`') && tok.val[len(tok.val)-1] == q
}

func isStableTargetTokenExpr(toks []celToken) bool {
	if len(toks) == 1 && isCELStringLiteralToken(toks[0]) {
		return true
	}
	if len(toks) == 5 &&
		toks[0].isIdent && (toks[0].val == "object" || toks[0].val == "namespaceObject") &&
		toks[1].val == "." && toks[2].isIdent && toks[2].val == "metadata" &&
		toks[3].val == "." && toks[4].isIdent && (toks[4].val == "name" || (toks[0].val == "object" && toks[4].val == "namespace")) {
		return true
	}
	return false
}

func isStableFetchArgTokens(toks []celToken) bool {
	if isStableTargetTokenExpr(toks) {
		return true
	}
	// Allow resource.ToGVR(<stringLit>, ...)
	if len(toks) >= 5 &&
		toks[0].isIdent && toks[0].val == "resource" &&
		toks[1].val == "." && toks[2].isIdent && toks[2].val == "ToGVR" &&
		toks[3].val == "(" && toks[len(toks)-1].val == ")" {
		inner, ok := splitTopLevelCELArgs(toks[4 : len(toks)-1])
		if !ok || len(inner) == 0 {
			return false
		}
		for _, item := range inner {
			if len(item) != 1 || !isCELStringLiteralToken(item[0]) {
				return false
			}
		}
		return true
	}
	// Allow static map literal of string-literal pairs: {} or {"k": "v", ...}
	if len(toks) >= 2 && toks[0].val == "{" && toks[len(toks)-1].val == "}" {
		entries, ok := splitTopLevelCELArgs(toks[1 : len(toks)-1])
		if !ok {
			return false
		}
		for _, entry := range entries {
			if len(entry) != 3 || !isCELStringLiteralToken(entry[0]) || entry[1].val != ":" || !isCELStringLiteralToken(entry[2]) {
				return false
			}
		}
		return true
	}
	return false
}

func celTokensVarUsage(toks []celToken, varName string) (count int, fieldAccess bool) {
	for i := 0; i+2 < len(toks); i++ {
		if i > 0 && toks[i-1].val == "." {
			continue
		}
		if toks[i].isIdent && toks[i].val == "variables" &&
			toks[i+1].val == "." &&
			toks[i+2].isIdent && toks[i+2].val == varName {
			count++
			if i+3 < len(toks) && (toks[i+3].val == "." || toks[i+3].val == "[" || toks[i+3].val == "?") {
				fieldAccess = true
			}
		}
	}
	return count, fieldAccess
}

func policyReferencesOldObject(spec *policiesv1beta1.GeneratingPolicySpec) bool {
	if spec == nil {
		return false
	}
	for _, mc := range spec.MatchConditions {
		if celExprReferencesOldObject(mc.Expression) {
			return true
		}
	}
	for _, v := range spec.Variables {
		if celExprReferencesOldObject(v.Expression) {
			return true
		}
	}
	for _, gen := range spec.Generation {
		if gen.Expression != "" && celExprReferencesOldObject(gen.Expression) {
			return true
		}
		if gen.Template != nil && gen.Template.Interpolate == policiesv1beta1.InterpolationModeCEL {
			for _, tplExpr := range gpoltemplate.ExtractExpressions(gen.Template.Value) {
				if celExprReferencesOldObject(tplExpr) {
					return true
				}
			}
		}
	}
	for _, aa := range spec.AuditAnnotations {
		if celExprReferencesOldObject(aa.ValueExpression) {
			return true
		}
	}
	return false
}

func policyGenerationNeedsOldObject(spec *policiesv1beta1.GeneratingPolicySpec) bool {
	if spec == nil {
		return false
	}
	for _, mc := range spec.MatchConditions {
		if celExprNeedsOldObject(mc.Expression, true) {
			return true
		}
	}
	for _, v := range spec.Variables {
		if celExprNeedsOldObject(v.Expression, false) {
			return true
		}
	}
	for _, gen := range spec.Generation {
		if gen.Expression != "" && celExprNeedsOldObject(gen.Expression, false) {
			return true
		}
		if gen.Template != nil && gen.Template.Interpolate == policiesv1beta1.InterpolationModeCEL {
			for _, tplExpr := range gpoltemplate.ExtractExpressions(gen.Template.Value) {
				if celExprNeedsOldObject(tplExpr, false) {
					return true
				}
			}
		}
	}
	return false
}

func policyAuditNeedsOldObject(spec *policiesv1beta1.GeneratingPolicySpec) bool {
	if spec == nil {
		return false
	}
	for _, aa := range spec.AuditAnnotations {
		if celExprNeedsOldObject(aa.ValueExpression, false) {
			return true
		}
	}
	return false
}

func celExprNeedsOldObject(expr string, rejectFalseFallback bool) bool {
	return celTokensNeedOldObject(scanCELTokens(expr), rejectFalseFallback)
}

func celExprReferencesOldObject(expr string) bool {
	return celTokensReferenceOldObject(scanCELTokens(expr))
}

func celTokensReferenceOldObject(toks []celToken) bool {
	for i, tok := range toks {
		if tok.isIdent && tok.val == "oldObject" {
			// Top-level oldObject (including optional oldObject.?foo where toks[i-1] is not '.'):
			if i == 0 || toks[i-1].val != "." {
				return true
			}
			// Explicit request.oldObject or parenthesized (request).oldObject:
			if i >= 2 && isRequestReceiverAtEnd(toks[:i-1]) {
				return true
			}
		}
		// Optional/bracket access on request (or (request)): .?oldObject or ["oldObject"] / [?"oldObject"]
		if !tok.isIdent && tok.val == "." && i >= 1 && i+2 < len(toks) &&
			toks[i+1].val == "?" && toks[i+2].isIdent && toks[i+2].val == "oldObject" &&
			isRequestReceiverAtEnd(toks[:i]) {
			return true
		}
		if !tok.isIdent && tok.val == "[" && i >= 1 && i+1 < len(toks) && isRequestReceiverAtEnd(toks[:i]) {
			idx := i + 1
			if toks[idx].val == "?" && idx+1 < len(toks) {
				idx++
			}
			if isCELStringLiteralToken(toks[idx]) && strings.Trim(toks[idx].val, "\"'`") == "oldObject" {
				return true
			}
		}
	}
	return false
}

func isRequestReceiverAtEnd(prefix []celToken) bool {
	if len(prefix) == 0 {
		return false
	}
	last := len(prefix) - 1
	if prefix[last].isIdent && prefix[last].val == "request" {
		return last == 0 || prefix[last-1].val != "."
	}
	if !prefix[last].isIdent && prefix[last].val == ")" {
		depth := 0
		openIdx := -1
		for j := last; j >= 0; j-- {
			if !prefix[j].isIdent {
				switch prefix[j].val {
				case ")":
					depth++
				case "(":
					depth--
					if depth == 0 {
						openIdx = j
					}
				}
				if openIdx >= 0 {
					break
				}
			}
		}
		if openIdx < 0 || (openIdx > 0 && (prefix[openIdx-1].isIdent || prefix[openIdx-1].val == ".")) {
			return false
		}
		inner := prefix[openIdx+1 : last]
		if len(inner) == 1 && inner[0].isIdent && inner[0].val == "request" {
			return true
		}
		return isRequestReceiverAtEnd(inner)
	}
	return false
}

func unwrapOuterCELParens(toks []celToken) []celToken {
	for len(toks) >= 2 && !toks[0].isIdent && toks[0].val == "(" && !toks[len(toks)-1].isIdent && toks[len(toks)-1].val == ")" {
		depth := 0
		wrapsAll := true
		for i := 0; i < len(toks)-1; i++ {
			if !toks[i].isIdent {
				switch toks[i].val {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
					if depth == 0 {
						wrapsAll = false
					}
				}
			}
			if !wrapsAll {
				break
			}
		}
		if !wrapsAll || depth != 1 {
			break
		}
		toks = toks[1 : len(toks)-1]
	}
	return toks
}

func isOldObjectReceiverTokens(toks []celToken) bool {
	toks = unwrapOuterCELParens(toks)
	if len(toks) == 1 && toks[0].isIdent && toks[0].val == "oldObject" {
		return true
	}
	if len(toks) >= 3 && toks[len(toks)-1].isIdent && toks[len(toks)-1].val == "oldObject" &&
		toks[len(toks)-2].val == "." && isRequestReceiverAtEnd(toks[:len(toks)-2]) {
		return true
	}
	if len(toks) >= 4 && toks[len(toks)-1].isIdent && toks[len(toks)-1].val == "oldObject" &&
		toks[len(toks)-2].val == "?" && toks[len(toks)-3].val == "." && isRequestReceiverAtEnd(toks[:len(toks)-3]) {
		return true
	}
	if len(toks) >= 4 && !toks[len(toks)-1].isIdent && toks[len(toks)-1].val == "]" {
		depth := 0
		openIdx := -1
		for i := len(toks) - 1; i >= 0; i-- {
			if !toks[i].isIdent {
				switch toks[i].val {
				case "]":
					depth++
				case "[":
					depth--
					if depth == 0 {
						openIdx = i
					}
				}
				if openIdx >= 0 {
					break
				}
			}
		}
		if openIdx >= 1 && isRequestReceiverAtEnd(toks[:openIdx]) {
			inner := toks[openIdx+1 : len(toks)-1]
			if len(inner) == 2 && inner[0].val == "?" {
				inner = inner[1:]
			}
			if len(inner) == 1 && isCELStringLiteralToken(inner[0]) && strings.Trim(inner[0].val, "\"'`") == "oldObject" {
				return true
			}
		}
	}
	return false
}

func isCELNullLiteralTokens(toks []celToken) bool {
	toks = unwrapOuterCELParens(toks)
	return len(toks) == 1 && toks[0].isIdent && toks[0].val == "null"
}

// classifyOldObjectNullCond returns:
//
//	 1 when cond strictly tests that oldObject is null (e.g. oldObject == null, request.oldObject == null)
//	-1 when cond strictly tests that oldObject is non-null (e.g. oldObject != null, request.oldObject != null)
//	 0 otherwise
func classifyOldObjectNullCond(toks []celToken) int {
	toks = unwrapOuterCELParens(toks)
	if len(toks) >= 2 && !toks[0].isIdent && toks[0].val == "!" && toks[1].val != "=" {
		return -classifyOldObjectNullCond(toks[1:])
	}
	depth := 0
	for i := 0; i+1 < len(toks); i++ {
		if !toks[i].isIdent {
			switch toks[i].val {
			case "(", "[", "{":
				depth++
				continue
			case ")", "]", "}":
				depth--
				continue
			}
		}
		if depth != 0 || toks[i].isIdent || toks[i+1].isIdent {
			continue
		}
		isEq := toks[i].val == "=" && toks[i+1].val == "="
		isNe := toks[i].val == "!" && toks[i+1].val == "="
		if !isEq && !isNe {
			continue
		}
		lhs := toks[:i]
		rhs := toks[i+2:]
		if (isOldObjectReceiverTokens(lhs) && isCELNullLiteralTokens(rhs)) ||
			(isCELNullLiteralTokens(lhs) && isOldObjectReceiverTokens(rhs)) {
			if isEq {
				return 1
			}
			return -1
		}
	}
	return 0
}

func splitTopLevelCELTernary(toks []celToken) (cond, thenToks, elseToks []celToken, ok bool) {
	depth := 0
	qIdx := -1
	for i, tok := range toks {
		if !tok.isIdent {
			switch tok.val {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
				if depth < 0 {
					return nil, nil, nil, false
				}
			case "?":
				if depth == 0 && !(i > 0 && (toks[i-1].val == "." || toks[i-1].val == "[")) {
					qIdx = i
				}
			}
			if qIdx >= 0 {
				break
			}
		}
	}
	if qIdx <= 0 {
		return nil, nil, nil, false
	}
	depth = 0
	nestedTernary := 0
	colonIdx := -1
	for j := qIdx + 1; j < len(toks); j++ {
		if !toks[j].isIdent {
			switch toks[j].val {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
				if depth < 0 {
					return nil, nil, nil, false
				}
			case "?":
				if depth == 0 && !(toks[j-1].val == "." || toks[j-1].val == "[") {
					nestedTernary++
				}
			case ":":
				if depth == 0 {
					if nestedTernary == 0 {
						colonIdx = j
					} else {
						nestedTernary--
					}
				}
			}
			if colonIdx >= 0 {
				break
			}
		}
	}
	if colonIdx <= qIdx+1 || colonIdx >= len(toks)-1 {
		return nil, nil, nil, false
	}
	return toks[:qIdx], toks[qIdx+1 : colonIdx], toks[colonIdx+1:], true
}

func isInvalidOldObjectNullFallback(branch []celToken, rejectFalseFallback bool) bool {
	branch = unwrapOuterCELParens(branch)
	if len(branch) == 0 || isCELNullLiteralTokens(branch) {
		return true
	}
	if rejectFalseFallback && len(branch) == 1 && branch[0].isIdent && branch[0].val == "false" {
		return true
	}
	return celTokensNeedOldObject(branch, rejectFalseFallback)
}

func hasValidOptionalOldObjectOrValue(toks []celToken, rejectFalseFallback bool) bool {
	if len(toks) < 6 || toks[len(toks)-1].isIdent || toks[len(toks)-1].val != ")" {
		return false
	}
	depth := 0
	openIdx := -1
	for i := len(toks) - 1; i >= 0; i-- {
		if !toks[i].isIdent {
			switch toks[i].val {
			case ")":
				depth++
			case "(":
				depth--
				if depth == 0 {
					openIdx = i
				}
			}
			if openIdx >= 0 {
				break
			}
		}
	}
	if openIdx < 3 || toks[openIdx-2].val != "." || !toks[openIdx-1].isIdent || toks[openIdx-1].val != "orValue" {
		return false
	}
	args, ok := splitTopLevelCELArgs(toks[openIdx+1 : len(toks)-1])
	if !ok || len(args) != 1 || isInvalidOldObjectNullFallback(args[0], rejectFalseFallback) {
		return false
	}
	chain := unwrapOuterCELParens(toks[:openIdx-2])
	// Find the base oldObject prefix and ensure every subsequent access in chain is optional (.? or [?).
	baseEnd := -1
	for end := 1; end <= len(chain); end++ {
		if isOldObjectReceiverTokens(chain[:end]) {
			baseEnd = end
		}
	}
	if baseEnd < 0 {
		return false
	}
	rest := chain[baseEnd:]
	if celTokensReferenceOldObject(rest) {
		return false
	}
	depth = 0
	for i := 0; i < len(rest); i++ {
		if !rest[i].isIdent {
			switch rest[i].val {
			case "(", "{":
				return false
			case "[":
				if depth == 0 && (i+1 >= len(rest) || rest[i+1].val != "?") {
					return false
				}
				depth++
			case "]":
				depth--
			case ".":
				if depth == 0 && (i+1 >= len(rest) || rest[i+1].val != "?") {
					return false
				}
			}
		}
	}
	return depth == 0
}

func celTokensNeedOldObject(toks []celToken, rejectFalseFallback bool) bool {
	if !celTokensReferenceOldObject(toks) {
		return false
	}
	toks = unwrapOuterCELParens(toks)
	if !celTokensReferenceOldObject(toks) {
		return false
	}
	if cond, thenToks, elseToks, ok := splitTopLevelCELTernary(toks); ok {
		if kind := classifyOldObjectNullCond(cond); kind != 0 {
			if kind == 1 {
				return isInvalidOldObjectNullFallback(thenToks, rejectFalseFallback)
			}
			return isInvalidOldObjectNullFallback(elseToks, rejectFalseFallback)
		}
		return celTokensNeedOldObject(cond, false) ||
			celTokensNeedOldObject(thenToks, rejectFalseFallback) ||
			celTokensNeedOldObject(elseToks, rejectFalseFallback)
	}
	// oldObject == null || <rhs> short-circuits to true when oldObject is null.
	depth := 0
	for i := 0; i+1 < len(toks); i++ {
		if !toks[i].isIdent {
			switch toks[i].val {
			case "(", "[", "{":
				depth++
				continue
			case ")", "]", "}":
				depth--
				continue
			}
		}
		if depth == 0 && !toks[i].isIdent && toks[i].val == "|" && !toks[i+1].isIdent && toks[i+1].val == "|" {
			if classifyOldObjectNullCond(toks[:i]) == 1 {
				return false
			}
			break
		}
	}
	if classifyOldObjectNullCond(toks) == 1 {
		return false
	}
	if hasValidOptionalOldObjectOrValue(toks, rejectFalseFallback) {
		return false
	}
	// List literal [a, b, ...] where every element has a valid null fallback.
	if len(toks) >= 2 && toks[0].val == "[" && toks[len(toks)-1].val == "]" {
		items, ok := splitTopLevelCELArgs(toks[1 : len(toks)-1])
		if ok {
			allSafe := true
			for _, item := range items {
				if celTokensNeedOldObject(item, false) {
					allSafe = false
					break
				}
			}
			if allSafe {
				return false
			}
		}
	}
	// Ordinary function or method call (excluding comprehension macros) whose receiver
	// does not reference oldObject and whose arguments each have a valid null fallback.
	if len(toks) >= 3 && !toks[len(toks)-1].isIdent && toks[len(toks)-1].val == ")" {
		pDepth := 0
		openIdx := -1
		for i := len(toks) - 1; i >= 0; i-- {
			if !toks[i].isIdent {
				switch toks[i].val {
				case ")":
					pDepth++
				case "(":
					pDepth--
					if pDepth == 0 {
						openIdx = i
					}
				}
				if openIdx >= 0 {
					break
				}
			}
		}
		if openIdx >= 1 && toks[openIdx-1].isIdent {
			fnName := toks[openIdx-1].val
			switch fnName {
			case "has", "filter", "all", "exists", "exists_one", "map":
			default:
				calleePrefix := toks[:openIdx-1]
				validPrefix := len(calleePrefix) == 0 ||
					(calleePrefix[len(calleePrefix)-1].val == "." && !celTokensReferenceOldObject(calleePrefix[:len(calleePrefix)-1]))
				if validPrefix {
					args, ok := splitTopLevelCELArgs(toks[openIdx+1 : len(toks)-1])
					if ok {
						allSafe := true
						for _, arg := range args {
							if celTokensNeedOldObject(arg, false) {
								allSafe = false
								break
							}
						}
						if allSafe {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func hasActivePolicyExceptions(exceptions []*policiesv1beta1.PolicyException) bool {
	return slices.ContainsFunc(exceptions, func(ex *policiesv1beta1.PolicyException) bool {
		return ex != nil && !ex.IsExpired()
	})
}

func matchedFullExceptionsExpiry(exceptions []engineapi.GenericException) time.Time {
	var (
		hasFull   bool
		maxExpiry time.Time
	)
	for _, gex := range exceptions {
		if gex == nil {
			continue
		}
		celEx := gex.AsCELException()
		if celEx == nil {
			return time.Time{}
		}
		// Scoped exceptions (images or allowedValues) do not grant a full skip and must not delay
		// automatic resumption once the last matched full exception expires.
		if len(celEx.Spec.Images) > 0 || len(celEx.Spec.AllowedValues) > 0 {
			continue
		}
		hasFull = true
		if celEx.Spec.ExpiresAt == nil {
			// A matched full exception without a deadline remains active until modified or deleted.
			return time.Time{}
		}
		t := celEx.Spec.ExpiresAt.Time
		if maxExpiry.IsZero() || t.After(maxExpiry) {
			maxExpiry = t
		}
	}
	if !hasFull {
		return time.Time{}
	}
	return maxExpiry
}

func backgroundOperationForTrigger(
	match *admissionregistrationv1.MatchResources,
	gvr schema.GroupVersionResource,
	resourceNamespace string,
	resourceName string,
	preferred admissionv1.Operation,
) admissionv1.Operation {
	op, _ := selectBackgroundOperation(match, gvr, resourceNamespace, resourceName, preferred)
	return op
}

func selectBackgroundOperation(
	match *admissionregistrationv1.MatchResources,
	gvr schema.GroupVersionResource,
	resourceNamespace string,
	resourceName string,
	preferred admissionv1.Operation,
) (admissionv1.Operation, bool) {
	if match == nil {
		if preferred != "" {
			return preferred, true
		}
		return admissionv1.Create, true
	}
	candidates := []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Connect}
	if preferred != "" && slices.Contains(candidates, preferred) {
		ordered := []admissionv1.Operation{preferred}
		for _, c := range candidates {
			if c != preferred {
				ordered = append(ordered, c)
			}
		}
		candidates = ordered
	}
	for _, cand := range candidates {
		if matchAllowsOperation(match, gvr, resourceNamespace, resourceName, cand) {
			return cand, true
		}
	}
	return "", false
}

func matchAllowsOperation(
	match *admissionregistrationv1.MatchResources,
	gvr schema.GroupVersionResource,
	resourceNamespace string,
	resourceName string,
	op admissionv1.Operation,
) bool {
	opType := admissionregistrationv1.OperationType(op)
	included := len(match.ResourceRules) == 0
	for _, r := range match.ResourceRules {
		if namedRuleMatches(r, gvr, resourceNamespace, resourceName, opType) {
			included = true
			break
		}
	}
	if !included {
		return false
	}
	for _, ex := range match.ExcludeResourceRules {
		if namedRuleMatches(ex, gvr, resourceNamespace, resourceName, opType) {
			return false
		}
	}
	return true
}

func namedRuleMatches(
	rule admissionregistrationv1.NamedRuleWithOperations,
	gvr schema.GroupVersionResource,
	resourceNamespace string,
	resourceName string,
	op admissionregistrationv1.OperationType,
) bool {
	if !ruleMatchesScope(rule.Scope, resourceNamespace) {
		return false
	}
	if len(rule.ResourceNames) > 0 && (resourceName == "" || !slices.Contains(rule.ResourceNames, resourceName)) {
		return false
	}
	if !ruleMatchesGVR(rule.Rule, gvr) {
		return false
	}
	if len(rule.Operations) == 0 {
		return true
	}
	for _, candidate := range rule.Operations {
		if candidate == admissionregistrationv1.OperationAll || candidate == op {
			return true
		}
	}
	return false
}

func ruleMatchesScope(scope *admissionregistrationv1.ScopeType, resourceNamespace string) bool {
	if scope == nil || *scope == "" || *scope == admissionregistrationv1.AllScopes {
		return true
	}
	switch *scope {
	case admissionregistrationv1.NamespacedScope:
		return resourceNamespace != ""
	case admissionregistrationv1.ClusterScope:
		return resourceNamespace == ""
	default:
		return false
	}
}

func constraintsWithSyntheticOperations(constraints *admissionregistrationv1.MatchResources) *admissionregistrationv1.MatchResources {
	if constraints == nil {
		return nil
	}
	needsCopy := false
	for _, r := range constraints.ResourceRules {
		if len(r.Operations) == 0 {
			needsCopy = true
			break
		}
	}
	if !needsCopy {
		for _, ex := range constraints.ExcludeResourceRules {
			if len(ex.Operations) == 0 {
				needsCopy = true
				break
			}
		}
	}
	if !needsCopy {
		return constraints
	}
	cp := constraints.DeepCopy()
	for i := range cp.ResourceRules {
		if len(cp.ResourceRules[i].Operations) == 0 {
			cp.ResourceRules[i].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll}
		}
	}
	for i := range cp.ExcludeResourceRules {
		if len(cp.ExcludeResourceRules[i].Operations) == 0 {
			cp.ExcludeResourceRules[i].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll}
		}
	}
	return cp
}

func policyWithSyntheticMatchOperations(policy gpolengine.Policy) gpolengine.Policy {
	if policy.Policy == nil {
		return policy
	}
	spec := policy.Policy.GetSpec()
	if spec == nil {
		return policy
	}
	widened := constraintsWithSyntheticOperations(spec.MatchConstraints)
	if widened == spec.MatchConstraints {
		return policy
	}
	switch typed := policy.Policy.(type) {
	case *policiesv1beta1.GeneratingPolicy:
		polCopy := *typed
		polCopy.Spec.MatchConstraints = widened
		policy.Policy = &polCopy
	case *policiesv1beta1.NamespacedGeneratingPolicy:
		polCopy := *typed
		polCopy.Spec.MatchConstraints = widened
		policy.Policy = &polCopy
	}
	return policy
}

func ruleMatchesGVR(rule admissionregistrationv1.Rule, gvr schema.GroupVersionResource) bool {
	if len(rule.APIGroups) > 0 && !slices.Contains(rule.APIGroups, "*") && !slices.Contains(rule.APIGroups, gvr.Group) {
		return false
	}
	if len(rule.APIVersions) > 0 && !slices.Contains(rule.APIVersions, "*") && !slices.Contains(rule.APIVersions, gvr.Version) {
		return false
	}
	for _, res := range rule.Resources {
		base, sub, _ := strings.Cut(res, "/")
		if (res == "*" || base == "*" || base == gvr.Resource) && (sub == "" || sub == "*") {
			return true
		}
	}
	return len(rule.Resources) == 0
}

func isCELFieldSelectorIdent(toks []celToken, idx int) bool {
	dotIdx := -1
	if idx >= 1 && !toks[idx-1].isIdent && toks[idx-1].val == "." {
		dotIdx = idx - 1
	} else if idx >= 2 && !toks[idx-2].isIdent && toks[idx-2].val == "." && !toks[idx-1].isIdent && toks[idx-1].val == "?" {
		dotIdx = idx - 2
	}
	if dotIdx < 1 {
		return false
	}
	prev := toks[dotIdx-1]
	if prev.isIdent {
		return prev.val != "in"
	}
	if isCELStringLiteralToken(prev) {
		return true
	}
	if prev.val == ")" || prev.val == "]" || prev.val == "}" {
		return true
	}
	return len(prev.val) == 1 && prev.val[0] >= '0' && prev.val[0] <= '9'
}

func celExprHasRootIdent(expr string, names ...string) bool {
	toks := scanCELTokens(expr)
	for i, tok := range toks {
		if !tok.isIdent || isCELFieldSelectorIdent(toks, i) {
			continue
		}
		if slices.Contains(names, tok.val) {
			return true
		}
	}
	return false
}

func celExprHasUninterceptedExternalRoot(expr string) bool {
	return celExprHasRootIdent(expr, "http", "generator", "globalContext", "globalcontext", "random", "time")
}

func exceptionsRefOldObjectOrRequest(exceptions []*policiesv1beta1.PolicyException) (refsOld, refsReq bool) {
	for _, ex := range exceptions {
		if ex == nil {
			continue
		}
		for _, mc := range ex.Spec.MatchConditions {
			if !refsOld && celExprReferencesOldObject(mc.Expression) {
				refsOld = true
			}
			if !refsReq && celExprHasRootIdent(mc.Expression, "request") {
				refsReq = true
			}
			if refsOld && refsReq {
				return true, true
			}
		}
	}
	return refsOld, refsReq
}

var errProbeExternalCall = errors.New("external call disabled during synthetic non-match probe")

type noExternalIOContext struct {
	libs.FakeContextProvider
}

func (*noExternalIOContext) GetGlobalReference(string, string) (any, error) {
	return nil, errProbeExternalCall
}

func (*noExternalIOContext) ToGVR(string, string) (*schema.GroupVersionResource, error) {
	return nil, errProbeExternalCall
}

func (*noExternalIOContext) ListResources(string, string, string, map[string]string) (*unstructured.UnstructuredList, error) {
	return nil, errProbeExternalCall
}

func (*noExternalIOContext) GetResource(string, string, string, string) (*unstructured.Unstructured, error) {
	return nil, errProbeExternalCall
}

func (*noExternalIOContext) PostResource(string, string, string, map[string]any) (*unstructured.Unstructured, error) {
	return nil, errProbeExternalCall
}

func (*noExternalIOContext) GenerateResources(string, []map[string]any) error {
	return errProbeExternalCall
}

func (n *noExternalIOContext) Clone() libs.Context {
	return n
}

func syntheticOpLacksOldObject(op admissionv1.Operation) bool {
	return op != admissionv1.Create
}

func isSyntheticPopulatedRequestField(field string) bool {
	switch field {
	case "operation", "kind", "resource", "subResource",
		"requestKind", "requestResource", "requestSubResource",
		"name", "namespace", "object", "dryRun", "oldObject":
		return true
	default:
		return false
	}
}

func celExprReferencesAbsentSyntheticRequestField(expr string) bool {
	toks := scanCELTokens(expr)
	for i, tok := range toks {
		if !tok.isIdent || tok.val != "request" || isCELFieldSelectorIdent(toks, i) {
			continue
		}
		left := i - 1
		if left >= 0 && !toks[left].isIdent && toks[left].val == "." {
			left--
		}
		right := i + 1
		for left >= 0 && right < len(toks) &&
			!toks[left].isIdent && toks[left].val == "(" &&
			!toks[right].isIdent && toks[right].val == ")" {
			if left > 0 && toks[left-1].isIdent && toks[left-1].val != "in" {
				break
			}
			left--
			right++
		}
		field := ""
		if right < len(toks) && !toks[right].isIdent && toks[right].val == "." {
			next := right + 1
			if next < len(toks) && !toks[next].isIdent && toks[next].val == "?" {
				next++
			}
			if next < len(toks) && toks[next].isIdent {
				field = toks[next].val
			}
		} else if right < len(toks) && !toks[right].isIdent && toks[right].val == "[" {
			next := right + 1
			if next < len(toks) && !toks[next].isIdent && toks[next].val == "?" {
				next++
			}
			if next+1 < len(toks) && isCELStringLiteralToken(toks[next]) && !toks[next+1].isIdent && toks[next+1].val == "]" {
				field = strings.Trim(toks[next].val, "\"'`")
			}
		}
		if !isSyntheticPopulatedRequestField(field) {
			return true
		}
	}
	return false
}

// isSyntheticNonMatchAuthoritative checks whether a trigger rejected during a synthetic
// evaluation (without oldObject history, admission userInfo, or an authoritative trigger
// admission operation) would also be rejected by matchConstraints or side-effect-free,
// history- and identity-independent matchConditions across every candidate operation the
// policy permits. When it returns false, the non-match may be an artifact of missing
// history/identity or synthetic/source-event operation selection, so existing synchronized
// downstreams must be preserved.
func (c *CELGenerateController) isSyntheticNonMatchAuthoritative(
	ctx context.Context,
	policy gpolengine.Policy,
	triggerGVR schema.GroupVersionResource,
	trigger *unstructured.Unstructured,
	preferredOp admissionv1.Operation,
	selectedOp admissionv1.Operation,
	matchCondsRefOldObject bool,
	matchCondsRefRequest bool,
	skippedIdx int,
	hasSkipped bool,
	request celengine.EngineRequest,
) bool {
	pol := policy.Policy
	if pol == nil || c.engine == nil || trigger == nil {
		return false
	}
	spec := pol.GetSpec()
	if spec == nil {
		return false
	}
	var (
		fullExRefsOld       bool
		fullExRefsReq       bool
		fullExRefsAbsentReq bool
		scopedExRefsOld     bool
		scopedExRefsReq     bool
		scopedExRefsAbsent  bool
	)
	for _, ex := range policy.Exceptions {
		if ex == nil {
			continue
		}
		isFullEx := len(ex.Spec.Images) == 0 && len(ex.Spec.AllowedValues) == 0
		for _, mc := range ex.Spec.MatchConditions {
			if celExprHasUninterceptedExternalRoot(mc.Expression) {
				return false
			}
			if celExprReferencesOldObject(mc.Expression) {
				if isFullEx {
					fullExRefsOld = true
				} else {
					scopedExRefsOld = true
				}
			}
			if celExprReferencesAbsentSyntheticRequestField(mc.Expression) {
				if isFullEx {
					fullExRefsAbsentReq = true
				} else {
					scopedExRefsAbsent = true
				}
			}
			if celExprHasRootIdent(mc.Expression, "request") {
				if isFullEx {
					fullExRefsReq = true
				} else {
					scopedExRefsReq = true
				}
			}
		}
	}
	if fullExRefsAbsentReq {
		return false
	}
	selectedLacksOld := syntheticOpLacksOldObject(selectedOp)
	selectedOpProvenFalse := false
	if !(selectedLacksOld && fullExRefsOld) && hasSkipped && skippedIdx >= 0 && skippedIdx < len(spec.MatchConditions) {
		failedExpr := spec.MatchConditions[skippedIdx].Expression
		failedReadsEx := celExprHasRootIdent(failedExpr, "exceptions")
		failedRefsOld := selectedLacksOld && (celExprReferencesOldObject(failedExpr) || (failedReadsEx && scopedExRefsOld))
		failedRefsAbsent := celExprReferencesAbsentSyntheticRequestField(failedExpr) || (failedReadsEx && scopedExRefsAbsent)
		if !failedRefsOld && !failedRefsAbsent {
			failedRefsReq := celExprHasRootIdent(failedExpr, "request") || fullExRefsReq || (failedReadsEx && scopedExRefsReq)
			failedDependsOnCreateNullOld := !selectedLacksOld && (celExprReferencesOldObject(failedExpr) || fullExRefsOld || (failedReadsEx && scopedExRefsOld))
			if !failedRefsReq && !failedDependsOnCreateNullOld {
				return true
			}
			selectedOpProvenFalse = true
		}
	}
	var candOps []admissionv1.Operation
	if preferredOp == "" || matchCondsRefRequest || matchCondsRefOldObject {
		allOps := []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Connect}
		if spec.MatchConstraints == nil {
			candOps = allOps
		} else {
			for _, cand := range allOps {
				if matchAllowsOperation(spec.MatchConstraints, triggerGVR, trigger.GetNamespace(), trigger.GetName(), cand) {
					candOps = append(candOps, cand)
				}
			}
		}
	} else {
		candOps = []admissionv1.Operation{selectedOp}
	}
	if selectedOpProvenFalse {
		remaining := candOps[:0]
		for _, cand := range candOps {
			if cand != selectedOp {
				remaining = append(remaining, cand)
			}
		}
		candOps = remaining
	}
	if len(candOps) == 0 {
		return true
	}
	var compiledCache [2]*gpolengine.Policy
	buildProbeForLacksOld := func(lacksOld bool) (*gpolengine.Policy, bool) {
		cacheIdx := 0
		if lacksOld {
			if fullExRefsOld {
				return nil, false
			}
			cacheIdx = 1
		}
		if cached := compiledCache[cacheIdx]; cached != nil {
			return cached, true
		}
		probeConds := make([]admissionregistrationv1.MatchCondition, 0, len(spec.MatchConditions))
		for _, mc := range spec.MatchConditions {
			if celExprHasUninterceptedExternalRoot(mc.Expression) {
				continue
			}
			if celExprReferencesAbsentSyntheticRequestField(mc.Expression) {
				continue
			}
			readsEx := celExprHasRootIdent(mc.Expression, "exceptions")
			if readsEx && scopedExRefsAbsent {
				continue
			}
			if lacksOld && (celExprReferencesOldObject(mc.Expression) || (readsEx && scopedExRefsOld)) {
				continue
			}
			probeConds = append(probeConds, mc)
		}
		probeExceptions := make([]*policiesv1beta1.PolicyException, 0, len(policy.Exceptions))
		for _, ex := range policy.Exceptions {
			if ex == nil {
				continue
			}
			isScoped := len(ex.Spec.Images) > 0 || len(ex.Spec.AllowedValues) > 0
			if isScoped {
				dropScoped := false
				for _, mc := range ex.Spec.MatchConditions {
					if celExprReferencesAbsentSyntheticRequestField(mc.Expression) ||
						(lacksOld && celExprReferencesOldObject(mc.Expression)) {
						dropScoped = true
						break
					}
				}
				if dropScoped {
					continue
				}
			}
			probeExceptions = append(probeExceptions, ex)
		}
		probeSpec := *spec
		probeSpec.MatchConstraints = constraintsWithSyntheticOperations(spec.MatchConstraints)
		probeSpec.MatchConditions = probeConds
		probeSpec.Variables = nil
		probeSpec.Generation = nil
		probeSpec.AuditAnnotations = nil
		var probePol policiesv1beta1.GeneratingPolicyLike
		if pol.GetNamespace() == "" {
			probePol = &policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: pol.GetName()},
				Spec:       probeSpec,
			}
		} else {
			probePol = &policiesv1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: pol.GetName(), Namespace: pol.GetNamespace()},
				Spec:       probeSpec,
			}
		}
		compiled, errs := gpolcompiler.NewCompiler().Compile(probePol, probeExceptions)
		if len(errs) > 0 {
			return nil, false
		}
		built := &gpolengine.Policy{
			Policy:         probePol,
			CompiledPolicy: compiled,
			Exceptions:     probeExceptions,
		}
		compiledCache[cacheIdx] = built
		return built, true
	}
	probeCtx := &noExternalIOContext{}
	for _, candOp := range candOps {
		probeEnginePol, ok := buildProbeForLacksOld(syntheticOpLacksOldObject(candOp))
		if !ok {
			return false
		}
		var probeReq celengine.EngineRequest
		if candOp == selectedOp {
			probeReq = request
			probeReq.Context = probeCtx
		} else {
			probeReq = celengine.Request(
				probeCtx,
				trigger.GroupVersionKind(),
				triggerGVR,
				"",
				trigger.GetName(),
				trigger.GetNamespace(),
				candOp,
				authenticationv1.UserInfo{},
				trigger,
				nil,
				false,
				nil,
			)
		}
		resp, err := c.engine.Handle(ctx, probeReq, *probeEnginePol, false)
		if err != nil || len(resp.Policies) != 1 || resp.Policies[0].Result != nil {
			return false
		}
	}
	return true
}
