package compiler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/ext"
	"github.com/google/cel-go/interpreter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	apiservercel "k8s.io/apiserver/pkg/cel"
)

func newOrValueTestEnv(t *testing.T, extra ...cel.EnvOption) *cel.Env {
	t.Helper()
	declProvider := apiservercel.NewDeclTypeProvider(NamespaceType, RequestType)
	opts := make([]cel.EnvOption, 0, 5+len(extra)+len(DefaultEnvOptionsWithCompat()))
	opts = append(opts, DefaultEnvOptionsWithCompat()...)
	opts = append(opts,
		cel.Variable("object", cel.DynType),
		cel.Variable(RequestKey, RequestType.CelType()),
		cel.Types(RequestType.CelType()),
		ext.Lists(),
		ext.TwoVarComprehensions(),
	)
	baseTmp, err := cel.NewEnv()
	require.NoError(t, err)
	declOpts, err := declProvider.EnvOptions(baseTmp.CELTypeProvider())
	require.NoError(t, err)
	opts = append(opts, declOpts...)
	opts = append(opts, extra...)
	env, err := NewEnv(opts...)
	require.NoError(t, err)
	return env
}

func TestOrValueCompat_StaticTypesAndCompileChecks(t *testing.T) {
	baseEnv := newOrValueTestEnv(t)

	tests := []struct {
		name     string
		expr     string
		wantType *cel.Type
	}{
		{
			name:     "typed optional bool with bool fallback keeps bool type",
			expr:     `request.?dryRun.orValue(false)`,
			wantType: types.BoolType,
		},
		{
			name:     "typed optional string with string fallback keeps string type",
			expr:     `request.userInfo.?username.orValue("unnamed")`,
			wantType: types.StringType,
		},
		{
			name:     "typed optional map lookup with string fallback keeps string type",
			expr:     `{"env": "prod"}[?'env'].orValue('default')`,
			wantType: types.StringType,
		},
		{
			name:     "typed optional int with int fallback keeps int type",
			expr:     `optional.of(3).orValue(1)`,
			wantType: types.IntType,
		},
		{
			name:     "typed optional list with list fallback keeps list(string) type",
			expr:     `optional.of(['kubernetes']).orValue(['default'])`,
			wantType: cel.ListType(types.StringType),
		},
		{
			name:     "optional dyn receiver with bool fallback preserves dyn type",
			expr:     `object.spec.?securityContext.?runAsNonRoot.orValue(false)`,
			wantType: types.DynType,
		},
		{
			name:     "optional dyn receiver with string fallback preserves dyn type",
			expr:     `object.?count.orValue('missing')`,
			wantType: types.DynType,
		},
		{
			name:     "optional dyn receiver with string fallback compiles in arithmetic expression",
			expr:     `object.?count.orValue('missing') + 1 == 8`,
			wantType: types.BoolType,
		},
		{
			name:     "optional dyn metadata name preserves dyn type",
			expr:     `object.metadata.?name.orValue("unnamed")`,
			wantType: types.DynType,
		},
		{
			name:     "optional dyn map lookup preserves dyn type",
			expr:     `object.metadata.?labels[?'env'].orValue('default')`,
			wantType: types.DynType,
		},
		{
			name:     "optional dyn int fallback preserves dyn type",
			expr:     `object.spec.?replicas.orValue(1)`,
			wantType: types.DynType,
		},
		{
			name:     "optional dyn list fallback preserves dyn type",
			expr:     `object.spec.?finalizers.orValue(['kubernetes'])`,
			wantType: types.DynType,
		},
		{
			name:     "concrete non-optional dyn LHS preserves dyn type",
			expr:     `object.spec.runAsNonRoot.orValue(true)`,
			wantType: types.DynType,
		},
		{
			name:     "list with dyn element and string list fallback preserves list(dyn)",
			expr:     `[object.x].orValue(['a'])`,
			wantType: cel.ListType(types.DynType),
		},
		{
			name:     "map with dyn value and int map fallback preserves map(string, dyn)",
			expr:     `{"k": object.v}.orValue({"k": 1})`,
			wantType: cel.MapType(types.StringType, types.DynType),
		},
		{
			name:     "empty list with string list fallback narrows TypeParam to list(string)",
			expr:     `[].orValue(['a'])`,
			wantType: cel.ListType(types.StringType),
		},
		{
			name:     "concrete optional LHS paired with dyn RHS retains LHS type bool",
			expr:     `request.?dryRun.orValue(object.fallback)`,
			wantType: types.BoolType,
		},
		{
			name:     "concrete optional userInfo paired with dyn RHS retains string",
			expr:     `request.userInfo.?username.orValue(object.fallback)`,
			wantType: types.StringType,
		},
		{
			name:     "explicit optional.of bool retains bool type",
			expr:     `optional.of(true).orValue(false)`,
			wantType: types.BoolType,
		},
		{
			name:     "explicit optional.none() string retains string type",
			expr:     `optional.none().orValue("fallback")`,
			wantType: types.StringType,
		},
		{
			name:     "chained optional dyn orValue preserves dyn type",
			expr:     `object.metadata.?name.orValue(object.metadata.?generateName.orValue("gen-"))`,
			wantType: types.DynType,
		},
		{
			name:     "compatible concrete list with empty list literal retains list(int)",
			expr:     `[1, 2].orValue([])`,
			wantType: cel.ListType(types.IntType),
		},
		{
			name:     "nullable optional struct with null fallback keeps struct type",
			expr:     `optional.of(request).orValue(null)`,
			wantType: RequestType.CelType(),
		},
		{
			name:     "nullable optional duration with null fallback keeps duration type",
			expr:     `optional.of(duration("1s")).orValue(null)`,
			wantType: types.DurationType,
		},
		{
			name:     "nullable optional timestamp with null fallback keeps timestamp type",
			expr:     `optional.of(timestamp("2020-01-01T00:00:00Z")).orValue(null)`,
			wantType: types.TimestampType,
		},
		{
			name:     "null LHS with nullable struct fallback retains struct type",
			expr:     `null.orValue(request)`,
			wantType: RequestType.CelType(),
		},
		{
			name:     "concrete map with empty map fallback retains map(string, int)",
			expr:     `{"a": 1}.orValue({})`,
			wantType: cel.MapType(types.StringType, types.IntType),
		},
		{
			name:     "concrete duration with duration fallback retains duration",
			expr:     `duration("1s").orValue(duration("2s"))`,
			wantType: types.DurationType,
		},
		{
			name:     "enclosing negation propagates refined bool from optional(bool).orValue(dyn)",
			expr:     `!(request.?dryRun.orValue(object.fallback))`,
			wantType: types.BoolType,
		},
		{
			name:     "enclosing arithmetic propagates refined int from optional(int).orValue(dyn)",
			expr:     `optional.of(1).orValue(object.fallback) + 2`,
			wantType: types.IntType,
		},
		{
			name:     "enclosing member call propagates refined string from optional(string).orValue(dyn)",
			expr:     `optional.of("abc").orValue(object.fallback).startsWith("a")`,
			wantType: types.BoolType,
		},
		{
			name:     "enclosing list/map/select/comprehension propagate refined types",
			expr:     `[1].exists(x, has(object.k) && !request.?dryRun.orValue(object.fallback) && {"flag": request.?dryRun.orValue(object.fallback)}.flag)`,
			wantType: types.BoolType,
		},
		{
			name:     "enclosing two-var comprehension and has() select propagate refined types",
			expr:     `[1, 2].exists(i, x, has(optional.of(request).orValue(object.fallback).dryRun) && optional.of(1).orValue(object.fallback) + i + x > 0)`,
			wantType: types.BoolType,
		},
		{
			name:     "enclosing struct literal field propagates refined type",
			expr:     `kubernetes.AdmissionRequest{dryRun: request.?dryRun.orValue(object.fallback)}`,
			wantType: RequestType.CelType(),
		},
		{
			name:     "nested and root refined orValue propagates inner refinement cleanly",
			expr:     `optional.of(optional.of(1).orValue(object.fallback) + 2).orValue(object.fallback2)`,
			wantType: types.IntType,
		},
		{
			name:     "nullable opaque optional type with null fallback retains optional(string)",
			expr:     `optional.of(optional.of("a")).orValue(null)`,
			wantType: cel.OptionalType(types.StringType),
		},
		{
			name:     "null LHS with null fallback retains null_type",
			expr:     `null.orValue(null)`,
			wantType: types.NullType,
		},
		{
			name:     "field selection after optional struct orValue(null) resolves before selection",
			expr:     `optional.of(request).orValue(null).dryRun`,
			wantType: types.BoolType,
		},
		{
			name:     "parameterized container with list(null_type) fallback retains element type",
			expr:     `[request].orValue([null])`,
			wantType: cel.ListType(RequestType.CelType()),
		},
		{
			name:     "optional.none().orValue(null) retains null_type",
			expr:     `optional.none().orValue(null)`,
			wantType: types.NullType,
		},
		{
			name:     "nested orValue inside orValue(null).dryRun retains bool",
			expr:     `optional.of(optional.of(request).orValue(object.fallback)).orValue(null).dryRun`,
			wantType: types.BoolType,
		},
		{
			name:     "field selection after non-literal null-typed fallback expression retains bool",
			expr:     `optional.of(request).orValue(true ? null : null).dryRun`,
			wantType: types.BoolType,
		},
		{
			name:     "field selection after list(null_type) fallback element retains bool",
			expr:     `[request].orValue([null])[0].dryRun`,
			wantType: types.BoolType,
		},
		{
			name:     "comprehension propagates refined iterator type to dependent body orValue",
			expr:     `[optional.of("x").orValue(object.fallback)].all(x, x.orValue("y").startsWith("x"))`,
			wantType: types.BoolType,
		},
		{
			name:     "nested container orValue narrows outer list(dyn) to list(int) on recheck",
			expr:     `[optional.of(1).orValue(object.fallback)].orValue([])`,
			wantType: cel.ListType(types.IntType),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compiledAST, errs := Compile(baseEnv, tt.expr)
			require.Nil(t, errs, "expected expression %q to compile cleanly", tt.expr)
			assert.True(t, compiledAST.OutputType().IsExactType(tt.wantType),
				"expr %q got output type %s, want exact %s", tt.expr, compiledAST.OutputType(), tt.wantType)
		})
	}

	t.Run("rechecked enclosing ASTs execute cleanly at runtime without leaking synthetic variables", func(t *testing.T) {
		execCases := []struct {
			name         string
			expr         string
			object       map[string]any
			extendCompat bool
			want         any
		}{
			{
				name:   "enclosing arithmetic executes with missing fallback",
				expr:   `optional.of(1).orValue(object.fallback) + 2`,
				object: map[string]any{},
				want:   int64(3),
			},
			{
				name:   "enclosing member call executes with missing fallback",
				expr:   `optional.of("abc").orValue(object.fallback).startsWith("a")`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "enclosing 1-var comprehension using iter var executes with missing fallback",
				expr:   `[1, 2].exists(x, !optional.of(false).orValue(object.fallback) && x > 1)`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "enclosing list/map/select/comprehension executes with missing fallback",
				expr:   `[1].exists(x, has(object.k) && !request.?dryRun.orValue(object.fallback) && {"flag": request.?dryRun.orValue(object.fallback)}.flag)`,
				object: map[string]any{"k": true},
				want:   false,
			},
			{
				name:   "enclosing 2-var comprehension using iter vars executes with missing fallback",
				expr:   `[1, 2].exists(i, x, has(optional.of(request).orValue(object.fallback).dryRun) && optional.of(1).orValue(object.fallback) + i + x > 3)`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "nested and root refined orValue executes with missing fallbacks",
				expr:   `optional.of(optional.of(1).orValue(object.fallback) + 2).orValue(object.fallback2)`,
				object: map[string]any{},
				want:   int64(3),
			},
			{
				name:   "field selection after optional struct orValue(null) executes cleanly",
				expr:   `optional.of(request).orValue(null).dryRun`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "parameterized container with list(null_type) fallback element executes cleanly",
				expr:   `[request].orValue([null])[0].dryRun`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "field selection after non-literal null-typed fallback executes cleanly",
				expr:   `optional.of(request).orValue(true ? null : null).dryRun`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "null.orValue(null) executes to null",
				expr:   `null.orValue(null)`,
				object: map[string]any{},
				want:   types.NullValue,
			},
			{
				name:         "OrValueCompatEnvOptions extended after CostLibOption builds program cleanly",
				expr:         `optional.of(request).orValue(null).dryRun`,
				object:       map[string]any{},
				extendCompat: true,
				want:         true,
			},
			{
				name:   "nested orValue inside orValue(null).dryRun executes cleanly",
				expr:   `optional.of(optional.of(request).orValue(object.fallback)).orValue(null).dryRun`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "comprehension with refined iterator and body orValue executes cleanly",
				expr:   `[optional.of("x").orValue(object.fallback)].all(x, x.orValue("y").startsWith("x"))`,
				object: map[string]any{},
				want:   true,
			},
			{
				name:   "chained empty list orValue executes to empty list and preserves list type",
				expr:   `[].orValue([]).size()`,
				object: map[string]any{},
				want:   int64(0),
			},
			{
				name:   "chained empty map orValue executes to empty map and preserves map type",
				expr:   `{}.orValue({}).size()`,
				object: map[string]any{},
				want:   int64(0),
			},
			{
				name:   "nested container orValue narrows outer list and executes cleanly",
				expr:   `[optional.of(1).orValue(object.fallback)].orValue([])[0] + 2`,
				object: map[string]any{},
				want:   int64(3),
			},
			{
				name:   "optional dyn receiver with string fallback preserves dyn and executes arithmetic on runtime int",
				expr:   `object.?count.orValue('missing') + 1 == 8`,
				object: map[string]any{"count": 7},
				want:   true,
			},
			{
				name:   "concrete dyn receiver with string fallback preserves dyn and executes arithmetic on runtime int",
				expr:   `object.count.orValue('missing') + 1 == 8`,
				object: map[string]any{"count": 7},
				want:   true,
			},
			{
				name:   "dyn receiver with empty list fallback preserves dyn and executes arithmetic on runtime int",
				expr:   `object.fallback.orValue([]) + 1 == 8`,
				object: map[string]any{"fallback": 7},
				want:   true,
			},
			{
				name:   "list with dyn element and string list fallback preserves list(dyn) for runtime int",
				expr:   `[object.x].orValue(['missing'])[0] + 1 == 8`,
				object: map[string]any{"x": 7},
				want:   true,
			},
			{
				name:   "map with dyn value and string map fallback preserves map(string, dyn) for runtime int",
				expr:   `{"k": object.v}.orValue({"k": "missing"})["k"] + 1 == 8`,
				object: map[string]any{"v": 7},
				want:   true,
			},
			{
				name:   "optional.none receiver with optional container fallback resolves inner value",
				expr:   `optional.none().orValue(optional.of("x")).orValue("y")`,
				object: map[string]any{},
				want:   "x",
			},
			{
				name:   "concrete null receiver with optional container fallback returns null",
				expr:   `null.orValue(optional.of("x"))`,
				object: map[string]any{},
				want:   types.NullValue,
			},
			{
				name:   "null list element paired with dyn list widens slot to dyn",
				expr:   `[null].orValue([object.x])[0]`,
				object: map[string]any{"x": 7},
				want:   types.NullValue,
			},
			{
				name:   "null list element paired with dyn list compiles enclosing arithmetic",
				expr:   `optional.none().orValue([object.x])[0] + 1 == 8`,
				object: map[string]any{"x": 7},
				want:   true,
			},
		}
		for _, tc := range execCases {
			t.Run(tc.name, func(t *testing.T) {
				env := baseEnv
				if tc.extendCompat {
					declProvider := apiservercel.NewDeclTypeProvider(NamespaceType, RequestType)
					opts := make([]cel.EnvOption, 0, 5+len(DefaultEnvOptions()))
					opts = append(opts, DefaultEnvOptions()...)
					opts = append(opts,
						cel.Variable("object", cel.DynType),
						cel.Variable(RequestKey, RequestType.CelType()),
						cel.Types(RequestType.CelType()),
						ext.Lists(),
						ext.TwoVarComprehensions(),
					)
					baseTmp, err := cel.NewEnv()
					require.NoError(t, err)
					declOpts, err := declProvider.EnvOptions(baseTmp.CELTypeProvider())
					require.NoError(t, err)
					opts = append(opts, declOpts...)
					env, err = NewEnv(opts...)
					require.NoError(t, err)
					require.False(t, env.HasLibrary("kyverno.orValueCompat"), "fixture must start without kyverno.orValueCompat")
					env, err = env.Extend(OrValueCompatEnvOptions()...)
					require.NoError(t, err)
					require.True(t, env.HasLibrary("kyverno.orValueCompat"))
				}
				compiledAST, errs := Compile(env, tc.expr)
				require.Nil(t, errs, "expected expression %q to compile cleanly", tc.expr)
				prog, err := NewProgram(env, compiledAST)
				require.NoError(t, err)

				out, _, evalErr := prog.ContextEval(context.Background(), map[string]any{
					"object":  tc.object,
					"request": map[string]any{"dryRun": true},
				})
				require.NoError(t, evalErr)
				if tc.want == types.NullValue {
					assert.Equal(t, types.NullValue, out)
				} else {
					assert.Equal(t, tc.want, out.Value())
				}
			})
		}
	})

	t.Run("mismatched LHS and RHS fail compile check", func(t *testing.T) {
		badCases := []struct {
			name    string
			expr    string
			wantErr string
		}{
			{name: "typed optional string with int fallback", expr: `optional.of("hello").orValue(123)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "typed optional bool with string fallback", expr: `optional.of(true).orValue("nope")`, wantErr: "found no matching overload for 'orValue'"},
			{name: "typed optional int with double fallback", expr: `optional.of(1).orValue(2.0)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "typed optional string with null fallback rejected (not nullable)", expr: `optional.of("a").orValue(null)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "null LHS with non-nullable string fallback rejected", expr: `null.orValue("bad")`, wantErr: "found no matching overload for 'orValue'"},
			{name: "concrete string with bool fallback", expr: `"hello".orValue(false)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "concrete int with string fallback", expr: `123.orValue("abc")`, wantErr: "found no matching overload for 'orValue'"},
			{name: "concrete int with double fallback", expr: `1.orValue(2.0)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "concrete list(int) with string fallback", expr: `[1].orValue("bad")`, wantErr: "found no matching overload for 'orValue'"},
			{name: "concrete list(int) with list(string) fallback", expr: `[1].orValue(["bad"])`, wantErr: "found no matching overload for 'orValue'"},
			{name: "concrete map(string, int) with map(string, string) fallback", expr: `{"a": 1}.orValue({"b": "bad"})`, wantErr: "found no matching overload for 'orValue'"},
			{name: "opaque duration with timestamp fallback rejected", expr: `duration("1s").orValue(timestamp("2020-01-01T00:00:00Z"))`, wantErr: "found no matching overload for 'orValue'"},
			{name: "nested optional preserves inner string and rejects outer int", expr: `optional.of(optional.of("hello")).orValue(optional.none()).orValue(123)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "opaque optional parameter mismatch rejected", expr: `optional.of(optional.of(1)).orValue(optional.of("a"))`, wantErr: "found no matching overload for 'orValue'"},
			{name: "enclosing addition rejects refined string + int", expr: `optional.of("x").orValue(object.fallback) + 1`, wantErr: "found no matching overload for '_+_'"},
			{name: "enclosing negation rejects refined string", expr: `!optional.of("x").orValue(object.fallback)`, wantErr: "found no matching overload for '!_'"},
			{name: "enclosing comprehension rejects refined string predicate", expr: `[1].exists(x, optional.of("x").orValue(object.fallback))`, wantErr: "expected type 'bool'"},
			{name: "root refined orValue does not mask invalid inner operator", expr: `optional.of(optional.of("x").orValue(object.fallback) + 1).orValue(object.fallback2)`, wantErr: "found no matching overload for '_+_'"},
			{name: "outer refined orValue does not mask invalid inner operator under parent op", expr: `optional.of(optional.of("x").orValue(object.fallback) + 1).orValue(object.fallback2) + 2`, wantErr: "found no matching overload for '_+_'"},
			{name: "struct literal rejects mismatched refined field type", expr: `kubernetes.AdmissionRequest{dryRun: optional.of("not-bool").orValue(object.fallback)}`, wantErr: "expected type of field 'dryRun'"},
			{name: "struct literal rejects invalid enclosing op inside field", expr: `kubernetes.AdmissionRequest{name: optional.of(1).orValue(object.fallback) + "x"}`, wantErr: "found no matching overload for '_+_'"},
			{name: "field selection after optional struct orValue(null) rejects unknown field", expr: `optional.of(request).orValue(null).nonExistentField`, wantErr: "undefined field 'nonExistentField'"},
			{name: "non-root null.orValue(null) rejects addition", expr: `null.orValue(null) + 1`, wantErr: "found no matching overload for '_+_'"},
			{name: "non-root null.orValue(null) rejects negation", expr: `!null.orValue(null)`, wantErr: "found no matching overload for '!_'"},
			{name: "non-root null.orValue(null) rejects field selection", expr: `null.orValue(null).dryRun`, wantErr: "does not support field selection"},
			{name: "non-root optional.none().orValue(null) rejects addition", expr: `optional.none().orValue(null) + 1`, wantErr: "found no matching overload for '_+_'"},
			{name: "non-root optional.none().orValue(null) rejects negation", expr: `!optional.none().orValue(null)`, wantErr: "found no matching overload for '!_'"},
			{name: "field selection after non-literal null-typed fallback rejects unknown field", expr: `optional.of(request).orValue(true ? null : null).nonExistentField`, wantErr: "undefined field 'nonExistentField'"},
			{name: "field selection after list(null_type) fallback element rejects unknown field", expr: `[request].orValue([null])[0].nonExistentField`, wantErr: "undefined field 'nonExistentField'"},
			{name: "comprehension preserves refined string iterator type and rejects int orValue", expr: `[optional.of("x").orValue(object.fallback)].all(x, x.orValue(1) > 0)`, wantErr: "found no matching overload for 'orValue' applied to '(string, int)'"},
			{name: "chained empty list orValue preserves list(dyn) and rejects bool", expr: `[].orValue([]).orValue(false)`, wantErr: "found no matching overload for 'orValue' applied to '(list(dyn), bool)'"},
			{name: "chained empty map orValue preserves map(dyn, dyn) and rejects bool", expr: `{}.orValue({}).orValue(false)`, wantErr: "found no matching overload for 'orValue' applied to '(map(dyn, dyn), bool)'"},
			{name: "chained empty list with dyn fallback preserves list(dyn) and rejects bool", expr: `[].orValue(object.fallback).orValue(false)`, wantErr: "found no matching overload for 'orValue' applied to '(list(dyn), bool)'"},
			{name: "list with dyn element and empty list fallback preserves list(dyn) and rejects bool", expr: `[object.x].orValue([]).orValue(false)`, wantErr: "found no matching overload for 'orValue' applied to '(list(dyn), bool)'"},
			{name: "optional.none with string fallback narrows TypeParam and rejects int addition", expr: `optional.none().orValue("missing") + 1`, wantErr: "found no matching overload for '_+_'"},
			{name: "empty list with string list fallback narrows TypeParam and rejects int addition", expr: `[].orValue(["missing"])[0] + 1`, wantErr: "found no matching overload for '_+_'"},
			{name: "null with optional(string) fallback preserves optional(string) and rejects int orValue", expr: `null.orValue(optional.of("x")).orValue(123)`, wantErr: "found no matching overload for 'orValue'"},
			{name: "chained nested optional(string) preserves opaque optional type and rejects bool", expr: `optional.of(optional.of("x")).orValue(optional.of("y")).orValue(false)`, wantErr: "found no matching overload for 'orValue' applied to '(optional_type(string), bool)'"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, errs := Compile(baseEnv, tc.expr)
				require.NotNil(t, errs, "expected type mismatch error for %q", tc.expr)
				assert.Contains(t, errs.Error(), tc.wantErr)
			})
		}
	})

	t.Run("CompileValidation and CompileMatchConditions accept top-level orValue expressions", func(t *testing.T) {
		for _, traceMode := range []bool{false, true} {
			t.Run(fmt.Sprintf("trace=%v", traceMode), func(t *testing.T) {
				valRule := admissionregistrationv1.Validation{
					Expression:        `object.metadata.?name.orValue(object.metadata.generateName) == "web-1"`,
					MessageExpression: `object.metadata.?name.orValue(object.metadata.generateName) + " invalid"`,
				}
				compiledVal, errs := CompileValidation(field.NewPath("spec", "validations").Index(0), baseEnv, valRule, traceMode)
				require.Empty(t, errs, "CompileValidation(trace=%v) failed", traceMode)
				require.NotNil(t, compiledVal.Program)
				require.NotNil(t, compiledVal.MessageExpression)

				out, _, evalErr := compiledVal.Program.ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"metadata": map[string]any{"name": "web-1"}},
					"request": map[string]any{},
				})
				require.NoError(t, evalErr)
				assert.Equal(t, true, out.Value())

				msgOut, _, msgErr := compiledVal.MessageExpression.ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"metadata": map[string]any{"generateName": "web-"}},
					"request": map[string]any{},
				})
				require.NoError(t, msgErr)
				assert.Equal(t, "web- invalid", msgOut.Value())

				if traceMode {
					require.NotNil(t, compiledVal.Traced)
					compiledAST, compileErr := Compile(baseEnv, valRule.Expression)
					require.Nil(t, compileErr)

					tracedOut, details, traceErr := compiledVal.Traced.ContextEval(context.Background(), map[string]any{
						"object":  map[string]any{"metadata": map[string]any{"name": "web-1"}},
						"request": map[string]any{},
					})
					require.NoError(t, traceErr)
					assert.Equal(t, true, tracedOut.Value())
					require.NotNil(t, details)
					require.NotNil(t, details.State())

					// Confirm short-circuited RHS node (generateName) was never evaluated into EvalState.
					checkedAST := ast.NavigateAST(compiledAST.NativeRep())
					var genNameIDs []int64
					for _, sel := range ast.MatchDescendants(checkedAST, func(n ast.NavigableExpr) bool {
						return n.Kind() == ast.SelectKind && n.AsSelect().FieldName() == "generateName"
					}) {
						genNameIDs = append(genNameIDs, sel.ID())
					}
					require.NotEmpty(t, genNameIDs)
					for _, id := range genNameIDs {
						_, recorded := details.State().Value(id)
						assert.False(t, recorded, "short-circuited RHS node %d must not be recorded in EvalState", id)
					}
				}

				mc := admissionregistrationv1.MatchCondition{
					Name:       "check-flag",
					Expression: `request.?dryRun.orValue(object.fallback)`,
				}
				compiledMC, tracedMC, errs := CompileMatchConditionsWithTrace(field.NewPath("spec", "matchConditions"), baseEnv, traceMode, mc)
				require.Empty(t, errs, "CompileMatchConditionsWithTrace(trace=%v) failed", traceMode)
				require.Len(t, compiledMC, 1)
				mcOut, _, mcErr := compiledMC[0].ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"fallback": false},
					"request": map[string]any{"dryRun": true},
				})
				require.NoError(t, mcErr)
				assert.Equal(t, true, mcOut.Value())
				if traceMode {
					require.Len(t, tracedMC, 1)
					tracedMCOut, _, tracedMCErr := tracedMC[0].Traced.ContextEval(context.Background(), map[string]any{
						"object":  map[string]any{"fallback": false},
						"request": map[string]any{},
					})
					require.NoError(t, tracedMCErr)
					assert.Equal(t, false, tracedMCOut.Value())
				}

				ann := admissionregistrationv1.AuditAnnotation{
					Key:             "workload-name",
					ValueExpression: `object.metadata.?name.orValue("unnamed")`,
				}
				compiledAnn, errs := CompileAuditAnnotations(field.NewPath("spec", "auditAnnotations"), baseEnv, ann)
				require.Empty(t, errs)
				require.Contains(t, compiledAnn, "workload-name")
				annOut, _, annErr := compiledAnn["workload-name"].ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"metadata": map[string]any{}},
					"request": map[string]any{},
				})
				require.NoError(t, annErr)
				assert.Equal(t, "unnamed", annOut.Value())

				bareValRule := admissionregistrationv1.Validation{
					Expression:        `object.spec.?securityContext.?runAsNonRoot.orValue(false)`,
					MessageExpression: `object.metadata.?name.orValue("unnamed")`,
				}
				bareCompiledVal, bareErrs := CompileValidation(field.NewPath("spec", "validations").Index(1), baseEnv, bareValRule, traceMode)
				require.Empty(t, bareErrs, "bare CompileValidation(trace=%v) failed", traceMode)
				bareOut, _, bareEvalErr := bareCompiledVal.Program.ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"metadata": map[string]any{}, "spec": map[string]any{}},
					"request": map[string]any{},
				})
				require.NoError(t, bareEvalErr)
				assert.Equal(t, false, bareOut.Value())
				bareMsgOut, _, bareMsgErr := bareCompiledVal.MessageExpression.ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"metadata": map[string]any{}},
					"request": map[string]any{},
				})
				require.NoError(t, bareMsgErr)
				assert.Equal(t, "unnamed", bareMsgOut.Value())

				chainedMsgRule := admissionregistrationv1.Validation{
					Expression:        `object.spec.?securityContext.?runAsNonRoot.orValue(false)`,
					MessageExpression: `object.metadata.?name.orValue(object.metadata.?generateName.orValue("unnamed"))`,
				}
				chainedCompiled, chainedErrs := CompileValidation(field.NewPath("spec", "validations").Index(2), baseEnv, chainedMsgRule, false)
				require.Empty(t, chainedErrs)
				chainedMsgOut, _, chainedMsgErr := chainedCompiled.MessageExpression.ContextEval(context.Background(), map[string]any{
					"object":  map[string]any{"metadata": map[string]any{}},
					"request": map[string]any{},
				})
				require.NoError(t, chainedMsgErr)
				assert.Equal(t, "unnamed", chainedMsgOut.Value())

				_, badFallbackErrs := CompileValidation(field.NewPath("spec", "validations").Index(3), baseEnv, admissionregistrationv1.Validation{
					Expression: `object.spec.?securityContext.?runAsNonRoot.orValue(123)`,
				}, false)
				require.NotEmpty(t, badFallbackErrs)
				assert.Contains(t, badFallbackErrs.ToAggregate().Error(), "output is expected to be of type bool")
			})
		}
	})
}

