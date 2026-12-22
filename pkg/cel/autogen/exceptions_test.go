package autogen

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

func newTestException(matchExpr, valExpr, msgExpr string) *policiesv1beta1.PolicyException {
	polex := &policiesv1beta1.PolicyException{}
	if matchExpr != "" {
		polex.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
			{Name: "match", Expression: matchExpr},
		}
	}
	if valExpr != "" || msgExpr != "" {
		polex.Spec.Validations = []admissionregistrationv1.Validation{
			{Expression: valExpr, MessageExpression: msgExpr},
		}
	}
	return polex
}

func TestRewriteExceptions(t *testing.T) {
	tests := []struct {
		name       string
		exceptions []*policiesv1beta1.PolicyException
		config     string
		wantMatch  string
		wantVal    string
		wantMsg    string
	}{
		{
			name:       "deployments containers expression is rewritten",
			exceptions: []*policiesv1beta1.PolicyException{newTestException("object.spec.containers.exists(c, c.name == 'nginx')", "", "")},
			config:     AutogenDefaults,
			wantMatch:  "object.spec.template.spec.containers.exists(c, c.name == 'nginx')",
		},
		{
			name:       "cronjobs containers expression is rewritten",
			exceptions: []*policiesv1beta1.PolicyException{newTestException("", "object.spec.containers.all(c, c.image.startsWith('ghcr.io/'))", "object.spec.containers[0].name + ' invalid'")},
			config:     AutogenCronjobs,
			wantVal:    "object.spec.jobTemplate.spec.template.spec.containers.all(c, c.image.startsWith('ghcr.io/'))",
			wantMsg:    "object.spec.jobTemplate.spec.template.spec.containers[0].name + ' invalid'",
		},
		{
			name: "metadata path is strictly preserved while spec is rewritten",
			exceptions: []*policiesv1beta1.PolicyException{
				newTestException(
					"object.metadata.name == 'prod' && object.spec.initContainers.size() > 0",
					"",
					"",
				),
			},
			config:    AutogenDefaults,
			wantMatch: "object.metadata.name == 'prod' && object.spec.template.spec.initContainers.size() > 0",
		},
		{
			name:       "empty config returns unchanged",
			exceptions: []*policiesv1beta1.PolicyException{newTestException("object.spec.containers.size() > 0", "", "")},
			config:     "unknown",
			wantMatch:  "object.spec.containers.size() > 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RewriteExceptions(tt.exceptions, tt.config)
			require.NoError(t, err)
			require.Len(t, got, len(tt.exceptions))

			if tt.wantMatch != "" {
				assert.Equal(t, tt.wantMatch, got[0].Spec.MatchConditions[0].Expression)
			}
			if tt.wantVal != "" {
				assert.Equal(t, tt.wantVal, got[0].Spec.Validations[0].Expression)
			}
			if tt.wantMsg != "" {
				assert.Equal(t, tt.wantMsg, got[0].Spec.Validations[0].MessageExpression)
			}
		})
	}
}

func TestRewriteExceptions_Immutability(t *testing.T) {
	origMatch := "object.spec.containers.size() > 0"
	polex := newTestException(origMatch, "", "")
	orig := []*policiesv1beta1.PolicyException{polex}

	got, err := RewriteExceptions(orig, AutogenDefaults)
	require.NoError(t, err)

	assert.Equal(t, origMatch, orig[0].Spec.MatchConditions[0].Expression, "original exception must not be mutated")
	assert.NotEqual(t, orig[0].Spec.MatchConditions[0].Expression, got[0].Spec.MatchConditions[0].Expression)
}

func TestRewriteExceptions_NilInput(t *testing.T) {
	got, err := RewriteExceptions(nil, AutogenDefaults)
	require.NoError(t, err)
	assert.Nil(t, got)

	got, err = RewriteExceptions([]*policiesv1beta1.PolicyException{}, AutogenDefaults)
	require.NoError(t, err)
	assert.Nil(t, got)
}

