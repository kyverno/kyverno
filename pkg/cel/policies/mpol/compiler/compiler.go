package compiler

import (
	"fmt"
	"reflect"
	"strings"

	cel "github.com/google/cel-go/cel"
	celcommon "github.com/google/cel-go/common"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
	"github.com/google/cel-go/parser"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	compiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/libs/gzip"
	"github.com/kyverno/sdk/extensions/cel/libs/globalcontext"
	"github.com/kyverno/sdk/extensions/cel/libs/hash"
	"github.com/kyverno/sdk/extensions/cel/libs/http"
	"github.com/kyverno/sdk/extensions/cel/libs/image"
	"github.com/kyverno/sdk/extensions/cel/libs/imagedata"
	"github.com/kyverno/sdk/extensions/cel/libs/json"
	"github.com/kyverno/sdk/extensions/cel/libs/math"
	"github.com/kyverno/sdk/extensions/cel/libs/random"
	"github.com/kyverno/sdk/extensions/cel/libs/resource"
	"github.com/kyverno/sdk/extensions/cel/libs/time"
	"github.com/kyverno/sdk/extensions/cel/libs/transform"
	"github.com/kyverno/sdk/extensions/cel/libs/user"
	"github.com/kyverno/sdk/extensions/cel/libs/x509"
	"github.com/kyverno/sdk/extensions/cel/libs/yaml"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/version"
	apiservercel "k8s.io/apiserver/pkg/cel"
	"k8s.io/apiserver/pkg/cel/common"
	environment "k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/apiserver/pkg/cel/library"
	"k8s.io/apiserver/pkg/cel/mutation"
)

var (
	mpolCompilerVersion  = version.MajorMinor(2, 0)
	compileExtendedError = "mutating policy extended compiler " + mpolCompilerVersion.String() + " error: %s"
)

type Compiler interface {
	Compile(policy policiesv1beta1.MutatingPolicyLike, exceptions []*policiesv1beta1.PolicyException) (*Policy, field.ErrorList)
}

func NewCompiler() Compiler {
	return NewCompilerWithTrace(false)
}

// NewCompilerWithTrace is NewCompiler with decision tracing optionally turned on, for
// `kyverno apply --explain`. With trace true, match conditions, target match conditions,
// variables and mutations also get an explain-only tracking program and keep their AST (see
// compiler.TracedProgram), so a later evaluation can produce a trace. The webhook admission path
// must keep using NewCompiler; only offline callers (the CLI) should turn tracing on. Mirrors
// vpol's NewCompilerWithTrace (pkg/cel/policies/vpol/compiler/compiler.go).
func NewCompilerWithTrace(trace bool) Compiler {
	return &compilerImpl{trace: trace}
}

type compilerImpl struct{ trace bool }

func (c *compilerImpl) Compile(policy policiesv1beta1.MutatingPolicyLike, exceptions []*policiesv1beta1.PolicyException) (*Policy, field.ErrorList) {
	path := field.NewPath("spec")
	if policy == nil || (reflect.ValueOf(policy).Kind() == reflect.Pointer && reflect.ValueOf(policy).IsNil()) {
		return nil, field.ErrorList{field.Required(path, "policy is required")}
	}
	spec := policy.GetSpec()
	if spec == nil {
		return nil, field.ErrorList{field.Required(path, "spec is required")}
	}
	if spec.EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
		return c.compileForJSON(policy, exceptions)
	}
	return c.compileForKubernetes(policy, exceptions)
}

