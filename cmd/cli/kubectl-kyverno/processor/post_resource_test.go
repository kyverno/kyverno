package processor

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const postResourceContext = `apiVersion: cli.kyverno.io/v1alpha1
kind: Context
metadata:
  name: post-mocks
spec:
  postResources:
  # literal: plain partial match on nested fields
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    match:
      spec:
        user: system:serviceaccount:team-a:deployer
        resourceAttributes:
          name: team-a-config
    response:
      apiVersion: authorization.k8s.io/v1
      kind: SubjectAccessReview
      status:
        allowed: false
  # prefix: CEL expression key, same syntax as checks[].match
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    match:
      (object.spec.user.startsWith('system:serviceaccount:team-')): true
    response:
      apiVersion: authorization.k8s.io/v1
      kind: SubjectAccessReview
      status:
        allowed: true
  - apiVersion: authorization.k8s.io/v1
    resource: localsubjectaccessreviews
    namespace: team-a
    response:
      apiVersion: authorization.k8s.io/v1
      kind: LocalSubjectAccessReview
      status:
        allowed: true
`

func writeContext(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "context.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func sar(user, name string) map[string]any {
	return map[string]any{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SubjectAccessReview",
		"spec": map[string]any{
			"user": user,
			"resourceAttributes": map[string]any{
				"verb":     "get",
				"resource": "configmaps",
				"name":     name,
			},
		},
	}
}

func TestNewContextProvider_PostResources(t *testing.T) {
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, postResourceContext), false, true, nil, nil)
	require.NoError(t, err, "context file with postResources should load")

	post := func(apiVersion, resource, namespace string, body map[string]any) (*unstructured.Unstructured, error) {
		t.Helper()
		var (
			out *unstructured.Unstructured
			err error
		)
		require.NotPanics(t, func() { out, err = cp.PostResource(apiVersion, resource, namespace, body) })
		return out, err
	}
	allowed := func(out *unstructured.Unstructured) bool {
		t.Helper()
		require.NotNil(t, out)
		v, found, err := unstructured.NestedBool(out.Object, "status", "allowed")
		require.NoError(t, err)
		require.True(t, found)
		return v
	}

	tests := []struct {
		name        string
		resource    string
		namespace   string
		body        map[string]any
		wantErr     bool
		wantAllowed bool
	}{{
		name:        "partial match on nested fields",
		resource:    "subjectaccessreviews",
		body:        sar("system:serviceaccount:team-a:deployer", "team-a-config"),
		wantAllowed: false,
	}, {
		// same user, other name: misses the first mock, falls to the expression mock
		name:        "partial match needs every field",
		resource:    "subjectaccessreviews",
		body:        sar("system:serviceaccount:team-a:deployer", "other"),
		wantAllowed: true,
	}, {
		// literal and prefix SARs differ only in spec.user
		name:        "expression match",
		resource:    "subjectaccessreviews",
		body:        sar("system:serviceaccount:team-:deployer", "team-a-config"),
		wantAllowed: true,
	}, {
		name:     "no match",
		resource: "subjectaccessreviews",
		body:     sar("alice", "team-a-config"),
		wantErr:  true,
	}, {
		name:        "namespaced, no match block",
		resource:    "localsubjectaccessreviews",
		namespace:   "team-a",
		body:        sar("alice", "x"),
		wantAllowed: true,
	}, {
		name:      "namespaced, wrong namespace",
		resource:  "localsubjectaccessreviews",
		namespace: "team-b",
		body:      sar("alice", "x"),
		wantErr:   true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := post("authorization.k8s.io/v1", tt.resource, tt.namespace, tt.body)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAllowed, allowed(out))
		})
	}
}