// An exception that reads object through an alias is not rewritten as text, so it runs against a
// Pod-shaped view of the controller and sees the pod template's spec.
func TestRewriteExceptions_AliasedObject(t *testing.T) {
	const trusted = "p.spec.?containers.orValue([]).all(c, c.image.startsWith('ghcr.io/trusted/'))"
	deployment := func(image string) map[string]any {
		return map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": "web"},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "c", "image": image}},
			}}},
		}
	}
	cronjob := func(image string) map[string]any {
		return map[string]any{
			"apiVersion": "batch/v1", "kind": "CronJob",
			"metadata": map[string]any{"name": "job"},
			"spec": map[string]any{"jobTemplate": map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "c", "image": image}},
			}}}}},
		}
	}
	const allTrusted = ".spec.?containers.orValue([]).all(c, c.image.startsWith('ghcr.io/trusted/'))"
	withLabels := func(m map[string]any, labels map[string]any) map[string]any {
		m["metadata"].(map[string]any)["labels"] = labels
		return m
	}
	withStatus := func(m map[string]any) map[string]any {
		m["status"] = map[string]any{"replicas": int64(2)}
		return m
	}
	tests := []struct {
		name   string
		config string
		expr   string
		object any
		old    any
		// reqObject and reqOld replace request.object and request.oldObject when set
		reqObject any
		reqOld    any
		want      bool
	}{
		{name: "trusted deployment", config: AutogenDefaults, expr: "cel.bind(p, object, " + trusted + ")", object: deployment("ghcr.io/trusted/a:1"), want: true},
		{name: "untrusted deployment", config: AutogenDefaults, expr: "cel.bind(p, object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "trusted cronjob", config: AutogenCronjobs, expr: "cel.bind(p, object, " + trusted + ")", object: cronjob("ghcr.io/trusted/a:1"), want: true},
		{name: "untrusted cronjob", config: AutogenCronjobs, expr: "cel.bind(p, object, " + trusted + ")", object: cronjob("docker.io/evil/a:1"), want: false},
		{name: "strict container read", config: AutogenDefaults, expr: "cel.bind(p, object, p.spec.containers.all(c, c.image.startsWith('ghcr.io/trusted/')))", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "metadata stays the controller's", config: AutogenDefaults, expr: "cel.bind(p, object, p.metadata.name == 'web')", object: deployment("x"), want: true},
		{name: "root-qualified alias, untrusted", config: AutogenDefaults, expr: "cel.bind(p, .object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root-qualified alias, trusted", config: AutogenDefaults, expr: "cel.bind(p, .object, " + trusted + ")", object: deployment("ghcr.io/trusted/a:1"), want: true},
		{name: "root-qualified request alias", config: AutogenDefaults, expr: "cel.bind(r, .request, r.object.spec.containers.all(c, c.image.startsWith('ghcr.io/trusted/')))", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root-qualified alias after a comment with a non-ASCII character", config: AutogenDefaults, expr: "// é\ncel.bind(p, .object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "alias keeps the controller's status", config: AutogenDefaults, expr: "cel.bind(p, object, p.status.replicas == 2 && p.spec.containers.size() == 1)", object: withStatus(deployment("x")), want: true},
		{name: "request alias keeps the controller's status", config: AutogenDefaults, expr: "cel.bind(r, request, r.object.status.replicas == 2)", object: withStatus(deployment("x")), want: true},
		{name: "a local object binding does not shadow .object, changed labels", config: AutogenDefaults, expr: "cel.bind(object, oldObject, .object.metadata.labels == object.metadata.labels)", object: withLabels(deployment("x"), map[string]any{"a": "b"}), old: withLabels(deployment("x"), map[string]any{"a": "c"}), want: false},
		{name: "a local object binding does not shadow .object, unchanged labels", config: AutogenDefaults, expr: "cel.bind(object, oldObject, .object.metadata.labels == object.metadata.labels)", object: withLabels(deployment("x"), map[string]any{"a": "b"}), old: withLabels(deployment("x"), map[string]any{"a": "b"}), want: true},
		{name: "a local request binding does not shadow .request", config: AutogenDefaults, expr: "cel.bind(request, {'object': {}}, .request.object.spec.containers.size() == 1)", object: deployment("x"), want: true},
		{name: "root dot, space before the name", config: AutogenDefaults, expr: "cel.bind(p, object, true) && . object" + allTrusted, object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root dot, newline before the name", config: AutogenDefaults, expr: "cel.bind(p, object, true) && .\nobject" + allTrusted, object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root dot, comment before the name", config: AutogenDefaults, expr: "cel.bind(p, object, true) && . // not .object\nobject" + allTrusted, object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root dot, oldObject spaced", config: AutogenDefaults, expr: "cel.bind(p, object, true) && . oldObject" + allTrusted, object: deployment("ghcr.io/trusted/a:1"), old: deployment("docker.io/evil/a:1"), want: false},
		{name: "root dot, request.object spaced", config: AutogenDefaults, expr: "cel.bind(p, object, true) && . request.object" + allTrusted, object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root dot after a string with an apostrophe", config: AutogenDefaults, expr: "\"a'b\" != '' && cel.bind(p, .object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "root dot after a raw string", config: AutogenDefaults, expr: "r'\\' != '' && cel.bind(p, .object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "a local binding named like the root alias does not shadow .object", config: AutogenDefaults, expr: "cel.bind(__kyverno_root_object, oldObject, .object.metadata.labels == __kyverno_root_object.metadata.labels)", object: withLabels(deployment("x"), map[string]any{"a": "b"}), old: withLabels(deployment("x"), map[string]any{"a": "c"}), want: false},
		{name: "oldObject alias on update", config: AutogenDefaults, expr: "cel.bind(p, oldObject, p.spec.containers.size() == 1)", object: deployment("x"), old: deployment("x"), want: true},
		{name: "oldObject is null on create", config: AutogenDefaults, expr: "cel.bind(p, oldObject, p == null || p.spec.containers.size() == 1)", object: deployment("x"), want: true},
		{name: "object is null on delete", config: AutogenDefaults, expr: "cel.bind(p, object, p == null)", old: deployment("x"), want: true},
		{name: "request alias", config: AutogenDefaults, expr: "cel.bind(p, request.object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "request alias, trusted", config: AutogenDefaults, expr: "cel.bind(r, request, r.object.spec.containers.all(c, c.image.startsWith('ghcr.io/trusted/')))", object: deployment("ghcr.io/trusted/a:1"), want: true},
		{name: "request alias keeps other fields", config: AutogenDefaults, expr: "cel.bind(r, request, r.operation == 'CREATE' && r.object.metadata.name == 'web')", object: deployment("x"), want: true},
		{name: "mixed alias and direct request read", config: AutogenDefaults, expr: "cel.bind(p, object, true) && request.object.spec.?containers.orValue([]).all(c, c.image.startsWith('ghcr.io/trusted/'))", object: deployment("docker.io/evil/a:1"), want: false},
		{name: "update: request.oldObject alias sees the old object", config: AutogenDefaults, expr: "cel.bind(p, request.oldObject, " + trusted + ")", object: deployment("docker.io/evil/a:1"), old: deployment("ghcr.io/trusted/a:1"), want: true},
		{name: "update: request.oldObject alias, untrusted old", config: AutogenDefaults, expr: "cel.bind(p, request.oldObject, " + trusted + ")", object: deployment("ghcr.io/trusted/a:1"), old: deployment("docker.io/evil/a:1"), want: false},
		{name: "update: mixed alias and direct request.oldObject read", config: AutogenDefaults, expr: "cel.bind(p, object, true) && request.oldObject.spec.?containers.orValue([]).all(c, c.image.startsWith('ghcr.io/trusted/'))", object: deployment("ghcr.io/trusted/a:1"), old: deployment("docker.io/evil/a:1"), want: false},
		{name: "update: mixed alias and direct request.oldObject read, cronjob", config: AutogenCronjobs, expr: "cel.bind(p, object, true) && request.oldObject.spec.?containers.orValue([]).all(c, c.image.startsWith('ghcr.io/trusted/'))", object: cronjob("ghcr.io/trusted/a:1"), old: cronjob("docker.io/evil/a:1"), want: false},
		{name: "update: request alias, cronjob", config: AutogenCronjobs, expr: "cel.bind(r, request, r.oldObject.spec.containers.all(c, c.image.startsWith('ghcr.io/trusted/')))", object: cronjob("docker.io/evil/a:1"), old: cronjob("ghcr.io/trusted/a:1"), want: true},
		{name: "request views come from the raw request.object", config: AutogenDefaults, expr: "cel.bind(p, request.object, " + trusted + ")", object: deployment("docker.io/evil/a:1"), reqObject: deployment("ghcr.io/trusted/a:1"), want: true},
		{name: "request.oldObject is null when the request has none", config: AutogenDefaults, expr: "cel.bind(p, request.oldObject, p == null)", object: deployment("x"), want: true},
		{name: "raw request.oldObject differs from oldObject, untrusted raw", config: AutogenDefaults, expr: "cel.bind(r, request, r.oldObject.spec.containers.all(c, c.image.startsWith('ghcr.io/trusted/')))", object: deployment("x"), old: deployment("ghcr.io/trusted/a:1"), reqOld: deployment("docker.io/evil/a:1"), want: false},
		{name: "raw request.oldObject differs from oldObject, trusted raw", config: AutogenDefaults, expr: "cel.bind(r, request, r.oldObject.spec.containers.all(c, c.image.startsWith('ghcr.io/trusted/')))", object: deployment("x"), old: deployment("docker.io/evil/a:1"), reqOld: deployment("ghcr.io/trusted/a:1"), want: true},
		{name: "an empty request.oldObject map stays empty", config: AutogenDefaults, expr: "cel.bind(p, request.oldObject, size(p) == 0)", object: deployment("x"), reqOld: map[string]any(nil), want: true},
		{name: "an empty request.object map stays empty", config: AutogenCronjobs, expr: "cel.bind(r, request, size(r.object) == 0 && r.oldObject.spec.containers.size() == 1)", object: cronjob("x"), old: cronjob("x"), reqObject: map[string]any(nil), want: true},
		{name: "an empty object map stays empty", config: AutogenDefaults, expr: "cel.bind(p, object, size(p) == 0)", object: map[string]any{}, want: true},
		{name: "an object without a pod template has no spec", config: AutogenDefaults, expr: "cel.bind(p, object, !has(p.spec))", object: map[string]any{"metadata": map[string]any{"name": "web"}}, want: true},
		{name: "mixed alias and direct request read, cronjob", config: AutogenCronjobs, expr: "cel.bind(p, object, true) && request.object.spec.?containers.orValue([]).all(c, c.image.startsWith('ghcr.io/trusted/'))", object: cronjob("docker.io/evil/a:1"), want: false},
		{name: "trailing comment", config: AutogenDefaults, expr: "cel.bind(p, object, p.spec.containers.size() == 1) // one container", object: deployment("x"), want: true},
	}
	env, err := cel.NewEnv(
		ext.Bindings(),
		cel.OptionalTypes(),
		cel.Variable("object", cel.DynType),
		cel.Variable("oldObject", cel.DynType),
		cel.Variable("request", cel.DynType),
	)
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.True(t, ReadsAliasedObject(tt.expr), "the expression must take the alias path")
			out, err := RewriteExceptions([]*policiesv1beta1.PolicyException{newTestException(tt.expr, "", "")}, tt.config)
			require.NoError(t, err)
			ast, issues := env.Compile(out[0].Spec.MatchConditions[0].Expression)
			require.NoError(t, issues.Err())
			prg, err := env.Program(ast)
			require.NoError(t, err)
			request := map[string]any{"operation": "CREATE"}
			for key, v := range map[string]any{"object": tt.object, "oldObject": tt.old} {
				if override := map[string]any{"object": tt.reqObject, "oldObject": tt.reqOld}[key]; override != nil {
					v = override
				}
				if v != nil {
					request[key] = v
				}
			}
			val, _, err := prg.Eval(map[string]any{
				"object": tt.object, "oldObject": tt.old,
				"request": request,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, val.Value())
		})
	}

	t.Run("a direct read is still rewritten as text", func(t *testing.T) {
		out, err := RewriteExceptions([]*policiesv1beta1.PolicyException{newTestException("object.spec.containers.size() == 1", "", "")}, AutogenDefaults)
		require.NoError(t, err)
		assert.Equal(t, "object.spec.template.spec.containers.size() == 1", out[0].Spec.MatchConditions[0].Expression)
	})

	t.Run("only the variables the expression mentions are bound", func(t *testing.T) {
		// a JSON mode policy's environment declares object but not oldObject or request
		jsonEnv, err := cel.NewEnv(ext.Bindings(), cel.OptionalTypes(), cel.Variable("object", cel.DynType))
		require.NoError(t, err)
		for name, expr := range map[string]string{
			"plain":                      "cel.bind(p, object, " + trusted + ")",
			"request in a comment":       "cel.bind(p, object, " + trusted + ") // request",
			"oldObject in a comment":     "cel.bind(p, object, " + trusted + ") // oldObject",
			"request in a string":        "cel.bind(p, object, " + trusted + ") && 'request' != 'oldObject'",
			"oldObject in a long string": "cel.bind(p, object, " + trusted + ") && 'the oldObject and request roots' != ''",
		} {
			out, err := RewriteExceptions([]*policiesv1beta1.PolicyException{newTestException(expr, "", "")}, AutogenDefaults)
			require.NoError(t, err, name)
			_, issues := jsonEnv.Compile(out[0].Spec.MatchConditions[0].Expression)
			require.NoError(t, issues.Err(), name)
		}
	})
}

func TestCodeDots(t *testing.T) {
	tests := []struct {
		expr string
		want []int
	}{
		{expr: ".object", want: []int{0}},
		{expr: ". object", want: []int{0}},
		{expr: "a.b.c", want: []int{1, 3}},
		{expr: ". // a . comment\nobject", want: []int{0}},
		{expr: ". /* a . comment */ object", want: []int{0}},
		{expr: "'a.b' + \"c.d\" + .x", want: []int{16}},
		{expr: "\"a'b\" + .x", want: []int{8}},
		{expr: "r'\\' + .x", want: []int{7}},
		{expr: "'''a.'b''' + .x", want: []int{13}},
		{expr: "'\\'.' + .x", want: []int{8}},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			assert.Equal(t, tt.want, codeDots([]rune(tt.expr)))
		})
	}
}