func (c *compilerImpl) compileForKubernetes(policy policiesv1beta1.MutatingPolicyLike, exceptions []*policiesv1beta1.PolicyException) (*Policy, field.ErrorList) {
	var allErrs field.ErrorList
	libCtx := libs.GetLibsCtx()

	// create a read/write env for evaluating mutations
	extendedCompiler, variablesProvider, err := newBaseMpolEnv(libCtx, policy.GetNamespace(), false)
	if err != nil {
		return nil, append(allErrs, field.InternalError(nil, fmt.Errorf(compileExtendedError, err)))
	}

	// create a read-only env for evaluating variables and match conditions. expressions
	// in either of those policy fields shouldn't be allowed to mutate external state
	roBase, _, err := newBaseMpolEnv(libCtx, policy.GetNamespace(), true)
	if err != nil {
		return nil, append(allErrs, field.InternalError(nil, fmt.Errorf(compileExtendedError, err)))
	}

	// we don't wanna have to compile variables twice (through the variables provider of
	// each env). create another read-only with the variables provider of the read/write env
	roEnv, err := compiler.NewWithVariablesProvider(roBase, variablesProvider)
	if err != nil {
		return nil, append(allErrs, field.InternalError(nil, fmt.Errorf(compileExtendedError, err)))
	}

	spec := policy.GetSpec()
	path := field.NewPath("spec")
	allErrs = append(allErrs, validateMAPCompatibleMatchConditions(spec)...)
	if len(allErrs) > 0 {
		return nil, allErrs
	}

	variables, tracedVariables, errs := compiler.CompileVariablesWithTrace(path.Child("variables"), roEnv, variablesProvider, c.trace, spec.Variables...)
	if errs != nil {
		if ro := compiler.ReadOnlyVariableErrors(path.Child("variables"), spec.Variables...); len(ro) > 0 {
			return nil, append(allErrs, ro...)
		}
		return nil, append(allErrs, errs...)
	}

	matchConditions := make([]cel.Program, 0, len(spec.MatchConditions))
	var tracedMatchConditions []compiler.TracedProgram
	{
		path := path.Child("matchConditions")
		programs, traced, errs := compiler.CompileMatchConditionsWithTrace(path, roEnv, c.trace, spec.MatchConditions...)
		if errs != nil {
			if ro := compiler.ReadOnlyMatchConditionErrors(path, spec.MatchConditions...); len(ro) > 0 {
				return nil, append(allErrs, ro...)
			}
			return nil, append(allErrs, errs...)
		}
		matchConditions = append(matchConditions, programs...)
		tracedMatchConditions = traced
	}

	var targetExpression cel.Program
	if expression := policy.GetTargetMatchConstraints().Expression; expression != "" {
		ast, issues := roEnv.Compile(expression)
		if err := issues.Err(); err != nil {
			if call := compiler.FindWriteCall(expression); call != "" {
				return nil, append(allErrs, compiler.WriteCallError(path.Child("targetMatchConstraints").Child("expression"), call))
			}
			return nil, append(allErrs, field.Invalid(path.Child("targetMatchConstraints").Child("expression"), expression, err.Error()))
		}
		if !ast.OutputType().IsExactType(types.NewMapType(types.StringType, types.AnyType)) {
			return nil, append(allErrs, field.Invalid(path.Child("targetMatchConstraints").Child("expression"), expression, "output type must be a map"))
		}
		targetExpression, err = compiler.NewProgram(roEnv, ast)
		if err != nil {
			return nil, append(allErrs, field.InternalError(path.Child("targetMatchConstraints").Child("expression"), err))
		}
	}

	targetMatchConditions := make([]cel.Program, 0, len(spec.TargetMatchConditions))
	var tracedTargetMatchConditions []compiler.TracedProgram
	{
		path := path.Child("targetMatchConditions")
		programs, traced, errs := compiler.CompileMatchConditionsWithTrace(path, roEnv, c.trace, spec.TargetMatchConditions...)
		if errs != nil {
			if ro := compiler.ReadOnlyMatchConditionErrors(path, spec.TargetMatchConditions...); len(ro) > 0 {
				return nil, append(allErrs, ro...)
			}
			return nil, append(allErrs, errs...)
		}
		targetMatchConditions = append(targetMatchConditions, programs...)
		tracedTargetMatchConditions = traced
	}

	// exceptions' match conditions
	compiledExceptions := make([]compiler.Exception, 0, len(exceptions))
	for _, polex := range exceptions {
		polexMatchConditions, errs := compiler.CompileMatchConditions(field.NewPath("spec").Child("matchConditions"), roEnv, polex.Spec.MatchConditions...)
		if errs != nil {
			return nil, append(allErrs, errs...)
		}
		compiledExceptions = append(compiledExceptions, compiler.Exception{
			Exception:       polex,
			MatchConditions: polexMatchConditions,
		})
	}

	auditAnnotations, errs := compiler.CompileAuditAnnotations(path.Child("auditAnnotations"), extendedCompiler, spec.AuditAnnotations...)
	if errs != nil {
		return nil, append(allErrs, errs...)
	}

	useServerSideApply := false
	if ec := spec.EvaluationConfiguration; ec != nil {
		useServerSideApply = ec.UseServerSideApply
	}

	var patchers []Patcher
	var tracedMutations []compiler.TracedProgram
	for i, m := range policy.GetSpec().Mutations {
		switch m.PatchType {
		case admissionregistrationv1alpha1.PatchTypeJSONPatch:
			if m.JSONPatch != nil {
				traced, errs := compiler.CompileMutationWithTrace(path.Child("mutations").Index(i).Child("jsonPatch"), extendedCompiler, m.JSONPatch.Expression, cel.ListType(jsonPatchType), c.trace)
				if errs != nil {
					return nil, append(allErrs, errs...)
				}
				patchers = append(patchers, newJSONPatcher(traced.Program))
				if c.trace {
					traced.Name = fmt.Sprintf("mutations[%d] (jsonPatch)", i)
					tracedMutations = append(tracedMutations, traced)
				}
			}
		case admissionregistrationv1alpha1.PatchTypeApplyConfiguration:
			if m.ApplyConfiguration != nil {
				traced, errs := compiler.CompileMutationWithTrace(path.Child("mutations").Index(i).Child("applyConfiguration"), extendedCompiler, m.ApplyConfiguration.Expression, applyConfigObjectType, c.trace)
				if errs != nil {
					return nil, append(allErrs, errs...)
				}
				patchers = append(patchers, newApplyConfigPatcher(traced.Program, useServerSideApply))
				if c.trace {
					traced.Name = fmt.Sprintf("mutations[%d] (applyConfiguration)", i)
					tracedMutations = append(tracedMutations, traced)
				}
			}
		}
	}

	return &Policy{
		independentVariables:        objectIndependentVariables(extendedCompiler, spec.Variables),
		matchConditions:             matchConditions,
		targetMatchConditions:       targetMatchConditions,
		targetExpression:            targetExpression,
		variables:                   variables,
		auditAnnotations:            auditAnnotations,
		exceptions:                  compiledExceptions,
		matchConstraints:            policy.GetSpec().MatchConstraints,
		patchers:                    patchers,
		trace:                       c.trace,
		tracedMatchConditions:       tracedMatchConditions,
		tracedTargetMatchConditions: tracedTargetMatchConditions,
		tracedVariables:             tracedVariables,
		tracedMutations:             tracedMutations,
	}, allErrs
}

