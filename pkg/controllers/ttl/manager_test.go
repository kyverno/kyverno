package ttl

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

type countingChecker struct {
	verbs   []string
	allowed string
	results map[string]checker.AuthResult
	errorOn string
}

func (c *countingChecker) Check(_ context.Context, _, _, resource, _, _, _, verb string) (*checker.AuthResult, error) {
	c.verbs = append(c.verbs, verb)
	if verb == c.errorOn {
		return nil, errors.New("review unavailable")
	}
	if result, ok := c.results[verb]; ok {
		return &result, nil
	}
	return &checker.AuthResult{Allowed: resource == c.allowed}, nil
}

func TestPermissionCacheVerbs(t *testing.T) {
	t.Parallel()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	resources := []schema.GroupVersionResource{pods}
	all := []string{"watch", "list", "delete"}
	for _, tc := range []struct {
		name      string
		results   map[string]checker.AuthResult
		errorOn   string
		wantVerbs []string
		allowed   bool
		retry     bool
	}{
		{name: "allowed", wantVerbs: all, allowed: true},
		{name: "watch denied", results: map[string]checker.AuthResult{"watch": {}}, wantVerbs: all[:1]},
		{name: "list denied", results: map[string]checker.AuthResult{"list": {}}, wantVerbs: all[:2]},
		{name: "delete denied", results: map[string]checker.AuthResult{"delete": {}}, wantVerbs: all},
		{name: "list request failed", errorOn: "list", wantVerbs: all[:2], retry: true},
		{
			name:      "incomplete denial",
			results:   map[string]checker.AuthResult{"delete": {EvaluationError: "authorizer unavailable"}},
			wantVerbs: all, retry: true,
		},
		{
			name:      "incomplete allow followed by complete reviews",
			results:   map[string]checker.AuthResult{"watch": {Allowed: true, EvaluationError: "authorizer unavailable"}},
			wantVerbs: all, allowed: true, retry: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auth := &countingChecker{allowed: "pods", results: tc.results, errorOn: tc.errorOn}
			m := manager{checker: auth}
			got := m.filterPermissionsResource(t.Context(), resources)
			require.Equal(t, tc.allowed, got.Has(pods))
			require.Equal(t, tc.wantVerbs, auth.verbs)

			// Reverse the decision to distinguish a cache hit from a fresh review.
			auth.verbs, auth.results, auth.errorOn = nil, nil, ""
			if tc.allowed {
				auth.allowed = ""
			}
			got = m.filterPermissionsResource(t.Context(), resources)
			if !tc.retry {
				require.Empty(t, auth.verbs)
				require.Equal(t, tc.allowed, got.Has(pods))
				return
			}
			require.Equal(t, !tc.allowed, got.Has(pods))
			if tc.allowed {
				require.Equal(t, all[:1], auth.verbs)
			} else {
				require.Equal(t, all, auth.verbs)
			}
		})
	}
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
			require.Len(t, auth.verbs, 4)
			time.Sleep(time.Minute)
		}

		auth.allowed = "services"
		got := m.filterPermissionsResource(t.Context(), resources)
		require.False(t, got.Has(pods))
		require.True(t, got.Has(services))
		require.Len(t, auth.verbs, 8)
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
	require.Len(t, auth.verbs, 6)

	m.filterPermissionsResource(t.Context(), []schema.GroupVersionResource{v2})
	auth.allowed = ""
	got = m.filterPermissionsResource(t.Context(), []schema.GroupVersionResource{v1, v2})
	require.False(t, got.Has(v1))
	require.True(t, got.Has(v2))
	require.Len(t, auth.verbs, 7)
}

type podDiscovery struct {
	discovery.DiscoveryInterface
}

func (podDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	return []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{{Name: "pods", Verbs: metav1.Verbs{"watch", "list", "delete"}}},
	}}, nil
}

func TestPermissionCacheOnlyAppliesToReconciliation(t *testing.T) {
	t.Parallel()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	auth := &countingChecker{allowed: "pods", results: map[string]checker.AuthResult{"delete": {}}}
	m := manager{checker: auth, discoveryClient: podDiscovery{}}
	require.NoError(t, m.reconcile(t.Context(), 1))
	auth.results = nil
	require.NoError(t, m.reconcile(t.Context(), 1))
	require.Equal(t, []string{"watch", "list", "delete"}, auth.verbs)

	auth.verbs = nil
	require.True(t, HasResourcePermissions(m.logger, pods, auth))
	require.Equal(t, []string{"watch", "list", "delete"}, auth.verbs)
	auth.errorOn = "list"
	require.False(t, HasResourcePermissions(m.logger, pods, auth))
}
