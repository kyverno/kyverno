package compiler

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/interpreter"
)

const orValueCompatFuncName = "__orValueCompat__"

// OrValueCompatEnvOptions returns the EnvOptions that restore cel-go v0.27 behaviour
// for orValue called on non-optional (concrete) LHS values while preserving standard
// CEL optional.orValue semantics:
//   - Static return types are preserved via parametric overload `(dyn, T) -> dyn` plus
//     post-order refinement in `orValueCompatValidator` (and re-checking enclosing parent
//     expressions when any non-root node is refined).
//   - Type compatibility is enforced for both optional and concrete non-dyn LHS types.
//   - Evaluation is lazy (short-circuiting) via `InterpretableV2`: `rhs` is only evaluated when
//     `lhs` is `optional.none()` or a non-resource error, matching `evalOptionalOrValue`.
//   - Resource errors (cost limit exceeded, guard refusal) on `lhs` are propagated rather
//     than absorbed into `rhs`.
//
// The returned slice intentionally keeps 2 elements (macro option + library option) for
// callers that index OrValueCompatEnvOptions()[0] and [1].
func OrValueCompatEnvOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Macros(cel.ReceiverMacro("orValue", 1, orValueCompatMacro)),
		cel.Lib(orValueCompatLib{}),
	}
}

// orValueCompatMacro rewrites x.orValue(y) -> __orValueCompat__(x, y) at parse time.
func orValueCompatMacro(eh cel.MacroExprFactory, target ast.Expr, args []ast.Expr) (ast.Expr, *cel.Error) {
	return eh.NewCall(orValueCompatFuncName, target, args[0]), nil
}

type orValueCompatLib struct{}

func (orValueCompatLib) LibraryName() string { return "kyverno.orValueCompat" }

func (orValueCompatLib) CompileOptions() []cel.EnvOption {
	t := cel.TypeParamType("T")
	return []cel.EnvOption{
		cel.Function(orValueCompatFuncName,
			// Return dyn during initial type-checking so null-typed fallbacks (e.g. `null`,
			// `true ? null : null`, or `[null]`) do not bind T to null_type/list(null_type)
			// and reject enclosing field selections before orValueCompatValidator refines the type.
			cel.Overload(orValueCompatFuncName+"_dyn_T",
				[]*cel.Type{cel.DynType, t},
				cel.DynType,
			),
		),
		cel.ASTValidators(orValueCompatValidator{}),
	}
}

func (orValueCompatLib) ProgramOptions() []cel.ProgramOption {
	return []cel.ProgramOption{
		cel.CustomDecoratorV2(orValueCompatDecorator),
	}
}

// orValueCompatValidator enforces type compatibility for both optional and concrete LHS
// expressions, refines node types in post-order so concrete LHS types are not erased
// when paired with a dynamic/null/type-param fallback, and re-checks enclosing parent
// expressions whenever a non-root node's static type is narrowed.
type orValueCompatValidator struct{}

func (orValueCompatValidator) Name() string { return "kyverno.orValueCompat.validator" }

func (orValueCompatValidator) Validate(env *cel.Env, _ cel.ValidatorConfig, a *ast.AST, iss *cel.Issues) {
	root := ast.NavigateAST(a)
	var nodes []ast.NavigableExpr
	collectOrValueCallsPostOrder(root, &nodes)
	if len(nodes) == 0 {
		return
	}

	refinedByID := make(map[int64]*types.Type)
	for _, node := range nodes {
		args := node.AsCall().Args()
		lhsType := a.GetType(args[0].ID())
		rhsType := a.GetType(args[1].ID())
		lhsInner := unwrapOptionalType(lhsType)
		if !compatibleOrValueTypes(lhsInner, rhsType) {
			iss.ReportErrorAtID(node.ID(), "found no matching overload for 'orValue' applied to '(%s, %s)'", lhsType, rhsType)
			continue
		}
		if refined := refineOrValueType(lhsInner, rhsType, args[0]); refined != nil {
			a.SetType(node.ID(), refined)
			refinedByID[node.ID()] = refined
		}
	}

	// Propagate whenever at least one non-root node was refined (a lone refined
	// root has no enclosing operators whose overload resolution depended on dyn).
	if len(refinedByID) > 1 || (len(refinedByID) == 1 && refinedByID[a.Expr().ID()] == nil) {
		propagateRefinedTypes(env, a, refinedByID, iss)
	}
}

