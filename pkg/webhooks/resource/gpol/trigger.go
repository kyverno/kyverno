package gpol

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	celutils "github.com/kyverno/sdk/extensions/cel/utils"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
)

// admissionPlan is the UpdateRequest the admission handler should write for one
// generating policy. queue is false when the object is neither a trigger nor a
// trigger that just stopped matching.
type admissionPlan struct {
	queue            bool
	deleteDownstream bool
	synchronize      bool
}

// planGeneratingAdmission decides whether this admission is a trigger for policy.
//
// The webhook lets UPDATE and DELETE through for every resource of the kind so
// synchronize can delete downstream objects when a trigger stops matching
// (kyverno/kyverno#16832). resourceNames cannot be expressed on a webhook rule,
// and those match conditions are wrapped so they only apply to CREATE. Both
// checks happen here, before an UpdateRequest is written.
//
// A check that cannot be evaluated (a Kyverno-only CEL function, a namespace
// selector, a namespaceObject condition) does not exclude the request. The
// background engine still matches before it generates.
func planGeneratingAdmission(
	ctx context.Context,
	policy policiesv1beta1.GeneratingPolicyLike,
	request admissionv1.AdmissionRequest,
	object unstructured.Unstructured,
	oldObject unstructured.Unstructured,
) admissionPlan {
	spec := policy.GetSpec()
	if spec == nil {
		return admissionPlan{queue: true}
	}
	sync := spec.SynchronizationEnabled()
	constraints := policy.GetMatchConstraints()
	conditions := policy.GetMatchConditions()

	switch request.Operation {
	case admissionv1.Create:
		if triggerMatches(ctx, constraints, conditions, request, &object, &oldObject, matchLive) {
			return admissionPlan{queue: true}
		}
	case admissionv1.Update:
		if triggerMatches(ctx, constraints, conditions, request, &object, &oldObject, matchLive) {
			return admissionPlan{queue: true, synchronize: sync}
		}
		// The live object no longer matches. If the previous object did, synchronize
		// still has to delete the downstream resources it created for this trigger.
		if sync && triggerMatches(ctx, constraints, conditions, request, &oldObject, &oldObject, matchCleanup) {
			return admissionPlan{queue: true, synchronize: true}
		}
	case admissionv1.Delete:
		// Generate only when a rule lists DELETE and the engine's own DELETE
		// objects match. `*` matches DELETE at admission, but it is not a
		// generate-on-delete rule: synchronize still has to remove downstreams.
		// A listed DELETE that matches only after rebinding object to oldObject
		// is not a generate: the engine would evaluate the empty object and
		// leave downstreams in place.
		listedDelete := listsDelete(constraints)
		if listedDelete && triggerMatches(ctx, constraints, conditions, request, &object, &oldObject, matchDeleteGenerate) {
			return admissionPlan{queue: true}
		}
		if sync && triggerMatches(ctx, constraints, conditions, request, &oldObject, &oldObject, matchCleanup) {
			return admissionPlan{queue: true, deleteDownstream: true}
		}
		// A listed DELETE whose condition still errors must not hide a trigger.
		if listedDelete && triggerMatches(ctx, constraints, conditions, request, &object, &oldObject, matchLive) {
			return admissionPlan{queue: true}
		}
	default:
		if triggerMatches(ctx, constraints, conditions, request, &object, &oldObject, matchLive) {
			return admissionPlan{queue: true}
		}
	}
	return admissionPlan{}
}

// matchMode selects how strictly a candidate is treated as a generate trigger.
type matchMode struct {
	enforceOperation bool
	cleanup          bool
	retryEmptyObject bool
	failOpen         bool
}

