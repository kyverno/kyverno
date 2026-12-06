package compiler

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/sdk/extensions/cel/libs/generator"
	"github.com/kyverno/kyverno/pkg/sdk/extensions/cel/libs/versions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestRegexReplace(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		want       string
	}{
		{
			name:       "simple replace",
			expression: `regex.replace("hello world hello", "hello", "hi")`,
			want:       "hi world hi",
		},
		{
			name:       "replace with capture group",
			expression: `regex.replace("foo bar", "(fo)o (ba)r", r'\2 \1')`,
			want:       "ba fo",
		},
		{
			name:       "replace image registry",
			expression: `regex.replace("docker.io/myimage:latest", "^docker\\.io/", "myregistry.io/")`,
			want:       "myregistry.io/myimage:latest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewBaseEnv()
			assert.NoError(t, err)
			assert.NotNil(t, env)

			ast, issues := env.Compile(tt.expression)
			if issues != nil {
				assert.NoError(t, issues.Err())
			}
			prg, err := env.Program(ast)
			assert.NoError(t, err)

			out, _, err := prg.Eval(map[string]any{})
			assert.NoError(t, err)
			assert.Equal(t, tt.want, out.Value())
		})
	}
}

func TestCompileMatchConditions(t *testing.T) {
	tests := []struct {
		name            string
		matchConditions []admissionregistrationv1.MatchCondition
		wantProgs       int
		wantErrs        field.ErrorList
	}{{
		name:            "nil",
		matchConditions: nil,
		wantProgs:       0,
		wantErrs:        nil,
	}, {
		name:            "empty",
		matchConditions: []admissionregistrationv1.MatchCondition{},
		wantProgs:       0,
		wantErrs:        nil,
	}, {
		name: "not bool",
		matchConditions: []admissionregistrationv1.MatchCondition{{
			Name:       "test",
			Expression: `"foo"`,
		}},
		wantProgs: 0,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[0].expression",
			BadValue: `"foo"`,
			Detail:   "output is expected to be of type bool",
		}},
	}, {
		name: "not valid",
		matchConditions: []admissionregistrationv1.MatchCondition{{
			Name:       "test",
			Expression: `foo()`,
		}},
		wantProgs: 0,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[0].expression",
			BadValue: `foo()`,
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'foo' (in container '')\n | foo()\n | ...^",
		}},
	}, {
		name: "single",
		matchConditions: []admissionregistrationv1.MatchCondition{{
			Name:       "test",
			Expression: `"foo" == "bar"`,
		}},
		wantProgs: 1,
		wantErrs:  nil,
	}, {
		name: "multiple",
		matchConditions: []admissionregistrationv1.MatchCondition{{
			Name:       "test",
			Expression: `"foo" == "bar"`,
		}, {
			Name:       "test-2",
			Expression: `"foo" == "baz"`,
		}},
		wantProgs: 2,
		wantErrs:  nil,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewBaseEnv()
			assert.NoError(t, err)
			got, errs := CompileMatchConditions(nil, env, tt.matchConditions...)
			assert.Equal(t, tt.wantErrs, errs)
			assert.Equal(t, tt.wantProgs, len(got))
		})
	}
}