// propagateRefinedTypes substitutes leaf-most refined __orValueCompat__ nodes with typed
// synthetic variables and re-runs type-checking so enclosing operators/calls see the
// narrowed concrete type instead of dyn (e.g. rejecting `optional.of("x").orValue(dyn) + 1`
// and resolving `!(request.?dryRun.orValue(dyn))` to bool).
func propagateRefinedTypes(env *cel.Env, a *ast.AST, refinedByID map[int64]*types.Type, iss *cel.Issues) {
	f := ast.NewExprFactory()
	substituted := make(map[int64]bool, len(refinedByID))
	rewritten, _ := cloneExprWithSubstitution(f, a.Expr(), refinedByID, substituted)
	if len(substituted) == 0 {
		return
	}

	extOpts := make([]cel.EnvOption, 0, len(substituted))
	for id := range substituted {
		extOpts = append(extOpts, cel.Variable(fmt.Sprintf("__orVal_%d", id), refinedByID[id]))
	}
	recheckEnv, err := env.Extend(extOpts...)
	if err != nil {
		iss.ReportErrorAtID(a.Expr().ID(), "failed to extend CEL env for orValue type propagation: %v", err)
		return
	}

	checkedProto, err := ast.ToProto(ast.NewAST(rewritten, a.SourceInfo()))
	if err != nil {
		iss.ReportErrorAtID(a.Expr().ID(), "failed to serialize AST for orValue type propagation: %v", err)
		return
	}
	parsedProto, err := cel.AstToParsedExpr(cel.CheckedExprToAst(checkedProto))
	if err != nil {
		iss.ReportErrorAtID(a.Expr().ID(), "failed to build parsed AST for orValue type propagation: %v", err)
		return
	}
	rechecked, recheckIss := recheckEnv.Check(cel.ParsedExprToAst(parsedProto))
	if recheckIss.Err() != nil {
		for _, ce := range recheckIss.Errors() {
			errID := ce.ExprID
			if errID <= 0 {
				errID = a.Expr().ID()
			}
			iss.ReportErrorAtID(errID, "%s", ce.Message)
		}
		return
	}

	checkedRep := rechecked.NativeRep()
	for id, typ := range checkedRep.TypeMap() {
		// Preserve substituted call nodes, but allow rechecking to narrow outer calls.
		if !substituted[id] {
			a.SetType(id, typ)
		}
	}
	for id, refInfo := range checkedRep.ReferenceMap() {
		if !substituted[id] {
			a.SetReference(id, refInfo)
		}
	}
}

