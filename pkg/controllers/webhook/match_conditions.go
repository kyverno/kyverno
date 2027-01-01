package webhook

import (
	"fmt"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

// namespaceObjectVarName is declared by the API server CEL environment used to
// compile webhook match conditions, but it is only populated for
// ValidatingAdmissionPolicy/MutatingAdmissionPolicy. For webhook match
// conditions the API server always binds it to null (see
// k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions), so any field
// access on it fails at evaluation time (e.g. "no such key: metadata").
const namespaceObjectVarName = "namespaceObject"

const maxMatchConditionsPerWebhook = 64

// webhookMatchConditions filters out match conditions that cannot be offloaded
// to the API server because they reference variables the API server never
// populates for webhook match conditions (namespaceObject). Offloaded match
// conditions are only a pre-filter: the Kyverno engine always re-evaluates the
// full set of match conditions with the resolved namespace, so dropping a
// condition here only means the corresponding requests are forwarded to Kyverno
// instead of being filtered by the API server.
func webhookMatchConditions(conditions []admissionregistrationv1.MatchCondition) []admissionregistrationv1.MatchCondition {
	var result []admissionregistrationv1.MatchCondition
	for _, condition := range conditions {
		if referencesNamespaceObject(condition.Expression) {
			continue
		}
		result = append(result, condition)
	}
	return result
}

// matchConditionParseEnv is a parse-only CEL environment: expressions are not
// type-checked, so no variable declarations are needed, but parsing must
// support the syntax accepted for match conditions (e.g. optional field
// selection).
var (
	matchConditionParseEnv     *cel.Env
	errMatchConditionParseEnv  error
	matchConditionParseEnvOnce sync.Once
)

func getMatchConditionParseEnv() (*cel.Env, error) {
	matchConditionParseEnvOnce.Do(func() {
		matchConditionParseEnv, errMatchConditionParseEnv = cel.NewEnv(cel.OptionalTypes())
	})
	return matchConditionParseEnv, errMatchConditionParseEnv
}

// referencesNamespaceObject reports whether the given CEL expression references
// the namespaceObject variable. If the expression cannot be parsed, it is
// conservatively treated as referencing it so evaluation stays on the Kyverno
// side.
func referencesNamespaceObject(expression string) bool {
	env, err := getMatchConditionParseEnv()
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
		if node.Kind() == celast.IdentKind && strings.TrimPrefix(node.AsIdent(), ".") == namespaceObjectVarName {
			// the parser keeps the leading dot of a root-qualified name such as .namespaceObject
			found = true
		}
	}))
	return found
}

// foldMatchConditions keeps a webhook inside the API server limit by conjoining
// overflowing conditions into consecutive chunks; the API server conjoins the
// webhook's conditions anyway, so the result is equivalent. The trailing bootstrap
// exclusion keeps its own slot, and a folded set that does not compile is an error.
func foldMatchConditions(conditions []admissionregistrationv1.MatchCondition) ([]admissionregistrationv1.MatchCondition, error) {
	if len(conditions) <= maxMatchConditionsPerWebhook {
		return conditions, nil
	}
	remaining := conditions
	var bootstrap []admissionregistrationv1.MatchCondition
	if last := len(conditions) - 1; conditions[last].Name == bootstrapExclusionMatchConditionName {
		remaining, bootstrap = conditions[:last], conditions[last:]
	}
	slots := maxMatchConditionsPerWebhook - len(bootstrap)
	folded := make([]admissionregistrationv1.MatchCondition, 0, maxMatchConditionsPerWebhook)
	for len(remaining) > 0 {
		size := (len(remaining) + slots - 1) / slots
		if size == 1 {
			folded = append(folded, remaining[0])
		} else {
			// The newline ends a trailing // comment that would swallow the closing parenthesis.
			expressions := make([]string, size)
			for i, condition := range remaining[:size] {
				expressions[i] = "(" + condition.Expression + "\n)"
			}
			folded = append(folded, admissionregistrationv1.MatchCondition{
				Name:       remaining[0].Name,
				Expression: strings.Join(expressions, " && "),
			})
		}
		remaining = remaining[size:]
		slots--
	}
	folded = append(folded, bootstrap...)
	if errs := compiler.CompileMatchConditionsWithKubernetesEnv(folded, nil); len(errs) > 0 {
		return nil, fmt.Errorf("folded match conditions are invalid: %w", errs.ToAggregate())
	}
	return folded, nil
}
