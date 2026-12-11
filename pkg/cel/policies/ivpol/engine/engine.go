package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/cel/autogen/extract"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/libs/imageverify"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	eval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	"github.com/kyverno/kyverno/pkg/logging"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type (
	EngineRequest  = engine.EngineRequest
	EngineResponse = engine.EngineResponse
	Predicate      = func(policiesv1beta1.ImageValidatingPolicyLike) bool
)

type Engine interface {
	HandleMutating(context.Context, EngineRequest, Predicate) (eval.ImageVerifyEngineResponse, []jsonpatch.JsonPatchOperation, error)
	HandleValidating(context.Context, EngineRequest, Predicate) (eval.ImageVerifyEngineResponse, error)
}

type NamespaceResolver = engine.NamespaceResolver

// newActivationBuilder constructs the ActivationBuilder for an admission review.
// Overridden in tests to verify memoized activation assembly behavior.
var newActivationBuilder = celcompiler.NewActivationBuilder

type engineImpl struct {
	provider        Provider
	nsResolver      NamespaceResolver
	matcher         matching.Matcher
	lister          corev1listers.SecretLister
	ivCache         imageverifycache.Client
	configuration   config.Configuration
	newImageContext func() (imagedataloader.ImageContext, error)
}

func NewEngine(
	provider Provider,
	nsResolver NamespaceResolver,
	matcher matching.Matcher,
	lister corev1listers.SecretLister,
	ivCache imageverifycache.Client,
	configuration config.Configuration,
) Engine {
	return &engineImpl{
		provider:      provider,
		nsResolver:    nsResolver,
		matcher:       matcher,
		lister:        lister,
		ivCache:       ivCache,
		configuration: configuration,
		newImageContext: func() (imagedataloader.ImageContext, error) {
			return imagedataloader.NewImageContext(lister, nil, nil)
		},
	}
}