func newBaseMpolEnv(libCtx libs.Context, namespace string, readOnly bool) (*cel.Env, *compiler.VariablesProvider, error) {
	baseOpts := compiler.DefaultEnvOptionsWithCompat()
	baseOpts = append(baseOpts,
		cel.Variable(compiler.NamespaceObjectKey, compiler.NamespaceType.CelType()),
		cel.Variable(compiler.ObjectKey, cel.DynType),
		cel.Variable(compiler.OldObjectKey, cel.DynType),
		cel.Variable(compiler.RequestKey, compiler.RequestType.CelType()),
		cel.Types(compiler.NamespaceType.CelType()),
		cel.Types(compiler.RequestType.CelType()),
		cel.Types(applyConfigObjectType),
		cel.Types(jsonPatchType),
		cel.Variable(compiler.VariablesKey, compiler.VariablesType),
	)

	base := environment.MustBaseEnvSet(mpolCompilerVersion)
	env, err := base.Env(environment.StoredExpressions)
	if err != nil {
		return nil, nil, err
	}

	variablesProvider := compiler.NewVariablesProvider(env.CELTypeProvider())
	declProvider := apiservercel.NewDeclTypeProvider(compiler.NamespaceType, compiler.RequestType)
	declOptions, err := declProvider.EnvOptions(variablesProvider)
	if err != nil {
		return nil, nil, err
	}

	baseOpts = append(baseOpts, declOptions...)
	baseOpts = append(baseOpts, common.ResolverEnvOption(&mutation.DynamicTypeResolver{}))

	libEnvOpts := []cel.EnvOption{
		ext.NativeTypes(reflect.TypeFor[libs.Exception](), ext.ParseStructTags(true)),
		cel.Variable(compiler.ExceptionsKey, types.NewObjectType("libs.Exception")),
		environment.UnversionedLib(library.JSONPatch), // the kubernetes jsonpatch library to enable escapeKey
		globalcontext.Lib(
			globalcontext.Context{ContextInterface: compiler.ConfineGlobalContext(libCtx, namespace)},
			globalcontext.Latest(),
		),
		resource.Lib(
			resource.Context{ContextInterface: libCtx},
			namespace,
			resource.Latest(),
			readOnly,
		),
		image.Lib(
			image.Latest(),
		),
		imagedata.Lib(
			imagedata.Context{ContextInterface: libCtx},
			imagedata.Latest(),
			nil, // this policy doesn't have a way to specify extra registry credentials, only the ivpol does.
		),
		hash.Lib(
			hash.Latest(),
		),
		math.Lib(
			math.Latest(),
		),
		json.Lib(
			&json.JsonImpl{},
			json.Latest(),
		),
		yaml.Lib(
			&yaml.YamlImpl{},
			yaml.Latest(),
		),
		random.Lib(
			random.Latest(),
		),
		x509.Lib(
			x509.Latest(),
		),
		time.Lib(
			time.Latest(),
		),
		transform.Lib(
			transform.Latest(),
		),
		gzip.Lib(
			gzip.Latest(), 0,
		),
		user.Lib(
			user.Latest(),
		),
		http.Lib(
			http.Context{ContextInterface: libs.NewMockAwareHTTPContext(compiler.NewLazyCELHTTPContext(namespace), libCtx.GetHTTPMocks())},
			http.Latest(),
			readOnly,
		),
	}

	// the custom types have to be registered after the decl options have been registered, because these are what allow
	// go struct type resolution
	// compiler.BaseEnvSet, not base.Extend: registers CostLib last, in this one Extend
	// call (see pkg/cel/compiler/env.go).
	extendedBase, err := compiler.BaseEnvSet(mpolCompilerVersion,
		environment.VersionedOptions{
			IntroducedVersion: mpolCompilerVersion,
			EnvOptions:        baseOpts,
		},
		// libraries
		environment.VersionedOptions{
			IntroducedVersion: mpolCompilerVersion,
			EnvOptions:        libEnvOpts,
		},
	)
	if err != nil {
		return nil, nil, err
	}

	extendedEnv, err := extendedBase.Env(environment.StoredExpressions)
	if err != nil {
		return nil, nil, err
	}
	return extendedEnv, variablesProvider, nil
}