func TestCompileValidation(t *testing.T) {
	tests := []struct {
		name            string
		rule            admissionregistrationv1.Validation
		wantMessage     string
		wantMessageExpr bool
		wantProg        bool
		wantErrs        field.ErrorList
	}{{
		name: "empty",
		rule: admissionregistrationv1.Validation{},
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "expression",
			BadValue: "",
			Detail:   "ERROR: <input>:1:0: Syntax error: mismatched input '<EOF>' expecting {'[', '{', '(', '.', '-', '!', 'true', 'false', 'null', NUM_FLOAT, NUM_INT, NUM_UINT, STRING, BYTES, IDENTIFIER}",
		}},
	}, {
		name: "valid",
		rule: admissionregistrationv1.Validation{
			Expression: "true",
		},
		wantProg: true,
		wantErrs: nil,
	}, {
		name: "invalid",
		rule: admissionregistrationv1.Validation{
			Expression: "foo()",
		},
		wantProg: false,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "expression",
			BadValue: "foo()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'foo' (in container '')\n | foo()\n | ...^",
		}},
	}, {
		name: "invalid",
		rule: admissionregistrationv1.Validation{
			Expression: `"foo"`,
		},
		wantProg: false,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "expression",
			BadValue: `"foo"`,
			Detail:   "output is expected to be of type bool",
		}},
	}, {
		name: "with message",
		rule: admissionregistrationv1.Validation{
			Message:    "test",
			Expression: "true",
		},
		wantMessage: "test",
		wantProg:    true,
		wantErrs:    nil,
	}, {
		name: "with message expression",
		rule: admissionregistrationv1.Validation{
			MessageExpression: `"test"`,
			Expression:        "true",
		},
		wantMessageExpr: true,
		wantProg:        true,
		wantErrs:        nil,
	}, {
		name: "with invalid message expression",
		rule: admissionregistrationv1.Validation{
			MessageExpression: "true",
			Expression:        "true",
		},
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "messageExpression",
			BadValue: "true",
			Detail:   "output is expected to be of type string",
		}},
	}, {
		name: "with invalid message expression",
		rule: admissionregistrationv1.Validation{
			MessageExpression: "foo()",
			Expression:        "true",
		},
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "messageExpression",
			BadValue: "foo()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'foo' (in container '')\n | foo()\n | ...^",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewBaseEnv()
			assert.NoError(t, err)
			got, errs := CompileValidation(nil, env, tt.rule, false)
			assert.Equal(t, tt.wantErrs, errs)
			assert.Equal(t, tt.wantMessage, got.Message)
			assert.Equal(t, tt.wantMessageExpr, got.MessageExpression != nil)
			assert.Equal(t, tt.wantProg, got.Program != nil)
		})
	}
}

func TestCompileAuditAnnotation(t *testing.T) {
	tests := []struct {
		name            string
		auditAnnotation admissionregistrationv1.AuditAnnotation
		wantProg        bool
		wantErrs        field.ErrorList
	}{{
		name:            "empty",
		auditAnnotation: admissionregistrationv1.AuditAnnotation{},
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "valueExpression",
			BadValue: "",
			Detail:   "ERROR: <input>:1:0: Syntax error: mismatched input '<EOF>' expecting {'[', '{', '(', '.', '-', '!', 'true', 'false', 'null', NUM_FLOAT, NUM_INT, NUM_UINT, STRING, BYTES, IDENTIFIER}",
		}},
	}, {
		name: "bad type",
		auditAnnotation: admissionregistrationv1.AuditAnnotation{
			Key:             "test",
			ValueExpression: "true",
		},
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "valueExpression",
			BadValue: "true",
			Detail:   "output is expected to be either of type string or null_type",
		}},
	}, {
		name: "doesn't compile",
		auditAnnotation: admissionregistrationv1.AuditAnnotation{
			Key:             "test",
			ValueExpression: "foo()",
		},
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "valueExpression",
			BadValue: "foo()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'foo' (in container '')\n | foo()\n | ...^",
		}},
	}, {
		name: "valid",
		auditAnnotation: admissionregistrationv1.AuditAnnotation{
			Key:             "test",
			ValueExpression: `"test"`,
		},
		wantProg: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewBaseEnv()
			assert.NoError(t, err)
			got, errs := CompileAuditAnnotation(nil, env, tt.auditAnnotation)
			assert.Equal(t, tt.wantErrs, errs)
			assert.Equal(t, tt.wantProg, got != nil)
		})
	}
}