func TestNewContextProvider_PostResources_Invalid(t *testing.T) {
	tests := []struct {
		name string
		spec string
	}{{
		name: "missing apiVersion",
		spec: `
  - resource: subjectaccessreviews
    response: {status: {allowed: true}}`,
	}, {
		name: "missing resource",
		spec: `
  - apiVersion: authorization.k8s.io/v1
    response: {status: {allowed: true}}`,
	}, {
		name: "missing response",
		spec: `
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews`,
	}, {
		name: "array response",
		spec: `
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    response: [allowed]`,
	}, {
		name: "scalar response",
		spec: `
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    response: allowed`,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := "apiVersion: cli.kyverno.io/v1alpha1\nkind: Context\nmetadata:\n  name: bad\nspec:\n  postResources:" + tt.spec + "\n"
			_, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "unknown field", "postResources must be a known field")
			assert.Contains(t, err.Error(), "postResources[0]")
		})
	}
}

func TestNewContextProvider_PostResources_ExpressionErrorFallsThrough(t *testing.T) {
	content := `apiVersion: cli.kyverno.io/v1alpha1
kind: Context
metadata:
  name: fallthrough
spec:
  postResources:
  # errors on a body w/o spec.user
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    match:
      (object.spec.user.startsWith('system:serviceaccount:')): true
    response:
      status:
        allowed: true
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    response:
      status:
        allowed: false
`
	warnings := captureWarnings(t)
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.NoError(t, err)

	out, err := cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", map[string]any{
		"spec": map[string]any{"groups": []any{"system:authenticated"}},
	})
	require.NoError(t, err, "catch-all should answer when an earlier expression errors")
	allowed, _, err := unstructured.NestedBool(out.Object, "status", "allowed")
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Contains(t, warnings.String(), "postResources[0].match skipped", "a skipped match is never silent")

	out, err = cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", sar("system:serviceaccount:team-a:deployer", "x"))
	require.NoError(t, err)
	allowed, _, err = unstructured.NestedBool(out.Object, "status", "allowed")
	require.NoError(t, err)
	assert.True(t, allowed)
}

func TestNewContextProvider_PostResources_ClusterClient(t *testing.T) {
	// clusterResources in a Test (or apply --cluster) selects the client-backed provider,
	// which never reads the context file. postResources must not be silently ignored.
	_, err := NewContextProvider(dclient.NewEmptyFakeClient(), nil, nil, writeContext(t, postResourceContext), false, false, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "postResources only work in offline evaluation")
	assert.Contains(t, err.Error(), "drop clusterResources from the Test, or run apply w/o --cluster")
	assert.NotContains(t, err.Error(), "resources instead", "context resources don't reach the cluster-backed provider either")

	noMocks := "apiVersion: cli.kyverno.io/v1alpha1\nkind: Context\nmetadata:\n  name: empty\nspec: {}\n"
	_, err = NewContextProvider(dclient.NewEmptyFakeClient(), nil, nil, writeContext(t, noMocks), false, false, nil, nil)
	require.NoError(t, err, "a context file w/o postResources keeps today's behavior")
}

func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := postResourceWarnings
	postResourceWarnings = &buf
	t.Cleanup(func() { postResourceWarnings = prev })
	return &buf
}

const catchAllDeny = `
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    response:
      status:
        allowed: false
`

func contextWithMatch(match string) string {
	return `apiVersion: cli.kyverno.io/v1alpha1
kind: Context
metadata:
  name: broken
spec:
  postResources:
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    match:
      ` + match + `
    response:
      status:
        allowed: true
` + catchAllDeny
}

func TestNewContextProvider_PostResources_SyntaxErrorFailsLoad(t *testing.T) {
	content := contextWithMatch(`"(object.spec.user.startsWith('system:)": true`)
	_, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.Error(t, err, "a match expression that doesn't compile must fail the load")
	assert.Contains(t, err.Error(), "postResources[0].match")
	assert.Contains(t, err.Error(), "invalid expression")
}

func TestNewContextProvider_PostResources_TypoWarns(t *testing.T) {
	warnings := captureWarnings(t)
	// spec.usr is a typo for spec.user: it compiles, then hits a missing key on every body
	content := contextWithMatch(`"(object.spec.usr.startsWith('system:serviceaccount:team-a:'))": true`)
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.NoError(t, err)

	for range 2 {
		out, err := cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", sar("system:serviceaccount:team-a:deployer", "x"))
		require.NoError(t, err)
		allowed, _, err := unstructured.NestedBool(out.Object, "status", "allowed")
		require.NoError(t, err)
		assert.False(t, allowed, "the catch-all answers")
	}

	lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
	require.Len(t, lines, 1, "the same skip should warn once, got: %q", warnings.String())
	assert.Contains(t, lines[0], "postResources[0].match skipped")
	assert.Contains(t, lines[0], "no such key: usr")
}

