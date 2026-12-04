package trace

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInputsOf_RootQualified: .variables and .resource read the same things as variables and
// resource. A parsed AST keeps the leading dot of a root-qualified name; the checker drops it
// unless a local binding shadows the name.
func TestInputsOf_RootQualified(t *testing.T) {
	tests := map[string]Inputs{
		".variables.password":                     {Variables: []string{"password"}},
		".variables.?password.orValue('')":        {Variables: []string{"password"}},
		".variables['password']":                  {Variables: []string{"password"}},
		".variables[?'password'].orValue('')":     {Variables: []string{"password"}},
		".variables[object.metadata.name]":        {AnyVariable: true},
		".variables":                              {AnyVariable: true},
		"[1].map(variables, .variables.password)": {Variables: []string{"password"}},
		// the local binding is itself read, as the result of cel.bind
		"cel.bind(variables, 1, .variables.password)":                  {Variables: []string{"password"}, AnyVariable: true},
		".resource.Get('v1', 'secrets', 'a', 'b')":                     {Secret: true},
		".resource.Get('v1', 'configmaps', 'a', 'b')":                  {},
		".resource.Get(.resource.ToGVR('v1', 'configmaps'), 'a', 'b')": {},
	}
	env := secretEnv(t, "")
	for expression, want := range tests {
		t.Run(expression, func(t *testing.T) {
			parsed, iss := env.Parse(expression)
			require.NoError(t, iss.Err())
			assert.Equal(t, want, Build(expression, parsed, nil, nil).Inputs, "parsed")
			checked, iss := env.Compile(expression)
			require.NoError(t, iss.Err())
			assert.Equal(t, want, Build(expression, checked, nil, nil).Inputs, "checked")
		})
	}
}