func (e *engineImpl) HandleValidating(ctx context.Context, request EngineRequest, predicate Predicate) (eval.ImageVerifyEngineResponse, error) {
	// A shared CEL cost budget for every policy this call evaluates. Ensure is a no-op if
	// an outer scope already set one, so this only matters for an entry point that does
	// not go through the webhook handler or the reports scanner. Every other family does
	// this in its own engine; without it ivpol was the one asymmetric family.
	ctx, _ = requestbudget.Ensure(ctx)
	var response eval.ImageVerifyEngineResponse
	// fetch compiled policies
	policies, err := e.provider.Fetch(ctx)
	if err != nil {
		return response, err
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
	// default dry run
	dryRun := false
	if request.Request.DryRun != nil {
		dryRun = *request.Request.DryRun
	}
	// create admission attributes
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
	// resolve namespace
	var namespace runtime.Object
	if ns := request.Request.Namespace; ns != "" {
		namespace = e.nsResolver(ns)
	}
	// evaluate policies
	var relevant []Policy
	if predicate != nil {
		for _, policy := range policies {
			if !predicate(policy.Policy) {
				continue
			}
			relevant = append(relevant, policy)
		}
	} else {
		relevant = policies
	}
	responses, err := e.handleValidation(ctx, relevant, attr, &request.Request, namespace, request.Context)
	if err != nil {
		return response, err
	}
	response.Policies = append(response.Policies, responses...)
	return response, nil
}

// HandleMutating is the entry point for the ImageValidatingPolicy mutating
// admission webhook. Image verification (matching, signature/attestation
// checks, CEL validations) is a validation concern and is performed
// exclusively by HandleValidating. Running it here too would duplicate
// registry/attestor calls, and previously relied on an annotation to hand
// the outcome off to the validating webhook -- an outcome that a caller
// could forge and that would be trusted if the mutating webhook was ever
// skipped (see https://github.com/kyverno/kyverno/issues/16336).
//
// HandleMutating is therefore limited to true mutation responsibilities:
// for every policy with mutateDigest enabled (the default) that matches the
// request, it pins the tag of images matched by the policy's
// matchImageReferences to their resolved digest. No signature or
// attestation verification is performed here.
//
// Digest pinning is not best effort. A policy whose digests cannot be resolved
// yields an error result rather than an error return, so the remaining policies
// still contribute their patches, but that result is surfaced by the webhook
// handler and denies the request when the policy's validationActions include
// Deny. This mirrors ClusterPolicy, where a failing handleMutateDigest appends a
// RuleError that blocks the request under failurePolicy Fail
// (pkg/engine/internal/imageverifier.go). Failing open here would silently admit
// unpinned images, which is the very problem this handler exists to fix.
func (e *engineImpl) HandleMutating(ctx context.Context, request EngineRequest, predicate Predicate) (eval.ImageVerifyEngineResponse, []jsonpatch.JsonPatchOperation, error) {
	// A shared CEL cost budget for every policy this call evaluates. Ensure is a no-op if
	// an outer scope already set one, so this only matters for an entry point that does
	// not go through the webhook handler or the reports scanner. Every other family does
	// this in its own engine; without it ivpol was the one asymmetric family.
	ctx, _ = requestbudget.Ensure(ctx)
	var response eval.ImageVerifyEngineResponse
	// load objects
	object, oldObject, err := admissionutils.ExtractResources(nil, request.Request)
	if err != nil {
		return response, nil, err
	}
	response.Resource = &object
	if response.Resource.Object == nil {
		response.Resource = &oldObject
	}
	// fetch compiled policies
	policies, err := e.provider.Fetch(ctx)
	if err != nil {
		return response, nil, err
	}
	// default dry run
	dryRun := false
	if request.Request.DryRun != nil {
		dryRun = *request.Request.DryRun
	}
	// create admission attributes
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
	// resolve namespace
	var namespace runtime.Object
	if ns := request.Request.Namespace; ns != "" {
		namespace = e.nsResolver(ns)
	}
	// evaluate policies
	var relevant []Policy
	if predicate != nil {
		for _, policy := range policies {
			if !predicate(policy.Policy) {
				continue
			}
			relevant = append(relevant, policy)
		}
	} else {
		relevant = policies
	}
	patches, responses, err := e.handleMutation(ctx, relevant, attr, &request.Request, namespace, *response.Resource, request.Context)
	if err != nil {
		return response, nil, err
	}
	response.Policies = append(response.Policies, responses...)
	return response, patches, nil
}

// handleMutation applies image digest mutation for matching policies during admission review,
// reusing the shared activation builder across evaluations when supported by the compiled policy.
func (e *engineImpl) handleMutation(
	ctx context.Context,
	policies []Policy,
	attr admission.Attributes,
	request *admissionv1.AdmissionRequest,
	namespace runtime.Object,
	resource unstructured.Unstructured,
	libctx libs.Context,
) ([]jsonpatch.JsonPatchOperation, []eval.ImageVerifyPolicyResponse, error) {
	// leave remote and name options blank, each compiled policy will provide
	// its own credentials or the default global ones.
	ictx, err := e.newImageContext()
	if err != nil {
		return nil, nil, err
	}

	// Built at most once for the whole loop, lazily: matching happens per policy
	// inside the loop below (matchPolicy), before MutateDigest is ever called, so
	// a request whose policies all fail to match never pays this cost.
	requestMapFn := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildRawRequestMap(request)
	})
	activationBuilder := newActivationBuilder(attr, request, namespace, requestMapFn, celcompiler.BuildRawRequestMap)

	var patches []jsonpatch.JsonPatchOperation
	var responses []eval.ImageVerifyPolicyResponse
	seen := map[string]bool{}
	for _, ivpol := range policies {
		// apps and batch hold no pod templates other than the built-in controllers
		pinTemplates := ivpol.PinTemplates && (request.Resource.Group == "apps" || request.Resource.Group == "batch")
		if ivpol.ExtractionMode && !pinTemplates {
			// Digest-pinning mutation for extraction-mode targets would need
			// to write the patch back into the parent object at the
			// extracted template's path, not the top level - not
			// implemented yet. Skip rather than emit a patch at the wrong
			// location; HandleValidating still enforces the policy. Record an
			// explicit skip so the policy doesn't silently vanish from the
			// response as if mutation had run normally.
			responses = append(responses, eval.ImageVerifyPolicyResponse{
				Policy:     ivpol.Policy,
				Actions:    ivpol.Actions,
				Exceptions: ivpol.Exceptions,
				Result:     *engineapi.RuleSkip("mutateDigest", engineapi.ImageVerify, "digest-pinning mutation is not supported for extraction-mode targets", nil),
			})
			continue
		}
		validationCfg := ivpol.Policy.GetSpec().ValidationConfigurations
		if validationCfg.MutateDigest != nil && !*validationCfg.MutateDigest {
			continue
		}
		matches, err := e.matchPolicy(ivpol, attr, namespace)
		if err != nil {
			return nil, nil, err
		}
		if !matches {
			continue
		}
		// digest mutation performs no verification, so it takes no part in the
		// request-scoped verification results
		compiled := ivpol.CompiledPolicy
		if compiled == nil {
			responses = append(responses, eval.ImageVerifyPolicyResponse{
				Policy:     ivpol.Policy,
				Actions:    ivpol.Actions,
				Exceptions: ivpol.Exceptions,
				Result:     *engineapi.RuleError("mutateDigest", engineapi.ImageVerify, "failed to update digest", ivpol.compilationError(), nil),
			})
			continue
		}
		var polPatches []jsonpatch.JsonPatchOperation
		if pinTemplates {
			polPatches, err = e.mutateExtractedIv(ctx, compiled, ictx, attr, request, namespace, resource, libctx)
		} else if aware, ok := compiled.(eval.ActivationAwareCompiledPolicy); ok {
			polPatches, err = aware.MutateDigestWithActivation(ctx, ictx, nil, nil, attr, request, namespace, resource, activationBuilder, requestMapFn, e.configuration, libctx)
		} else {
			polPatches, err = compiled.MutateDigest(ctx, ictx, nil, nil, attr, request, namespace, resource, requestMapFn, e.configuration, libctx)
		}
		if err != nil {
			// Record the failure as a policy result and carry on with the remaining
			// policies rather than returning an error, which would abandon their
			// patches and deny with an unattributed message. This mirrors
			// ClusterPolicy, where a failing handleMutateDigest appends a RuleError
			// and continues (pkg/engine/internal/imageverifier.go). The webhook
			// handler turns this result into a denial when the policy's
			// validationActions include Deny.
			logging.WithName("ivpol/mutateDigest").Error(err, "failed to update digest",
				"policy", ivpol.Policy.GetName())
			responses = append(responses, eval.ImageVerifyPolicyResponse{
				Policy:     ivpol.Policy,
				Actions:    ivpol.Actions,
				Exceptions: ivpol.Exceptions,
				Result:     *engineapi.RuleError("mutateDigest", engineapi.ImageVerify, "failed to update digest", err, nil),
			})
			// deliberately no continue: MutateDigest resolves each image on its own, so
			// the images it did pin keep their patch even though another one failed
		}
		for _, p := range polPatches {
			if seen[p.Path] {
				continue
			}
			seen[p.Path] = true
			patches = append(patches, p)
		}
	}
	return patches, responses, nil
}