func TestRootAlias(t *testing.T) {
	tests := []struct {
		name string
		expr string
		want string
	}{
		{name: "unused", expr: "object.spec", want: "__kyverno_root_object"},
		{name: "used", expr: "cel.bind(__kyverno_root_object, 1, .object)", want: "__kyverno_root_object_"},
		{name: "used with a suffix", expr: "__kyverno_root_object___ + __kyverno_root_object_", want: "__kyverno_root_object____"},
		{name: "another root's alias", expr: "__kyverno_root_oldObject", want: "__kyverno_root_object"},
		{name: "in a string", expr: "'__kyverno_root_object'", want: "__kyverno_root_object_"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rootAlias("object", tt.expr)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, tt.expr, got)
		})
	}
}

func TestAliasedExceptions(t *testing.T) {
	named := func(namespace, name string, polex *policiesv1beta1.PolicyException) *policiesv1beta1.PolicyException {
		polex.Namespace, polex.Name = namespace, name
		return polex
	}
	exceptions := []*policiesv1beta1.PolicyException{
		named("", "direct", newTestException("object.spec.hostNetwork == false", "", "")),
		named("ns", "bound", newTestException("cel.bind(p, object, p.spec.hostNetwork == false)", "", "")),
		named("", "comprehension", newTestException("[object].exists(p, p.metadata.name == 'web')", "", "")),
		named("", "message", newTestException("true", "true", "string(request.object)")),
	}
	assert.Equal(t, []string{"ns/bound", "comprehension", "message"}, AliasedExceptions(exceptions, AutogenDefaults))
	assert.Equal(t, []string{"ns/bound", "comprehension", "message"}, AliasedExceptions(exceptions, AutogenCronjobs))
	assert.Empty(t, AliasedExceptions(exceptions, "no-such-config"))
	assert.Empty(t, AliasedExceptions(nil, AutogenDefaults))
}
