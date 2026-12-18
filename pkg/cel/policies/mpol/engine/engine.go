package engine

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/engine/handlers"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	schema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/client-go/tools/cache"
)

type Engine interface {
	Handle(context.Context, engine.EngineRequest, Predicate) (EngineResponse, error)
	Evaluate(context.Context, admission.Attributes, admissionv1.AdmissionRequest, Predicate) (EngineResponse, error)
	MatchedMutateExistingPolicies(context.Context, engine.EngineRequest) []string
	GetCompiledPolicy(name string) (Policy, error) // todo: support namespaced as well
	GetCompiledPolicies(names ...string) map[string]Policy
}

type EngineResponse struct {
	PatchedResource *unstructured.Unstructured
	Resource        *unstructured.Unstructured
	Policies        []MutatingPolicyResponse
}

func (er EngineResponse) GetPatches() []jsonpatch.JsonPatchOperation {
	originalBytes, err := er.Resource.MarshalJSON()
	if err != nil {
		return nil
	}
	patchedBytes, err := er.PatchedResource.MarshalJSON()
	if err != nil {
		return nil
	}
	patches, err := jsonpatch.CreatePatch(originalBytes, patchedBytes)
	if err != nil {
		return nil
	}
	return patches
}

type MutatingPolicyResponse struct {
	Policy          policiesv1beta1.MutatingPolicyLike
	Rules           []engineapi.RuleResponse
	PatchedResource *unstructured.Unstructured
	// Patched reports whether this policy changed the resource relative to the
	// preceding state in the evaluation chain.
	Patched bool
	// ChangedMutations holds the indexes (into the policy's spec.mutations) of the
	// mutations that actually changed the resource during this evaluation.
	ChangedMutations []int
	// Trace explains how this policy reached its result. It is nil unless the policy was
	// compiled with tracing on, so callers must nil-check it. Mirrors vpol's
	// ValidatingPolicyResponse.Trace (pkg/cel/engine/response.go).
	Trace *trace.Decision
}

type Predicate = func(policiesv1beta1.MutatingPolicyLike) bool

type engineImpl struct {
	provider        Provider
	nsResolver      engine.NamespaceResolver
	matcher         matching.Matcher
	typeConverter   compiler.TypeConverterManager
	contextProvider libs.Context
}

func NewEngine(provider Provider, nsResolver engine.NamespaceResolver, matcher matching.Matcher, typeConverter compiler.TypeConverterManager, contextProvider libs.Context) *engineImpl {
	return &engineImpl{
		provider:        provider,
		nsResolver:      nsResolver,
		matcher:         matcher,
		typeConverter:   typeConverter,
		contextProvider: contextProvider,
	}
}

func (e *engineImpl) Evaluate(ctx context.Context, attr admission.Attributes, request admissionv1.AdmissionRequest, predicate Predicate) (EngineResponse, error) {
	mpols := e.provider.Fetch(ctx, true)
	object := toUnstructuredObject(attr.GetObject())

	response := EngineResponse{
		Resource: object,
	}

	// Use the target's namespace: the trigger request can be in a different one.
	var namespace *corev1.Namespace
	if ns := attr.GetNamespace(); ns != "" && e.nsResolver != nil {
		namespace = e.nsResolver(ns)
	}

	// The request here is loop-invariant (attr is rebuilt per policy below,
	// but the underlying admission request is not), so the `request` CEL
	// activation value is built at most once for the whole loop instead of
	// once per policy - but lazily: matching happens per policy inside
	// handlePolicy, before this is ever called, so a request matching zero
	// policies must not pay this cost at all. sync.OnceValues memoizes on
	// first actual invocation. BuildNormalizedRequestMap self-extracts
	// request.object/oldObject from request - it must not take attr's
	// (per-policy patched) object, or the hoisted map would alias mutable
	// per-policy state. If a future change makes per-target synthetic
	// requests, this hoist must be re-examined.
	requestMapFn := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildNormalizedRequestMap(&request)
	})

	prev := object
	for _, mpol := range mpols {
		if predicate != nil && !predicate(mpol.Policy) {
			continue
		}
		r, patched := e.handlePolicy(ctx, mpol, attr, request, namespace, requestMapFn, true, nil)
		if patched != nil {
			r.Patched = resourceChanged(prev, patched)
			prev = patched
			response.PatchedResource = patched
			// Update attr to use the patched resource for the next policy evaluation
			attr = admission.NewAttributesRecord(
				patched,
				attr.GetOldObject(),
				attr.GetKind(),
				attr.GetNamespace(),
				attr.GetName(),
				attr.GetResource(),
				attr.GetSubresource(),
				attr.GetOperation(),
				nil,
				attr.IsDryRun(),
				attr.GetUserInfo(),
			)
		}
		response.Policies = append(response.Policies, r)
	}
	annotateTraces(response.Policies, response.Resource)
	return response, nil
}

