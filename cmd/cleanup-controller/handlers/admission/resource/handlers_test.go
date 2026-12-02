package resource

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

type mockAuthChecker struct {
	allowed bool
	err     error
}

func (m mockAuthChecker) Check(_ context.Context, _, _, _, _, _, _, _ string) (*checker.AuthResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &checker.AuthResult{Allowed: m.allowed}, nil
}

func TestValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		checker            checker.AuthChecker
		rawObject          []byte
		wantWarningContain string
		wantLogContain     string
	}{
		{
			name:      "valid duration ttl label",
			checker:   mockAuthChecker{allowed: true},
			rawObject: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"1h"}}}`),
		},
		{
			name:      "valid ISO8601 datetime ttl label",
			checker:   mockAuthChecker{allowed: true},
			rawObject: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"2026-12-02T120000Z"}}}`),
		},
		{
			name:      "valid date ttl label",
			checker:   mockAuthChecker{allowed: true},
			rawObject: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"2026-12-02"}}}`),
		},
		{
			name:      "no ttl label",
			checker:   mockAuthChecker{allowed: true},
			rawObject: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"app":"demo"}}}`),
		},
		{
			name:               "invalid ttl label returns warning without denying",
			checker:            mockAuthChecker{allowed: true},
			rawObject:          []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"not-a-valid-ttl"}}}`),
			wantWarningContain: "cleanup.kyverno.io/ttl label value cannot be parsed as any recognizable format",
		},
		{
			name:      "null object raw allows admission without panicking",
			checker:   mockAuthChecker{allowed: true},
			rawObject: []byte(`null`),
		},
		{
			name:               "malformed object raw returns unmarshal warning without denying",
			checker:            mockAuthChecker{allowed: true},
			rawObject:          []byte(`{invalid-json`),
			wantWarningContain: "invalid character",
		},
		{
			name:           "missing delete permissions logs without failing admission",
			checker:        mockAuthChecker{allowed: false},
			rawObject:      []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"1h"}}}`),
			wantLogContain: "doesn't have required permissions for deletion",
		},
		{
			name:           "permission check error logs without failing admission",
			checker:        mockAuthChecker{err: errors.New("sar failed")},
			rawObject:      []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"1h"}}}`),
			wantLogContain: "doesn't have required permissions for deletion",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logs []string
			logger := funcr.New(func(prefix, args string) {
				logs = append(logs, prefix+" "+args)
			}, funcr.Options{})

			h := New(tt.checker)
			uid := types.UID("ttl-validate-uid")
			req := handlers.AdmissionRequest{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID:       uid,
					Operation: admissionv1.Create,
					Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
					Object:    runtime.RawExtension{Raw: tt.rawObject},
				},
			}

			resp := h.Validate(context.Background(), logger, req, time.Now())
			assert.Equal(t, uid, resp.UID)
			assert.True(t, resp.Allowed)
			assert.Nil(t, resp.Result)

			if tt.wantWarningContain != "" {
				require.Len(t, resp.Warnings, 1)
				assert.Contains(t, resp.Warnings[0], tt.wantWarningContain)
			} else {
				assert.Empty(t, resp.Warnings)
			}

			if tt.wantLogContain != "" {
				assert.True(t, containsSubstring(logs, tt.wantLogContain), "expected log containing %q, got %v", tt.wantLogContain, logs)
			}
		})
	}
}

func containsSubstring(lines []string, substr string) bool {
	for _, line := range lines {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// Ensure logger satisfies logr.Logger at compile time.
var _ = logr.Discard()
