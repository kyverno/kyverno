package autogen

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRootQualifiedRoots: a leading dot qualifies a name from the root, so
// .object is the same root as object and not a field selection.
func TestRootQualifiedRoots(t *testing.T) {
	repl := Replacement{From: "spec", To: "spec.template.spec"}
	rewritten := map[string]string{
		".object.spec.x":                       ".object.spec.template.spec.x",
		".oldObject.spec.x":                    ".oldObject.spec.template.spec.x",
		"  .object.spec.x":                     "  .object.spec.template.spec.x",
		"a && .object.spec.x":                  "a && .object.spec.template.spec.x",
		"f(.object.spec.x, .object.spec.y)":    "f(.object.spec.template.spec.x, .object.spec.template.spec.y)",
		"[.object.spec.x]":                     "[.object.spec.template.spec.x]",
		"{'a': .object.spec.x}":                "{'a': .object.spec.template.spec.x}",
		"a ? .object.spec.x : .object.spec.y":  "a ? .object.spec.template.spec.x : .object.spec.template.spec.y",
		"a ?.object.spec.x : b":                "a ?.object.spec.template.spec.x : b",
		"!.object.spec.x":                      "!.object.spec.template.spec.x",
		"c in .object.spec.x":                  "c in .object.spec.template.spec.x",
		"a ==\n// the spec.\n.object.spec.x":   "a ==\n// the spec.\n.object.spec.template.spec.x",
		".request.object.spec.x":               ".request.object.spec.template.spec.x",
		"a && // see the docs.\nobject.spec.x": "a && // see the docs.\nobject.spec.template.spec.x",
		"a && .request.?object.spec.x":         "a && .request.?object.spec.template.spec.x",
	}
	for expr, want := range rewritten {
		assert.Equal(t, want, string(repl.Apply([]byte(expr))), "%q", expr)
		assert.Equal(t, want, string(ApplyMutatingCEL([]byte(expr), "deployments")), "mutating %q", expr)
	}
	for _, expr := range []string{
		"a.object.spec.x",
		"a .object.spec.x",
		"a /* c */ .object.spec.x",
		"a // c\n.object.spec.x",
		"x. // comment.\nobject.spec",
		"x.? // comment.\nobject.spec",
		"x.\n// comment.\noldObject.spec",
		"x.?\n// comment.\noldObject.spec",
		"f().object.spec.x",
		"a[0].object.spec.x",
		"{'a': 1}.object.spec.x",
		"'a'.object.spec.x",
		"a.in.object.spec.x",
		"within.object.spec.x",
		"a..object.spec.x",
		"a.request.object.spec.x",
		".a.object.spec.x",
	} {
		assert.Equal(t, expr, string(repl.Apply([]byte(expr))), "%q", expr)
	}
	// CEL treats a form feed as whitespace, so it does not make a dot root-qualified
	for _, expr := range []string{
		"variables.a\f.object.spec.x",
		"variables.a\f.oldObject.spec.x",
	} {
		assert.Equal(t, expr, string(repl.Apply([]byte(expr))), "%q", expr)
		assert.Equal(t, expr, string(ApplyMutatingCEL([]byte(expr), "deployments")), "mutating %q", expr)
	}
}

// BenchmarkApplyRootQualified: the cost of a rewrite grows with the length of the
// expression, not with its square, however many roots are root-qualified.
func BenchmarkApplyRootQualified(b *testing.B) {
	repl := Replacement{From: "spec", To: "spec.template.spec"}
	for _, n := range []int{100, 400, 1600} {
		data := []byte(strings.Repeat(".object.spec.x && ", n) + "true")
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				repl.Apply(data)
			}
		})
	}
}

// The constructor and variable rewrites share the same root-qualified rules.
func TestRootQualified_ConstructorsAndVariables(t *testing.T) {
	assert.Equal(t, `.Object.spec.template.metadata{}`, string(QualifyMutatingMetadataType([]byte(`.Object.metadata{}`), "deployments")))
	assert.Equal(t, `foo.Object.metadata{}`, string(QualifyMutatingMetadataType([]byte(`foo.Object.metadata{}`), "deployments")))
	assert.Equal(t, []string{"a"}, scanVariableSelectorsFallback([]byte(`.variables.a + x.variables.b`)))
	assert.Equal(t, `.variables.b`, string(rewriteVariableSelectorsFallback([]byte(`.variables.a`), map[string]string{"a": "b"})))
}