func (e *engineImpl) Handle(ctx context.Context, request engine.EngineRequest, predicate Predicate) (EngineResponse, error) {
	// A shared CEL cost budget for every policy this call evaluates (requestbudget.Ensure
	// is a no-op if the webhook handler already set one on ctx).
	ctx, _ = requestbudget.Ensure(ctx)
	var response EngineResponse
	mpols := e.provider.Fetch(ctx, false)
	if request.JsonPayload != nil {
		response.Resource = request.JsonPayload
		response.PatchedResource = request.JsonPayload.DeepCopy()
		for _, mpol := range mpols {
			if predicate != nil && !predicate(mpol.Policy) {
				continue
			}
			prev := response.PatchedResource
			result, patched := e.handlePolicy(ctx, mpol, nil, request.Request, nil, nil, false, response.PatchedResource)
			if patched != nil {
				result.Patched = resourceChanged(prev, patched)
				response.PatchedResource = patched
			}
			for _, rule := range result.Rules {
				if rule.Status() == engineapi.RuleStatusError {
					response.PatchedResource = nil
					response.Policies = append(response.Policies, result)
					annotateTraces(response.Policies, response.Resource)
					return response, fmt.Errorf("JSON policy %s: %s", PolicyKey(mpol.Policy), rule.Message())
				}
			}
			if patched != nil {
				result.PatchedResource = response.PatchedResource.DeepCopy()
			}
			response.Policies = append(response.Policies, result)
		}
		annotateTraces(response.Policies, response.Resource)
		return response, nil
	}

	object, oldObject, err := admissionutils.ExtractResources(nil, request.Request)
	if err != nil {
		return response, err
	}
	response.Resource = &object
	dryRun := false
	if request.Request.DryRun != nil {
		dryRun = *request.Request.DryRun
	}

	attr := admission.NewAttributesRecord(
		&object,
		&oldObject,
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

	var namespace *corev1.Namespace
	if ns := request.Request.Namespace; ns != "" {
		namespace = e.nsResolver(ns)
	}

	// request.Request is loop-invariant across the mpol loop below (only attr
	// is rebuilt per policy with the patched object), so the `request` CEL
	// activation value - including its object/oldObject, which derive from
	// this same original request via BuildNormalizedRequestMap's own
	// ExtractResources call - is built at most once until a policy patches the
	// object, lazily: a request matching zero policies below never invokes the
	// func, so it never pays the build cost. sync.OnceValues memoizes on first
	// actual invocation. After a patch, withPatchedObject swaps in the patched
	// request.object so it keeps matching object.
	requestMapFn := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildNormalizedRequestMap(&request.Request)
	})

	prev := response.Resource
	for _, mpol := range mpols {
		if predicate != nil && !predicate(mpol.Policy) {
			continue
		}
		ruleResponse, patchedResource := e.handlePolicy(ctx, mpol, attr, request.Request, namespace, requestMapFn, false, nil)
		if patchedResource != nil {
			ruleResponse.Patched = resourceChanged(prev, patchedResource)
			prev = patchedResource
			response.PatchedResource = patchedResource
			// request.object has to follow object, or a later policy reads two different resources
			requestMapFn = withPatchedObject(requestMapFn, patchedResource)
			// Update attr to use the patched resource for the next policy evaluation
			attr = admission.NewAttributesRecord(
				patchedResource,
				attr.GetOldObject(),
				attr.GetKind(),
				attr.GetNamespace(),
				attr.GetName(),
				attr.GetResource(),
				attr.GetSubresource(),
				attr.GetOperation(),
				nil,
				attr.IsDryRun(),
				attr.GetUserInfo(),
			)
		}
		response.Policies = append(response.Policies, ruleResponse)
	}
	annotateTraces(response.Policies, response.Resource)
	return response, nil
}

