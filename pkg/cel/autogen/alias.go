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
	return readsAliasedObject(expression, false)
}

// ReadsAliasedObjectMutating is ReadsAliasedObject for the MutatingPolicy rewrite,
// which moves only spec, metadata.labels and metadata.annotations to the pod
// template. An object passed through dyn or bound with cel.bind is not reported
// when every read of it reaches another field, such as metadata.namespace: the
// generated rule reads that field from the workload, as it would for a direct
// object read.
func ReadsAliasedObjectMutating(expression string) bool {
	return readsAliasedObject(expression, true)
}

func readsAliasedObject(expression string, mutating bool) bool {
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
	var parents map[int64]ast.Expr
	if mutating {
		parents = parentsOf(native.Expr())
	}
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
		if mutating && isObjectRoot(e) && !direct.Has(e.ID()) && readsOnlyWorkloadFields(e, parents) {
			direct.Insert(e.ID())
		}
		if bindsRootName(e) || (isObjectRoot(e) || isRequest(e)) && !direct.Has(e.ID()) {
			aliased = true
		}
	}))
	return aliased || rewritableReads([]byte(expression)) < reads.Len()
}

// parentsOf maps each node under root to the selection, call, list or
// comprehension it is a part of. Map and struct entries are not recorded, so a
// value used in one has no parent.
func parentsOf(root ast.Expr) map[int64]ast.Expr {
	parents := map[int64]ast.Expr{}
	ast.PreOrderVisit(root, ast.NewExprVisitor(func(e ast.Expr) {
		var children []ast.Expr
		switch e.Kind() {
		case ast.SelectKind:
			children = []ast.Expr{e.AsSelect().Operand()}
		case ast.CallKind:
			call := e.AsCall()
			if call.IsMemberFunction() {
				children = append(children, call.Target())
			}
			children = append(children, call.Args()...)
		case ast.ComprehensionKind:
			c := e.AsComprehension()
			children = []ast.Expr{c.IterRange(), c.AccuInit(), c.LoopCondition(), c.LoopStep(), c.Result()}
		case ast.ListKind:
			children = e.AsList().Elements()
		}
		for _, child := range children {
			parents[child.ID()] = e
		}
	}))
	return parents
}

// readsOnlyWorkloadFields reports whether e, which evaluates to the object, is
// only read at fields the mutating rewrite leaves on the workload. It follows
// the value through dyn and cel.bind; any other use, such as comparing or
// passing the whole value, is not followed.
func readsOnlyWorkloadFields(e ast.Expr, parents map[int64]ast.Expr) bool {
	parent, ok := parents[e.ID()]
	if !ok {
		return false
	}
	if operand, field, ok := fieldAccess(parent); ok && operand.ID() == e.ID() {
		switch field {
		case "spec":
			return false
		case "metadata":
			next, ok := parents[parent.ID()]
			if !ok {
				return false
			}
			operand, sub, ok := fieldAccess(next)
			return ok && operand.ID() == parent.ID() && sub != "labels" && sub != "annotations"
		}
		return true
	}
	switch parent.Kind() {
	case ast.CallKind:
		if call := parent.AsCall(); call.FunctionName() == "dyn" && len(call.Args()) == 1 {
			return readsOnlyWorkloadFields(parent, parents)
		}
	case ast.ComprehensionKind:
		c := parent.AsComprehension()
		// cel.bind expands to a comprehension over an empty list with this iteration variable
		if c.IterVar() == "#unused" && c.AccuInit().ID() == e.ID() {
			return bindingReadsOnlyWorkloadFields(c, parents)
		}
	}
	return false
}

// bindingReadsOnlyWorkloadFields reports whether every use of a cel.bind
// variable in its result reads only workload fields. Every use is its own node,
// so each one is checked.
func bindingReadsOnlyWorkloadFields(c ast.ComprehensionExpr, parents map[int64]ast.Expr) bool {
	name := c.AccuVar()
	safe := true
	ast.PreOrderVisit(c.Result(), ast.NewExprVisitor(func(e ast.Expr) {
		switch e.Kind() {
		case ast.IdentKind:
			if e.AsIdent() == name && !readsOnlyWorkloadFields(e, parents) {
				safe = false
			}
		case ast.ComprehensionKind:
			// a nested binding of the same name hides this one
			inner := e.AsComprehension()
			if slices.Contains([]string{inner.IterVar(), inner.IterVar2(), inner.AccuVar()}, name) {
				safe = false
			}
		}
	}))
	return safe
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
