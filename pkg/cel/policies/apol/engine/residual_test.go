package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
)

// Pruning does not descend into comprehension bodies, so a variable used there
// survives pruning and must be captured with cel.bind.
func TestResidualCapturesVariables(t *testing.T) {
	t.Parallel()
	vars := []admissionregistrationv1.Variable{
		{Name: "prefix", Expression: "request.user + '-'"},
		{Name: "unused", Expression: "'unused'"},
	}
	tests := []struct {
		name    string
		expr    string
		want    []string
		notWant []string
	}{{
		name:    "selected fields only",
		expr:    "object.spec.containers.all(c, c.name.startsWith(variables.prefix))",
		want:    []string{"cel.bind(variables", `"prefix": dyn("alice-")`},
		notWant: []string{"unused"},
	}, {
		name: "whole value",
		expr: "object.spec.containers.all(c, [variables][0].unused != '' && c.name.startsWith(variables.prefix))",
		want: []string{"cel.bind(variables", `"prefix": dyn("alice-")`, `"unused": dyn("unused")`},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEngine(t, policy("p", vars, rule("a", allowE, tt.expr)))
			d := e.Authorize(context.Background(), sar("create", "dev"), true)
			require.Equal(t, typeMap, d.Type, "%+v", d)
			require.Len(t, d.ConditionsMap.AllowConditions, 1)
			cond := d.ConditionsMap.AllowConditions[0].Condition
			for _, s := range tt.want {
				require.Contains(t, cond, s)
			}
			for _, s := range tt.notWant {
				require.NotContains(t, cond, s)
			}
			// The captured values decide the request without the policy.
			other := engineWith(t, StaticProvider())
			ok := admission(`{"metadata":{"name":"x"},"spec":{"containers":[{"name":"alice-a"}]}}`, "")
			bad := admission(`{"metadata":{"name":"x"},"spec":{"containers":[{"name":"bob-a"}]}}`, "")
			require.Equal(t, typeAllow, other.EvaluateConditions(context.Background(), &d, ok).Type)
			require.NotEqual(t, typeAllow, other.EvaluateConditions(context.Background(), &d, bad).Type)
		})
	}
}

// A variable that errors at authorization time cannot be captured, so the rule
// is an error: a Deny rule then fails closed.
func TestResidualWithUnavailableVariableFailsClosed(t *testing.T) {
	t.Parallel()
	vars := []admissionregistrationv1.Variable{{Name: "bad", Expression: "request.extra['missing'][0]"}}
	e := newEngine(t, policy("p", vars,
		rule("a", allowE, "true"),
		rule("d", denyE, "object.spec.containers.exists(c, c.name == variables.bad)"),
	))
	d := e.Authorize(context.Background(), sar("create", "dev"), true)
	require.Equal(t, typeDeny, d.Type, "%+v", d)
	require.Contains(t, d.Deny.EvaluationError, `variable "bad" is not available`)
}

// When the upstream constructor rejects the conditions map, the decision fails
// closed and reports why.
func TestDecideFailsClosedOnInvalidMap(t *testing.T) {
	t.Parallel()
	res := newRuleResult()
	res.addError(policiesv1alpha1.AuthorizingRuleEffectAllow, "p/broken", errTest)
	res.addResidual(policiesv1alpha1.AuthorizingRuleEffectDeny, authorizationv1.Condition{ID: "p/d", Type: ConditionType, Condition: "object.x == 1"})
	res.addResidual(policiesv1alpha1.AuthorizingRuleEffectDeny, authorizationv1.Condition{ID: "p/d", Type: ConditionType, Condition: "object.x == 2"})
	d := decide(sar("create", "dev"), true, res)
	require.Equal(t, typeDeny, d.Type, "%+v", d)
	require.Contains(t, d.Deny.EvaluationError, `duplicate condition ID "p/d"`)
}

func TestSetEvaluationErrorKeepsExisting(t *testing.T) {
	t.Parallel()
	d := deny("r", "")
	setEvaluationError(&d, "new")
	require.Equal(t, "new", d.Deny.EvaluationError)
	d = allow("r", "old")
	setEvaluationError(&d, "new")
	require.Equal(t, "old", d.Allow.EvaluationError)
}

func TestTruncate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"short", "abc", 5, "abc"},
		{"ascii cut", "abcdef", 3, "abc..."},
		{"cuts before a multi-byte rune", "aé", 2, "a..."},
		{"drops invalid UTF-8 first", "ab\xffc", 3, "abc"},
		{"zero length", "abc", 0, "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := truncate(tt.in, tt.n)
			require.Equal(t, tt.want, got)
			require.LessOrEqual(t, len(strings.TrimSuffix(got, "...")), max(tt.n, 0))
		})
	}
	require.Equal(t, 3, runeBoundary("abc", 10))
	require.Equal(t, 0, runeBoundary("abc", -1))
}

