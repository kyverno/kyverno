package internal

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	gcrname "github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	gcrremote "github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	apiutils "github.com/kyverno/kyverno/pkg/utils/api"
	imageutils "github.com/kyverno/kyverno/pkg/utils/image"
)

// transportTimeoutError mimics net/http's unexported transport timeouts (TLS
// handshake, response header): a net.Error that reports Timeout() but neither
// is a *net.OpError nor matches context.DeadlineExceeded.
type transportTimeoutError struct{}

func (transportTimeoutError) Error() string   { return "net/http: TLS handshake timeout" }
func (transportTimeoutError) Timeout() bool   { return true }
func (transportTimeoutError) Temporary() bool { return true }

// mockRegistryClient is a minimal RegistryClient that propagates context errors.
type mockRegistryClient struct{}

func (m *mockRegistryClient) ForRef(ctx context.Context, ref string) (*engineapi.ImageData, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("not implemented")
}

func (m *mockRegistryClient) FetchImageDescriptor(ctx context.Context, ref string) (*gcrremote.Descriptor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("not implemented")
}

func (m *mockRegistryClient) Options(ctx context.Context) ([]gcrremote.Option, []gcrname.Option, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return nil, nil, nil
}

func (m *mockRegistryClient) NameOptions() []gcrname.Option {
	return nil
}

func newTestImageVerifier() *imageVerifier {
	return &imageVerifier{
		logger: logr.Discard(),
		rule:   kyvernov1.Rule{Name: "test-rule"},
	}
}

func newTestImageVerifierWithClient() *imageVerifier {
	return &imageVerifier{
		logger:  logr.Discard(),
		rclient: &mockRegistryClient{},
		rule:    kyvernov1.Rule{Name: "test-rule"},
	}
}

func TestHandleRegistryErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		err            error
		expectedStatus engineapi.RuleStatus
	}{
		{
			name:           "network error returns RuleError",
			err:            &net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("connection refused")},
			expectedStatus: engineapi.RuleStatusError,
		},
		{
			name:           "context canceled returns RuleError",
			err:            context.Canceled,
			expectedStatus: engineapi.RuleStatusError,
		},
		{
			name:           "context deadline exceeded returns RuleError",
			err:            context.DeadlineExceeded,
			expectedStatus: engineapi.RuleStatusError,
		},
		{
			name:           "wrapped context canceled returns RuleError",
			err:            fmt.Errorf("Get \"test-image:latest\": %w", context.Canceled),
			expectedStatus: engineapi.RuleStatusError,
		},
		{
			name:           "wrapped deadline exceeded returns RuleError",
			err:            fmt.Errorf("operation error: DescribeKey: %w", context.DeadlineExceeded),
			expectedStatus: engineapi.RuleStatusError,
		},
		{
			name:           "signature mismatch returns RuleFail",
			err:            fmt.Errorf("no matching signatures: signature mismatch"),
			expectedStatus: engineapi.RuleStatusFail,
		},
		{
			name:           "generic error returns RuleFail",
			err:            fmt.Errorf("failed to load public key"),
			expectedStatus: engineapi.RuleStatusFail,
		},
		{
			name: "url.Error wrapping a transport timeout returns RuleError",
			err: fmt.Errorf("constructing cosign remote options: %w", &url.Error{
				Op:  "Get",
				URL: "https://registry.example.com/v2/",
				Err: transportTimeoutError{},
			}),
			expectedStatus: engineapi.RuleStatusError,
		},
		{
			name: "url.Error wrapping a non-timeout transport error returns RuleFail",
			err: &url.Error{
				Op:  "Get",
				URL: "https://registry.example.com/v2/",
				Err: io.ErrUnexpectedEOF,
			},
			expectedStatus: engineapi.RuleStatusFail,
		},
		{
			name:           "registry response returns RuleFail",
			err:            fmt.Errorf("GET https://registry.example.com/v2/: %w", &transport.Error{StatusCode: http.StatusServiceUnavailable}),
			expectedStatus: engineapi.RuleStatusFail,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iv := newTestImageVerifier()
			resp := iv.handleRegistryErrors("test-image:latest", tt.err)
			if resp.Status() != tt.expectedStatus {
				t.Errorf("expected %s, got %s", tt.expectedStatus, resp.Status())
			}
		})
	}
}