func cloneExprWithSubstitution(f ast.ExprFactory, e ast.Expr, refinedByID map[int64]*types.Type, substituted map[int64]bool) (ast.Expr, bool) {
	switch e.Kind() {
	case ast.CallKind:
		call := e.AsCall()
		hasRefined := false
		args := make([]ast.Expr, len(call.Args()))
		for i, arg := range call.Args() {
			var sub bool
			args[i], sub = cloneExprWithSubstitution(f, arg, refinedByID, substituted)
			hasRefined = hasRefined || sub
		}
		var target ast.Expr
		if call.IsMemberFunction() {
			var sub bool
			target, sub = cloneExprWithSubstitution(f, call.Target(), refinedByID, substituted)
			hasRefined = hasRefined || sub
		}
		// Only substitute leaf-most refined calls so outer orValue nodes do not mask
		// invalid intermediate operators inside their arguments.
		if !hasRefined && refinedByID[e.ID()] != nil {
			substituted[e.ID()] = true
			return f.NewIdent(e.ID(), fmt.Sprintf("__orVal_%d", e.ID())), true
		}
		if call.IsMemberFunction() {
			return f.NewMemberCall(e.ID(), call.FunctionName(), target, args...), hasRefined
		}
		return f.NewCall(e.ID(), call.FunctionName(), args...), hasRefined
	case ast.SelectKind:
		sel := e.AsSelect()
		operand, sub := cloneExprWithSubstitution(f, sel.Operand(), refinedByID, substituted)
		if sel.IsTestOnly() {
			return f.NewPresenceTest(e.ID(), operand, sel.FieldName()), sub
		}
		return f.NewSelect(e.ID(), operand, sel.FieldName()), sub
	case ast.ListKind:
		list := e.AsList()
		hasRefined := false
		elems := make([]ast.Expr, len(list.Elements()))
		for i, el := range list.Elements() {
			var sub bool
			elems[i], sub = cloneExprWithSubstitution(f, el, refinedByID, substituted)
			hasRefined = hasRefined || sub
		}
		return f.NewList(e.ID(), elems, list.OptionalIndices()), hasRefined
	case ast.MapKind:
		m := e.AsMap()
		hasRefined := false
		entries := make([]ast.EntryExpr, len(m.Entries()))
		for i, ent := range m.Entries() {
			me := ent.AsMapEntry()
			k, kSub := cloneExprWithSubstitution(f, me.Key(), refinedByID, substituted)
			v, vSub := cloneExprWithSubstitution(f, me.Value(), refinedByID, substituted)
			hasRefined = hasRefined || kSub || vSub
			entries[i] = f.NewMapEntry(ent.ID(), k, v, me.IsOptional())
		}
		return f.NewMap(e.ID(), entries), hasRefined
	case ast.StructKind:
		st := e.AsStruct()
		hasRefined := false
		fields := make([]ast.EntryExpr, len(st.Fields()))
		for i, ent := range st.Fields() {
			sf := ent.AsStructField()
			val, sub := cloneExprWithSubstitution(f, sf.Value(), refinedByID, substituted)
			hasRefined = hasRefined || sub
			fields[i] = f.NewStructField(ent.ID(), sf.Name(), val, sf.IsOptional())
		}
		return f.NewStruct(e.ID(), st.TypeName(), fields), hasRefined
	case ast.ComprehensionKind:
		comp := e.AsComprehension()
		iterRange, s1 := cloneExprWithSubstitution(f, comp.IterRange(), refinedByID, substituted)
		accuInit, s2 := cloneExprWithSubstitution(f, comp.AccuInit(), refinedByID, substituted)
		// Preserve body orValue calls when the range or accumulator init was refined so
		// recheckEnv.Check validates them against the narrowed iterator/binder type.
		bodyRefined := refinedByID
		if s1 || s2 {
			bodyRefined = nil
		}
		loopCond, s3 := cloneExprWithSubstitution(f, comp.LoopCondition(), bodyRefined, substituted)
		loopStep, s4 := cloneExprWithSubstitution(f, comp.LoopStep(), bodyRefined, substituted)
		result, s5 := cloneExprWithSubstitution(f, comp.Result(), bodyRefined, substituted)
		hasRefined := s1 || s2 || s3 || s4 || s5
		if comp.IterVar2() != "" {
			return f.NewComprehensionTwoVar(e.ID(), iterRange, comp.IterVar(), comp.IterVar2(), comp.AccuVar(), accuInit, loopCond, loopStep, result), hasRefined
		}
		return f.NewComprehension(e.ID(), iterRange, comp.IterVar(), comp.AccuVar(), accuInit, loopCond, loopStep, result), hasRefined
	default:
		return f.CopyExpr(e), false
	}
}

func collectOrValueCallsPostOrder(node ast.NavigableExpr, out *[]ast.NavigableExpr) {
	for _, child := range node.Children() {
		collectOrValueCallsPostOrder(child, out)
	}
	if node.Kind() == ast.CallKind && node.AsCall().FunctionName() == orValueCompatFuncName {
		*out = append(*out, node)
	}
}

func unwrapOptionalType(t *types.Type) *types.Type {
	if t.Kind() == types.OpaqueKind && t.TypeName() == "optional_type" && len(t.Parameters()) == 1 {
		return t.Parameters()[0]
	}
	return t
}

func isDynamicOrTypeParam(t *types.Type) bool {
	return t.Kind() == types.DynKind || t.Kind() == types.TypeParamKind
}

func hasNullOrDynamicOrTypeParam(t *types.Type) bool {
	if t.Kind() == types.NullTypeKind || isDynamicOrTypeParam(t) {
		return true
	}
	for _, p := range t.Parameters() {
		if hasNullOrDynamicOrTypeParam(p) {
			return true
		}
	}
	return false
}

// isCelNullable mirrors cel-go checker's nullability rules for null_type fallbacks.
func isCelNullable(t *types.Type) bool {
	switch t.Kind() {
	case types.NullTypeKind, types.StructKind, types.OpaqueKind, types.DurationKind, types.TimestampKind:
		return true
	default:
		return false
	}
}

