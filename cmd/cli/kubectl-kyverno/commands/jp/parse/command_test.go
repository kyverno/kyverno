package parse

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
	cmd.SetArgs([]string{"request.object.metadata.name | truncate(@, `9`)"})
	err := cmd.Execute()
	assert.NoError(t, err)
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
	expected := "Reading from terminal input.\nEnter a jmespath expression and hit Ctrl+D.\nError: SyntaxError: Incomplete expression\n\n^"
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

func TestCommandParse_HeaderToStderr(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		stdin          string
		expectedStderr []string
	}{
		{
			name:           "positional expression",
			args:           []string{"metadata.name"},
			expectedStderr: []string{"# metadata.name"},
		},
		{
			name:           "expression from stdin",
			args:           []string{},
			stdin:          "metadata.name",
			expectedStderr: []string{"Reading from terminal input.", "Enter a jmespath expression and hit Ctrl+D.", "# metadata.name"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := Command()
			assert.NotNil(t, cmd)
			stdoutBuf := bytes.NewBufferString("")
			stderrBuf := bytes.NewBufferString("")
			cmd.SetOut(stdoutBuf)
			cmd.SetErr(stderrBuf)
			if tt.stdin != "" {
				cmd.SetIn(strings.NewReader(tt.stdin))
			}
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			assert.NoError(t, err)

			stdoutStr := stdoutBuf.String()
			stderrStr := stderrBuf.String()
			expectedAST := "ASTSubexpression {\n  children: {\n    ASTField {\n      value: \"metadata\"\n    }\n    ASTField {\n      value: \"name\"\n    }\n}"
			assert.Equal(t, expectedAST, strings.TrimSpace(stdoutStr))
			for _, msg := range tt.expectedStderr {
				assert.Contains(t, stderrStr, msg)
				assert.NotContains(t, stdoutStr, msg)
			}
		})
	}
}
