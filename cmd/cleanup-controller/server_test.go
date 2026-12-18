package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/julienschmidt/httprouter"
	resourcehandlers "github.com/kyverno/kyverno/cmd/cleanup-controller/handlers/admission/resource"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/metrics"
	runtimeutils "github.com/kyverno/kyverno/pkg/utils/runtime"
	"github.com/kyverno/kyverno/pkg/webhooks"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
)

type mockMetricsConfig struct {
	metrics.MetricsConfigManager
}

func (m *mockMetricsConfig) Config() config.MetricsConfiguration { return nil }

type mockCertValidator struct {
	valid bool
	err   error
}

func (m mockCertValidator) ValidateCert(context.Context) (bool, error) {
	return m.valid, m.err
}

type mockProbes struct {
	ready bool
	live  bool
}

func (p mockProbes) IsReady(context.Context) bool { return p.ready }
func (p mockProbes) IsLive(context.Context) bool  { return p.live }

type mockServerAuthChecker struct {
	allowed bool
}

func (m mockServerAuthChecker) Check(_ context.Context, _, _, _, _, _, _, _ string) (*checker.AuthResult, error) {
	return &checker.AuthResult{Allowed: m.allowed}, nil
}

// buildTestServerWith wires NewServer with the given label validation handler and probes.
func buildTestServerWith(t *testing.T, labelHandler LabelValidationHandler, probes Probes) *httprouter.Router {
	t.Helper()
	successOnly := func(_ context.Context, _ logr.Logger, request handlers.AdmissionRequest, _ time.Time) handlers.AdmissionResponse {
		return handlers.AdmissionResponse{UID: request.UID, Allowed: true}
	}
	if labelHandler == nil {
		labelHandler = successOnly
	}
	tlsProvider := func() ([]byte, []byte, error) { return []byte("cert"), []byte("key"), nil }
	s := NewServer(
		tlsProvider, successOnly, labelHandler,
		&mockMetricsConfig{}, webhooks.DebugModeOptions{DumpPayload: false},
		probes, config.NewDefaultConfiguration(false),
	)
	srv, ok := s.(*server)
	require.True(t, ok, "NewServer must return a *server")
	router, ok := srv.server.Handler.(*httprouter.Router)
	require.True(t, ok, "server handler must be an httprouter.Router")
	return router
}

// buildTestServer wires NewServer the same way cmd/cleanup-controller/main.go does: a
// success-only inner validation handler decorated by WithLegacyPolicyDenial() one layer up
// (see server.go), so any denial observed here comes from the decorator, not the handler.
func buildTestServer(t *testing.T, probes Probes) *httprouter.Router {
	t.Helper()
	return buildTestServerWith(t, nil, probes)
}

// TestServerLegacyPolicyDenial proves the cleanup-controller's validating route denies legacy
// CleanupPolicy/ClusterCleanupPolicy writes at the mux level (WithLegacyPolicyDenial), including
// the 1.20 behavioural flip: a status-subresource update is now denied, not allowed.
func TestServerLegacyPolicyDenial(t *testing.T) {
	t.Parallel()
	router := buildTestServer(t, runtimeutils.NewRuntime(
		logr.Discard(),
		"",
		informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).Apps().V1().Deployments(),
		mockCertValidator{valid: true},
	))

	terminatingOld := []byte(`{"metadata":{"name":"ccleanup","deletionTimestamp":"2024-01-01T00:00:00Z","finalizers":["kyverno.io/cleanup"]},"spec":{}}`)
	terminatingNew := []byte(`{"metadata":{"name":"ccleanup","deletionTimestamp":"2024-01-01T00:00:00Z","finalizers":[]},"spec":{}}`)

	tests := []struct {
		name        string
		kind        metav1.GroupVersionKind
		operation   admissionv1.Operation
		subResource string
		oldObject   []byte
		object      []byte
		allowed     bool
	}{
		{
			name: "create ClusterCleanupPolicy denied",
			kind: metav1.GroupVersionKind{Group: "kyverno.io", Version: "v2beta1", Kind: "ClusterCleanupPolicy"}, operation: admissionv1.Create,
			object: []byte(`{"metadata":{"name":"ccleanup"},"spec":{}}`), allowed: false,
		},
		{
			name: "top-level update denied",
			kind: metav1.GroupVersionKind{Group: "kyverno.io", Version: "v2", Kind: "CleanupPolicy"}, operation: admissionv1.Update,
			oldObject: []byte(`{"metadata":{"name":"cleanup"},"spec":{"a":1}}`), object: []byte(`{"metadata":{"name":"cleanup"},"spec":{"a":2}}`), allowed: false,
		},
		{
			// This is PR 1's headline behavioural flip: the legacy status writer that used to
			// register "status" as a transitionally allowed subresource is gone, so this now
			// denies rather than succeeds.
			name: "status subresource update denied",
			kind: metav1.GroupVersionKind{Group: "kyverno.io", Version: "v2", Kind: "CleanupPolicy"}, operation: admissionv1.Update, subResource: "status",
			oldObject: []byte(`{"metadata":{"name":"cleanup"},"status":{"ready":false}}`), object: []byte(`{"metadata":{"name":"cleanup"},"status":{"ready":true}}`), allowed: false,
		},
		{
			name: "delete allowed",
			kind: metav1.GroupVersionKind{Group: "kyverno.io", Version: "v2beta1", Kind: "ClusterCleanupPolicy"}, operation: admissionv1.Delete,
			object: []byte(`{"metadata":{"name":"ccleanup"},"spec":{}}`), allowed: true,
		},
		{
			name: "finalizer removal on terminating object allowed",
			kind: metav1.GroupVersionKind{Group: "kyverno.io", Version: "v2beta1", Kind: "ClusterCleanupPolicy"}, operation: admissionv1.Update,
			oldObject: terminatingOld, object: terminatingNew, allowed: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			request := &admissionv1.AdmissionRequest{
				UID: "legacy-denial", Operation: test.operation, SubResource: test.subResource,
				Kind:      test.kind,
				Object:    runtime.RawExtension{Raw: test.object},
				OldObject: runtime.RawExtension{Raw: test.oldObject},
			}
			body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: request})
			require.NoError(t, err)
			httpRequest := httptest.NewRequest(http.MethodPost, config.CleanupValidatingWebhookServicePath, bytes.NewReader(body))
			httpRequest.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httpRequest)
			require.Equal(t, http.StatusOK, response.Code)
			var review admissionv1.AdmissionReview
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &review))
			require.NotNil(t, review.Response)
			assert.Equal(t, request.UID, review.Response.UID)
			assert.Equal(t, test.allowed, review.Response.Allowed)
		})
	}
}