func TestCompileAuditAnnotations(t *testing.T) {
	tests := []struct {
		name             string
		auditAnnotations []admissionregistrationv1.AuditAnnotation
		wantProgs        int
		wantAllErrs      field.ErrorList
	}{{
		name:             "nil",
		auditAnnotations: nil,
		wantProgs:        0,
	}, {
		name:             "empty",
		auditAnnotations: []admissionregistrationv1.AuditAnnotation{},
		wantProgs:        0,
	}, {
		name: "single",
		auditAnnotations: []admissionregistrationv1.AuditAnnotation{{
			Key:             "foo",
			ValueExpression: `"foo"`,
		}},
		wantProgs: 1,
	}, {
		name: "multiple",
		auditAnnotations: []admissionregistrationv1.AuditAnnotation{{
			Key:             "foo",
			ValueExpression: `"foo"`,
		}, {
			Key:             "bar",
			ValueExpression: `"bar"`,
		}},
		wantProgs: 2,
	}, {
		name: "with error",
		auditAnnotations: []admissionregistrationv1.AuditAnnotation{{
			Key:             "foo",
			ValueExpression: `"foo"`,
		}, {
			Key:             "bar",
			ValueExpression: `bar()`,
		}},
		wantProgs: 1,
		wantAllErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[1].valueExpression",
			BadValue: "bar()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'bar' (in container '')\n | bar()\n | ...^",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewBaseEnv()
			assert.NoError(t, err)
			gotProgs, gotAllErrs := CompileAuditAnnotations(nil, env, tt.auditAnnotations...)
			assert.Equal(t, tt.wantAllErrs, gotAllErrs)
			assert.Equal(t, tt.wantProgs, len(gotProgs))
		})
	}
}

func TestCompileVariables(t *testing.T) {
	tests := []struct {
		name        string
		variables   []admissionregistrationv1.Variable
		wantProgs   int
		wantAllErrs field.ErrorList
	}{{
		name:      "nil",
		variables: nil,
		wantProgs: 0,
	}, {
		name:      "empty",
		variables: []admissionregistrationv1.Variable{},
		wantProgs: 0,
	}, {
		name: "single",
		variables: []admissionregistrationv1.Variable{{
			Name:       "foo",
			Expression: `"foo"`,
		}},
		wantProgs: 1,
	}, {
		name: "multiple",
		variables: []admissionregistrationv1.Variable{{
			Name:       "foo",
			Expression: `"foo"`,
		}, {
			Name:       "bar",
			Expression: `"bar"`,
		}},
		wantProgs: 2,
	}, {
		name: "with dependency",
		variables: []admissionregistrationv1.Variable{{
			Name:       "foo",
			Expression: `"foo"`,
		}, {
			Name:       "foobar",
			Expression: `variables.foo + "bar"`,
		}},
		wantProgs: 2,
	}, {
		name: "with dependency error",
		variables: []admissionregistrationv1.Variable{{
			Name:       "foo",
			Expression: `"foo"`,
		}, {
			Name:       "errbar",
			Expression: `variables.err + "bar"`,
		}},
		wantProgs: 1,
		wantAllErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[1].expression",
			BadValue: `variables.err + "bar"`,
			Detail:   "ERROR: <input>:1:10: undefined field 'err'\n | variables.err + \"bar\"\n | .........^",
		}},
	}, {
		name: "with error",
		variables: []admissionregistrationv1.Variable{{
			Name:       "foo",
			Expression: `"foo"`,
		}, {
			Name:       "bar",
			Expression: `bar()`,
		}},
		wantProgs: 1,
		wantAllErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[1].expression",
			BadValue: "bar()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'bar' (in container '')\n | bar()\n | ...^",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewBaseEnv()
			assert.NoError(t, err)
			provider := NewVariablesProvider(env.CELTypeProvider())
			env, err = env.Extend(
				cel.Variable(VariablesKey, VariablesType),
				cel.CustomTypeProvider(provider),
			)
			assert.NoError(t, err)
			gotProgs, gotAllErrs := CompileVariables(nil, env, provider, tt.variables...)
			assert.Equal(t, tt.wantAllErrs, gotAllErrs)
			assert.Equal(t, tt.wantProgs, len(gotProgs))
		})
	}
}