func compatibleOrValueTypes(a, b *types.Type) bool {
	if isDynamicOrTypeParam(a) || isDynamicOrTypeParam(b) || a.Kind() == types.AnyKind || b.Kind() == types.AnyKind {
		return true
	}
	if a.Kind() == types.NullTypeKind {
		return isCelNullable(b)
	}
	if b.Kind() == types.NullTypeKind {
		return isCelNullable(a)
	}
	if a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case types.ListKind:
		ap, bp := a.Parameters(), b.Parameters()
		return len(ap) == 1 && len(bp) == 1 && compatibleOrValueTypes(ap[0], bp[0])
	case types.MapKind:
		ap, bp := a.Parameters(), b.Parameters()
		return len(ap) == 2 && len(bp) == 2 && compatibleOrValueTypes(ap[0], bp[0]) && compatibleOrValueTypes(ap[1], bp[1])
	case types.OpaqueKind:
		if a.TypeName() != b.TypeName() || len(a.Parameters()) != len(b.Parameters()) {
			return false
		}
		for i := range a.Parameters() {
			if !compatibleOrValueTypes(a.Parameters()[i], b.Parameters()[i]) {
				return false
			}
		}
		return true
	default:
		return a.IsAssignableType(b) || b.IsAssignableType(a)
	}
}

// refineOrValueType resolves the static result type from dyn while preserving dynamic
// receivers and known container structure (list, map, opaque). Unbound placeholders
// (optional.none(), empty list/map literals) and null placeholders adopt the
// complementary concrete type, whereas dyn receivers remain dyn because they can
// supply any runtime type when present.
func refineOrValueType(lhsInner, rhsType *types.Type, lhsExpr ast.Expr) *types.Type {
	if isOptionalNoneCall(lhsExpr) {
		if rhsType.Kind() == types.DynKind {
			return nil
		}
		return rhsType
	}
	if isEmptyListLiteral(lhsExpr) && rhsType.Kind() == types.ListKind {
		return rhsType
	}
	if isEmptyMapLiteral(lhsExpr) && rhsType.Kind() == types.MapKind {
		return rhsType
	}
	if refined := refineContainerOrConcreteType(lhsInner, rhsType); refined != nil {
		return refined
	}
	if rhsType.Kind() == types.NullTypeKind && lhsInner.Kind() == types.NullTypeKind {
		return types.NullType
	}
	return nil
}

func isOptionalNoneCall(e ast.Expr) bool {
	return e.Kind() == ast.CallKind && e.AsCall().FunctionName() == "optional.none"
}

func isEmptyListLiteral(e ast.Expr) bool {
	return e.Kind() == ast.ListKind && len(e.AsList().Elements()) == 0
}

func isEmptyMapLiteral(e ast.Expr) bool {
	return e.Kind() == ast.MapKind && len(e.AsMap().Entries()) == 0
}

func refineContainerOrConcreteType(a, b *types.Type) *types.Type {
	if !hasNullOrDynamicOrTypeParam(a) {
		return a
	}
	// Preserve dynamic receiver types: a dyn receiver (e.g. optional(dyn) from object.?field)
	// can yield any concrete value at runtime regardless of the fallback's static type.
	if a.Kind() == types.DynKind {
		return nil
	}
	if a.Kind() == b.Kind() {
		switch a.Kind() {
		case types.ListKind:
			ap, bp := a.Parameters(), b.Parameters()
			if len(ap) == 1 && len(bp) == 1 {
				return cel.ListType(refineContainerSlot(ap[0], bp[0]))
			}
		case types.MapKind:
			ap, bp := a.Parameters(), b.Parameters()
			if len(ap) == 2 && len(bp) == 2 {
				return cel.MapType(refineContainerSlot(ap[0], bp[0]), refineContainerSlot(ap[1], bp[1]))
			}
		case types.OpaqueKind:
			if a.TypeName() == b.TypeName() && len(a.Parameters()) == len(b.Parameters()) {
				ap, bp := a.Parameters(), b.Parameters()
				params := make([]*types.Type, len(ap))
				for i := range ap {
					params[i] = refineContainerSlot(ap[i], bp[i])
				}
				return cel.OpaqueType(a.TypeName(), params...)
			}
		}
	}
	if !hasNullOrDynamicOrTypeParam(b) {
		return b
	}
	if isContainerKind(a) && (b.Kind() == types.NullTypeKind || isDynamicOrTypeParam(b) || b.Kind() == types.AnyKind) {
		return a
	}
	if isContainerKind(b) && (a.Kind() == types.NullTypeKind || a.Kind() == types.TypeParamKind) {
		return b
	}
	return nil
}