var (
	// matchLive requires the listed operation and treats an evaluation error as a match.
	matchLive = matchMode{enforceOperation: true, retryEmptyObject: true, failOpen: true}
	// matchCleanup looks at the previous object and ignores the listed operation.
	matchCleanup = matchMode{cleanup: true, retryEmptyObject: true, failOpen: true}
	// matchDeleteGenerate requires a definite evaluation match on the engine
	// DELETE objects. Compile failures and namespaceObject conditions are skipped.
	matchDeleteGenerate = matchMode{enforceOperation: true}
)

// triggerMatches reports whether candidate is a resource this policy generates
// from. matchLive requires the listed operation. matchCleanup ignores that
// operation so a trigger deleted or updated out of its rule is still recognized.
func triggerMatches(
	ctx context.Context,
	constraints admissionregistrationv1.MatchResources,
	conditions []admissionregistrationv1.MatchCondition,
	request admissionv1.AdmissionRequest,
	candidate *unstructured.Unstructured,
	oldObject *unstructured.Unstructured,
	mode matchMode,
) bool {
	constraintObject := candidate
	if constraintObject == nil {
		constraintObject = &unstructured.Unstructured{}
	}
	constraintOld := oldObject
	if constraintOld == nil {
		constraintOld = &unstructured.Unstructured{}
	}
	matchConstraints := constraints
	if !mode.enforceOperation {
		matchConstraints = widenOperations(constraints, admissionregistrationv1.OperationType(request.Operation))
	}
	matched, err := constraintsMatch(&matchConstraints, request, constraintObject, constraintOld)
	if err != nil {
		// A matcher failure is not proof that the resource is not a trigger.
		matched = true
	}
	if !matched {
		return false
	}
	return conditionsMatch(ctx, conditions, request, candidate, oldObject, mode)
}

func listsDelete(constraints admissionregistrationv1.MatchResources) bool {
	for _, rule := range constraints.ResourceRules {
		if slices.Contains(rule.Operations, admissionregistrationv1.Delete) {
			return true
		}
	}
	return false
}

// widenOperations adds operation to include rules so a name and selector check
// still runs when synchronize observes an operation the policy did not list.
// Exclude rules stay as written: an UPDATE-only exclude must not hide DELETE
// cleanup for a resource that generated on CREATE.
func widenOperations(in admissionregistrationv1.MatchResources, operation admissionregistrationv1.OperationType) admissionregistrationv1.MatchResources {
	out := in.DeepCopy()
	widenRuleOperations(out.ResourceRules, operation)
	return *out
}

func widenRuleOperations(rules []admissionregistrationv1.NamedRuleWithOperations, operation admissionregistrationv1.OperationType) {
	for i := range rules {
		ops := rules[i].Operations
		if slices.Contains(ops, admissionregistrationv1.OperationAll) || slices.Contains(ops, operation) {
			continue
		}
		rules[i].Operations = append(append([]admissionregistrationv1.OperationType{}, ops...), operation)
	}
}

func constraintsMatch(
	constraints *admissionregistrationv1.MatchResources,
	request admissionv1.AdmissionRequest,
	object *unstructured.Unstructured,
	oldObject *unstructured.Unstructured,
) (bool, error) {
	// The admission handler does not have namespace objects. Leave namespace
	// selectors to the background engine instead of rejecting triggers whose
	// namespace labels are simply unknown here.
	if constraints != nil && constraints.NamespaceSelector != nil {
		copied := constraints.DeepCopy()
		copied.NamespaceSelector = nil
		constraints = copied
	}
	name := requestName(request, object, oldObject)
	namespace := requestNamespace(request, object, oldObject)
	attr := admission.NewAttributesRecord(
		object,
		oldObject,
		schema.GroupVersionKind(request.Kind),
		namespace,
		name,
		schema.GroupVersionResource(request.Resource),
		request.SubResource,
		admission.Operation(request.Operation),
		nil,
		false,
		admissionpolicy.NewUser(request.UserInfo),
	)
	return triggerMatcher.Match(&matching.MatchCriteria{Constraints: constraints}, attr, nil)
}