// mutateExtractedIv pins digests the way evaluateExtractedIv validates: the match conditions see
// the Pod synthesized from each pod template and the exceptions see the workload. Patches are
// moved back under the template's path.
func (e *engineImpl) mutateExtractedIv(
	ctx context.Context,
	compiled eval.CompiledPolicy,
	imgCtx imagedataloader.ImageContext,
	attr admission.Attributes,
	request *admissionv1.AdmissionRequest,
	namespace runtime.Object,
	resource unstructured.Unstructured,
	libctx libs.Context,
) ([]jsonpatch.JsonPatchOperation, error) {
	oldObj, _ := attr.GetOldObject().(*unstructured.Unstructured)
	oldByPath := map[string]extract.Extracted{}
	if oldObj != nil {
		for _, t := range extract.ExtractPodTemplates(oldObj.Object) {
			oldByPath[t.Path] = t
		}
	}
	workloadRequest := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildRawRequestMap(request)
	})
	var patches []jsonpatch.JsonPatchOperation
	var errs []error
	for _, tpl := range extract.ExtractPodTemplates(resource.Object) {
		var oldTpl *extract.Extracted
		if o, ok := oldByPath[tpl.Path]; ok {
			oldTpl = &o
		}
		synthAttr := extract.SynthesizePodAttributes(&tpl, oldTpl, attr)
		pod, ok := synthAttr.GetObject().(*unstructured.Unstructured)
		if !ok {
			continue
		}
		tplCtx := celcompiler.WithExceptionTarget(ctx, extract.ExceptionTarget(&tpl, oldTpl, &resource, oldObj, workloadRequest))
		podPatches, err := compiled.MutateDigest(tplCtx, imgCtx, nil, nil, synthAttr, extract.SynthesizePodAdmissionRequest(request, synthAttr), namespace, *pod, nil, e.configuration, libctx)
		if err != nil {
			errs = append(errs, err)
		}
		// built-in controllers have no list on the way to their template, so the path is dotted
		prefix := "/" + strings.ReplaceAll(tpl.Path, ".", "/")
		for _, p := range podPatches {
			p.Path = prefix + p.Path
			patches = append(patches, p)
		}
	}
	return patches, errors.Join(errs...)
}