func TestCompileMatchImageReference(t *testing.T) {
	tests := []struct {
		name      string
		match     v1beta1.MatchImageReference
		wantMatch bool
		wantErrs  field.ErrorList
	}{{
		name: "glob",
		match: v1beta1.MatchImageReference{
			Glob: "ghcr.io/*",
		},
		wantMatch: true,
	}, {
		name: "cel",
		match: v1beta1.MatchImageReference{
			Expression: "true",
		},
		wantMatch: true,
	}, {
		name: "cel error",
		match: v1beta1.MatchImageReference{
			Expression: "bar()",
		},
		wantMatch: false,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "test.expression",
			BadValue: "bar()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'bar' (in container '')\n | bar()\n | ...^",
		}},
	}, {
		name: "cel not bool",
		match: v1beta1.MatchImageReference{
			Expression: `"bar"`,
		},
		wantMatch: false,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "test.expression",
			BadValue: `"bar"`,
			Detail:   "output is expected to be of type bool",
		}},
	}, {
		name:      "unknown",
		match:     v1beta1.MatchImageReference{},
		wantMatch: false,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "test",
			BadValue: v1beta1.MatchImageReference{},
			Detail:   "either glob or expression must be set",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewMatchImageEnv()
			assert.NoError(t, err)
			got, gotErrs := CompileMatchImageReference(field.NewPath("test"), env, tt.match)
			assert.Equal(t, tt.wantErrs, gotErrs)
			assert.Equal(t, tt.wantMatch, got != nil)
		})
	}
}

func TestCompileMatchImageReferences(t *testing.T) {
	tests := []struct {
		name        string
		matches     []v1beta1.MatchImageReference
		wantResults int
		wantAllErrs field.ErrorList
	}{{
		name:        "nil",
		matches:     nil,
		wantResults: 0,
	}, {
		name:        "empty",
		matches:     []v1beta1.MatchImageReference{},
		wantResults: 0,
	}, {
		name: "single",
		matches: []v1beta1.MatchImageReference{{
			Expression: `true`,
		}},
		wantResults: 1,
	}, {
		name: "multiple",
		matches: []v1beta1.MatchImageReference{{
			Expression: `true`,
		}, {
			Expression: `false`,
		}},
		wantResults: 2,
	}, {
		name: "with error",
		matches: []v1beta1.MatchImageReference{{
			Expression: `true`,
		}, {
			Expression: `bar()`,
		}},
		wantResults: 1,
		wantAllErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[1].expression",
			BadValue: "bar()",
			Detail:   "ERROR: <input>:1:4: undeclared reference to 'bar' (in container '')\n | bar()\n | ...^",
		}},
	}, {
		name: "not bool",
		matches: []v1beta1.MatchImageReference{{
			Expression: `true`,
		}, {
			Expression: `"bar"`,
		}},
		wantResults: 1,
		wantAllErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[1].expression",
			BadValue: `"bar"`,
			Detail:   "output is expected to be of type bool",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := NewMatchImageEnv()
			assert.NoError(t, err)
			gotResults, gotAllErrs := CompileMatchImageReferences(nil, env, tt.matches...)
			assert.Equal(t, tt.wantAllErrs, gotAllErrs)
			assert.Equal(t, tt.wantResults, len(gotResults))
		})
	}
}