func TestOrValueCompat_LazyShortCircuitAndSemantics(t *testing.T) {
	var rhsCalls atomic.Int64

	env := newOrValueTestEnv(t,
		cel.Function("probe",
			cel.Overload("probe_string",
				[]*cel.Type{cel.StringType},
				cel.StringType,
				cel.UnaryBinding(func(arg ref.Val) ref.Val {
					rhsCalls.Add(1)
					return arg
				}),
			),
		),
	)

	tests := []struct {
		name         string
		expr         string
		object       map[string]any
		request      map[string]any
		wantVal      any
		wantCalls    int64
		wantErrSub   string
		wantResource bool
	}{
		{
			name:      "optional present short-circuits RHS missing field",
			expr:      `object.metadata.?name.orValue(probe(object.metadata.generateName))`,
			object:    map[string]any{"metadata": map[string]any{"name": "web-1"}},
			wantVal:   "web-1",
			wantCalls: 0,
		},
		{
			name:      "optional absent evaluates RHS fallback",
			expr:      `object.metadata.?name.orValue(probe(object.metadata.generateName))`,
			object:    map[string]any{"metadata": map[string]any{"generateName": "web-"}},
			wantVal:   "web-",
			wantCalls: 1,
		},
		{
			name:      "concrete optional dryRun with dyn fallback returns dryRun without calling RHS",
			expr:      `request.?dryRun.orValue(probe("fallback") == "x")`,
			request:   map[string]any{"dryRun": true},
			wantVal:   true,
			wantCalls: 0,
		},
		{
			name:      "optional present does not invoke RHS probe function",
			expr:      `object.metadata.?name.orValue(probe("fallback"))`,
			object:    map[string]any{"metadata": map[string]any{"name": "web-1"}},
			wantVal:   "web-1",
			wantCalls: 0,
		},
		{
			name:      "optional absent invokes RHS probe function once",
			expr:      `object.metadata.?name.orValue(probe("fallback"))`,
			object:    map[string]any{"metadata": map[string]any{}},
			wantVal:   "fallback",
			wantCalls: 1,
		},
		{
			name:      "concrete non-optional LHS present returns LHS and skips RHS probe",
			expr:      `object.metadata.name.orValue(probe("fallback"))`,
			object:    map[string]any{"metadata": map[string]any{"name": "concrete-1"}},
			wantVal:   "concrete-1",
			wantCalls: 0,
		},
		{
			name:      "concrete non-optional LHS absent absorbs missing-key error and calls RHS probe",
			expr:      `object.metadata.name.orValue(probe("fallback"))`,
			object:    map[string]any{"metadata": map[string]any{}},
			wantVal:   "fallback",
			wantCalls: 1,
		},
		{
			name:      "concrete v0.27 list field compat returns list and skips RHS probe",
			expr:      `object.spec.volumeMounts.orValue([{"name": probe("fallback")}])[0].name`,
			object:    map[string]any{"spec": map[string]any{"volumeMounts": []any{map[string]any{"name": "vol-a"}}}},
			wantVal:   "vol-a",
			wantCalls: 0,
		},
		{
			name:      "optional present short-circuits runtime-erroring RHS",
			expr:      `object.spec.?count.orValue(1 / 0 + int(probe("0")))`,
			object:    map[string]any{"spec": map[string]any{"count": 7}},
			wantVal:   int64(7),
			wantCalls: 0,
		},
		{
			name:      "constant optional.of evaluates cleanly with OptOptimize",
			expr:      `optional.of(string(1)).orValue(probe("b"))`,
			object:    map[string]any{},
			wantVal:   "1",
			wantCalls: 0,
		},
		{
			name:      "constant optional.none evaluates fallback cleanly with OptOptimize",
			expr:      `([string(1)].size() == 1 ? optional.none() : optional.of("x")).orValue(probe("b"))`,
			object:    map[string]any{},
			wantVal:   "b",
			wantCalls: 1,
		},
		{
			name:      "constant concrete LHS short-circuits dividing-by-zero RHS",
			expr:      `"a".orValue(string(1 / 0) + probe("b"))`,
			object:    map[string]any{},
			wantVal:   "a",
			wantCalls: 0,
		},
		{
			name:       "optional absent propagates runtime error from RHS",
			expr:       `object.spec.?count.orValue(1 / 0)`,
			object:     map[string]any{"spec": map[string]any{}},
			wantErrSub: "division by zero",
			wantCalls:  0,
		},
		{
			name:      "concrete present short-circuits hazardous RHS expression",
			expr:      `object.metadata.name.orValue(string(lists.range(60000).size()) + probe("b"))`,
			object:    map[string]any{"metadata": map[string]any{"name": "ok"}},
			wantVal:   "ok",
			wantCalls: 0,
		},
		{
			name:         "optional absent still enforces guard on RHS",
			expr:         `object.spec.?items.orValue(lists.range(60000))`,
			object:       map[string]any{"spec": map[string]any{}},
			wantErrSub:   "argument or guard limit exceeded",
			wantResource: true,
			wantCalls:    0,
		},
		{
			name:         "resource-erroring LHS propagates error without calling RHS probe",
			expr:         `lists.range(60000).orValue([int(probe("0"))])`,
			object:       map[string]any{},
			wantErrSub:   "argument or guard limit exceeded",
			wantResource: true,
			wantCalls:    0,
		},
		{
			name:      "orValue(null) on present optional struct returns struct field",
			expr:      `optional.of(request).orValue(null).dryRun`,
			object:    map[string]any{},
			request:   map[string]any{"dryRun": true},
			wantVal:   true,
			wantCalls: 0,
		},
		{
			name:      "orValue(null) on absent optional returns null",
			expr:      `optional.none().orValue(null)`,
			object:    map[string]any{},
			wantVal:   types.NullValue,
			wantCalls: 0,
		},
		{
			name:      "orValue(null) on missing concrete LHS absorbs error and returns null",
			expr:      `object.missing.orValue(null)`,
			object:    map[string]any{},
			wantVal:   types.NullValue,
			wantCalls: 0,
		},
		{
			name:      "dynamic optional int with matching present int returns sum and skips probe",
			expr:      `object.spec.?replicas.orValue(int(probe("1"))) + 2`,
			object:    map[string]any{"spec": map[string]any{"replicas": 7}},
			wantVal:   int64(9),
			wantCalls: 0,
		},
		{
			name:      "dynamic optional int with absent key invokes probe and returns sum",
			expr:      `object.spec.?replicas.orValue(int(probe("1"))) + 2`,
			object:    map[string]any{"spec": map[string]any{}},
			wantVal:   int64(3),
			wantCalls: 1,
		},
		{
			name:       "dynamic optional int with wrong-typed present string fails at runtime without calling probe",
			expr:       `object.spec.?replicas.orValue(int(probe("1"))) + 2`,
			object:     map[string]any{"spec": map[string]any{"replicas": "bad"}},
			wantErrSub: "no such overload",
			wantCalls:  0,
		},
		{
			name:       "dynamic optional int with wrong-typed present null fails at runtime without calling probe",
			expr:       `object.spec.?replicas.orValue(int(probe("1"))) + 2`,
			object:     map[string]any{"spec": map[string]any{"replicas": nil}},
			wantErrSub: "traits.Adder",
			wantCalls:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rhsCalls.Store(0)
			compiledAST, compileErr := Compile(env, tt.expr)
			require.Nil(t, compileErr)

			prog, err := NewProgram(env, compiledAST)
			require.NoError(t, err)

			req := tt.request
			if req == nil {
				req = map[string]any{}
			}
			out, details, err := prog.ContextEval(context.Background(), map[string]any{
				"object":  tt.object,
				"request": req,
			})
			if tt.wantErrSub != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrSub)
				assert.Equal(t, tt.wantResource, IsResourceError(err))
				assert.Equal(t, tt.wantCalls, rhsCalls.Load())
				return
			}
			require.NoError(t, err)
			require.NotNil(t, details)
			if tt.wantVal == types.NullValue {
				assert.Equal(t, types.NullValue, out)
			} else {
				assert.Equal(t, tt.wantVal, out.Value())
			}
			assert.Equal(t, tt.wantCalls, rhsCalls.Load())
		})
	}

	t.Run("short-circuited RHS incurs zero ActualCost", func(t *testing.T) {
		expr := `object.metadata.?name.orValue("a" + "b" + "c" + probe("d"))`
		compiledAST, compileErr := Compile(env, expr)
		require.Nil(t, compileErr)
		prog, err := NewProgram(env, compiledAST)
		require.NoError(t, err)

		rhsCalls.Store(0)
		_, presentDetails, err := prog.ContextEval(context.Background(), map[string]any{
			"object":  map[string]any{"metadata": map[string]any{"name": "ok"}},
			"request": map[string]any{},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), rhsCalls.Load())
		require.NotNil(t, presentDetails.ActualCost())
		presentCost := *presentDetails.ActualCost()

		_, absentDetails, err := prog.ContextEval(context.Background(), map[string]any{
			"object":  map[string]any{"metadata": map[string]any{}},
			"request": map[string]any{},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(1), rhsCalls.Load())
		require.NotNil(t, absentDetails.ActualCost())
		absentCost := *absentDetails.ActualCost()

		assert.Less(t, presentCost, absentCost, "short-circuited evaluation must cost strictly less than evaluating RHS")
	})

	t.Run("lazyOrValue Eval delegates to Exec", func(t *testing.T) {
		var rhsEvalCalls atomic.Int64
		countingRHS := &countingInterpretable{
			id:    12,
			calls: &rhsEvalCalls,
			val:   types.String("fallback"),
		}

		node := &lazyOrValue{
			id:  1,
			lhs: interpreter.NewConstValue(2, types.String("direct-eval")),
			rhs: countingRHS,
		}
		assert.Equal(t, int64(1), node.ID())
		assert.Equal(t, "direct-eval", node.Eval(interpreter.EmptyActivation()).Value())
		assert.Equal(t, int64(0), rhsEvalCalls.Load())

		var nilOpt *types.Optional
		var nilErr *types.Err
		unk := types.NewUnknown(1, nil)

		cases := []struct {
			name      string
			lhsVal    ref.Val
			wantCalls int64
			wantErr   error
			wantVal   ref.Val
		}{
			{
				name:      "resource error LHS preserves error and skips RHS",
				lhsVal:    types.WrapErr(ErrCostLimitExceeded),
				wantCalls: 0,
				wantErr:   ErrCostLimitExceeded,
			},
			{
				name:      "context.Canceled Err LHS preserves error and skips RHS",
				lhsVal:    types.WrapErr(context.Canceled),
				wantCalls: 0,
				wantErr:   context.Canceled,
			},
			{
				name:      "context.DeadlineExceeded Err LHS preserves error and skips RHS",
				lhsVal:    types.WrapErr(context.DeadlineExceeded),
				wantCalls: 0,
				wantErr:   context.DeadlineExceeded,
			},
			{
				name:      "types.Unknown LHS returns unknown and skips RHS",
				lhsVal:    unk,
				wantCalls: 0,
				wantVal:   unk,
			},
			{
				name:      "ordinary error LHS evaluates counting RHS once",
				lhsVal:    types.NewErr("no such key"),
				wantCalls: 1,
				wantVal:   types.String("fallback"),
			},
			{
				name:      "typed-nil optional LHS evaluates counting RHS once",
				lhsVal:    nilOpt,
				wantCalls: 1,
				wantVal:   types.String("fallback"),
			},
			{
				name:      "typed-nil Err LHS evaluates counting RHS once without panicking",
				lhsVal:    nilErr,
				wantCalls: 1,
				wantVal:   types.String("fallback"),
			},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rhsEvalCalls.Store(0)
				n := &lazyOrValue{
					id:  int64(10 + idx*2),
					lhs: interpreter.NewConstValue(int64(11+idx*2), tc.lhsVal),
					rhs: countingRHS,
				}
				out := n.Eval(interpreter.EmptyActivation())
				assert.Equal(t, tc.wantCalls, rhsEvalCalls.Load())
				if tc.wantErr != nil {
					require.True(t, types.IsError(out))
					errVal, ok := out.(*types.Err)
					require.True(t, ok)
					assert.ErrorIs(t, errVal.Unwrap(), tc.wantErr)
					return
				}
				assert.Equal(t, tc.wantVal, out)
			})
		}
	})

	t.Run("canceled or timed-out context on LHS comprehension preserves error and skips RHS probe", func(t *testing.T) {
		compiledAST, compileErr := Compile(env, `lists.range(200).all(i, i >= 0).orValue(probe("fallback") == "x")`)
		require.Nil(t, compileErr)
		prog, err := NewProgram(env, compiledAST, cel.InterruptCheckFrequency(1))
		require.NoError(t, err)

		ctxCases := []struct {
			name    string
			makeCtx func() (context.Context, context.CancelFunc)
			wantErr error
		}{
			{
				name: "context.Canceled",
				makeCtx: func() (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, cancel
				},
				wantErr: context.Canceled,
			},
			{
				name: "context.DeadlineExceeded",
				makeCtx: func() (context.Context, context.CancelFunc) {
					return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				},
				wantErr: context.DeadlineExceeded,
			},
		}

		for _, tc := range ctxCases {
			t.Run(tc.name, func(t *testing.T) {
				rhsCalls.Store(0)
				ctx, cancel := tc.makeCtx()
				defer cancel()

				_, _, evalErr := prog.ContextEval(ctx, map[string]any{
					"object":  map[string]any{},
					"request": map[string]any{},
				})
				require.Error(t, evalErr)
				assert.ErrorIs(t, evalErr, tc.wantErr)
				assert.Equal(t, int64(0), rhsCalls.Load())
			})
		}
	})
}

type countingInterpretable struct {
	id    int64
	calls *atomic.Int64
	val   ref.Val
}

func (c *countingInterpretable) ID() int64 { return c.id }

func (c *countingInterpretable) Eval(interpreter.Activation) ref.Val {
	c.calls.Add(1)
	return c.val
}

func (c *countingInterpretable) Exec(*interpreter.ExecutionFrame) ref.Val {
	c.calls.Add(1)
	return c.val
}
