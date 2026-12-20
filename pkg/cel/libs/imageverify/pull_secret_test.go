package imageverify

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/registryconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// A policy with configured credentials evaluated against a resource with an imagePullSecret tries the
// policy credentials first and falls back to the resource's Secret when the registry rejects them.
func TestRuntimeFallsBackFromPolicyCredentialsToPullSecret(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		policyUser string
		tried      []string
	}{
		{"accepted policy credentials are the only ones tried", "valid", []string{"valid"}},
		{"rejected policy credentials fall back to the pull secret", "rejected", []string{"rejected", "valid"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var tried []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, _, ok := r.BasicAuth()
				// remote pings /v2/ through the same transport first, count only the manifest fetch
				if ok && strings.Contains(r.URL.Path, "/manifests/") {
					mu.Lock()
					tried = append(tried, user)
					mu.Unlock()
				}
				if !ok || user != "valid" {
					w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)
			host := strings.TrimPrefix(server.URL, "http://")
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			addSecret := func(namespace, secretName, user string) {
				auth := base64.StdEncoding.EncodeToString([]byte(user + ":pw"))
				require.NoError(t, indexer.Add(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
					Type:       corev1.SecretTypeDockerConfigJson,
					Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, auth))},
				}))
			}
			addSecret(config.KyvernoNamespace(), "policy", tt.policyUser)
			addSecret("tenant", "pull", "valid")

			policy := &policiesv1beta1.ImageValidatingPolicy{Spec: policiesv1beta1.ImageValidatingPolicySpec{Credentials: &policiesv1beta1.Credentials{Secrets: []string{"policy"}}}}
			ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, corev1listers.NewSecretLister(indexer), types.DefaultTypeAdapter, nil)
			runtime := NewRuntimeForPolicy(t.Context(), ivFuncs, nil, nil, &ImageVerificationResults{}, []string{"pull"}, "tenant")

			ref, err := name.ParseReference(host+"/image:tag", runtime.functions.nameOpts...)
			require.NoError(t, err)
			opts, _, err := registryconfig.RemoteOptions(context.Background(), ref.String(), runtime.functions.nameOpts, runtime.functions.transport, runtime.functions.keychains...)
			require.NoError(t, err)
			_, err = remote.Head(ref, append(opts, remote.WithContext(t.Context()))...)
			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.tried, tried)
		})
	}
}