func validateMAPCompatibleMatchConditions(spec *policiesv1beta1.MutatingPolicySpec) field.ErrorList {
	var errs field.ErrorList
	if spec == nil || !spec.GenerateMutatingAdmissionPolicyEnabled() || len(spec.MatchConditions) == 0 {
		return nil
	}

	for i := range spec.MatchConditions {
		condition := spec.MatchConditions[i]
		parsed, parseErrs := parser.Parse(celcommon.NewStringSource(condition.Expression, "matchCondition"))
		if parseErrs != nil && len(parseErrs.GetErrors()) > 0 {
			continue
		}
		if referencesVariables(parsed.Expr()) {
			errs = append(errs, field.Forbidden(
				field.NewPath("spec").Child("matchConditions").Index(i).Child("expression"),
				"variables cannot be referenced in matchConditions when spec.autogen.mutatingAdmissionPolicy.enabled is true; native MutatingAdmissionPolicy evaluates match conditions before variables, so inline the expression instead",
			))
		}
	}
	return errs
}

func referencesVariables(expr celast.Expr) bool {
	if expr == nil {
		return false
	}

	found := false
	celast.PreOrderVisit(expr, celast.NewExprVisitor(func(node celast.Expr) {
		if found || node == nil {
			return
		}
		// the parser keeps the leading dot of a root-qualified name such as .variables
		if node.Kind() == celast.IdentKind && strings.TrimPrefix(node.AsIdent(), ".") == "variables" {
			found = true
		}
	}))
	return found
}
