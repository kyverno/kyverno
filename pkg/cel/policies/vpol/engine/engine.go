package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	celautogen "github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/kyverno/kyverno/pkg/cel/autogen/extract"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/engine/handlers"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/client-go/tools/cache"
)

type (
	EngineRequest  = engine.EngineRequest
	EngineResponse = engine.EngineResponse
	Engine         = engine.Engine[policiesv1beta1.ValidatingPolicyLike]
	Predicate      = func(policiesv1beta1.ValidatingPolicyLike) bool
)

type engineImpl struct {
	provider   Provider
	nsResolver engine.NamespaceResolver
	matcher    matching.Matcher
}

func NewEngine(provider Provider, nsResolver engine.NamespaceResolver, matcher matching.Matcher) Engine {
	return &engineImpl{
		provider:   provider,
		nsResolver: nsResolver,
		matcher:    matcher,
	}
}

// newActivationBuilder constructs the ActivationBuilder for an admission review.
// Swapped in unit tests to observe builder instantiation and assembly across Handle.
var newActivationBuilder = celcompiler.NewActivationBuilder

func (e *engineImpl) Handle(ctx context.Context, request EngineRequest, predicate Predicate) (EngineResponse, error) {
	// A shared CEL cost budget for every policy this call evaluates (requestbudget.Ensure
	// is a no-op if the webhook handler already set one on ctx).
	ctx, _ = requestbudget.Ensure(ctx)
	var response EngineResponse
	// fetch compiled policies
	policies, err := e.provider.Fetch(ctx)
	if err != nil {
		return response, err
	}
	// if the request is for a json payload, handle it directly
	if request.JsonPayload != nil {
		response.Resource = request.JsonPayload
		for _, policy := range policies {
			if predicate != nil && !predicate(policy.Policy) {
				continue
			}
			response.Policies = append(response.Policies, e.handlePolicy(ctx, policy, request.JsonPayload.Object, nil, nil, nil, nil, nil, request.Context))
		}
		annotateTraces(&response)
		return response, nil
	}
	// load objects
	object, oldObject, err := admissionutils.ExtractResources(nil, request.Request)
	if err != nil {
		return response, err
	}
	response.Resource = &object
	if response.Resource.Object == nil {
		response.Resource = &oldObject
	}
	if response.Resource.Object == nil {
		res := &unstructured.Unstructured{}
		res.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   request.Request.Kind.Group,
			Version: request.Request.Kind.Version,
			Kind:    request.Request.Kind.Kind,
		})
		res.SetName(request.Request.Name)
		res.SetNamespace(request.Request.Namespace)
		response.Resource = res
	}
	// default dry run
	dryRun := false
	if request.Request.DryRun != nil {
		dryRun = *request.Request.DryRun
	}
	// create admission attributes
	var obj runtime.Object
	if object.Object != nil {
		obj = &object
	}
	var oldObj runtime.Object
	if oldObject.Object != nil {
		oldObj = &oldObject
	}
	attr := admission.NewAttributesRecord(
		obj,
		oldObj,
		schema.GroupVersionKind(request.Request.Kind),
		request.Request.Namespace,
		request.Request.Name,
		schema.GroupVersionResource(request.Request.Resource),
		request.Request.SubResource,
		admission.Operation(request.Request.Operation),
		nil,
		dryRun,
		admissionpolicy.NewUser(request.Request.UserInfo),
	)
	// resolve namespace
	var namespace runtime.Object
	if ns := request.Request.Namespace; ns != "" {
		namespace = e.nsResolver(ns)
	}
	// Build the `request` CEL activation value at most once for the whole
	// loop below, instead of once per policy - but lazily: matching happens
	// per policy inside handlePolicy, before this is ever called, so a
	// request matching zero policies must not pay this cost at all.
	// sync.OnceValues memoizes on first actual invocation and reuses the
	// result (or error) for every subsequent policy that reaches it.
	// BuildRawRequestMap reproduces vpol's base semantics (an un-normalized
	// unmarshal of request.Object.Raw/request.OldObject.Raw) - it does not
	// take object/oldObject, since those are ExtractResources-normalized and
	// must not leak into request.object/request.oldObject here.
	requestMapFn := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildRawRequestMap(&request.Request)
	})
	activationBuilder := newActivationBuilder(attr, &request.Request, namespace, requestMapFn, celcompiler.BuildRawRequestMap)
	// evaluate policies
	for _, policy := range policies {
		if predicate != nil && !predicate(policy.Policy) {
			continue
		}

		startTime := time.Now()
		pol := e.handlePolicy(ctx, policy, nil, attr, &request.Request, namespace, activationBuilder, requestMapFn, request.Context)
		for i, rule := range pol.Rules {
			pol.Rules[i] = rule.WithStats(engineapi.NewExecutionStats(startTime, time.Now()))
		}

		response.Policies = append(response.Policies, pol)
	}
	annotateTraces(&response)
	return response, nil
}

