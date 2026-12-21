package processor

import (
	"os"
	"path/filepath"
	"testing"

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