func TestNewContextProvider_PostResources_OtherEvalErrorAborts(t *testing.T) {
	warnings := captureWarnings(t)
	// spec.user is a number here, so startsWith has no overload: not a missing key
	content := contextWithMatch(`"(object.spec.user.startsWith('x'))": true`)
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.NoError(t, err)

	_, err = cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", map[string]any{
		"spec": map[string]any{"user": int64(42)},
	})
	require.Error(t, err, "an evaluation error other than a missing key must not fall through to the catch-all")
	assert.Contains(t, err.Error(), "failed to match POST mock 0")
	assert.Empty(t, warnings.String())
}

func TestNewContextProvider_PostResources_EmptyResponse(t *testing.T) {
	content := `apiVersion: cli.kyverno.io/v1alpha1
kind: Context
metadata:
  name: empty-response
spec:
  postResources:
  - apiVersion: authorization.k8s.io/v1
    resource: subjectaccessreviews
    response: {}
`
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.NoError(t, err, "an empty object is a valid response")
	out, err := cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", sar("alice", "x"))
	require.NoError(t, err)
	assert.Empty(t, out.Object)
}

func TestNewContextProvider_PostResources_PlainFieldTypoWarns(t *testing.T) {
	warnings := captureWarnings(t)
	// spec.usr is a typo for spec.user in a plain partial match, not an expression
	content := contextWithMatch(`{spec: {usr: "system:serviceaccount:team-a:deployer"}}`)
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.NoError(t, err)

	for range 2 {
		out, err := cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", sar("system:serviceaccount:team-a:deployer", "x"))
		require.NoError(t, err)
		allowed, _, err := unstructured.NestedBool(out.Object, "status", "allowed")
		require.NoError(t, err)
		assert.False(t, allowed, "the catch-all answers")
	}

	lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
	require.Len(t, lines, 1, "the same skip should warn once, got: %q", warnings.String())
	assert.Contains(t, lines[0], "postResources[0].match skipped")
	assert.Contains(t, lines[0], "spec.usr")
}

func TestNewContextProvider_PostResources_PlainMismatchIsQuiet(t *testing.T) {
	warnings := captureWarnings(t)
	content := contextWithMatch(`{spec: {user: "system:serviceaccount:team-a:deployer"}}`)
	cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
	require.NoError(t, err)

	_, err = cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", sar("system:serviceaccount:team-b:deployer", "x"))
	require.NoError(t, err)
	assert.Empty(t, warnings.String(), "a field that's there w/ a different value is a normal miss")
}

func TestNewContextProvider_PostResources_WarningsPerLoad(t *testing.T) {
	warnings := captureWarnings(t)
	// Two test dirs w/ the same typo at the same index: each load warns for itself.
	content := contextWithMatch(`"(object.spec.usr.startsWith('x'))": true`)
	for range 2 {
		cp, err := NewContextProvider(nil, nil, nil, writeContext(t, content), false, true, nil, nil)
		require.NoError(t, err)
		_, err = cp.PostResource("authorization.k8s.io/v1", "subjectaccessreviews", "", sar("alice", "x"))
		require.NoError(t, err)
	}
	lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
	assert.Len(t, lines, 2, "got: %q", warnings.String())
}

func TestCheckContextForCluster(t *testing.T) {
	require.NoError(t, CheckContextForCluster(nil, ""))
	noMocks := "apiVersion: cli.kyverno.io/v1alpha1\nkind: Context\nmetadata:\n  name: empty\nspec: {}\n"
	require.NoError(t, CheckContextForCluster(nil, writeContext(t, noMocks)))
	err := CheckContextForCluster(nil, writeContext(t, postResourceContext))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "postResources only work in offline evaluation")
}