func TestCompileGenerations(t *testing.T) {
	tests := []struct {
		name        string
		generations []v1beta1.Generation
		wantProgs   int
		wantErrs    field.ErrorList
	}{{
		name:        "empty",
		generations: []v1beta1.Generation{},
		wantProgs:   0,
	}, {
		name: "valid",
		generations: []v1beta1.Generation{{
			Expression: `
generator.apply(
	"default",
	[
		{
			"apiVersion": dyn("apps/v1"),
			"kind":       dyn("Deployment"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
		}},
		wantProgs: 1,
	}, {
		name: "multiple",
		generations: []v1beta1.Generation{{
			Expression: `
generator.apply(
	"default",
	[
		{
			"apiVersion": dyn("apps/v1"),
			"kind":       dyn("Deployment"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
		}, {
			Expression: `
generator.apply(
	"default",
	[
		{
			"apiVersion": dyn("v1"),
			"kind":       dyn("ConfigMap"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
		}},
		wantProgs: 2,
	}, {
		name: "invalid",
		generations: []v1beta1.Generation{{
			Expression: `
generator.applyAll(
	"default",
	[
		{
			"apiVersion": dyn("apps/v1"),
			"kind":       dyn("Deployment"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
		}},
		wantProgs: 0,
		wantErrs: field.ErrorList{{
			Type:  field.ErrorTypeInvalid,
			Field: "[0].expression",
			BadValue: `
generator.applyAll(
	"default",
	[
		{
			"apiVersion": dyn("apps/v1"),
			"kind":       dyn("Deployment"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
			Detail: "ERROR: <input>:2:19: undeclared reference to 'applyAll' (in container '')\n | generator.applyAll(\n | ..................^",
		}},
	}, {
		name: "multiple invalid",
		generations: []v1beta1.Generation{{
			Expression: `
generator.apply(
	"default",
	[
		{
			"apiVersion": dyn("apps/v1"),
			"kind":       dyn("Deployment"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
		}, {
			Expression: `
generator.apply(
	[
		{
			"apiVersion": dyn("v1"),
			"kind":       dyn("ConfigMap"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
		}},
		wantProgs: 1,
		wantErrs: field.ErrorList{{
			Type:  field.ErrorTypeInvalid,
			Field: "[1].expression",
			BadValue: `
generator.apply(
	[
		{
			"apiVersion": dyn("v1"),
			"kind":       dyn("ConfigMap"),
			"metadata": dyn({
				"name":      "name",
				"namespace": "namespace",
			}),
		},
	]
)`,
			Detail: "ERROR: <input>:2:16: found no matching overload for 'apply' applied to 'generator.Context.(list(map(string, dyn)))'\n | generator.apply(\n | ...............^",
		}},
	}, {
		name: "bad type",
		generations: []v1beta1.Generation{{
			Expression: `"foo"`,
		}},
		wantProgs: 0,
		wantErrs: field.ErrorList{{
			Type:     field.ErrorTypeInvalid,
			Field:    "[0].expression",
			BadValue: `"foo"`,
			Detail:   "output is expected to be of type bool",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// NewEnv with the whole option list in one call, not NewBaseEnv() + a second
			// Extend: CostLib must be the last function-registering option, so a second
			// Extend adding more functions afterward leaves them out of the guard
			// decorator's binding registry and fails construction (env.go's chokepoint
			// comment).
			env, err := NewEnv(append(DefaultEnvOptions(),
				cel.Variable(GeneratorKey, generator.ContextType),
				generator.Lib(nil, "", versions.KyvernoLatest),
			)...)
			assert.NoError(t, err)
			gotProgs, gotErrs := CompileGenerations(nil, env, tt.generations...)
			assert.Equal(t, tt.wantErrs, gotErrs)
			assert.Equal(t, tt.wantProgs, len(gotProgs))
		})
	}
}

func TestCompileMutationWithTrace(t *testing.T) {
	env, err := NewBaseEnv()
	assert.NoError(t, err)

	t.Run("trace=false behaves exactly like CompileMutation", func(t *testing.T) {
		traced, errs := CompileMutationWithTrace(nil, env, `"hello"`, types.StringType, false)
		assert.Empty(t, errs)
		assert.NotNil(t, traced.Program)
		assert.Nil(t, traced.Traced, "no tracking twin when trace is off")
		assert.Nil(t, traced.AST, "AST must not be retained when trace is off")

		out, details, err := traced.Program.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Equal(t, "hello", out.Value())
		assert.Nil(t, details.State(), "no tracked state when the program wasn't built with tracking on")
	})

	t.Run("trace=true keeps the deciding program untracked and adds a tracking twin", func(t *testing.T) {
		traced, errs := CompileMutationWithTrace(nil, env, `"a" + "b"`, types.StringType, true)
		assert.Empty(t, errs)
		assert.NotNil(t, traced.AST, "AST must be retained when trace is on")

		// the deciding program is built exactly as without tracing, so it keeps the cost limit
		require.NotNil(t, traced.Program)
		out, details, err := traced.Program.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Equal(t, "ab", out.Value())
		assert.Nil(t, details.State(), "the deciding program must not track state")

		// the twin records per-node state for the explanation
		require.NotNil(t, traced.Traced)
		out, details, err = traced.Traced.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Equal(t, "ab", out.Value())
		require.NotNil(t, details)
		assert.NotNil(t, details.State(), "the tracking twin must record state")
	})

	t.Run("a compile error is reported the same way regardless of trace", func(t *testing.T) {
		for _, trace := range []bool{false, true} {
			traced, errs := CompileMutationWithTrace(nil, env, `1 + 1`, types.StringType, trace)
			assert.NotEmpty(t, errs, "wrong return type must still error with trace=%v", trace)
			assert.Nil(t, traced.Program)
			assert.Nil(t, traced.Traced)
			assert.Nil(t, traced.AST)
		}
	})
}

func TestCompileGenerationWithTrace(t *testing.T) {
	env, err := NewBaseEnv()
	assert.NoError(t, err)

	t.Run("trace=false behaves exactly like CompileGeneration", func(t *testing.T) {
		traced, errs := CompileGenerationWithTrace(nil, env, v1beta1.Generation{Expression: "true"}, false)
		assert.Empty(t, errs)
		assert.NotNil(t, traced.Program)
		assert.Nil(t, traced.Traced, "no tracking twin when trace is off")
		assert.Nil(t, traced.AST, "AST must not be retained when trace is off")

		_, details, err := traced.Program.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Nil(t, details.State(), "no tracked state when the program wasn't built with tracking on")
	})

	t.Run("trace=true keeps the deciding program untracked and adds a tracking twin", func(t *testing.T) {
		traced, errs := CompileGenerationWithTrace(nil, env, v1beta1.Generation{Expression: "1 + 1 == 2"}, true)
		assert.Empty(t, errs)
		assert.NotNil(t, traced.AST, "AST must be retained when trace is on")

		// the deciding program is built exactly as without tracing, so it keeps the cost limit
		require.NotNil(t, traced.Program)
		out, details, err := traced.Program.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Equal(t, true, out.Value())
		assert.Nil(t, details.State(), "the deciding program must not track state")

		// the twin records per-node state for the explanation
		require.NotNil(t, traced.Traced)
		out, details, err = traced.Traced.Eval(map[string]any{})
		assert.NoError(t, err)
		assert.Equal(t, true, out.Value())
		require.NotNil(t, details)
		assert.NotNil(t, details.State(), "the tracking twin must record state")
	})

	t.Run("compile errors match CompileGeneration regardless of trace", func(t *testing.T) {
		for _, expression := range []string{`"not a bool"`, `undefinedVar`} {
			_, want := CompileGeneration(nil, env, v1beta1.Generation{Expression: expression})
			assert.NotEmpty(t, want)
			for _, trace := range []bool{false, true} {
				traced, errs := CompileGenerationWithTrace(nil, env, v1beta1.Generation{Expression: expression}, trace)
				assert.Equal(t, want, errs, "trace=%v", trace)
				assert.Nil(t, traced.Program)
				assert.Nil(t, traced.Traced)
				assert.Nil(t, traced.AST)
			}
		}
	})
}
