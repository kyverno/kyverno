package ttl

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type countingChecker struct {
	calls           int
	allowed         string
	err             error
	evaluationError string
}

func (c *countingChecker) Check(_ context.Context, _, _, resource, _, _, _, _ string) (*checker.AuthResult, error) {
	c.calls++
	return &checker.AuthResult{Allowed: resource == c.allowed, EvaluationError: c.evaluationError}, c.err
}

func TestPermissionCacheRetriesIncompleteEvaluations(t *testing.T) {
	t.Parallel()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	resources := []schema.GroupVersionResource{pods}
	auth := &countingChecker{evaluationError: "authorizer unavailable"}
	m := manager{checker: auth}

	require.Empty(t, m.filterPermissionsResource(t.Context(), resources))
	auth.allowed = "pods"
	require.True(t, m.filterPermissionsResource(t.Context(), resources).Has(pods))
	auth.evaluationError = ""
	auth.allowed = ""
	require.Empty(t, m.filterPermissionsResource(t.Context(), resources))
	require.Equal(t, 5, auth.calls)
}

func TestPermissionCacheExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
		services := schema.GroupVersionResource{Version: "v1", Resource: "services"}
		resources := []schema.GroupVersionResource{pods, services}
		auth := &countingChecker{allowed: "pods"}
		m := manager{checker: auth}

		// Three reviews for pods, one for services (denied on watch).
		for range 5 {
			got := m.filterPermissionsResource(t.Context(), resources)
			require.True(t, got.Has(pods))
			require.False(t, got.Has(services))
			require.Equal(t, 4, auth.calls)
			time.Sleep(time.Minute)
		}

		auth.allowed = "services"
		got := m.filterPermissionsResource(t.Context(), resources)
		require.False(t, got.Has(pods))
		require.True(t, got.Has(services))
		require.Equal(t, 8, auth.calls)
	})
}

func TestPermissionCacheDiscoveryChanges(t *testing.T) {
	t.Parallel()
	v1 := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
	v2 := schema.GroupVersionResource{Group: "example.com", Version: "v2", Resource: "widgets"}
	auth := &countingChecker{allowed: "widgets"}
	m := manager{checker: auth}

	m.filterPermissionsResource(t.Context(), []schema.GroupVersionResource{v1})
	got := m.filterPermissionsResource(t.Context(), []schema.GroupVersionResource{v1, v2})
	require.True(t, got.HasAll(v1, v2))
	require.Equal(t, 6, auth.calls)

	m.filterPermissionsResource(t.Context(), []schema.GroupVersionResource{v2})
	auth.allowed = ""
	got = m.filterPermissionsResource(t.Context(), []schema.GroupVersionResource{v1, v2})
	require.False(t, got.Has(v1))
	require.True(t, got.Has(v2))
	require.Equal(t, 7, auth.calls)
}

func TestPermissionCacheRetriesErrors(t *testing.T) {
	t.Parallel()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	resources := []schema.GroupVersionResource{pods}
	auth := &countingChecker{allowed: "pods", err: errors.New("review unavailable")}
	m := manager{checker: auth}
	require.Empty(t, m.filterPermissionsResource(t.Context(), resources))
	auth.err = nil
	require.True(t, m.filterPermissionsResource(t.Context(), resources).Has(pods))
	require.Equal(t, 4, auth.calls)
}