// withPatchedObject returns a request map builder whose request.object is the patched
// resource and whose other fields are base's. The map is copied, never edited, because base's
// result is shared with every consumer; the patched resource is aliased, like the original.
func withPatchedObject(base func() (map[string]any, error), patched *unstructured.Unstructured) func() (map[string]any, error) {
	return sync.OnceValues(func() (map[string]any, error) {
		requestMap, err := base()
		if err != nil || requestMap == nil {
			return requestMap, err
		}
		requestMap = maps.Clone(requestMap)
		requestMap["object"] = patched.Object
		return requestMap, nil
	})
}

func toUnstructuredObject(obj runtime.Object) *unstructured.Unstructured {
	if obj == nil {
		return nil
	}
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil
	}
	return &unstructured.Unstructured{Object: content}
}

func resourceChanged(prev, next *unstructured.Unstructured) bool {
	if next == nil {
		return false
	}
	if prev == nil {
		return true
	}
	if prev == next {
		return false
	}
	return !apiequality.Semantic.DeepEqual(prev.Object, next.Object)
}

// annotateTraces fills in the policy and resource header of every trace. handlePolicy cannot do
// it because the resource is only known once the whole request has been unpacked. Mirrors vpol's
// annotateTraces (pkg/cel/policies/vpol/engine/engine.go).
func annotateTraces(policies []MutatingPolicyResponse, resource *unstructured.Unstructured) {
	for i := range policies {
		p := &policies[i]
		if p.Trace == nil {
			continue
		}
		p.Trace.PolicyName = p.Policy.GetName()
		p.Trace.PolicyKind = p.Policy.GetKind()
		if p.Trace.PolicyKind == "" {
			p.Trace.PolicyKind = "MutatingPolicy"
		}
		if resource != nil {
			p.Trace.ResourceKind = resource.GetKind()
			p.Trace.ResourceName = resource.GetName()
			p.Trace.ResourceNamespace = resource.GetNamespace()
		}
	}
}