// evaluateExtractedIv mirrors vpol's evaluateExtracted: instead of evaluating
// compiled against the real admitted object (a custom workload CRD, whose
// shape the policy's Pod-targeted rule knows nothing about), it extracts
// every pod-template-shaped subtree, synthesizes a Pod from each, and
// evaluates the same unmodified compiled policy against each synthesized Pod
// in turn. Any failing/erroring template denies the whole request; a
// resource with no discoverable pod template is an explicit error rather
// than a silent pass.
func (e *engineImpl) evaluateExtractedIv(
	ctx context.Context,
	compiled eval.CompiledPolicy,
	imgCtx imagedataloader.ImageContext,
	cache imageverifycache.Client,
	results *imageverify.ImageVerificationResults,
	attr admission.Attributes,
	request interface{},
	namespace runtime.Object,
	libctx libs.Context,
) (*eval.EvaluationResult, error) {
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
		return &eval.EvaluationResult{Error: fmt.Errorf("extraction mode: expected an unstructured object, got %T", attr.GetObject())}, nil
	}
	templates := extract.ExtractPodTemplates(source.Object)
	if len(templates) == 0 {
		return &eval.EvaluationResult{Error: fmt.Errorf("extraction mode: no pod template found in %s/%s", source.GetAPIVersion(), source.GetKind())}, nil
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
	var (
		last             *eval.EvaluationResult
		allExceptions    []*policiesv1beta1.PolicyException
		allMatchedImages []string
		// lastSkipped and lastExempt keep, with tracing on, the trace of the latest template a
		// match condition skipped or an exception exempted, so it is not lost if no template is
		// evaluated
		lastSkipped, lastExempt *eval.EvaluationResult
	)
	originalRequest, _ := request.(*admissionv1.AdmissionRequest)
	// exceptions match the workload's own admission request, not the synthesized Pod's; built
	// at most once, and only if an exception is evaluated
	workloadRequest := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildRawRequestMap(originalRequest)
	})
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
		synthRequest := extract.SynthesizePodAdmissionRequest(originalRequest, synthAttr)
		// The policy evaluates the synthesized Pod, but its exceptions keep
		// matching the workload, as they do for the built-in pod controllers.
		tplCtx := celcompiler.WithExceptionTarget(ctx, extract.ExceptionTarget(newTpl, oldTpl, newObj, oldObj, workloadRequest))
		// nil requestMapFn: the synthesized request embeds a different
		// object/oldObject than the outer hoisted map, so it must be rebuilt from
		// scratch for each synthetic Pod (see prepareK8sData's nil-fallback). This
		// is still exactly one build per template -- Evaluate calls prepareK8sData
		// once per call -- not one per (matchConditions + exceptions) as it would
		// be if match still assembled its own data.
		result, err := compiled.Evaluate(tplCtx, imgCtx, cache, results, synthAttr, synthRequest, namespace, true, nil, libctx)
		if err != nil {
			err = fmt.Errorf("pod template at %s: %w", tpl.Path, err)
			// result is nil here unless tracing is on, in which case it carries what was traced
			// before the failure; pass it up with the error, labelled with the template path
			if result != nil && result.Trace != nil {
				result.Trace.Verdict.Message = err.Error()
			}
			return result, err
		}
		if result == nil || result.Skipped {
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
			lastExempt = result
			continue
		}
		allMatchedImages = append(allMatchedImages, result.MatchedImages...)
		if result.Error != nil || !result.Result {
			if result.Message != "" {
				result.Message = fmt.Sprintf("%s (pod template at %s)", result.Message, tpl.Path)
			}
			if result.Error != nil {
				result.Error = fmt.Errorf("%w (pod template at %s)", result.Error, tpl.Path)
			}
			if result.Trace != nil {
				if result.Error != nil {
					result.Trace.Verdict.Message = result.Error.Error()
				} else {
					result.Trace.Verdict.Message = result.Message
				}
			}
			result.MatchedImages = allMatchedImages
			return result, nil
		}
		last = result
	}
	// No template failed. An exempted template outranks a passing one: the
	// workload is only admitted because of the exception, so it must still be
	// reported, the same as when the exempted template is the only one.
	// MatchedImages holds the images of the templates that passed, so required
	// is still enforced for them.
	if len(allExceptions) > 0 {
		exempt := &eval.EvaluationResult{Exceptions: allExceptions, MatchedImages: allMatchedImages}
		if lastExempt != nil {
			exempt.Trace = lastExempt.Trace
		}
		return exempt, nil
	}
	if last == nil {
		if lastSkipped != nil {
			return lastSkipped, nil
		}
		return nil, nil
	}
	last.MatchedImages = allMatchedImages
	return last, nil
}

