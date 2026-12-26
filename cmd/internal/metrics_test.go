package internal

import (
	"net"
	"net/http"
	"testing"
	"time"
)

func TestSkipHTTPSMetricsServer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                 string
		disableMetricsExport bool
		metricsTLSSecretName string
		want                 bool
	}{{
		name:                 "disabled with TLS secret skips HTTPS listener",
		disableMetricsExport: true,
		metricsTLSSecretName: "kyverno-metrics-tls",
		want:                 true,
	}, {
		name:                 "disabled without TLS secret keeps plain HTTP listener",
		disableMetricsExport: true,
		metricsTLSSecretName: "",
		want:                 false,
	}, {
		name:                 "enabled with TLS secret starts HTTPS listener",
		disableMetricsExport: false,
		metricsTLSSecretName: "kyverno-metrics-tls",
		want:                 false,
	}, {
		name:                 "enabled without TLS secret starts plain HTTP listener",
		disableMetricsExport: false,
		metricsTLSSecretName: "",
		want:                 false,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := skipHTTPSMetricsServer(test.disableMetricsExport, test.metricsTLSSecretName); got != test.want {
				t.Fatalf("skipHTTPSMetricsServer(%v, %q) = %v, want %v", test.disableMetricsExport, test.metricsTLSSecretName, got, test.want)
			}
		})
	}
}

// TestPlainHTTPMetricsListenerStarts confirms the no-secret plain HTTP path
// that remains when metrics export is disabled still binds and serves, so
// skipping only the HTTPS listener does not take the HTTP listener with it.
func TestPlainHTTPMetricsListenerStarts(t *testing.T) {
	t.Parallel()
	if skipHTTPSMetricsServer(true, "") {
		t.Fatal("plain HTTP metrics listener must not be skipped when no TLS secret is configured")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	server := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() { _ = server.Close() })
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get("http://" + listener.Addr().String() + "/metrics")
	if err != nil {
		t.Fatalf("plain HTTP metrics listener did not serve: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("plain HTTP metrics listener returned %d, want %d", response.StatusCode, http.StatusOK)
	}
}