// annotateTraces fills in the policy and resource header of every trace. handlePolicy cannot do
// it because the resource is only known once the whole request has been unpacked.
func annotateTraces(response *EngineResponse) {
	for i := range response.Policies {
		p := &response.Policies[i]
		if p.Trace == nil {
			continue
		}
		p.Trace.PolicyName = p.Policy.GetName()
		p.Trace.PolicyKind = p.Policy.GetKind()
		if p.Trace.PolicyKind == "" {
			p.Trace.PolicyKind = "ValidatingPolicy"
		}
		if r := response.Resource; r != nil {
			p.Trace.ResourceKind = r.GetKind()
			p.Trace.ResourceName = r.GetName()
			p.Trace.ResourceNamespace = r.GetNamespace()
		}
	}
}

// handlePolicy matches and evaluates a single ValidatingPolicy using the shared activationBuilder.
func (e *engineImpl) handlePolicy(ctx context.Context, policy Policy, jsonPayload any, attr admission.Attributes, request *admissionv1.AdmissionRequest, namespace runtime.Object, activationBuilder celcompiler.ActivationBuilder, requestMapFn func() (map[string]any, error), context libs.Context) engine.ValidatingPolicyResponse {
	response := engine.ValidatingPolicyResponse{
		Actions: policy.Actions,
		Policy:  policy.Policy,
	}
	tracing := policy.CompiledPolicy.Tracing()
	var scope trace.ScopeTrace
	if e.matcher != nil {
		constraints := policy.CompiledPolicy.MatchConstraints()
		matches, err := e.matchPolicy(constraints, attr, namespace)
		if tracing {
			scope = trace.ScopeTrace{Applied: matches && err == nil, Reason: matching.Explain(constraints, attr, namespace, matches)}
		}
		if err != nil {
			response.Rules = handlers.WithResponses(engineapi.RuleError("match", engineapi.Validation, "failed to execute matching", err, nil))
			if tracing {
				scope.Reason = "failed to evaluate matchConstraints: " + err.Error()
				response.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: err.Error()}}
			}
			return response
		} else if !matches {
			if tracing {
				response.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictSkip, Message: "the policy does not apply to this resource"}}
			}
			return response
		}
	} else if tracing {
		scope = trace.ScopeTrace{Applied: true, Reason: "evaluated against a JSON payload, so no matchConstraints apply"}
	}
	var result *compiler.EvaluationResult
	var err error
	switch {
	case jsonPayload != nil:
		result, err = policy.CompiledPolicy.Evaluate(ctx, jsonPayload, nil, nil, nil, nil, context)
	case policy.ExtractionMode:
		// the synthetic per-template request built inside evaluateExtracted
		// has a different embedded object/oldObject than the hoisted
		// requestMapFn above - it must not be forwarded here.
		result, err = e.evaluateExtracted(ctx, policy, attr, request, namespace, context)
	default:
		result, err = policy.CompiledPolicy.EvaluateWithActivation(ctx, nil, attr, request, namespace, activationBuilder, requestMapFn, context)
	}
	if err != nil {
		response.Rules = handlers.WithResponses(engineapi.RuleError("evaluation", engineapi.Validation, "failed to evaluate policy", err, nil))
	} else if result == nil || result.Skipped {
		response.Rules = append(response.Rules, *engineapi.RuleSkip("", engineapi.Validation, "skip", nil).WithSkipReason(engineapi.SkipReasonMatchConditions))
	} else if len(result.Exceptions) > 0 {
		exceptions := make([]engineapi.GenericException, 0, len(result.Exceptions))
		keys := make([]string, 0, len(result.Exceptions))

		var (
			highestPriority int
			selectedIndex   int
		)
		for i, ex := range result.Exceptions {
			key, err := cache.MetaNamespaceKeyFunc(ex)
			if err != nil {
				response.Rules = handlers.WithResponses(
					engineapi.RuleError(
						"exception",
						engineapi.Validation,
						"failed to compute exception key",
						err,
						nil,
					),
				)
				return response
			}

			keys = append(keys, key)
			exceptions = append(exceptions, engineapi.NewCELPolicyException(ex))

			// evaluate exception priority from label
			if val, ok := ex.GetLabels()[reportutils.LabelPolicyExceptionPriority]; ok {
				if p, err := strconv.Atoi(val); err == nil && p > highestPriority {
					highestPriority = p
					selectedIndex = i
				}
			}
		}
		// determine final result based on highest-priority exception
		selectedException := result.Exceptions[selectedIndex]
		reportResult := selectedException.Spec.ReportResult

		joinedKeys := strings.Join(keys, ", ")
		msgPrefix := "rule is %s due to policy exception: " + joinedKeys
		switch reportResult {
		case string(engineapi.RuleStatusPass):
			response.Rules = handlers.WithResponses(
				engineapi.RulePass("exception", engineapi.Validation,
					fmt.Sprintf(msgPrefix, "passed"), nil,
				).WithExceptions(exceptions),
			)
		default:
			response.Rules = handlers.WithResponses(
				engineapi.RuleSkip("exception", engineapi.Validation,
					fmt.Sprintf(msgPrefix, "skipped"), nil,
				).WithExceptions(exceptions),
			)
		}
	} else {
		ruleName := "validation"
		if result.Error != nil {
			response.Rules = append(response.Rules, *engineapi.RuleError(ruleName, engineapi.Validation, "error", result.Error, withValidationIndex(nil, result.Index)).WithMessageExpressionError(result.MessageExpressionError))
		} else if result.Result {
			response.Rules = append(response.Rules, *engineapi.RulePass(ruleName, engineapi.Validation, "success", result.AuditAnnotations))
		} else if refused := result.RefusedException; refused != nil {
			// an exception matched but its controls were not satisfied, and the policy then
			// failed. Report what the exception required: nowhere else does the submitter learn
			// one was in play. reportResult is not consulted — nothing was granted.
			exceptions := []engineapi.GenericException{engineapi.NewCELPolicyException(refused.Exception)}
			msgErr := result.MessageExpressionError
			if refused.MessageExpressionError != nil {
				msgErr = refused.MessageExpressionError
			}
			if refused.Error != nil {
				response.Rules = append(response.Rules, *engineapi.RuleError(ruleName, engineapi.Validation,
					fmt.Sprintf("failed to evaluate compensating controls of policy exception %s", cache.MetaObjectToName(refused.Exception)),
					refused.Error, withValidationIndex(nil, result.Index),
				).WithExceptions(exceptions).WithMessageExpressionError(msgErr))
			} else {
				props := withValidationIndex(result.AuditAnnotations, result.Index)
				response.Rules = append(response.Rules, *engineapi.RuleFail(ruleName, engineapi.Validation, refused.Message, props).WithExceptions(exceptions).WithMessageExpressionError(msgErr))
			}
		} else {
			props := withValidationIndex(result.AuditAnnotations, result.Index)
			response.Rules = append(response.Rules, *engineapi.RuleFail(ruleName, engineapi.Validation, result.Message, props).WithMessageExpressionError(result.MessageExpressionError))
		}
	}
	if tracing {
		switch {
		case err != nil && result != nil && result.Trace != nil:
			// Evaluate failed partway (e.g. a match condition errored) but kept what it traced
			result.Trace.Scope = scope
			response.Trace = result.Trace
		case err != nil:
			response.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: err.Error()}}
		case result != nil && result.Trace != nil:
			result.Trace.Scope = scope
			response.Trace = result.Trace
		case result != nil && len(result.Exceptions) > 0:
			response.Trace = &trace.Decision{Scope: scope, Verdict: exceptionVerdict(response.Rules)}
		}
	}
	return response
}