var triggerMatcher = matching.NewMatcher()

// conditionsMatch is false only when a match condition evaluates to false.
// A condition that cannot be compiled here, or that reads namespaceObject, is
// ignored so a Kyverno-only function or a missing namespace cannot hide a real
// trigger. Evaluation errors still follow mode.failOpen.
//
// On the cleanup path the admission operation is no longer the one that
// created the trigger. A condition that reads request is inconclusive there:
// request.operation == "CREATE" was true when the downstream resources were
// generated and is false on the delete that must remove them. A condition that
// compares object and oldObject is inconclusive for the same reason: cleanup
// binds both to the previous object.
func conditionsMatch(
	ctx context.Context,
	conditions []admissionregistrationv1.MatchCondition,
	request admissionv1.AdmissionRequest,
	object *unstructured.Unstructured,
	oldObject *unstructured.Unstructured,
	mode matchMode,
) bool {
	if len(conditions) == 0 {
		return true
	}
	activation, err := conditionActivation(request, object, oldObject)
	if err != nil {
		return mode.failOpen
	}
	// The worker outlives the HTTP request. Drop cancellation and keep the
	// request cost budget that admission already attached to ctx.
	evalCtx := context.WithoutCancel(ctx)
	for _, condition := range conditions {
		if mode.cleanup && (referencesRequest(condition.Expression) || referencesObjectChange(condition.Expression)) {
			continue
		}
		if referencesIdent(condition.Expression, compiler.NamespaceObjectKey) {
			// Admission has no namespace object. The worker resolves it before
			// it generates, so a namespace condition must not decide here.
			continue
		}
		program, ok := compileMatchCondition(condition.Expression)
		if !ok {
			// A Kyverno-only function cannot be compiled in this pre-filter.
			// Skipping it leaves the decision to the worker.
			continue
		}
		result, err := evalMatchCondition(evalCtx, program, activation)
		if err != nil && mode.retryEmptyObject && emptyObject(object) && !emptyObject(oldObject) {
			// DELETE leaves object empty, so object.metadata errors. The
			// generating engine sees that empty object and errors too. Rebind
			// object to the deleted resource so this pre-filter can still
			// exclude an unrelated delete instead of treating the error as a match.
			if retry, retryErr := conditionActivation(request, oldObject, oldObject); retryErr == nil {
				result, err = evalMatchCondition(evalCtx, program, retry)
			}
		}
		if err != nil {
			if !mode.failOpen {
				return false
			}
			continue
		}
		if !result {
			return false
		}
	}
	return true
}

func evalMatchCondition(ctx context.Context, program cel.Program, activation map[string]any) (bool, error) {
	out, _, err := program.ContextEval(ctx, activation)
	if err != nil {
		return false, err
	}
	return celutils.ConvertToNative[bool](out)
}

func conditionActivation(request admissionv1.AdmissionRequest, object, oldObject runtime.Object) (map[string]any, error) {
	unstructuredObject, _ := object.(*unstructured.Unstructured)
	unstructuredOld, _ := oldObject.(*unstructured.Unstructured)
	attr := admission.NewAttributesRecord(
		object,
		oldObject,
		schema.GroupVersionKind(request.Kind),
		requestNamespace(request, unstructuredObject, unstructuredOld),
		requestName(request, unstructuredObject, unstructuredOld),
		schema.GroupVersionResource(request.Resource),
		request.SubResource,
		admission.Operation(request.Operation),
		nil,
		false,
		admissionpolicy.NewUser(request.UserInfo),
	)
	activation, err := compiler.PrepareK8sActivation(attr, &request, nil, nil, compiler.BuildRawRequestMap)
	if err != nil {
		return nil, err
	}
	return activation.ToMap(), nil
}

func requestName(request admissionv1.AdmissionRequest, object, oldObject *unstructured.Unstructured) string {
	if request.Name != "" {
		return request.Name
	}
	if object != nil && object.GetName() != "" {
		return object.GetName()
	}
	if oldObject != nil {
		return oldObject.GetName()
	}
	return ""
}