func (e *engineImpl) handlePolicy(ctx context.Context, mpol Policy, attr admission.Attributes, request admissionv1.AdmissionRequest, namespace *corev1.Namespace, requestMapFn func() (map[string]any, error), target bool, jsonPayload *unstructured.Unstructured) (MutatingPolicyResponse, *unstructured.Unstructured) {
	ruleResponse := MutatingPolicyResponse{
		Policy: mpol.Policy,
		Rules:  []engineapi.RuleResponse{},
	}

	tracing := mpol.CompiledPolicy.Tracing()
	var scope trace.ScopeTrace
	startTime := time.Now()
	targetConstraints := mpol.Policy.GetTargetMatchConstraints()
	// A policy only defines a genuine, separate target when targetMatchConstraints is set.
	// Otherwise the resource being processed (e.g. during a background/mutateExisting scan)
	// is itself the trigger, so its matchConditions must still be evaluated - not skipped in
	// favor of the near-always-empty targetMatchConditions.
	hasExplicitTarget := len(targetConstraints.ResourceRules) > 0 || targetConstraints.Expression != ""
	if e.matcher != nil && jsonPayload == nil {
		constraints := mpol.Policy.GetMatchConstraints()
		if target && hasExplicitTarget {
			constraints = targetConstraints.MatchResources
		}
		matches, err := e.matcher.Match(&matching.MatchCriteria{Constraints: &constraints}, attr, namespace)
		if tracing {
			scope = trace.ScopeTrace{Applied: matches && err == nil, Reason: matching.Explain(&constraints, attr, namespace, matches)}
		}
		if err != nil {
			ruleResponse.Rules = append(ruleResponse.Rules, engineapi.RuleError("match", engineapi.Validation, "failed to execute matching", err, nil).WithStats(engineapi.NewExecutionStats(startTime, time.Now())))
			if tracing {
				scope.Reason = "failed to evaluate matchConstraints: " + err.Error()
				ruleResponse.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: err.Error()}}
			}
			return ruleResponse, nil
		} else if !matches {
			if tracing {
				ruleResponse.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictSkip, Message: "the policy does not apply to this resource"}}
			}
			return ruleResponse, nil
		}
	} else if tracing {
		reason := "evaluated without a matcher (mutate-existing), so matchConstraints were not checked here"
		if jsonPayload != nil {
			reason = "evaluated against a JSON payload, so no matchConstraints apply"
		} else if target && hasExplicitTarget {
			reason = "mutate-existing target, selected by the policy's targetMatchConstraints before evaluation"
		}
		scope = trace.ScopeTrace{Applied: true, Reason: reason}
	}
	if mpol.ExtractionMode {
		// A target is in extraction mode when autogen cannot place the
		// policy's mutations at the workload's pod template: a custom workload
		// CRD, or a built-in controller whose expressions the pod template
		// rewrite cannot convert (an unconvertible mutation, or object read
		// through an alias). Writing the patch back into the parent object at
		// the extracted template's path is not implemented yet. Skip rather
		// than apply the policy's Pod-shaped mutation to the literal admitted
		// object, which would produce a meaningless or broken patch.
		// ValidatingPolicy/ImageValidatingPolicy extraction-mode targets are
		// unaffected - this only concerns mutation.
		const msg = "extraction mode: the policy's mutations cannot be applied at this workload's pod template, so the workload is not mutated"
		ruleResponse.Rules = append(ruleResponse.Rules, engineapi.RuleSkip("", engineapi.Mutation, msg, nil).WithStats(engineapi.NewExecutionStats(startTime, time.Now())))
		if tracing {
			ruleResponse.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictSkip, Message: msg}}
		}
		return ruleResponse, nil
	}
	var result *compiler.EvaluationResult
	if jsonPayload != nil {
		result = mpol.CompiledPolicy.EvaluateJSON(ctx, jsonPayload)
	} else if target && hasExplicitTarget {
		result = mpol.CompiledPolicy.EvaluateTarget(ctx, attr, namespace, request, e.typeConverter, requestMapFn, e.contextProvider)
	} else {
		result = mpol.CompiledPolicy.Evaluate(ctx, attr, namespace, request, e.typeConverter, requestMapFn, e.contextProvider)
	}
	if result == nil || result.Skipped {
		ruleResponse.Rules = append(ruleResponse.Rules, engineapi.RuleSkip("", engineapi.Mutation, "skip", nil).WithStats(engineapi.NewExecutionStats(startTime, time.Now())))
		if tracing && result != nil && result.Trace != nil {
			result.Trace.Scope = scope
			ruleResponse.Trace = result.Trace
		}
		return ruleResponse, nil
	} else if result.Error != nil {
		ruleResponse.Rules = append(ruleResponse.Rules, engineapi.RuleError("evaluation", engineapi.Mutation, "failed to evaluate policy", result.Error, nil).WithStats(engineapi.NewExecutionStats(startTime, time.Now())))
		if tracing {
			if result.Trace != nil {
				result.Trace.Scope = scope
				ruleResponse.Trace = result.Trace
			} else {
				ruleResponse.Trace = &trace.Decision{Scope: scope, Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: result.Error.Error()}}
			}
		}
		return ruleResponse, nil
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
				ruleResponse.Rules = handlers.WithResponses(
					engineapi.RuleError(
						"exception",
						engineapi.Mutation,
						"failed to compute exception key",
						err,
						nil,
					),
				)
				return ruleResponse, nil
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
			ruleResponse.Rules = handlers.WithResponses(
				engineapi.RulePass("exception", engineapi.Mutation,
					fmt.Sprintf(msgPrefix, "passed"), nil,
				).WithExceptions(exceptions),
			)
		default:
			ruleResponse.Rules = handlers.WithResponses(
				engineapi.RuleSkip("exception", engineapi.Mutation,
					fmt.Sprintf(msgPrefix, "skipped"), nil,
				).WithExceptions(exceptions),
			)
		}
		if tracing {
			// evaluate() does not populate Trace for a full exemption (there is nothing to
			// trace: the policy never ran), so the verdict follows the rule reported above
			ruleResponse.Trace = &trace.Decision{Scope: scope, Verdict: exceptionVerdict(ruleResponse.Rules)}
		}
	} else {
		// Surface evaluated audit annotations as report result properties on successful evaluation.
		ruleResponse.Rules = append(ruleResponse.Rules, engineapi.RulePass("", engineapi.Mutation, "success", result.AuditAnnotations).WithStats(engineapi.NewExecutionStats(startTime, time.Now())))
		ruleResponse.ChangedMutations = result.ChangedMutations
		if tracing && result.Trace != nil {
			result.Trace.Scope = scope
			ruleResponse.Trace = result.Trace
		}
	}
	return ruleResponse, result.PatchedResource
}