func TestServerTtlValidatingWebhook(t *testing.T) {
	t.Parallel()
	ttlHandler := resourcehandlers.New(mockServerAuthChecker{allowed: true})
	router := buildTestServerWith(t, ttlHandler.Validate, mockProbes{ready: true, live: true})

	tests := []struct {
		name               string
		subResource        string
		object             []byte
		wantWarningContain string
	}{
		{
			name:   "valid duration ttl label",
			object: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"1h"}}}`),
		},
		{
			name:               "invalid ttl label returns warning",
			object:             []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"invalid"}}}`),
			wantWarningContain: "cleanup.kyverno.io/ttl label value cannot be parsed as any recognizable format",
		},
		{
			name:               "null object returns unmarshal warning without panicking",
			object:             []byte(`null`),
			wantWarningContain: "unexpected end of JSON input",
		},
		{
			name:               "invalid metadata shape returns unmarshal warning",
			object:             []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"labels":"not-a-map"}}`),
			wantWarningContain: "cannot unmarshal string into Go struct field",
		},
		{
			name:        "subresource request is filtered as allowed without calling ttl validator",
			subResource: "status",
			object:      []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","labels":{"cleanup.kyverno.io/ttl":"invalid"}}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			request := &admissionv1.AdmissionRequest{
				UID:         "ttl-webhook-test",
				Operation:   admissionv1.Create,
				SubResource: tt.subResource,
				Resource:    metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
				Kind:        metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
				Object:      runtime.RawExtension{Raw: tt.object},
			}
			body, err := json.Marshal(admissionv1.AdmissionReview{
				TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
				Request:  request,
			})
			require.NoError(t, err)

			httpRequest := httptest.NewRequest(http.MethodPost, config.TtlValidatingWebhookServicePath, bytes.NewReader(body))
			httpRequest.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httpRequest)

			require.Equal(t, http.StatusOK, response.Code)
			var review admissionv1.AdmissionReview
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &review))
			require.NotNil(t, review.Response)
			assert.Equal(t, request.UID, review.Response.UID)
			assert.True(t, review.Response.Allowed)
			if tt.wantWarningContain != "" {
				require.Len(t, review.Response.Warnings, 1)
				assert.Contains(t, review.Response.Warnings[0], tt.wantWarningContain)
			} else {
				assert.Empty(t, review.Response.Warnings)
			}
		})
	}
}

func TestServerProbes(t *testing.T) {
	t.Parallel()
	deploymentInformer := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).Apps().V1().Deployments()
	tests := []struct {
		name             string
		certValid        bool
		informerReady    bool
		expectedReady    int
		expectedLiveness int
	}{
		{
			name:             "healthy certs and informers",
			certValid:        true,
			informerReady:    true,
			expectedReady:    http.StatusOK,
			expectedLiveness: http.StatusOK,
		},
		{
			name:             "invalid cert fails readiness",
			certValid:        false,
			informerReady:    true,
			expectedReady:    http.StatusInternalServerError,
			expectedLiveness: http.StatusOK,
		},
		{
			name:             "unhealthy informer fails readiness",
			certValid:        true,
			informerReady:    false,
			expectedReady:    http.StatusInternalServerError,
			expectedLiveness: http.StatusOK,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			probes := runtimeutils.NewRuntime(
				logr.Discard(),
				"",
				deploymentInformer,
				mockCertValidator{valid: test.certValid},
				func() bool { return test.informerReady },
			)
			router := buildTestServer(t, probes)

			readyResp := httptest.NewRecorder()
			router.ServeHTTP(readyResp, httptest.NewRequest(http.MethodGet, config.ReadinessServicePath, nil))
			assert.Equal(t, test.expectedReady, readyResp.Code)

			liveResp := httptest.NewRecorder()
			router.ServeHTTP(liveResp, httptest.NewRequest(http.MethodGet, config.LivenessServicePath, nil))
			assert.Equal(t, test.expectedLiveness, liveResp.Code)
		})
	}

	t.Run("liveness unhealthy", func(t *testing.T) {
		t.Parallel()
		router := buildTestServer(t, mockProbes{ready: true, live: false})
		liveResp := httptest.NewRecorder()
		router.ServeHTTP(liveResp, httptest.NewRequest(http.MethodGet, config.LivenessServicePath, nil))
		assert.Equal(t, http.StatusInternalServerError, liveResp.Code)
	})
}
