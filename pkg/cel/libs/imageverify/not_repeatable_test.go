package imageverify

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_functions_are_not_repeatable: --explain must not re-run an expression that
// verifies an image, for any policy type that registers these functions.
func Test_functions_are_not_repeatable(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(Lib(), cel.Variable("attestors", cel.ListType(cel.DynType)))
	require.NoError(t, err)
	tests := map[string]string{
		`verifyImageSignatures("ghcr.io/example/app:v1", attestors) > 0`:                     "verifyImageSignatures",
		`verifyAttestationSignatures("ghcr.io/example/app:v1", "slsa", attestors) > 0`:        "verifyAttestationSignatures",
		`getImageData("ghcr.io/example/app:v1") != null`:                                      "getImageData",
		`extractPayload("ghcr.io/example/app:v1", "slsa") != null`:                            "extractPayload",
		`"ghcr.io/example/app:v1".startsWith("ghcr.io/") && size(attestors) > 0`:              "",
	}
	for expression, want := range tests {
		ast, iss := env.Compile(expression)
		require.NoError(t, iss.Err(), expression)
		assert.Equal(t, want, compiler.NotRepeatable(ast), expression)
	}
}
