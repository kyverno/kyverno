package values

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/yaml"
)

func TestCommand(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	err := cmd.Execute()
	assert.NoError(t, err)
}

func TestCommandWithArgs(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	cmd.SetArgs([]string{"foo"})
	err := cmd.Execute()
	assert.Error(t, err)
}

func TestCommandWithInvalidArg(t *testing.T) {
	cmd := Command()
	assert.NotNil(t, cmd)
	b := bytes.NewBufferString("")
	cmd.SetErr(b)
	cmd.SetArgs([]string{"foo"})
	err := cmd.Execute()
	assert.Error(t, err)
	out, err := io.ReadAll(b)
	assert.NoError(t, err)
	expected := `Error: unknown command "foo" for "values"`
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

func Test_parseKeyValue(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantKey   string
		wantValue string
	}{
		{name: "empty", in: "", wantKey: "", wantValue: ""},
		{name: "no equals", in: "foo", wantKey: "", wantValue: ""},
		{name: "simple", in: "foo=bar", wantKey: "foo", wantValue: "bar"},
		{name: "empty value", in: "foo=", wantKey: "foo", wantValue: ""},
		{name: "empty key", in: "=bar", wantKey: "", wantValue: "bar"},
		{name: "url with query", in: "url=https://example.com/api?a=1&b=2", wantKey: "url", wantValue: "https://example.com/api?a=1&b=2"},
		{name: "base64 padding", in: "token=aGVsbG8=", wantKey: "token", wantValue: "aGVsbG8="},
		{name: "expression", in: "expr=a==b", wantKey: "expr", wantValue: "a==b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, value := parseKeyValue(tt.in)
			assert.Equal(t, tt.wantKey, key)
			assert.Equal(t, tt.wantValue, value)
		})
	}
}

func TestCommandValuesContainingEquals(t *testing.T) {
	cmd := Command()
	b := bytes.NewBufferString("")
	cmd.SetOut(b)
	cmd.SetArgs([]string{
		"-g", "url=https://example.com/api?a=1&b=2",
		"-g", "token=aGVsbG8=",
		"-g", "plain=ok",
		"-n", "prod,selector=a=b",
		"--rule", "policy,rule,expr=a==b",
		"--resource", "policy,resource,token=aGVsbG8=",
	})
	assert.NoError(t, cmd.Execute())

	var got v1alpha1.ValuesSpec
	assert.NoError(t, yaml.Unmarshal(b.Bytes(), &got))
	assert.Equal(t, map[string]interface{}{
		"url":   "https://example.com/api?a=1&b=2",
		"token": "aGVsbG8=",
		"plain": "ok",
	}, got.GlobalValues)
	assert.Equal(t, []v1alpha1.NamespaceSelector{{
		Name:   "prod",
		Labels: map[string]string{"selector": "a=b"},
	}}, got.NamespaceSelectors)
	assert.Equal(t, []v1alpha1.Policy{{
		Name: "policy",
		Rules: []v1alpha1.Rule{{
			Name:   "rule",
			Values: map[string]interface{}{"expr": "a==b"},
		}},
	}, {
		Name: "policy",
		Resources: []v1alpha1.Resource{{
			Name:   "resource",
			Values: map[string]interface{}{"token": "aGVsbG8="},
		}},
	}}, got.Policies)
}