func (e *engineImpl) matchPolicy(policy Policy, attr admission.Attributes, namespace runtime.Object) (bool, error) {
	match := func(constraints *admissionregistrationv1.MatchResources) (bool, error) {
		criteria := matching.MatchCriteria{Constraints: constraints}
		matches, err := e.matcher.Match(&criteria, attr, namespace)
		if err != nil {
			return false, err
		}
		return matches, nil
	}
	// match against main policy constraints
	matches, err := match(policy.Policy.GetSpec().MatchConstraints)
	if err != nil {
		return false, err
	}
	if matches {
		return true, nil
	}
	return false, nil
}

func (e *engineImpl) handleValidation(
	ctx context.Context,
	policies []Policy,
	attr admission.Attributes,
	request *admissionv1.AdmissionRequest,
	namespace runtime.Object,
	libctx libs.Context,
) ([]eval.ImageVerifyPolicyResponse, error) {
	responses, filteredPolicies, scopes := e.filterPolicies(policies, attr, namespace, false)
	var err error
	responses, err = e.evaluatePolicies(ctx, filteredPolicies, attr, request, namespace, libctx, responses, scopes)
	if err != nil {
		return nil, err
	}
	out := make([]eval.ImageVerifyPolicyResponse, 0, len(responses))
	for _, pol := range policies {
		key := policyKey(pol.Policy)
		if resp, ok := responses[key]; ok {
			delete(responses, key)
			out = append(out, resp)
		}
	}
	return out, nil
}

func (e *engineImpl) filterPolicies(
	policies []Policy,
	attr admission.Attributes,
	namespace runtime.Object,
	includeUnmatched bool,
) (map[string]eval.ImageVerifyPolicyResponse, []Policy, []trace.ScopeTrace) {
	results := make(map[string]eval.ImageVerifyPolicyResponse, len(policies))
	filtered := make([]Policy, 0, len(policies))
	// scopes is index-aligned with filtered: why each policy that is evaluated applied. It is
	// kept per policy, not per name, because a policy's autogen variants share its name.
	scopes := make([]trace.ScopeTrace, 0, len(policies))
	if e.matcher == nil {
		for range policies {
			scopes = append(scopes, trace.ScopeTrace{Applied: true, Reason: "evaluated without a matcher, so matchConstraints were not checked here"})
		}
		return results, policies, scopes
	}
	for _, pol := range policies {
		matches, err := e.matchPolicy(pol, attr, namespace)
		response := eval.ImageVerifyPolicyResponse{
			Policy:     pol.Policy,
			Actions:    pol.Actions,
			Exceptions: pol.Exceptions,
		}
		traced := tracing(pol)
		var scope trace.ScopeTrace
		if traced {
			scope = trace.ScopeTrace{Applied: matches && err == nil, Reason: matching.Explain(pol.Policy.GetSpec().MatchConstraints, attr, namespace, matches)}
		}
		key := policyKey(pol.Policy)
		if err != nil {
			response.Result = *engineapi.RuleError("match", engineapi.ImageVerify, "failed to execute matching", err, nil)
			if traced {
				response.Trace = withTraceHeader(&trace.Decision{
					Scope:   trace.ScopeTrace{Reason: "failed to evaluate matchConstraints: " + err.Error()},
					Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: err.Error()},
				}, pol, attr)
			}
			results[key] = response
			continue
		}
		if matches {
			filtered = append(filtered, pol)
			scopes = append(scopes, scope)
			continue
		}
		if includeUnmatched {
			results[key] = response
		} else if traced {
			// a traced policy that did not apply is kept, with an empty Result, for its trace. Its
			// autogen variants share its name and come after it, so keep the first: the policy as
			// written, not a generated variant; an evaluated variant replaces it below.
			if _, seen := results[key]; !seen {
				response.Trace = withTraceHeader(&trace.Decision{
					Scope:   scope,
					Verdict: trace.VerdictTrace{Status: trace.VerdictSkip, Message: "the policy does not apply to this resource"},
				}, pol, attr)
				results[key] = response
			}
		}
	}
	return results, filtered, scopes
}

// tracing reports whether the policy was compiled with tracing on.
func tracing(pol Policy) bool {
	return pol.CompiledPolicy != nil && pol.CompiledPolicy.Tracing()
}

