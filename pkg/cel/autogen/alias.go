package autogen

import (
	"slices"
	"strings"

	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

// templateFields are the object fields the pod template rewrite moves.
var templateFields = []string{"spec", "metadata"}

// ReadsAliasedObject reports whether expression reaches object or oldObject in a
// way the pod template rewrite cannot follow. That is the case when object,
// oldObject or request is used as a value, as in cel.bind(p, object, ...), or
// when a spec or metadata read is written so that the text rewrite misses it, as
// in (object).spec or request['object'].spec. It is also reported when a binding
// or comprehension reuses one of those names, as the rewrite would move reads of
// the local value too.
func ReadsAliasedObject(expression string) bool {
	env, err := variableParserEnv()
	if err != nil {
		return false
	}
	parsed, issues := env.Parse(expression)
	if issues != nil && issues.Err() != nil {
		// an expression that does not parse does not compile either
		return false
	}
	native := parsed.NativeRep()
	direct := sets.New[int64]()
	// source offsets of the reads, as macros such as optMap repeat their target
	reads := sets.New[int32]()
	aliased := false
	// the visit is pre-order, so a parent marks its operand before the operand is seen
	ast.PreOrderVisit(native.Expr(), ast.NewExprVisitor(func(e ast.Expr) {
		if operand, field, ok := fieldAccess(e); ok {
			direct.Insert(operand.ID())
			if isObjectRoot(operand) && (field == "spec" || field == "metadata") {
				offsets, _ := native.SourceInfo().GetOffsetRange(e.ID())
				reads.Insert(offsets.Start)
			}
		}
		if operand, ok := nullComparand(e); ok {
			direct.Insert(operand.ID())
		}
		if bindsRootName(e) || (isObjectRoot(e) || isRequest(e)) && !direct.Has(e.ID()) {
			aliased = true
		}
	}))
	return aliased || rewritableReads([]byte(expression)) < reads.Len()
}

// fieldAccess splits a read of a constant field, written as a selection
// (a.b, a.?b, has(a.b)) or as an index (a['b'], a[?'b']).
func fieldAccess(e ast.Expr) (ast.Expr, string, bool) {
	switch e.Kind() {
	case ast.SelectKind:
		return e.AsSelect().Operand(), e.AsSelect().FieldName(), true
	case ast.CallKind:
		call := e.AsCall()
		switch call.FunctionName() {
		case operators.Index, operators.OptIndex, operators.OptSelect:
			if args := call.Args(); len(args) == 2 && args[1].Kind() == ast.LiteralKind {
				field, ok := args[1].AsLiteral().Value().(string)
				return args[0], field, ok
			}
		}
	}
	return nil, "", false
}

// nullComparand returns x for the comparisons x == null and x != null, in either
// order.
func nullComparand(e ast.Expr) (ast.Expr, bool) {
	if e.Kind() != ast.CallKind {
		return nil, false
	}
	call := e.AsCall()
	if fn := call.FunctionName(); fn != operators.Equals && fn != operators.NotEquals {
		return nil, false
	}
	args := call.Args()
	for i := range args {
		if args[i].Kind() == ast.LiteralKind && args[i].AsLiteral() == types.NullValue {
			return args[1-i], true
		}
	}
	return nil, false
}

// isObjectRoot reports whether e denotes object or oldObject, directly or as a
// field of request.
func isObjectRoot(e ast.Expr) bool {
	isRootName := func(name string) bool { return name == "object" || name == "oldObject" }
	if e.Kind() == ast.IdentKind {
		return isRootName(strings.TrimPrefix(e.AsIdent(), "."))
	}
	if e.Kind() == ast.SelectKind && e.AsSelect().IsTestOnly() {
		return false
	}
	operand, field, ok := fieldAccess(e)
	return ok && isRootName(field) && isRequest(operand)
}

// bindsRootName reports whether e declares a local named object, oldObject or
// request.
func bindsRootName(e ast.Expr) bool {
	if e.Kind() != ast.ComprehensionKind {
		return false
	}
	c := e.AsComprehension()
	return slices.ContainsFunc([]string{c.IterVar(), c.IterVar2(), c.AccuVar()}, func(name string) bool {
		return name == "object" || name == "oldObject" || name == "request"
	})
}

// isRequest reports whether e is the request identifier.
func isRequest(e ast.Expr) bool {
	return e.Kind() == ast.IdentKind && strings.TrimPrefix(e.AsIdent(), ".") == "request"
}

// rewritableReads counts the spec and metadata reads of object and oldObject
// that the text rewrite finds in data.
func rewritableReads(data []byte) int {
	roots := [][]byte{[]byte("object"), []byte("oldObject")}
	count := 0
	for _, field := range templateFields {
		transformRoots(data, roots, func(data []byte, i int, root []byte) (int, []byte, bool) {
			selector, ok := scanFieldSelector(data[i+len(root):], field)
			if !ok {
				return 0, nil, false
			}
			count++
			end := i + len(root) + selector.length
			return end - i, data[i:end], true
		})
	}
	return count
}
