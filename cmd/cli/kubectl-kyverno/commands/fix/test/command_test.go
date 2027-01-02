package test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fatihcolor "github.com/fatih/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/stretchr/testify/assert"
)

func TestCommand(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	err := cmd.Execute()
	assert.Error(t, err)
}

func TestCommandInvalidFileName(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	cmd.SetArgs([]string{"foo", "-f", ""})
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
	expected := `Error: requires at least 1 arg(s), only received 0`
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

func TestCommand_ColorAndRemoveColor(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})

	testContent := `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
policies:
  - policy.yaml
resources:
  - resource.yaml
results:
  - policy: my-policy
    rule: my-rule
    resources:
      - my-pod
    result: pass
`
	tmpDir := t.TempDir()
	testFilePath := tmpDir + "/kyverno-test.yaml"
	err := os.WriteFile(testFilePath, []byte(testContent), 0o600)
	assert.NoError(t, err)

	t.Run("color enabled by default", func(t *testing.T) {
		fatihcolor.NoColor = false
		color.Init(false)

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{tmpDir})
		err := cmd.Execute()
		assert.NoError(t, err)

		output := out.String()
		assert.Contains(t, output, "\x1b[36;1m"+testFilePath+"\x1b[0;22m")
		assert.Contains(t, output, "\x1b[33;1mWARNING:\x1b[0;22m")
		assert.Contains(t, output, "\x1b[32;1mDone.\x1b[0;22m")
	})

	t.Run("remove color with flag", func(t *testing.T) {
		fatihcolor.NoColor = false
		color.Init(false)

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{tmpDir, "--remove-color"})
		err := cmd.Execute()
		assert.NoError(t, err)

		output := out.String()
		assert.Contains(t, output, testFilePath)
		assert.Contains(t, output, "WARNING: name is not set")
		assert.Contains(t, output, "Done.")
		assert.NotContains(t, output, "\x1b[")
	})
}

func TestCommand_SaveWithLoadError(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})
	const (
		// uses the deprecated name field, so it needs to be fixed
		fixable = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
name: fixable
policies:
- policy.yaml
resources:
- resource.yaml
`
		// has an unknown field, so it fails to load
		broken = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: broken
typoField: oops
`
		valid = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: valid
policies:
- policy.yaml
resources:
- resource.yaml
`
	)
	tests := []struct {
		name      string
		content   string
		args      []string
		wantSaved bool
	}{{
		name:    "broken document between two others",
		content: fixable + "---\n" + broken + "---\n" + valid,
		args:    []string{"--save"},
	}, {
		name:    "only a broken document with force",
		content: broken,
		args:    []string{"--save", "--force"},
	}, {
		name:    "only a broken document without force",
		content: broken,
		args:    []string{"--save"},
	}, {
		name:      "all documents load",
		content:   fixable + "---\n" + valid,
		args:      []string{"--save"},
		wantSaved: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "kyverno-test.yaml")
			assert.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))

			cmd := Command()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append([]string{dir, "--remove-color"}, tt.args...))
			assert.NoError(t, cmd.Execute())

			got, err := os.ReadFile(path)
			assert.NoError(t, err)
			if tt.wantSaved {
				assert.Contains(t, string(got), "name: fixable")
				assert.Contains(t, string(got), "name: valid")
				assert.NotEqual(t, tt.content, string(got))
				assert.NotContains(t, out.String(), "not saved")
			} else {
				assert.Equal(t, tt.content, string(got))
				assert.Contains(t, out.String(), "not saved")
				assert.NotContains(t, out.String(), "Saving test file")
			}
		})
	}
}

func TestCommand_SaveWithLoadErrorInOtherFile(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})
	const (
		broken = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: broken
typoField: oops
`
		fixable = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
name: fixable
policies:
- policy.yaml
resources:
- resource.yaml
`
		fixed = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: fixable
policies:
- policy.yaml
resources:
- resource.yaml
`
	)
	brokenDir, fixableDir := t.TempDir(), t.TempDir()
	brokenPath := filepath.Join(brokenDir, "kyverno-test.yaml")
	fixablePath := filepath.Join(fixableDir, "kyverno-test.yaml")
	assert.NoError(t, os.WriteFile(brokenPath, []byte(broken), 0o600))
	assert.NoError(t, os.WriteFile(fixablePath, []byte(fixable), 0o600))

	cmd := Command()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{brokenDir, fixableDir, "--save", "--remove-color"})
	assert.NoError(t, cmd.Execute())

	got, err := os.ReadFile(brokenPath)
	assert.NoError(t, err)
	assert.Equal(t, broken, string(got))
	got, err = os.ReadFile(fixablePath)
	assert.NoError(t, err)
	assert.Equal(t, fixed, string(got))
}