var errTest = errors.New("test error")

// A comprehension variable named `variables` or `request` shadows the policy
// identifier, so its fields are not captured.
func TestResidualIgnoresShadowingIterators(t *testing.T) {
	t.Parallel()
	vars := []admissionregistrationv1.Variable{
		{Name: "prefix", Expression: "request.user + '-'"},
		{Name: "bad", Expression: "request.extra['missing'][0]"},
	}
	e := newEngine(t, policy("p", vars,
		rule("a", allowE, "true"),
		rule("d", denyE, "object.spec.containers.exists(variables, variables.image.startsWith('evil/')) && "+
			"object.spec.containers.all(c, c.name.startsWith(variables.prefix)) && "+
			"object.spec.containers.exists(request, request.name == 'x')"),
	))
	d := e.Authorize(context.Background(), sar("create", "dev"), true)
	require.Equal(t, typeMap, d.Type, "%+v", d)
	require.Len(t, d.ConditionsMap.DenyConditions, 1)
	cond := d.ConditionsMap.DenyConditions[0].Condition
	require.Contains(t, cond, `"prefix": dyn("alice-")`)
	require.NotContains(t, cond, `"image"`)
	require.NotContains(t, cond, `"bad"`)
	require.NotContains(t, cond, "cel.bind(request")
}

// Optional variables are captured as optional.of or optional.none, so the
// residual decides the request the same way the original rule would.
func TestResidualCapturesOptionalVariables(t *testing.T) {
	t.Parallel()
	vars := []admissionregistrationv1.Variable{
		{Name: "user", Expression: "request.?user"},
		{Name: "missing", Expression: "request.?nope"},
	}
	e := newEngine(t, policy("p", vars,
		rule("a", allowE, "object.spec.containers.all(c, c.name == variables.user.orValue('') && !variables.missing.hasValue())"),
	))
	ok := admission(`{"metadata":{"name":"x"},"spec":{"containers":[{"name":"alice"}]}}`, "")
	bad := admission(`{"metadata":{"name":"x"},"spec":{"containers":[{"name":"bob"}]}}`, "")
	d := e.Authorize(context.Background(), sar("create", "dev"), true)
	require.Equal(t, typeMap, d.Type, "%+v", d)
	cond := d.ConditionsMap.AllowConditions[0].Condition
	require.Contains(t, cond, `optional.of(dyn("alice"))`)
	require.Contains(t, cond, "optional.none()")
	require.Equal(t, typeAllow, e.EvaluateConditions(context.Background(), &d, ok).Type)
	require.NotEqual(t, typeAllow, e.EvaluateConditions(context.Background(), &d, bad).Type)
}

// A request waiting to compile a new condition gives up at its deadline
// instead of queueing behind other compilations, and a later request compiles
// and caches the same condition.
func TestConditionsPoolHonorsDeadlineWhileCompiling(t *testing.T) {
	t.Parallel()
	pool, err := newConditionsPool(DefaultLimits())
	require.NoError(t, err)
	pool.compiling <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = pool.program(ctx, "object == null")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	<-pool.compiling
	prog, err := pool.program(context.Background(), "object == null")
	require.NoError(t, err)
	cached, err := pool.program(context.Background(), "object == null")
	require.NoError(t, err)
	require.Same(t, prog, cached)
}

// A root-qualified reference that no comprehension variable shadows is
// captured like an unqualified one.
func TestResidualCapturesRootQualifiedReferences(t *testing.T) {
	t.Parallel()
	vars := []admissionregistrationv1.Variable{{Name: "prefix", Expression: ".request.user + '-'"}}
	for _, expr := range []string{
		"object.spec.containers.all(c, c.name.startsWith(.variables.prefix))",
		"object.spec.containers.all(c, c.name.startsWith(.request.user + '-'))",
	} {
		t.Run(expr, func(t *testing.T) {
			t.Parallel()
			e := newEngine(t, policy("p", vars, rule("a", allowE, expr)))
			d := e.Authorize(context.Background(), sar("create", "dev"), true)
			require.Equal(t, typeMap, d.Type, "%+v", d)
			other := engineWith(t, StaticProvider())
			ok := admission(`{"metadata":{"name":"x"},"spec":{"containers":[{"name":"alice-a"}]}}`, "")
			bad := admission(`{"metadata":{"name":"x"},"spec":{"containers":[{"name":"bob-a"}]}}`, "")
			require.Equal(t, typeAllow, other.EvaluateConditions(context.Background(), &d, ok).Type)
			require.NotEqual(t, typeAllow, other.EvaluateConditions(context.Background(), &d, bad).Type)
		})
	}
}