// withTraceHeader fills in the policy and resource the trace is about; the compiled policy cannot
// know them. A nil trace stays nil.
func withTraceHeader(d *trace.Decision, pol Policy, attr admission.Attributes) *trace.Decision {
	if d == nil {
		return nil
	}
	d.PolicyName = pol.Policy.GetName()
	d.PolicyKind = pol.Policy.GetKind()
	if d.PolicyKind == "" {
		d.PolicyKind = "ImageValidatingPolicy"
	}
	resource, _ := attr.GetObject().(*unstructured.Unstructured)
	if resource == nil || len(resource.Object) == 0 {
		resource, _ = attr.GetOldObject().(*unstructured.Unstructured)
	}
	if resource != nil {
		d.ResourceKind = resource.GetKind()
		d.ResourceName = resource.GetName()
		d.ResourceNamespace = resource.GetNamespace()
	}
	return d
}

// evaluatePolicies evaluates matching image validation policies concurrently against
// the admission request, sharing memoized Kubernetes activation data across non-extraction policies.
func (e *engineImpl) evaluatePolicies(
	ctx context.Context,
	policies []Policy,
	attr admission.Attributes,
	request *admissionv1.AdmissionRequest,
	namespace runtime.Object,
	libctx libs.Context,
	responses map[string]eval.ImageVerifyPolicyResponse,
	scopes []trace.ScopeTrace,
) (map[string]eval.ImageVerifyPolicyResponse, error) {
	// Built at most once for the whole evaluation: the thunk is only invoked
	// when a policy's Evaluate reaches prepareK8sData, and memoized so every
	// policy after the first reuses the same map.
	requestMapFn := sync.OnceValues(func() (map[string]any, error) {
		return celcompiler.BuildRawRequestMap(request)
	})
	activationBuilder := newActivationBuilder(attr, request, namespace, requestMapFn, celcompiler.BuildRawRequestMap)

	type evaluation struct {
		response      eval.ImageVerifyPolicyResponse
		compiled      eval.CompiledPolicy
		result        *eval.EvaluationResult
		verifications *imageverify.ImageVerificationResults
		err           error
		startTime     time.Time
	}

	results := make([]evaluation, len(policies))

	// Each policy gets its own image context. The context caches the fetched
	// image data and the verifiers mutate that data in place (for example
	// ImageData.AddVerifiedIntotoPayloads), so sharing one context across the
	// goroutines below would race on, and corrupt, the cached data when several
	// policies verify the same image. The contexts are built here, before
	// evaluation starts, so a construction failure is still returned as a
	// request-level error, which rejects the request, rather than being
	// downgraded to a per-policy result that a Warn or Audit policy would admit.
	// Credentials and name options are left blank; each compiled policy supplies
	// its own or the default global ones.
	imageContexts := make([]imagedataloader.ImageContext, len(policies))
	for i := range policies {
		ictx, err := e.newImageContext()
		if err != nil {
			return nil, err
		}
		imageContexts[i] = ictx
	}

	// Evaluate all already-compiled policies concurrently.
	//
	// Each policy gets its own result slot. Responses and pendingRequired are
	// processed sequentially below to preserve deterministic ordering and map
	// writes.
	var wg sync.WaitGroup

	for i, ivpol := range policies {
		results[i] = evaluation{
			response: eval.ImageVerifyPolicyResponse{
				Policy:     ivpol.Policy,
				Actions:    ivpol.Actions,
				Exceptions: ivpol.Exceptions,
			},
			compiled:      ivpol.CompiledPolicy,
			verifications: imageverify.NewImageVerificationResults(),
			startTime:     time.Now(),
		}

		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			ivpol := policies[i]
			evaluation := &results[i]

			// An unrecovered panic in this goroutine would terminate the whole
			// process, not just this request. Record it as this policy's
			// evaluation error instead, so it is reported like any other failure
			// to evaluate the policy and the other policies keep their results.
			defer func() {
				if r := recover(); r != nil {
					evaluation.err = fmt.Errorf("panic while evaluating policy: %v", r)
					logging.WithName("ivpol/evaluatePolicies").Error(evaluation.err, "recovered from a panic", "policy", ivpol.Policy.GetName(), "stack", string(debug.Stack()))
				}
			}()

			if evaluation.compiled == nil {
				evaluation.err = ivpol.compilationError()
				return
			}

			ictx := imageContexts[i]

			if ivpol.ExtractionMode {
				evaluation.result, evaluation.err = e.evaluateExtractedIv(ctx, evaluation.compiled, ictx, e.ivCache, evaluation.verifications, attr, request, namespace, libctx)
			} else if aware, ok := evaluation.compiled.(eval.ActivationAwareCompiledPolicy); ok {
				evaluation.result, evaluation.err = aware.EvaluateWithActivation(ctx, ictx, e.ivCache, evaluation.verifications, attr, request, namespace, true, activationBuilder, requestMapFn, libctx)
			} else {
				evaluation.result, evaluation.err = evaluation.compiled.Evaluate(ctx, ictx, e.ivCache, evaluation.verifications, attr, request, namespace, true, requestMapFn, libctx)
			}
		}(i)
	}
	wg.Wait()

	// Process results sequentially so response ordering and map writes remain
	// deterministic, and required enforcement happens only after every policy
	// has contributed its verification evidence.
	type passingVerification struct {
		key          string
		contribution imageverify.VerificationContribution
	}
	var pendingRequired []pendingRequiredCheck
	var passing []passingVerification
	for i, ivpol := range policies {
		evaluation := results[i]
		response := evaluation.response
		startTime := evaluation.startTime
		traced := tracing(ivpol)
		// attach puts the evaluation's trace, with its scope and header, on the response
		attach := func(d *trace.Decision) {
			if !traced || d == nil {
				return
			}
			if i < len(scopes) {
				d.Scope = scopes[i]
			}
			response.Trace = withTraceHeader(d, ivpol, attr)
		}

		key := policyKey(ivpol.Policy)
		if evaluation.err != nil {
			response.Result = *engineapi.RuleError("evaluation", engineapi.ImageVerify, "failed to evaluate policy", evaluation.err, nil)
			response.Result = response.Result.WithStats(engineapi.NewExecutionStats(startTime, time.Now()))
			if evaluation.result != nil && evaluation.result.Trace != nil {
				// Evaluate failed partway but kept what it traced
				attach(evaluation.result.Trace)
			} else {
				attach(&trace.Decision{Verdict: trace.VerdictTrace{Status: trace.VerdictError, Message: evaluation.err.Error()}})
			}
			storeResponse(responses, key, response)
			continue
		}
		result := evaluation.result
		if result == nil {
			continue
		}
		if result.Skipped {
			// only returned with tracing on: a match condition excluded the resource. It has no
			// Result, exactly like the nil case, and is kept only for its trace.
			attach(result.Trace)
			storeResponse(responses, key, response)
			continue
		}
		if len(result.Exceptions) > 0 {
			exceptions := make([]engineapi.GenericException, 0, len(result.Exceptions))
			var keys []string
			for i := range result.Exceptions {
				exKey, err := cache.MetaNamespaceKeyFunc(result.Exceptions[i])
				if err != nil {
					response.Result = *engineapi.RuleError("exception", engineapi.ImageVerify, "failed to compute exception key", err, nil)
					continue
				}
				keys = append(keys, exKey)
				exceptions = append(exceptions, engineapi.NewCELPolicyException(result.Exceptions[i]))
			}
			if response.Result.Name() == "" {
				response.Result = *engineapi.RuleSkip("exception", engineapi.ImageVerify, "rule is skipped due to policy exception: "+strings.Join(keys, ", "), nil).WithExceptions(exceptions)
				// extraction mode only: the images of the pod templates that were evaluated
				// and passed, next to the exempted ones. The exception does not cover them,
				// so required still applies to them.
				if len(result.MatchedImages) > 0 {
					pendingRequired = append(pendingRequired, pendingRequiredCheck{
						key:              key,
						name:             ivpol.Policy.GetName(),
						compiled:         evaluation.compiled,
						images:           result.MatchedImages,
						auditAnnotations: result.AuditAnnotations,
						startTime:        startTime,
						partlyExempted:   true,
					})
				}
			}
			if result.Trace != nil {
				// the verdict follows the rule reported above
				result.Trace.Verdict = trace.VerdictTrace{Status: trace.VerdictSkip, Message: response.Result.Message()}
				if response.Result.Status() == engineapi.RuleStatusError {
					result.Trace.Verdict.Status = trace.VerdictError
				}
			}
		} else {
			ruleName := ivpol.Policy.GetName()
			if result.Error != nil {
				response.Result = *engineapi.RuleError(ruleName, engineapi.ImageVerify, "error", result.Error, nil)
			} else if result.Result {
				response.Result = *engineapi.RulePass(ruleName, engineapi.ImageVerify, "success", result.AuditAnnotations)
				ns := ivpol.Policy.GetNamespace()
				enforcing := imageverify.IsEnforcingPolicy(ivpol.Actions, ivpol.Policy)
				passing = append(passing, passingVerification{
					key: key,
					contribution: imageverify.VerificationContribution{
						Namespace: ns,
						Enforcing: enforcing,
						Results:   evaluation.verifications,
					},
				})
				pendingRequired = append(pendingRequired, pendingRequiredCheck{
					key:              key,
					name:             ruleName,
					namespace:        ns,
					enforcing:        enforcing,
					compiled:         evaluation.compiled,
					images:           result.MatchedImages,
					verifications:    evaluation.verifications,
					auditAnnotations: result.AuditAnnotations,
					startTime:        startTime,
				})
			} else {
				response.Result = *engineapi.RuleFail(ruleName, engineapi.ImageVerify, result.Message, result.AuditAnnotations)
			}
		}
		attach(result.Trace)
		response.Result = response.Result.WithStats(engineapi.NewExecutionStats(startTime, time.Now()))
		storeResponse(responses, key, response)
	}
	// Only policies whose final stored status is Pass (so an overlapping failing
	// autogen variant cannot mask a failure) may contribute verification evidence.
	contributions := make([]imageverify.VerificationContribution, 0, len(passing))
	for _, p := range passing {
		if resp, ok := responses[p.key]; ok && resp.Result.Status() == engineapi.RuleStatusPass {
			contributions = append(contributions, p.contribution)
		}
	}
	enforceRequired(pendingRequired, responses, contributions)
	return responses, nil
}