func TestVerifyAttestors_InfraErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		makeCtx func() (context.Context, context.CancelFunc)
	}{
		{
			name: "canceled context returns RuleError",
			makeCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
		},
		{
			name: "expired deadline returns RuleError",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 0)
			},
		},
	}
	attestors := []kyvernov1.AttestorSet{
		{
			Entries: []kyvernov1.Attestor{
				{
					Keys: &kyvernov1.StaticKeyAttestor{
						PublicKeys: `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE0f0yKRJhhVLpwQ5GdEm2Wfg7mDc
sFoG1k2SHF5h8B4rkl46GnVHgzGPGMVBk3omHqo3KVajkSMSIw9+U6xPOA==
-----END PUBLIC KEY-----`,
						SignatureAlgorithm: "sha256",
					},
				},
			},
		},
	}
	imageVerify := kyvernov1.ImageVerification{
		ImageReferences: []string{"*"},
	}
	imageInfo := apiutils.ImageInfo{
		ImageInfo: imageutils.ImageInfo{
			Registry: "registry.example.com",
			Name:     "test-app",
			Path:     "test-app",
			Tag:      "latest",
		},
		Pointer: "/spec/containers/0/image",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iv := newTestImageVerifierWithClient()
			ctx, cancel := tt.makeCtx()
			defer cancel()

			resp, cosignResp := iv.verifyAttestors(ctx, attestors, imageVerify, imageInfo)
			if cosignResp != nil {
				t.Errorf("expected nil cosign response, got %v", cosignResp)
			}
			if resp.Status() != engineapi.RuleStatusError {
				t.Errorf("expected RuleStatusError, got %s: %s", resp.Status(), resp.Message())
			}
		})
	}
}

// TestVerifyAttestors_ImageNotFound pins how a subject the registry does not
// have is classified, against a real in-process registry. The subject was never
// checked against an attestor, so the rule is an Error. An image that exists but
// carries no signature must still Fail: the 404 for its signature is a genuine
// rejection.
func TestVerifyAttestors_ImageNotFound(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	present, err := gcrname.ParseReference(host + "/test-app:present")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := gcrremote.Write(present, img); err != nil {
		t.Fatal(err)
	}

	attestors := []kyvernov1.AttestorSet{
		{
			Entries: []kyvernov1.Attestor{
				{
					Keys: &kyvernov1.StaticKeyAttestor{
						PublicKeys: `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE8nXRh950IZbRj8Ra/N9sbqOPZrfM
5/KAQN0/KjHcorm/J5yctVd7iEcnessRQjU917hmKO6JWVGHpDguIyakZA==
-----END PUBLIC KEY-----`,
						SignatureAlgorithm: "sha256",
						Rekor:              &kyvernov1.Rekor{IgnoreTlog: true},
						CTLog:              &kyvernov1.CTLog{IgnoreSCT: true},
					},
				},
			},
		},
	}
	imageVerify := kyvernov1.ImageVerification{ImageReferences: []string{"*"}}

	tests := []struct {
		name           string
		path           string
		tag            string
		expectedStatus engineapi.RuleStatus
	}{
		{name: "missing tag returns RuleError", path: "test-app", tag: "absent", expectedStatus: engineapi.RuleStatusError},
		{name: "missing repository returns RuleError", path: "missing-app", tag: "latest", expectedStatus: engineapi.RuleStatusError},
		{name: "unsigned image returns RuleFail", path: "test-app", tag: "present", expectedStatus: engineapi.RuleStatusFail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			imageInfo := apiutils.ImageInfo{
				ImageInfo: imageutils.ImageInfo{Registry: host, Name: tt.path, Path: tt.path, Tag: tt.tag},
				Pointer:   "/spec/containers/0/image",
			}
			iv := newTestImageVerifierWithClient()
			resp, cosignResp := iv.verifyAttestors(context.Background(), attestors, imageVerify, imageInfo)
			if cosignResp != nil {
				t.Errorf("expected nil cosign response, got %v", cosignResp)
			}
			if resp.Status() != tt.expectedStatus {
				t.Errorf("expected %s, got %s: %s", tt.expectedStatus, resp.Status(), resp.Message())
			}
			if strings.Contains(resp.Message(), "failed to load public key") {
				t.Errorf("the attestor key must load, or the result says nothing about the registry: %s", resp.Message())
			}
		})
	}
}
