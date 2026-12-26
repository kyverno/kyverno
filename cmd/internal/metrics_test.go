package internal

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	kyvernotls "github.com/kyverno/kyverno/pkg/tls"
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

func TestShouldSetupMetricsTLS(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                 string
		disableMetricsExport bool
		metricsTLSSecretName string
		want                 bool
	}{{
		name:                 "disabled with TLS secret skips TLS setup",
		disableMetricsExport: true,
		metricsTLSSecretName: "kyverno-metrics-tls",
		want:                 false,
	}, {
		name:                 "disabled without TLS secret has no TLS setup",
		disableMetricsExport: true,
		metricsTLSSecretName: "",
		want:                 false,
	}, {
		name:                 "enabled with TLS secret runs TLS setup",
		disableMetricsExport: false,
		metricsTLSSecretName: "kyverno-metrics-tls",
		want:                 true,
	}, {
		name:                 "enabled without TLS secret has no TLS setup",
		disableMetricsExport: false,
		metricsTLSSecretName: "",
		want:                 false,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := shouldSetupMetricsTLS(test.disableMetricsExport, test.metricsTLSSecretName); got != test.want {
				t.Fatalf("shouldSetupMetricsTLS(%v, %q) = %v, want %v", test.disableMetricsExport, test.metricsTLSSecretName, got, test.want)
			}
		})
	}
}

// TestServeMetricsServerSkipsHTTPSWhenDisabled confirms the production
// serving path returns without listening when metrics export is disabled and
// a TLS secret is configured: the address is already bound, so any attempt
// to listen on it would fail.
func TestServeMetricsServerSkipsHTTPSWhenDisabled(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer listener.Close()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	if err := serveMetricsServer(logr.Discard(), listener.Addr().String(), kyvernotls.NewServerConfig(nil), handler, true, "kyverno-metrics-tls"); err != nil {
		t.Fatalf("serveMetricsServer with disabled export and TLS secret = %v, want nil without listening", err)
	}
}

// TestServeMetricsListenerPlainHTTP exercises the production listener
// selection for the no-secret path, both with metrics export disabled (the
// plain HTTP listener must still start) and enabled.
func TestServeMetricsListenerPlainHTTP(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                 string
		disableMetricsExport bool
	}{{
		name:                 "disabled without TLS secret serves plain HTTP",
		disableMetricsExport: true,
	}, {
		name:                 "enabled without TLS secret serves plain HTTP",
		disableMetricsExport: false,
	}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if skipHTTPSMetricsServer(test.disableMetricsExport, "") {
				t.Fatal("plain HTTP metrics listener must not be skipped when no TLS secret is configured")
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("failed to listen: %v", err)
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			serveErr := make(chan error, 1)
			go func() {
				serveErr <- serveMetricsListener(logr.Discard(), listener, kyvernotls.NewServerConfig(nil), handler, "")
			}()
			t.Cleanup(func() { _ = listener.Close() })
			client := &http.Client{Timeout: 5 * time.Second}
			response, err := client.Get("http://" + listener.Addr().String() + "/metrics")
			if err != nil {
				t.Fatalf("plain HTTP metrics listener did not serve: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("plain HTTP metrics listener returned %d, want %d", response.StatusCode, http.StatusOK)
			}
		})
	}
}
