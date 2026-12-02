package webhooks

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	apolengine "github.com/kyverno/kyverno/pkg/cel/policies/apol/engine"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/webhooks/resource/apol"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type tlsTestCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTLSTestCA(t *testing.T, cn string) tlsTestCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tlsTestCA{cert: cert, key: key}
}

// issue returns a PEM certificate and key signed by the CA.
func (ca tlsTestCA) issue(t *testing.T, cn string, usage x509.ExtKeyUsage, ips ...net.IP) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func (ca tlsTestCA) pemFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o600))
	return path
}

// startTLSServer serves NewServer's handler with NewServer's TLS
// configuration on a loopback listener, the way Run does.
func startTLSServer(t *testing.T, serverCA, clientCA tlsTestCA) string {
	t.Helper()
	certPEM, keyPEM := serverCA.issue(t, "kyverno-svc", x509.ExtKeyUsageServerAuth, net.ParseIP("127.0.0.1"))
	engine, err := apolengine.NewEngine(apolengine.StaticProvider())
	require.NoError(t, err)
	auth, err := apol.LoadClientAuth(clientCA.pemFile(t), []string{"kube-apiserver"})
	require.NoError(t, err)

	dummyHandler := &mockHandler{}
	s := NewServer(
		context.Background(),
		PolicyHandlers{Mutation: dummyHandler, Validation: dummyHandler},
		ResourceHandlers{
			MutatingPolicies: dummyHandler, NamespacedMutatingPolicies: dummyHandler,
			ValidatingPolicies: dummyHandler, NamespacedValidatingPolicies: dummyHandler,
			GeneratingPolicies: dummyHandler, NamespacedGeneratingPolicies: dummyHandler,
			ImageVerificationPolicies: dummyHandler, ImageVerificationPoliciesMutation: dummyHandler,
			NamespacedImageVerificationPolicies: dummyHandler, NamespacedImageVerificationPoliciesMutation: dummyHandler,
			AuthorizingPolicies: apol.New(engine).WithClientAuth(auth),
		},
		ExceptionHandlers{Validation: dummyHandler},
		CELExceptionHandlers{Validation: dummyHandler},
		GlobalContextHandlers{Validation: dummyHandler},
		config.NewDefaultConfiguration(false), &mockMetricsConfig{}, DebugModeOptions{},
		func() ([]byte, []byte, error) { return certPEM, keyPEM, nil },
		&mockDeleteCollectionClient{}, &mockDeleteCollectionClient{}, &mockDeleteClient{}, &mockRuntime{},
		&mockRBLister{}, &mockCRBLister{}, &mockDiscovery{}, "127.0.0.1", 0, "",
	)
	srv := s.(*server).server
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(tls.NewListener(ln, srv.TLSConfig)) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String()
}

func tlsClient(t *testing.T, serverCA tlsTestCA, certPEM, keyPEM []byte) *http.Client {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(serverCA.cert)
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if certPEM != nil {
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		require.NoError(t, err)
		cfg.Certificates = []tls.Certificate{pair}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
}

func post(t *testing.T, c *http.Client, url string, body any) int {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	resp, err := c.Post(url, "application/json", bytes.NewReader(raw))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

// The production listener requests a client certificate without verifying it
// in the handshake: /authz authenticates it, and admission routes still accept
// callers that send none.
func TestServerAuthzClientCertificates(t *testing.T) {
	t.Parallel()
	serverCA := newTLSTestCA(t, "server-ca")
	clientCA := newTLSTestCA(t, "client-ca")
	otherCA := newTLSTestCA(t, "other-ca")
	base := startTLSServer(t, serverCA, clientCA)

	sar := authorizationv1.SubjectAccessReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SubjectAccessReview"},
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               "alice",
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "get", Resource: "configmaps", Namespace: "default"},
		},
	}
	trustedCert, trustedKey := clientCA.issue(t, "kube-apiserver", x509.ExtKeyUsageClientAuth)
	untrustedCert, untrustedKey := otherCA.issue(t, "kube-apiserver", x509.ExtKeyUsageClientAuth)
	authz := base + config.AuthorizingPolicySubjectAccessReviewPath

	tests := []struct {
		name      string
		cert, key []byte
		want      int
	}{
		{"trusted client certificate", trustedCert, trustedKey, http.StatusOK},
		{"untrusted client certificate", untrustedCert, untrustedKey, http.StatusUnauthorized},
		{"no client certificate", nil, nil, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, post(t, tlsClient(t, serverCA, tt.cert, tt.key), authz, sar))
		})
	}

	t.Run("admission route without a client certificate", func(t *testing.T) {
		t.Parallel()
		review := admissionv1.AdmissionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
			Request: &admissionv1.AdmissionRequest{
				UID:       types.UID("uid"),
				Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
				Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
				Operation: admissionv1.Create,
			},
		}
		raw, err := json.Marshal(review)
		require.NoError(t, err)
		resp, err := tlsClient(t, serverCA, nil, nil).Post(base+config.PolicyValidatingWebhookServicePath, "application/json", bytes.NewReader(raw))
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out admissionv1.AdmissionReview
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		require.NotNil(t, out.Response)
		require.True(t, out.Response.Allowed)
	})
}
