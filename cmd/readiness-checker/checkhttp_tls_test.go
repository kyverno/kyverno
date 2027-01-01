package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "*.kyverno.svc"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// serverCert returns a serving certificate for dnsNames signed by the CA.
func (ca testCA) serverCert(t *testing.T, dnsNames ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writeCADir(t *testing.T, key string, data []byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, key), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func startTLSServer(t *testing.T, cert tls.Certificate, maxVersion uint16) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MaxVersion: maxVersion}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, cfg *tls.Config, url string) error {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func TestCheckHTTPTLSConfig(t *testing.T) {
	ca := newTestCA(t)
	otherCA := newTestCA(t)

	tests := []struct {
		name       string
		serverCert tls.Certificate
		maxVersion uint16
		caDir      func(t *testing.T) string
		wantErr    bool
	}{
		{
			// what the chart's createSelfSignedCert generates: only the .svc name
			name:       "cert with only <svc>.<ns>.svc verifies",
			serverCert: ca.serverCert(t, "kyverno-svc.kyverno.svc"),
			caDir:      func(t *testing.T) string { return writeCADir(t, "tls.crt", ca.pem) },
		},
		{
			// what Kyverno's own renewer generates (pkg/config.DnsNames)
			name:       "Kyverno-managed cert verifies",
			serverCert: ca.serverCert(t, "kyverno-svc", "kyverno-svc.kyverno", "kyverno-svc.kyverno.svc"),
			caDir:      func(t *testing.T) string { return writeCADir(t, "tls.crt", ca.pem) },
		},
		{
			name:       "CA under the legacy rootCA.crt key verifies",
			serverCert: ca.serverCert(t, "kyverno-svc.kyverno.svc"),
			caDir:      func(t *testing.T) string { return writeCADir(t, "rootCA.crt", ca.pem) },
		},
		{
			// pkg/tls falls back to rootCA.crt when tls.crt is empty, not only missing
			name:       "empty tls.crt falls back to rootCA.crt",
			serverCert: ca.serverCert(t, "kyverno-svc.kyverno.svc"),
			caDir: func(t *testing.T) string {
				dir := writeCADir(t, "tls.crt", nil)
				if err := os.WriteFile(filepath.Join(dir, "rootCA.crt"), ca.pem, 0o600); err != nil {
					t.Fatal(err)
				}
				return dir
			},
		},
		{
			name:       "cert for another service is rejected",
			serverCert: ca.serverCert(t, "other-svc.kyverno.svc"),
			caDir:      func(t *testing.T) string { return writeCADir(t, "tls.crt", ca.pem) },
			wantErr:    true,
		},
		{
			name:       "cert from another CA is rejected",
			serverCert: otherCA.serverCert(t, "kyverno-svc.kyverno.svc"),
			caDir:      func(t *testing.T) string { return writeCADir(t, "tls.crt", ca.pem) },
			wantErr:    true,
		},
		{
			name:       "TLS 1.2 only server is rejected with a CA",
			serverCert: ca.serverCert(t, "kyverno-svc.kyverno.svc"),
			maxVersion: tls.VersionTLS12,
			caDir:      func(t *testing.T) string { return writeCADir(t, "tls.crt", ca.pem) },
			wantErr:    true,
		},
		{
			name:       "without a CA any cert is accepted, as before",
			serverCert: otherCA.serverCert(t, "unrelated"),
			caDir:      func(*testing.T) string { return "" },
		},
		{
			name:       "TLS 1.2 only server is rejected without a CA",
			serverCert: otherCA.serverCert(t, "unrelated"),
			maxVersion: tls.VersionTLS12,
			caDir:      func(*testing.T) string { return "" },
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := startTLSServer(t, tt.serverCert, tt.maxVersion)
			cfg, err := checkHTTPTLSConfig(tt.caDir(t), "kyverno-svc", "kyverno")
			if err != nil {
				t.Fatalf("checkHTTPTLSConfig: %v", err)
			}
			if cfg.MinVersion != tls.VersionTLS13 {
				t.Fatalf("MinVersion = %x, want TLS 1.3", cfg.MinVersion)
			}
			err = get(t, cfg, srv.URL)
			if tt.wantErr && err == nil {
				t.Fatal("request succeeded, want an error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("request failed: %v", err)
			}
		})
	}
}

func TestCheckHTTPTLSConfigCAErrors(t *testing.T) {
	ca := newTestCA(t)
	tests := []struct {
		name  string
		caDir func(t *testing.T) string
	}{
		{name: "empty directory", caDir: func(t *testing.T) string { return t.TempDir() }},
		{name: "missing directory", caDir: func(t *testing.T) string { return filepath.Join(t.TempDir(), "nope") }},
		{name: "no PEM in tls.crt", caDir: func(t *testing.T) string { return writeCADir(t, "tls.crt", []byte("not a cert")) }},
		{name: "tls.crt is preferred over rootCA.crt", caDir: func(t *testing.T) string {
			dir := writeCADir(t, "tls.crt", []byte("not a cert"))
			if err := os.WriteFile(filepath.Join(dir, "rootCA.crt"), ca.pem, 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := checkHTTPTLSConfig(tt.caDir(t), "kyverno-svc", "kyverno"); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestCheckHTTPTransportReloadsCA(t *testing.T) {
	ca := newTestCA(t)
	srv := startTLSServer(t, ca.serverCert(t, "kyverno-svc.kyverno.svc"), 0)
	caDir := t.TempDir()
	client := &http.Client{Transport: &checkHTTPTransport{caDir: caDir, serviceName: "kyverno-svc", namespace: "kyverno"}}

	// no CA yet: every attempt fails and checkHTTP keeps retrying until the deadline
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := checkHTTP(ctx, client, srv.URL, 5*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("without a CA: expected context.DeadlineExceeded, got %v", err)
	}

	// the CA shows up later (kubelet volume sync): the same client picks it up
	if err := os.WriteFile(filepath.Join(caDir, "tls.crt"), ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := checkHTTP(ctx, client, srv.URL, 5*time.Millisecond); err != nil {
		t.Fatalf("with the CA: expected nil error, got %v", err)
	}
}