func requestNamespace(request admissionv1.AdmissionRequest, object, oldObject *unstructured.Unstructured) string {
	if request.Namespace != "" {
		return request.Namespace
	}
	if object != nil && object.GetNamespace() != "" {
		return object.GetNamespace()
	}
	if oldObject != nil {
		return oldObject.GetNamespace()
	}
	return ""
}

func emptyObject(object *unstructured.Unstructured) bool {
	return object == nil || object.Object == nil
}

var (
	conditionEnvOnce sync.Once
	conditionEnv     *cel.Env
	errConditionEnv  error

	conditionPrograms sync.Mutex
	conditionCache    = map[string]compiledCondition{}
)

const maxConditionPrograms = 1024

type compiledCondition struct {
	program cel.Program
	ok      bool
}

func matchConditionEnv() (*cel.Env, error) {
	conditionEnvOnce.Do(func() {
		conditionEnv, errConditionEnv = compiler.NewEnv(append(
			compiler.DefaultEnvOptionsWithCompat(),
			cel.Variable(compiler.NamespaceObjectKey, cel.DynType),
			cel.Variable(compiler.ObjectKey, cel.DynType),
			cel.Variable(compiler.OldObjectKey, cel.DynType),
			cel.Variable(compiler.RequestKey, cel.DynType),
		)...)
	})
	return conditionEnv, errConditionEnv
}

// referencesRequest reports whether expression reads the admission request.
// An expression that cannot be parsed is treated as if it does, so cleanup
// does not drop a trigger on a condition this pre-filter cannot understand.
func referencesRequest(expression string) bool {
	return referencesIdent(expression, compiler.RequestKey)
}

// referencesObjectChange reports whether expression reads both object and
// oldObject. Cleanup binds both to the previous object, so that comparison
// cannot reconstruct the match that created the downstream resources.
func referencesObjectChange(expression string) bool {
	return referencesIdent(expression, compiler.ObjectKey) && referencesIdent(expression, compiler.OldObjectKey)
}

func referencesIdent(expression, ident string) bool {
	env, err := matchConditionEnv()
	if err != nil {
		return true
	}
	parsed, iss := env.Parse(expression)
	if iss != nil && iss.Err() != nil {
		return true
	}
	found := false
	celast.PreOrderVisit(parsed.NativeRep().Expr(), celast.NewExprVisitor(func(node celast.Expr) {
		if found || node == nil {
			return
		}
		if node.Kind() == celast.IdentKind && strings.TrimPrefix(node.AsIdent(), ".") == ident {
			// The parser keeps the leading dot of a root-qualified name such as .object.
			found = true
		}
	}))
	return found
}

func compileMatchCondition(expression string) (cel.Program, bool) {
	conditionPrograms.Lock()
	if cached, ok := conditionCache[expression]; ok {
		conditionPrograms.Unlock()
		return cached.program, cached.ok
	}
	conditionPrograms.Unlock()

	compiled := compiledCondition{}
	env, err := matchConditionEnv()
	if err == nil {
		program, errs := compiler.CompileMatchCondition(field.NewPath("spec").Child("matchConditions"), env, admissionregistrationv1.MatchCondition{
			Name:       "match",
			Expression: expression,
		})
		if len(errs) == 0 && program != nil {
			compiled = compiledCondition{program: program, ok: true}
		}
	}

	conditionPrograms.Lock()
	defer conditionPrograms.Unlock()
	if cached, ok := conditionCache[expression]; ok {
		return cached.program, cached.ok
	}
	if len(conditionCache) >= maxConditionPrograms {
		for key := range conditionCache {
			delete(conditionCache, key)
			break
		}
	}
	conditionCache[expression] = compiled
	return compiled.program, compiled.ok
}