// pendingRequiredCheck defers a passing policy's required check until every
// policy in the request has contributed its verifications.
type pendingRequiredCheck struct {
	key              string
	name             string
	namespace        string
	enforcing        bool
	compiled         eval.CompiledPolicy
	images           []string
	verifications    *imageverify.ImageVerificationResults
	auditAnnotations map[string]string
	startTime        time.Time
	// partlyExempted is set when an exception exempted some pod templates but not the ones
	// these images come from, so the exception's skip must not shield them from required
	partlyExempted bool
}

// enforceRequired turns a policy that passed its validations into a failure when
// one of the images it matched was never verified by a passing policy in scope.
func enforceRequired(checks []pendingRequiredCheck, responses map[string]eval.ImageVerifyPolicyResponse, contributions []imageverify.VerificationContribution) {
	for _, check := range checks {
		response, ok := responses[check.key]
		if !ok || isFailure(response) || (response.Result.Status() == engineapi.RuleStatusSkip && !check.partlyExempted) {
			continue
		}
		visible := imageverify.VisibleVerifications(check.verifications, contributions, check.namespace, check.enforcing)
		err := check.compiled.EnforceRequired(check.images, visible)
		if err == nil {
			continue
		}
		result := *engineapi.RuleFail(check.name, engineapi.ImageVerify, err.Error(), check.auditAnnotations)
		response.Result = result.WithStats(engineapi.NewExecutionStats(check.startTime, time.Now()))
		if response.Trace != nil {
			// the validations passed, then required turned the result into a failure; no single
			// expression decided that, so the verdict carries only the message
			response.Trace.Verdict = trace.VerdictTrace{
				Status:  trace.VerdictFail,
				Message: "every validation passed, but validationConfigurations.required failed: " + err.Error(),
			}
		}
		responses[check.key] = response
	}
}

