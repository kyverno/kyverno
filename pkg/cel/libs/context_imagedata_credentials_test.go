package libs

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/kyverno/pkg/registryconfig"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type staticKeychain struct{ authn.Authenticator }

func (k staticKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return k.Authenticator, nil
}

func basicKeychain(user string) authn.Keychain {
	return staticKeychain{authn.FromConfig(authn.AuthConfig{Username: user, Password: "pw"})}
}

// newAuthRegistry serves image from an in-memory registry that only accepts the user "valid".
func newAuthRegistry(t *testing.T, image string) string {
	t.Helper()
	backend := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "valid" || pass != "pw" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "http://")
	img, err := random.Image(64, 1)
	require.NoError(t, err)
	ref, err := name.ParseReference(host + "/" + image)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img, remote.WithAuth(&authn.Basic{Username: "valid", Password: "pw"})))
	return host
}

func TestGetImageDataContext_CredentialSelection(t *testing.T) {
	image := newAuthRegistry(t, "app:v1") + "/app:v1"
	loader, err := imagedataloader.New(nil, nil, nil)
	require.NoError(t, err)
	cp := &contextProvider{imagedata: loader}
	tests := []struct {
		name    string
		users   []string
		wantErr bool
	}{
		// the global defaults hold no credentials for this registry
		{"no options use the global credentials", nil, true},
		{"rejected explicit credentials fail", []string{"rejected"}, true},
		{"valid explicit credentials succeed", []string{"valid"}, false},
		{"a rejected credential falls back to a valid one", []string{"rejected", "valid"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []remote.Option
			if tt.users != nil {
				var keychains []authn.Keychain
				for _, user := range tt.users {
					keychains = append(keychains, basicKeychain(user))
				}
				var err error
				opts, _, err = registryconfig.RemoteOptions(t.Context(), image, nil, nil, keychains...)
				require.NoError(t, err)
			}
			data, err := cp.GetImageDataContext(t.Context(), image, opts)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, image, data["image"])
		})
	}
}