// exceptionVerdict mirrors the rule reported for an exempted resource: the selected exception's
// reportResult decides between pass and skip, and the rule's message names the exceptions.
func exceptionVerdict(rules []engineapi.RuleResponse) trace.VerdictTrace {
	verdict := trace.VerdictTrace{Status: trace.VerdictSkip, Message: "exempted by a policy exception"}
	if len(rules) == 0 {
		return verdict
	}
	rule := rules[len(rules)-1]
	if rule.Status() == engineapi.RuleStatusPass {
		verdict.Status = trace.VerdictPass
	}
	if message := rule.Message(); message != "" {
		verdict.Message = message
	}
	return verdict
}

// isBuiltInController reports whether resource is a pod controller autogen has rewrite rules for.
func isBuiltInController(resource schema.GroupVersionResource) bool {
	config := celautogen.ConfigsMap[resource.Resource]
	return config != nil && config.Target.Group == resource.Group
}

// keepWorkloadIdentity restores on the synthesized request what the rewritten rules of a built-in
// controller see: the workload's kind, resource and name, on the request and on object and
// oldObject. Match conditions written against them must not stop matching because an expression
// elsewhere moved the policy to extraction mode.
func keepWorkloadIdentity(attr, synthAttr admission.Attributes, synthesized, workload *admissionv1.AdmissionRequest) {
	// the objects are shared with synthesized.Object and synthesized.OldObject
	keepObjectIdentity(synthAttr.GetObject(), attr.GetObject())
	keepObjectIdentity(synthAttr.GetOldObject(), attr.GetOldObject())
	if synthesized == nil || workload == nil {
		return
	}
	synthesized.Kind, synthesized.RequestKind = workload.Kind, workload.RequestKind
	synthesized.Resource, synthesized.RequestResource = workload.Resource, workload.RequestResource
	synthesized.Name = workload.Name
}

