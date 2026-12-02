package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

var (
	errNilPolicy         = errors.New("generating policy is nil")
	errNilCompiledPolicy = errors.New("compiled generating policy is nil")
)

type Engine interface {
	Handle(ctx context.Context, request engine.EngineRequest, policy Policy, cacheRestore bool) (EngineResponse, error)
}

type engineImpl struct {
	nsResolver engine.NamespaceResolver
	matcher    matching.Matcher
}

func NewEngine(nsResolver engine.NamespaceResolver, matcher matching.Matcher) Engine {
	return &engineImpl{
		nsResolver: nsResolver,
		matcher:    matcher,
	}
}

// Handle evaluates a generating policy against the trigger in the provided request.
func (e *engineImpl) Handle(ctx context.Context, request engine.EngineRequest, policy Policy, cacheRestore bool) (EngineResponse, error) {
	var response EngineResponse
	// load objects
	object, oldObject, err := admissionutils.ExtractResources(nil, request.Request)
	if err != nil {
		return response, err
	}
	response.Trigger = &object
	if response.Trigger.Object == nil {
		response.Trigger = &oldObject
	}
	// default dry run
	dryRun := false
	if request.Request.DryRun != nil {
		dryRun = *request.Request.DryRun
	}
	ns := request.Request.Namespace
	if ns == "" && response.Trigger != nil {
		ns = response.Trigger.GetNamespace()
	}
	// create admission attributes
	attr := admission.NewAttributesRecord(
		&object,
		&oldObject,
		schema.GroupVersionKind(request.Request.Kind),
		ns,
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
	if ns != "" {
		namespace = e.nsResolver(ns)
	}

	startTime := time.Now()
	// Handle is the request scope for a generate, so establish the budget here if the
	// caller has not already -- EnsureBackground reuses an existing one, so a budget from
	// an outer scope still totals across the whole call chain. Without this a generating
	// policy is bounded per expression but its expressions never total against a ceiling.
	genCtx, releaseBudget := requestbudget.EnsureBackground(ctx)
	defer releaseBudget()
	var triggerUID string
	if response.Trigger != nil {
		triggerUID = string(response.Trigger.GetUID())
	}
	genReresponse := e.generate(genCtx, policy, attr, &request.Request, namespace, request.Context, triggerUID, cacheRestore)
	if genReresponse.Result != nil {
		genReresponse.Result = ptr.To(genReresponse.Result.WithStats(engineapi.NewExecutionStats(startTime, time.Now())))
	}
	response.Policies = append(
		response.Policies,
		genReresponse,
	)
	return response, nil
}

func (e *engineImpl) generate(
	ctx context.Context,
	policy Policy,
	attr admission.Attributes,
	request *admissionv1.AdmissionRequest,
	namespace runtime.Object,
	context libs.Context,
	triggerUID string,
	cacheRestore bool,
) GeneratingPolicyResponse {
	response := GeneratingPolicyResponse{
		Policy: policy.Policy,
	}
	if policy.Policy == nil {
		response.Result = engineapi.RuleError("", engineapi.Generation, "policy is not provided", errNilPolicy, nil)
		return response
	}
	spec := policy.Policy.GetSpec()
	tracing := policy.CompiledPolicy != nil && policy.CompiledPolicy.Tracing()
	var scope trace.ScopeTrace
	// withTrace attaches d, with the scope and the policy/resource header filled in, to the
	// response. A no-op when the policy was not compiled for tracing.
	withTrace := func(d *trace.Decision) {
		if !tracing || d == nil {
			return
		}
		d.Scope = scope
		d.PolicyName = policy.Policy.GetName()
		d.PolicyKind = policy.Policy.GetKind()
		if d.PolicyKind == "" {
			d.PolicyKind = "GeneratingPolicy"
		}
		trigger, _ := attr.GetObject().(*unstructured.Unstructured)
		if trigger == nil || len(trigger.Object) == 0 {
			trigger, _ = attr.GetOldObject().(*unstructured.Unstructured)
		}
		if trigger != nil {
			d.ResourceKind = trigger.GetKind()
			d.ResourceName = trigger.GetName()
			d.ResourceNamespace = trigger.GetNamespace()
		}
		response.Trace = d
	}
	errored := func(err error) *trace.Decision {
		return &trace.Decision{Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: err.Error()}}
	}
	if e.matcher != nil {
		matchAttr := attr
		if attr.GetOperation() == admission.Update {
			// On update, webhook objectSelector matches both Object and OldObject so the API
			// server still notifies Kyverno when labels stop matching. Policy evaluation must
			// check matchConstraints against the current object only so stale synchronized
			// downstreams are deleted.
			matchAttr = admission.NewAttributesRecord(
				attr.GetObject(),
				nil,
				attr.GetKind(),
				attr.GetNamespace(),
				attr.GetName(),
				attr.GetResource(),
				attr.GetSubresource(),
				attr.GetOperation(),
				attr.GetOperationOptions(),
				attr.IsDryRun(),
				attr.GetUserInfo(),
			)
		}
		matches, err := e.matchPolicy(spec.MatchConstraints, matchAttr, namespace)
		if tracing {
			scope = trace.ScopeTrace{Applied: matches && err == nil, Reason: matching.Explain(spec.MatchConstraints, matchAttr, namespace, matches)}
		}
		if err != nil {
			response.Result = engineapi.RuleError(policy.Policy.GetName(), engineapi.Generation, "failed to execute matching", err, nil)
			scope.Reason = "failed to evaluate matchConstraints: " + err.Error()
			withTrace(errored(err))
			return response
		} else if !matches {
			withTrace(&trace.Decision{Verdict: trace.VerdictTrace{Status: trace.VerdictSkip, Message: "the policy does not apply to this resource"}})
			return response
		}
	} else {
		scope = trace.ScopeTrace{Applied: true, Reason: "evaluated without a matcher, so matchConstraints were not checked here"}
	}
	if policy.CompiledPolicy == nil {
		response.Result = engineapi.RuleError(policy.Policy.GetName(), engineapi.Generation, "policy has not been compiled", errNilCompiledPolicy, nil)
		return response
	}
	context.SetGenerateContext(policy.Policy.GetName(), policy.Policy.GetNamespace(), request.Name, attr.GetNamespace(), request.Kind.Version, request.Kind.Group, request.Kind.Kind, triggerUID, cacheRestore, policy.Policy.GetSpec().UseServerSideApply)
	result, err := policy.CompiledPolicy.Evaluate(ctx, attr, request, namespace, context)
	if err != nil {
		response.Result = engineapi.RuleError(policy.Policy.GetName(), engineapi.Generation, "failed to evaluate policy", err, nil)
		if result != nil {
			// Keep the error verdict and diagnostics, but do not lose resources
			// already written by the generator before evaluation failed.
			response.Result = response.Result.WithGeneratedResources(result.GeneratedResources)
		}
		if result != nil && result.Trace != nil {
			// Evaluate failed partway but kept what it traced
			withTrace(result.Trace)
		} else {
			withTrace(errored(err))
		}
		return response
	}
	if result == nil || result.Skipped {
		// policy did not match; with tracing on a skip still carries the match-condition trace
		if result != nil {
			withTrace(result.Trace)
		}
		return response
	}
	// Always surface audit annotations on successful evaluation, even if no resources were generated.
	// This aligns with other CEL policy types and allows users to track evaluation metadata
	// (e.g., reasons, context, or conditions that applied) regardless of generation outcome.
	if len(result.Exceptions) != 0 {
		exceptions := result.Exceptions
		genericpolex := make([]engineapi.GenericException, 0, len(exceptions))
		keys := make([]string, 0, len(exceptions))

		var (
			highestPriority int
			selectedIndex   int
		)
		for i, ex := range exceptions {
			key, err := cache.MetaNamespaceKeyFunc(ex)
			if err != nil {
				response.Result = engineapi.RuleError(
					"exception",
					engineapi.Generation,
					"failed to compute exception key",
					err,
					nil,
				)
				withTrace(errored(err))
				return response
			}
			keys = append(keys, key)
			genericpolex = append(genericpolex, engineapi.NewCELPolicyException(ex))

			// evaluate exception priority from label
			if val, ok := ex.GetLabels()[reportutils.LabelPolicyExceptionPriority]; ok {
				if p, err := strconv.Atoi(val); err == nil && p > highestPriority {
					highestPriority = p
					selectedIndex = i
				}
			}
		}
		// determine final result based on highest-priority exception
		selectedException := exceptions[selectedIndex]
		reportResult := selectedException.Spec.ReportResult

		joinedKeys := strings.Join(keys, ", ")
		msgPrefix := "rule is %s due to policy exception: " + joinedKeys
		switch reportResult {
		case string(engineapi.RuleStatusPass):
			response.Result = engineapi.RulePass("exception", engineapi.Generation,
				fmt.Sprintf(msgPrefix, "passed"), nil,
			).WithExceptions(genericpolex)
		default:
			response.Result = engineapi.RuleSkip("exception", engineapi.Generation,
				fmt.Sprintf(msgPrefix, "skipped"), nil,
			).WithExceptions(genericpolex)
		}
		if result.Trace != nil {
			// the verdict follows the rule reported above: the selected exception's reportResult
			// decides between pass and skip, and the rule's message names the exceptions
			if response.Result.Status() == engineapi.RuleStatusPass {
				result.Trace.Verdict.Status = trace.VerdictPass
			}
			result.Trace.Verdict.Message = response.Result.Message()
		}
		withTrace(result.Trace)
		return response
	}
	response.Result = engineapi.RulePass(policy.Policy.GetName(), engineapi.Generation, "policy evaluated successfully", result.AuditAnnotations).WithGeneratedResources(result.GeneratedResources)
	withTrace(result.Trace)
	return response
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
