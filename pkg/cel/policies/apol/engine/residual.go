package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/interpreter"
	"cel.dev/cel-go/parser"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	apolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/apol/compiler"
	"k8s.io/apiserver/pkg/cel/lazy"
)

// residual returns a self-contained CEL condition over `object` and
// `oldObject` for a rule whose partial evaluation is unknown.
//
// Known values are first substituted by pruning the checked AST with the
// evaluation state (cel-go ResidualAst). Pruning does not descend into
// comprehension bodies, and some values cannot be written as literals, so any
// remaining reference to `request` or `variables` is captured with
// `cel.bind(request, <value>, ...)` and `cel.bind(variables, <value>, ...)`.
// The result therefore never depends on later policy edits. If pruning fails,
// the source expression is captured the same way, which evaluates exactly as
// the full expression would.
func (e *engine) residual(ctx context.Context, ev *evaluation, pol *apolcompiler.Policy, rule apolcompiler.CompiledRule, details *cel.EvalDetails, vars *lazy.MapValue) (string, error) {
	expr, src, err := pruned(rule.AST, details)
	if err == nil {
		out, perr := e.selfContained(ctx, ev, pol, expr, src, vars)
		if perr == nil {
			return out, nil
		}
		err = perr
	}
	// Pruning can fail, or fold a known sub-expression into one that no longer
	// compiles (for example `int("")`), although full evaluation would have
	// short-circuited it. Capture the unpruned source expression instead,
	// which evaluates exactly as the full expression would.
	logger.V(4).Info("pruned residual unusable, capturing the source expression", "policy", pol.Policy.Name, "rule", rule.Name, "error", err)
	return e.selfContained(ctx, ev, pol, rule.AST.NativeRep().Expr(), rule.Expression, vars)
}

// selfContained binds the `request` and `variables` values an expression uses
// and checks that the result compiles in the conditions environment.
func (e *engine) selfContained(ctx context.Context, ev *evaluation, pol *apolcompiler.Policy, expr ast.Expr, src string, vars *lazy.MapValue) (string, error) {
	refs := freeReferences(expr)
	builder := newLiteralBuilder(ev.limits.MaxValueDepth)
	if r, ok := refs[celcompiler.VariablesKey]; ok {
		val, err := captureVariables(pol, vars, r)
		if err != nil {
			return "", err
		}
		lit, err := builder.render(val)
		if err != nil {
			return "", fmt.Errorf("capturing variables: %w", err)
		}
		src = fmt.Sprintf("cel.bind(%s, %s, %s)", celcompiler.VariablesKey, lit, src)
	}
	if r, ok := refs[celcompiler.RequestKey]; ok {
		val := captureRequest(ev.request, r)
		lit, err := builder.render(types.DefaultTypeAdapter.NativeToValue(val))
		if err != nil {
			return "", fmt.Errorf("capturing request: %w", err)
		}
		src = fmt.Sprintf("cel.bind(%s, %s, %s)", celcompiler.RequestKey, lit, src)
	}
	if len(src) > ev.limits.MaxConditionBytes {
		return "", fmt.Errorf("residual condition is %d bytes, more than the %d byte limit", len(src), ev.limits.MaxConditionBytes)
	}
	// The residual must compile in the conditions environment, which declares
	// only object and oldObject: it is self-contained. Compiled programs are
	// cached, so a repeated residual is not parsed again on the request path.
	if _, err := e.authorize.program(ctx, src); err != nil {
		return "", fmt.Errorf("residual %q is not self-contained: %w", truncate(src, 256), err)
	}
	return src, nil
}

// pruned substitutes known values into the checked AST using the evaluation
// state (constant folding) and renders the result. It is cel-go's
// Env.ResidualAst without the re-parse and re-check: the macro call map is
// cloned because the pruner mutates it, and the compiled AST is shared by
// concurrent requests.
func pruned(checked *cel.Ast, details *cel.EvalDetails) (ast.Expr, string, error) {
	native := checked.NativeRep()
	res := interpreter.PruneAst(native.Expr(), maps.Clone(native.SourceInfo().MacroCalls()), details.State())
	src, err := parser.Unparse(res.Expr(), res.SourceInfo())
	if err != nil {
		return nil, "", err
	}
	return res.Expr(), src, nil
}

// reference describes how an expression uses a top-level identifier.
type reference struct {
	// whole is true when the identifier is used other than through a field
	// selection, so the whole value must be captured.
	whole  bool
	fields []string
}

// freeReferences returns the uses of `request` and `variables` in an
// expression. A comprehension variable with the same name shadows the
// identifier inside the comprehension, so its uses are not references.
func freeReferences(expr ast.Expr) map[string]*reference {
	w := referenceWalker{idents: map[string]int{}, selects: map[string]int{}, out: map[string]*reference{}}
	w.walk(expr, nil)
	for name, r := range w.out {
		if w.idents[name] > w.selects[name] {
			r.whole = true
		}
		slices.Sort(r.fields)
	}
	return w.out
}

type referenceWalker struct {
	idents  map[string]int
	selects map[string]int
	out     map[string]*reference
}

// free reports whether name is `request` or `variables` and not shadowed by
// a comprehension variable.
func free(name string, shadowed []string) bool {
	return (name == celcompiler.RequestKey || name == celcompiler.VariablesKey) && !slices.Contains(shadowed, name)
}