func refineContainerSlot(a, b *types.Type) *types.Type {
	if r := refineContainerOrConcreteType(a, b); r != nil {
		return r
	}
	if (a.Kind() == types.NullTypeKind || a.Kind() == types.TypeParamKind) && isDynamicOrTypeParam(b) {
		return types.DynType
	}
	return a
}

func isContainerKind(t *types.Type) bool {
	return t.Kind() == types.ListKind || t.Kind() == types.MapKind || t.Kind() == types.OpaqueKind
}

// hasOrValueCompatOutputType reports whether a dyn-typed AST has an __orValueCompat__
// root whose fallback branch resolves to one of expectedTypes. This lets top-level policy
// expressions on untyped dyn receivers (e.g. object.spec.?runAsNonRoot.orValue(false)
// and object.metadata.?name.orValue("unnamed")) satisfy policy output-type boundaries
// without narrowing dyn receivers inside enclosing expressions.
func hasOrValueCompatOutputType(celAST *cel.Ast, expectedTypes ...*types.Type) bool {
	if celAST == nil {
		return false
	}
	nativeAST := celAST.NativeRep()
	root := nativeAST.Expr()
	if root.Kind() != ast.CallKind || root.AsCall().FunctionName() != orValueCompatFuncName || len(root.AsCall().Args()) != 2 {
		return false
	}
	return orValueFallbackMatches(nativeAST, root.AsCall().Args()[1], expectedTypes...)
}

func orValueFallbackMatches(nativeAST *ast.AST, e ast.Expr, expectedTypes ...*types.Type) bool {
	t := nativeAST.GetType(e.ID())
	if t == nil {
		return false
	}
	for _, exp := range expectedTypes {
		if t.IsExactType(exp) {
			return true
		}
	}
	if t.IsExactType(types.DynType) && e.Kind() == ast.CallKind && e.AsCall().FunctionName() == orValueCompatFuncName && len(e.AsCall().Args()) == 2 {
		return orValueFallbackMatches(nativeAST, e.AsCall().Args()[1], expectedTypes...)
	}
	return false
}

// orValueCompatDecorator replaces strict __orValueCompat__ call nodes with lazyOrValue
// interpretables so that rhs is never evaluated when lhs already yields a value or a
// resource error.
func orValueCompatDecorator(i interpreter.InterpretableV2) (interpreter.InterpretableV2, error) {
	call, ok := i.(interpreter.InterpretableCall)
	if !ok || call.Function() != orValueCompatFuncName {
		return i, nil
	}
	args := call.Args()
	if len(args) != 2 {
		return i, nil
	}
	return &lazyOrValue{
		id:  call.ID(),
		lhs: args[0],
		rhs: args[1],
	}, nil
}

type lazyOrValue struct {
	id  int64
	lhs interpreter.InterpretableV2
	rhs interpreter.InterpretableV2
}

func (e *lazyOrValue) ID() int64 { return e.id }

func (e *lazyOrValue) Exec(frame *interpreter.ExecutionFrame) ref.Val {
	val := e.lhs.Exec(frame)
	switch v := val.(type) {
	case *types.Optional:
		if v != nil && v.HasValue() {
			return v.GetValue()
		}
	case *types.Err:
		// Propagate resource errors (cost limit exceeded, guard refusal) and context
		// cancellation interrupts instead of absorbing them into the compat default --
		// otherwise an expensive or canceled LHS would silently select the fallback.
		// Type and presence errors, the idiom this macro exists for, keep the
		// v0.27-compatible absorb-to-default behavior.
		if v != nil && (IsResourceError(v) || errors.Is(v, interpreter.InterruptError{}) || errors.Is(v, context.Canceled) || errors.Is(v, context.DeadlineExceeded)) {
			return v
		}
	default:
		// Concrete non-optional value (or types.Unknown): return as-is without evaluating rhs.
		return val
	}
	return e.rhs.Exec(frame)
}

func (e *lazyOrValue) Eval(ctx interpreter.Activation) ref.Val {
	return e.Exec(interpreter.AsFrame(ctx))
}
