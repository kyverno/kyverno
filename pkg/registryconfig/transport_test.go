package registryconfig

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/image/verification/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type staticKeychain struct{ authn.Authenticator }

func (k staticKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return k.Authenticator, nil
}

func TestMultiAuthTransport_Fallback(t *testing.T) {
	t.Parallel()
	// The registry answers each user with its own status.
	status := map[string]int{
		"rejected":  http.StatusUnauthorized,
		"forbidden": http.StatusForbidden,
		"missing":   http.StatusNotFound,
		"valid":     http.StatusOK,
	}
	tests := []struct {
		name  string
		users []string
		want  int
		tried []string
	}{
		{"401 falls back to the next credential", []string{"rejected", "valid"}, http.StatusOK, []string{"rejected", "valid"}},
		{"403 falls back to the next credential", []string{"forbidden", "valid"}, http.StatusOK, []string{"forbidden", "valid"}},
		{"a valid first credential is the only one tried", []string{"valid", "rejected"}, http.StatusOK, []string{"valid"}},
		{"all rejected returns the anonymous rejection", []string{"rejected", "forbidden"}, http.StatusUnauthorized, []string{"rejected", "forbidden"}},
		{"a non-auth status is returned without trying the next credential", []string{"missing", "valid"}, http.StatusNotFound, []string{"missing"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server, tried := newAuthServer(t, status)
			var keychains []authn.Keychain
			for _, user := range tt.users {
				keychains = append(keychains, staticKeychain{authn.FromConfig(authn.AuthConfig{Username: user, Password: "pw"})})
			}
			assert.Equal(t, tt.want, fetchManifest(t, server, keychains))
			assert.Equal(t, tt.tried, tried())
		})
	}
}

// A rejected credential must not block an image the registry serves anonymously, so anonymous is
// tried after every credential.
func TestMultiAuthTransport_AnonymousFallback(t *testing.T) {
	t.Parallel()
	server, tried := newAuthServer(t, map[string]int{"rejected": http.StatusUnauthorized, "": http.StatusOK})
	keychains := []authn.Keychain{staticKeychain{authn.FromConfig(authn.AuthConfig{Username: "rejected", Password: "pw"})}}
	assert.Equal(t, http.StatusOK, fetchManifest(t, server, keychains))
	assert.Equal(t, []string{"rejected"}, tried())
}

// newAuthServer starts a registry that answers each basic-auth user with status[user]. tried returns
// the users that reached it, in order.
func newAuthServer(t *testing.T, status map[string]int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var users []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, ok := r.BasicAuth()
		if !ok {
			// anonymous requests are served only when status has an entry for the empty user
			if code, anonymous := status[""]; anonymous {
				w.WriteHeader(code)
				return
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		users = append(users, user)
		mu.Unlock()
		w.WriteHeader(status[user])
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(users)
	}
}

func fetchManifest(t *testing.T, server *httptest.Server, keychains []authn.Keychain) int {
	t.Helper()
	target, err := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/repo", name.Insecure)
	require.NoError(t, err)
	rt := NewMultiAuthTransport(t.Context(), target, http.DefaultTransport, keychains...)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/v2/repo/manifests/latest", nil)
	require.NoError(t, err)
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

// A single keychain over several Secrets resolves to one authenticator, so both constructors must
// build one keychain per Secret for a rejected first Secret to fall back to a valid second one.
func TestConstructorsFallBackAcrossSecrets(t *testing.T) {
	t.Parallel()
	secrets := []string{"rejected", "valid"}
	tests := []struct {
		name      string
		keychains func(corev1listers.SecretLister) []authn.Keychain
	}{
		{"registryconfig.New", func(lister corev1listers.SecretLister) []authn.Keychain {
			return New(lister, "ns", secrets, nil, false, logr.Discard()).Keychains()
		}},
		{"credentials.Keychains", func(lister corev1listers.SecretLister) []authn.Keychain {
			return credentials.Keychains(lister, policiesv1beta1.Credentials{Secrets: secrets}, "ns", logr.Discard())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server, tried := newAuthServer(t, map[string]int{"rejected": http.StatusUnauthorized, "valid": http.StatusOK})
			host := strings.TrimPrefix(server.URL, "http://")
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			for _, user := range secrets {
				config := fmt.Sprintf(`{"auths":{%q:{"username":%q,"password":"pw"}}}`, host, user)
				require.NoError(t, indexer.Add(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: "ns"},
					Type:       corev1.SecretTypeDockerConfigJson,
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(config)},
				}))
			}
			assert.Equal(t, http.StatusOK, fetchManifest(t, server, tt.keychains(corev1listers.NewSecretLister(indexer))))
			assert.Equal(t, secrets, tried())
		})
	}
}

// A failed token exchange surfaces as a *transport.Error instead of a response; any other error stops fallback.
func TestShouldTryNextAuthOnErrors(t *testing.T) {
	t.Parallel()
	tokenErr := &transport.Error{StatusCode: http.StatusUnauthorized}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"token exchange error", tokenErr, true},
		{"wrapped token exchange error", fmt.Errorf("refreshing token: %w", tokenErr), true},
		{"unrelated error", errors.New("connection refused"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, shouldTryNextAuth(nil, tt.err))
		})
	}
}
