package apply

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A context file w/ postResources can't be used w/ --cluster. apply has to say so before
// it truncates the output file, or a bad context file costs the previous output.
func TestApply_ClusterRejectsPostResourcesBeforeTruncatingOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api":
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"],"serverAddressByClientCIDRs":[{"clientCIDR":"0.0.0.0/0","serverAddress":"127.0.0.1"}]}`))
		case "/api/v1":
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"v1","resources":[]}`))
		case "/apis":
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	const previous = "output from the last run\n"
	output := filepath.Join(t.TempDir(), "out.yaml")
	require.NoError(t, os.WriteFile(output, []byte(previous), 0o600))

	fixtures := "../../../../../test/cli/test-validating-policy/post-resource-sar"
	config := &ApplyCommandConfig{
		Cluster:     true,
		KubeConfig:  kubeconfigForHost(t, server.URL),
		PolicyPaths: []string{filepath.Join(fixtures, "policy.yaml")},
		ContextPath: filepath.Join(fixtures, "context.yaml"),
		OutputFile:  output,
	}
	_, _, _, _, err := config.applyCommandHelper(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "postResources only work in offline evaluation")

	got, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Equal(t, previous, string(got), "the output file must be left alone")
}

// Same for an offline run whose postResources don't load.
func TestApply_InvalidPostResourcesLeavesOutputAlone(t *testing.T) {
	const (
		previous   = "output from the last run\n"
		badContext = `apiVersion: cli.kyverno.io/v1alpha1
kind: Context
metadata:
  name: bad-match
spec:
  postResources:
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    match:
      "(object.spec.user.startsWith('system:)": true
    response:
      status:
        allowed: true
`
	)
	dir := t.TempDir()
	output := filepath.Join(dir, "out.yaml")
	require.NoError(t, os.WriteFile(output, []byte(previous), 0o600))
	contextPath := filepath.Join(dir, "context.yaml")
	require.NoError(t, os.WriteFile(contextPath, []byte(badContext), 0o600))

	fixtures := "../../../../../test/cli/test-validating-policy/post-resource-sar"
	newConfig := func() *ApplyCommandConfig {
		return &ApplyCommandConfig{
			PolicyPaths:   []string{filepath.Join(fixtures, "policy.yaml")},
			ResourcePaths: []string{filepath.Join(fixtures, "resources.yaml")},
			ContextPath:   contextPath,
			OutputFile:    output,
		}
	}

	_, _, _, _, err := newConfig().applyCommandHelper(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "postResources[0].match")
	got, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Equal(t, previous, string(got), "the output file must be left alone")

	// --continue-on-fail still counts a bad context file as an error and carries on
	config := newConfig()
	config.ContinueOnFail = true
	rc, _, _, _, err := config.applyCommandHelper(context.Background(), io.Discard)
	require.NoError(t, err)
	require.NotNil(t, rc)
	assert.Positive(t, rc.Error)
}