// exceptionVerdict mirrors the rule reported for an exempted resource: the selected exception's
// reportResult decides between pass and skip, and the rule's message names the exceptions.
// Mirrors vpol's exceptionVerdict (pkg/cel/policies/vpol/engine/engine.go).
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

func (e *engineImpl) GetCompiledPolicy(policyName string) (Policy, error) {
	policies := e.GetCompiledPolicies(policyName)
	if policy, ok := policies[policyName]; ok {
		return policy, nil
	}
	return Policy{}, fmt.Errorf("policy with name %s wasn't found", policyName)
}

func (e *engineImpl) GetCompiledPolicies(names ...string) map[string]Policy {
	expectedNames := make(map[string]struct{}, len(names))
	for _, name := range names {
		expectedNames[name] = struct{}{}
	}

	policies := make(map[string]Policy, len(expectedNames))
	for _, mutateExisting := range []bool{false, true} {
		compiledPolicies := e.provider.Fetch(context.TODO(), mutateExisting)
		for _, policy := range compiledPolicies {
			name := policy.Policy.GetName()
			key := PolicyKey(policy.Policy)
			if len(expectedNames) > 0 {
				// index by whichever identifier the caller used: the stable
				// policy key (namespace/name) or the bare name. Never overwrite
				// a recorded match so lookups stay stable when autogenerated
				// variants or same-named policies share an identifier.
				if _, ok := expectedNames[key]; ok {
					if _, exists := policies[key]; !exists {
						policies[key] = policy
					}
				}
				if _, ok := expectedNames[name]; ok {
					if _, exists := policies[name]; !exists {
						policies[name] = policy
					}
				}
				continue
			}
			if _, ok := policies[key]; !ok {
				policies[key] = policy
			}
			if _, ok := policies[name]; !ok {
				policies[name] = policy
			}
		}
	}
	return policies
}

func (e *engineImpl) MatchedMutateExistingPolicies(ctx context.Context, request engine.EngineRequest) []string {
	object, oldObject, err := admissionutils.ExtractResources(nil, request.Request)
	if err != nil {
		return nil
	}
	dryRun := false
	if request.Request.DryRun != nil {
		dryRun = *request.Request.DryRun
	}

	attr := admission.NewAttributesRecord(
		&object,
		&oldObject,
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

	var namespace *corev1.Namespace
	if ns := request.Request.Namespace; ns != "" {
		namespace = e.nsResolver(ns)
	}

	// Build the `request` CEL activation value at most once for the whole
	// mutate-existing matching pass below, lazily: both provider
	// implementations (staticProvider, reconciler) call MatchesConditions
	// once per candidate policy inside their own loops, and previously each
	// call independently rebuilt the request map from scratch - the exact
	// O(policy count) cost this hoist eliminates elsewhere in mpol. A
	// request matching zero policies (or whose policies have no
	// matchConditions) never invokes this func at all.
	//
	// Reuse the object/oldObject already extracted above (for attr) via the
	// FromResources variant, so building the request map does not re-run
	// ExtractResources - a second full unmarshal of the admitted object.
	// This matching pass is read-only (attr is built once here and never
	// rebuilt with a patch, and MatchesConditions only reads), so aliasing
	// those resources into request.object/request.oldObject is safe; see
	// BuildNormalizedRequestMapFromResources' aliasing contract.
	requestMapFn := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildNormalizedRequestMapFromResources(&request.Request, object, oldObject)
	})

	return e.provider.MatchesMutateExisting(ctx, attr, &request.Request, namespace, requestMapFn)
}
