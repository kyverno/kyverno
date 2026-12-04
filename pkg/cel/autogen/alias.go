package autogen

import (
	"strings"

	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

// ReadsAliasedObject reports whether expression uses object or oldObject (also
// through request) as a value, for example in cel.bind(p, object, ...). Field
// paths read through such an alias are invisible to the pod template rewrite.
// Selecting a field and comparing with null are not aliases.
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
	data := []byte(expression)
	byteOffsets := buildRuneToByteOffsets(data)
	direct := sets.New[int64]()
	aliased := false
	// the visit is pre-order, so a parent marks its operand before the operand is seen
	ast.PreOrderVisit(native.Expr(), ast.NewExprVisitor(func(e ast.Expr) {
		switch e.Kind() {
		case ast.SelectKind:
			direct.Insert(e.AsSelect().Operand().ID())
			// the text rewrite cannot follow the parentheses of `(object).spec`
			if operand := e.AsSelect().Operand(); operand.Kind() == ast.IdentKind && isObjectRoot(operand) {
				if offsets, ok := native.SourceInfo().GetOffsetRange(operand.ID()); ok {
					aliased = aliased || closesParenthesis(data, byteOffsets[offsets.Start])
				}
			}
		case ast.CallKind:
			call := e.AsCall()
			args := call.Args()
			if len(args) != 2 {
				break
			}
			switch call.FunctionName() {
			case operators.Index, operators.OptIndex, operators.OptSelect:
				if args[1].Kind() == ast.LiteralKind {
					direct.Insert(args[0].ID())
				}
			case operators.Equals, operators.NotEquals:
				for i := range args {
					if args[i].Kind() == ast.LiteralKind && args[i].AsLiteral() == types.NullValue {
						direct.Insert(args[1-i].ID())
					}
				}
			}
		}
		if isObjectRoot(e) && !direct.Has(e.ID()) {
			aliased = true
		}
	}))
	return aliased
}

// closesParenthesis reports whether the identifier starting at i is followed by
// a closing parenthesis.
func closesParenthesis(data []byte, i int) bool {
	if i < len(data) && data[i] == '.' {
		i++
	}
	for i < len(data) && isIdentifierByte(data[i]) {
		i++
	}
	i = skipCELTrivia(data, i)
	return i < len(data) && data[i] == ')'
}

// isObjectRoot reports whether expr denotes object or oldObject, directly or as
// a field of request.
func isObjectRoot(expr ast.Expr) bool {
	isRootName := func(name string) bool { return name == "object" || name == "oldObject" }
	switch expr.Kind() {
	case ast.IdentKind:
		return isRootName(strings.TrimPrefix(expr.AsIdent(), "."))
	case ast.SelectKind:
		sel := expr.AsSelect()
		return !sel.IsTestOnly() && isRootName(sel.FieldName()) &&
			sel.Operand().Kind() == ast.IdentKind && strings.TrimPrefix(sel.Operand().AsIdent(), ".") == "request"
	}
	return false
}