func (w *referenceWalker) ref(name string) *reference {
	if w.out[name] == nil {
		w.out[name] = &reference{}
	}
	return w.out[name]
}

func (w *referenceWalker) walk(e ast.Expr, shadowed []string) {
	switch e.Kind() {
	case ast.IdentKind:
		if name := e.AsIdent(); free(name, shadowed) {
			w.idents[name]++
			w.ref(name)
		}
	case ast.SelectKind:
		sel := e.AsSelect()
		if op := sel.Operand(); op.Kind() == ast.IdentKind && free(op.AsIdent(), shadowed) {
			name := op.AsIdent()
			w.selects[name]++
			r := w.ref(name)
			if !slices.Contains(r.fields, sel.FieldName()) {
				r.fields = append(r.fields, sel.FieldName())
			}
		}
		w.walk(sel.Operand(), shadowed)
	case ast.CallKind:
		call := e.AsCall()
		if call.IsMemberFunction() {
			w.walk(call.Target(), shadowed)
		}
		for _, arg := range call.Args() {
			w.walk(arg, shadowed)
		}
	case ast.ListKind:
		for _, elem := range e.AsList().Elements() {
			w.walk(elem, shadowed)
		}
	case ast.MapKind:
		for _, entry := range e.AsMap().Entries() {
			w.walk(entry.AsMapEntry().Key(), shadowed)
			w.walk(entry.AsMapEntry().Value(), shadowed)
		}
	case ast.StructKind:
		for _, field := range e.AsStruct().Fields() {
			w.walk(field.AsStructField().Value(), shadowed)
		}
	case ast.ComprehensionKind:
		c := e.AsComprehension()
		w.walk(c.IterRange(), shadowed)
		w.walk(c.AccuInit(), shadowed)
		inner := append(slices.Clip(shadowed), c.IterVar(), c.AccuVar())
		if c.HasIterVar2() {
			inner = append(inner, c.IterVar2())
		}
		w.walk(c.LoopCondition(), inner)
		w.walk(c.LoopStep(), inner)
		w.walk(c.Result(), inner)
	}
}

// captureRequest returns the part of the request a residual uses.
func captureRequest(request map[string]any, r *reference) map[string]any {
	if r.whole {
		return request
	}
	out := make(map[string]any, len(r.fields))
	for _, f := range r.fields {
		if v, ok := request[f]; ok {
			out[f] = v
		}
	}
	return out
}

// captureVariables evaluates the variables a residual uses. A variable that
// cannot be evaluated at authorization time makes the rule an error.
func captureVariables(pol *apolcompiler.Policy, vars *lazy.MapValue, r *reference) (ref.Val, error) {
	names := r.fields
	if r.whole {
		names = make([]string, 0, len(pol.Variables))
		for _, v := range pol.Variables {
			names = append(names, v.Name)
		}
	}
	out := make(map[string]ref.Val, len(names))
	for _, name := range names {
		val := vars.Get(types.String(name))
		if types.IsUnknownOrError(val) {
			return nil, fmt.Errorf("variable %q is not available at authorization time: %v", name, val)
		}
		out[name] = val
	}
	return types.NewStringInterfaceMap(types.DefaultTypeAdapter, toInterfaceMap(out)), nil
}

func toInterfaceMap(in map[string]ref.Val) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// program returns the cached program of a condition, compiling it in the
// conditions environment on a cache miss. Concurrent misses for the same
// condition share one compilation, and a caller whose context ends while it
// waits to compile gets the context error instead of blocking.
func (p *conditionsPool) program(ctx context.Context, expr string) (cel.Program, error) {
	if cached, ok := p.programs.Get(expr); ok {
		if prog, ok := cached.(cel.Program); ok {
			return prog, nil
		}
	}
	ch := p.inflight.DoChan(expr, func() (any, error) {
		return p.compile(ctx, expr)
	})
	select {
	case res := <-ch:
		if res.Err == nil {
			return res.Val.(cel.Program), nil
		}
		// The shared compilation ran under the context of the request that
		// started it. If that request's deadline ended it, compile under this
		// request's context instead.
		if ctx.Err() == nil && (errors.Is(res.Err, context.Canceled) || errors.Is(res.Err, context.DeadlineExceeded)) {
			return p.compile(ctx, expr)
		}
		return nil, res.Err
	case <-ctx.Done():
		return nil, fmt.Errorf("compiling condition: %w", ctx.Err())
	}
}

// compile type-checks and plans a condition and caches the program.
func (p *conditionsPool) compile(ctx context.Context, expr string) (cel.Program, error) {
	select {
	case p.compiling <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("compiling condition: %w", ctx.Err())
	}
	checked, iss := p.env.Compile(expr)
	<-p.compiling
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if out := checked.OutputType(); !out.IsExactType(types.BoolType) && !out.IsExactType(types.DynType) {
		return nil, fmt.Errorf("condition must evaluate to bool, got %v", out)
	}
	prog, err := celcompiler.NewProgram(p.env, checked, apolcompiler.ProgramOptions(false)...)
	if err != nil {
		return nil, err
	}
	p.programs.Add(expr, prog)
	return prog, nil
}