// keepObjectIdentity gives a synthesized Pod the apiVersion, kind and name of its workload. The
// rest of its metadata stays the template's, as under the rewrite.
func keepObjectIdentity(synthesized, workload runtime.Object) {
	pod, ok := synthesized.(*unstructured.Unstructured)
	source, sourceOk := workload.(*unstructured.Unstructured)
	if !ok || !sourceOk || pod == nil || source == nil || len(source.Object) == 0 {
		return
	}
	pod.SetAPIVersion(source.GetAPIVersion())
	pod.SetKind(source.GetKind())
	pod.SetName(source.GetName())
}

// evaluateExtracted implements ExtractionMode: instead of evaluating
// CompiledPolicy against the real admitted object (a custom workload CRD,
// whose shape CompiledPolicy's Pod-targeted rule knows nothing about), it
// extracts every pod-template-shaped subtree, synthesizes a Pod from each,
// and evaluates the same unmodified CompiledPolicy against each synthesized
// Pod in turn. Any failing/erroring template denies the whole request; a
// resource with no discoverable pod template is an explicit error rather
// than a silent pass, since a coverage gap should be visible during this
// phase rather than mistaken for correct enforcement.
func (e *engineImpl) evaluateExtracted(ctx context.Context, policy Policy, attr admission.Attributes, request *admissionv1.AdmissionRequest, namespace runtime.Object, context libs.Context) (*compiler.EvaluationResult, error) {
	newObj, _ := attr.GetObject().(*unstructured.Unstructured)
	oldObj, _ := attr.GetOldObject().(*unstructured.Unstructured)
	// On a real DELETE, object is empty and the resource content lives only
	// in oldObject (see admissionutils.ExtractResources) - fall back to it so
	// extraction still finds the pod template(s) being deleted.
	source, usingOld := newObj, false
	if source == nil || len(source.Object) == 0 {
		source, usingOld = oldObj, true
	}
	if source == nil || len(source.Object) == 0 {
		return &compiler.EvaluationResult{Error: fmt.Errorf("extraction mode: expected an unstructured object, got %T", attr.GetObject())}, nil
	}
	templates := extract.ExtractPodTemplates(source.Object)
	if len(templates) == 0 {
		return &compiler.EvaluationResult{Error: fmt.Errorf("extraction mode: no pod template found in %s/%s", source.GetAPIVersion(), source.GetKind())}, nil
	}
	other := oldObj
	if usingOld {
		other = newObj
	}
	var otherByPath map[string]extract.Extracted
	if other != nil && len(other.Object) > 0 {
		otherTemplates := extract.ExtractPodTemplates(other.Object)
		otherByPath = make(map[string]extract.Extracted, len(otherTemplates))
		for _, t := range otherTemplates {
			otherByPath[t.Path] = t
		}
	}
	// exceptions match the workload's own admission request, not the synthesized Pod's; built
	// at most once, and only if an exception is evaluated
	workloadRequest := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildRawRequestMap(request)
	})
	var (
		last          *compiler.EvaluationResult
		lastSkipped   *compiler.EvaluationResult
		allExceptions []*policiesv1beta1.PolicyException
	)
	for _, tpl := range templates {
		var otherTpl *extract.Extracted
		if o, ok := otherByPath[tpl.Path]; ok {
			otherTpl = &o
		}
		newTpl, oldTpl := &tpl, otherTpl
		if usingOld {
			// The template found belongs to oldObject; keep it there so the
			// synthesized Pod mirrors a real DELETE (object nil, oldObject set).
			newTpl, oldTpl = otherTpl, &tpl
		}
		synthAttr := extract.SynthesizePodAttributes(newTpl, oldTpl, attr)
		synthRequest := extract.SynthesizePodAdmissionRequest(request, synthAttr)
		if policy.Aliased && isBuiltInController(attr.GetResource()) {
			keepWorkloadIdentity(attr, synthAttr, synthRequest, request)
		}
		// The policy evaluates the synthesized Pod, but its exceptions keep
		// matching the workload, as they do for the built-in pod controllers.
		tplCtx := celcompiler.WithExceptionTarget(ctx, extract.ExceptionTarget(newTpl, oldTpl, newObj, oldObj, workloadRequest))
		// nil requestMap: the synthesized request embeds a different
		// object/oldObject than the outer hoisted map, so it must be
		// rebuilt from scratch for each synthetic Pod (see prepareK8sData's
		// nil-fallback).
		result, err := policy.CompiledPolicy.Evaluate(tplCtx, nil, synthAttr, synthRequest, namespace, nil, context)
		if err != nil {
			err = fmt.Errorf("pod template at %s: %w", tpl.Path, err)
			// result is nil here unless tracing is on, in which case it carries what was traced
			// before the failure (e.g. the match conditions); pass it up with the error so
			// handlePolicy can still render it, labelled with the same template path
			if result != nil && result.Trace != nil {
				result.Trace.Verdict.Message = err.Error()
			}
			return result, err
		}
		if result == nil || result.Skipped {
			// with tracing on, a skipped template still carries its match-condition trace;
			// keep the most recent one so it is not lost if every template ends up skipped.
			if result != nil && result.Trace != nil {
				lastSkipped = result
			}
			continue
		}
		// A policy-exception match is a per-template skip, not a failure - it
		// must not short-circuit the remaining templates, or a genuinely bad
		// template later in the list would go unevaluated.
		if len(result.Exceptions) > 0 {
			allExceptions = append(allExceptions, result.Exceptions...)
			continue
		}
		if result.Error != nil || !result.Result {
			if result.Message != "" {
				result.Message = fmt.Sprintf("%s (pod template at %s)", result.Message, tpl.Path)
			}
			if result.Error != nil {
				result.Error = fmt.Errorf("%w (pod template at %s)", result.Error, tpl.Path)
			}
			// a refusal is what gets reported, so it must carry the path too
			if refused := result.RefusedException; refused != nil {
				if refused.Message != "" {
					refused.Message = fmt.Sprintf("%s (pod template at %s)", refused.Message, tpl.Path)
				}
				if refused.Error != nil {
					refused.Error = fmt.Errorf("%w (pod template at %s)", refused.Error, tpl.Path)
				}
			}
			return result, nil
		}
		last = result
	}
	// No template failed. An exempted template outranks a passing one: the
	// workload is only admitted because of the exception, so it must still be
	// reported, the same as when the exempted template is the only one.
	if len(allExceptions) > 0 {
		return &compiler.EvaluationResult{Exceptions: allExceptions}, nil
	}
	if last == nil && lastSkipped != nil {
		return lastSkipped, nil
	}
	return last, nil
}

const validationIndexKey = "cel.validationIndex"

// withValidationIndex returns a copy of props with validationIndexKey set to
// the zero-based position of the failing validation expression when that key
// is not already present.
func withValidationIndex(props map[string]string, idx int) map[string]string {
	out := make(map[string]string, len(props)+1)
	for k, v := range props {
		out[k] = v
	}
	if _, exists := out[validationIndexKey]; !exists {
		out[validationIndexKey] = strconv.Itoa(idx)
	}
	return out
}

func (e *engineImpl) matchPolicy(constraints *admissionregistrationv1.MatchResources, attr admission.Attributes, namespace runtime.Object) (bool, error) {
	if constraints == nil {
		return false, nil
	}
	matches, err := e.matcher.Match(&matching.MatchCriteria{Constraints: constraints}, attr, namespace)
	if err != nil {
		return false, err
	}
	return matches, nil
}
