package compiler

import (
	"strings"

	cel "github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// objectIndependentVariables returns the variables whose value cannot change when a mutation
// patches object: they read neither object nor, directly or through other variables, a variable
// that does. Anything that cannot be decided from the expression counts as depending on object,
// which only costs a re-evaluation.
func objectIndependentVariables(env *cel.Env, variables []admissionregistrationv1.Variable) sets.Set[string] {
	reads := make(map[string][]string, len(variables))
	independent := sets.New[string]()
	for _, variable := range variables {
		// a later declaration of a name replaces the earlier one, as in the compiled programs
		independent.Delete(variable.Name)
		parsed, issues := env.Parse(variable.Expression)
		if issues.Err() != nil {
			continue
		}
		expr := parsed.NativeRep().Expr()
		inputs := trace.InputsOf(expr)
		if inputs.AnyVariable || mayReadObject(expr) {
			continue
		}
		reads[variable.Name] = inputs.Variables
		independent.Insert(variable.Name)
	}
	// remove the readers of dependent variables until nothing changes, so that neither the
	// declaration order nor a reference cycle matters
	for changed := true; changed; {
		changed = false
		for _, name := range sets.List(independent) {
			if !independent.HasAll(reads[name]...) {
				independent.Delete(name)
				changed = true
			}
		}
	}
	return independent
}

// mayReadObject reports whether expr uses the object identifier. A local binding named object
// also counts, as do identifiers written with a leading dot, such as .object.
func mayReadObject(expr celast.Expr) bool {
	found := false
	celast.PreOrderVisit(expr, celast.NewExprVisitor(func(node celast.Expr) {
		if node.Kind() != celast.IdentKind {
			return
		}
		if name := node.AsIdent(); name == compiler.ObjectKey || strings.HasPrefix(name, ".") {
			found = true
		}
	}))
	return found
}