func policyKey(p policiesv1beta1.ImageValidatingPolicyLike) string {
	return celpolicies.PolicyKey(p)
}

func isFailure(resp eval.ImageVerifyPolicyResponse) bool {
	status := resp.Result.Status()
	return status == engineapi.RuleStatusFail || status == engineapi.RuleStatusError
}

func storeResponse(responses map[string]eval.ImageVerifyPolicyResponse, key string, resp eval.ImageVerifyPolicyResponse) {
	if existing, exists := responses[key]; !exists || shouldReplaceResponse(existing, resp) {
		responses[key] = resp
	}
}

func responseRank(resp eval.ImageVerifyPolicyResponse) int {
	if resp.Result.Name() == "" {
		return 0
	}
	switch resp.Result.Status() {
	case engineapi.RuleStatusSkip:
		return 1
	case engineapi.RuleStatusPass:
		return 2
	case engineapi.RuleStatusFail, engineapi.RuleStatusError:
		return 3
	default:
		return 0
	}
}

// shouldReplaceResponse determines whether a subsequent evaluation response for the same
// policy (e.g. overlapping autogen variants) should replace an existing response.
// Rankings follow empty (0) < skip (1) < pass (2) < fail/error (3), ensuring failures
// are never masked and pass takes precedence over skip.
func shouldReplaceResponse(existing, candidate eval.ImageVerifyPolicyResponse) bool {
	return responseRank(candidate) >= responseRank(existing)
}
