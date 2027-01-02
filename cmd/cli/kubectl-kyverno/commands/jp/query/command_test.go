package query

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCommand(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	cmd.SetArgs([]string{"-i", "object.yaml", "-q", "query-file"})
	err := cmd.Execute()
	assert.Error(t, err)
}

func TestCommandWithInvalidArg(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetErr(b)
	err := cmd.Execute()
	assert.Error(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	expected := `Error: at least one query or input object is required`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(out)))
}

func TestCommandWithInvalidFlag(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetErr(b)
	cmd.SetArgs([]string{"--xxx"})
	err := cmd.Execute()
	assert.Error(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	expected := `Error: unknown flag: --xxx`
	assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(out)))
}

func TestCommandHelp(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetOut(b)
	cmd.SetArgs([]string{"--help"})
	err := cmd.Execute()
	assert.NoError(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(out), cmd.Long))
}

// TestCommandQuantityScalarDivision checks that equivalent CPU quantities
// produce the same fractional result through the query command.
func TestCommandQuantityScalarDivision(t *testing.T) {
	for _, cpu := range []string{"1", "1.0", "1000m"} {
		t.Run(cpu, func(t *testing.T) {
			cmd := Command()
			cmd.SetArgs([]string{"--compact", "divide(cpu, divisor)"})
			cmd.SetIn(strings.NewReader(`{"cpu":"` + cpu + `","divisor":2}`))
			var output bytes.Buffer
			cmd.SetOut(&output)

			assert.NoError(t, cmd.Execute())
			assert.Contains(t, output.String(), "# divide(cpu, divisor)\n\"500m\"\n")
		})
	}
}

func TestCommandRoundOverflow(t *testing.T) {
	testCases := []struct {
		name          string
		input         string
		expectedError string
	}{
		{
			name:          "precision overflow",
			input:         `{"n":1.25,"places":309}`,
			expectedError: "JMESPath function 'round': precision exceeds the supported numeric range",
		},
		{
			name:          "scaling overflow",
			input:         `{"n":1e308,"places":2}`,
			expectedError: "JMESPath function 'round': rounding produced a non-finite result",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := Command()
			cmd.SetArgs([]string{"--compact", "round(n, places)"})
			cmd.SetIn(strings.NewReader(tc.input))
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)

			err := cmd.Execute()
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectedError)
		})
	}
}
