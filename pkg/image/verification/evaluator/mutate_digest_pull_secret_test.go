package evaluator

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// headImages resolves a digest with a manifest HEAD using the remote options MutateDigest passes,
// so the registry sees exactly the credentials MutateDigest chose.
type headImages struct{ imagedataloader.ImageContext }

func (headImages) Get(ctx context.Context, image string, remoteOpts []remote.Option, nameOpts []name.Option) (*imagedataloader.ImageData, error) {
	ref, err := name.ParseReference(image, nameOpts...)
	if err != nil {
		return nil, err
	}
	desc, err := remote.Head(ref, remoteOpts...)
	if err != nil {
		return nil, err
	}
	data := &imagedataloader.ImageData{}
	data.Digest = desc.Digest.String()
	return data, nil
}

// The digest mutation fetch uses the resource's imagePullSecrets after the policy credentials, so a
// private image only the pod can pull is still pinned.
func TestMutateDigestUsesResourcePullSecrets(t *testing.T) {
	t.Parallel()
	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name        string
		pullSecrets []any
		wantErr     bool
		tried       []string
	}{
		{"rejected policy credentials fall back to the pull secret", []any{map[string]any{"name": "pull"}}, false, []string{"policy", "pod"}},
		{"without the pull secret the rejected policy credentials fail", nil, true, []string{"policy"}},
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
				if !ok || user != "pod" {
					w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", digest)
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
			addSecret(config.KyvernoNamespace(), "policy", "policy")
			addSecret("default", "pull", "pod")

			policy := &policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ivpol-mutate-pull-secret"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: host + "/*"}},
					Credentials:          &policiesv1beta1.Credentials{Secrets: []string{"policy"}},
				},
			}
			compiled, errs := NewCompiler(corev1listers.NewSecretLister(indexer)).Compile(policy, nil)
			require.Empty(t, errs)
			request, attr, pod := buildRequestMapHoistRequestAndAttr(t, admissionv1.Create)
			image := host + "/app:tag"
			require.NoError(t, unstructured.SetNestedSlice(pod.Object, []any{map[string]any{"name": "main", "image": image}}, "spec", "containers"))
			if tt.pullSecrets != nil {
				require.NoError(t, unstructured.SetNestedSlice(pod.Object, tt.pullSecrets, "spec", "imagePullSecrets"))
			}

			patches, err := compiled.MutateDigest(t.Context(), headImages{}, nil, nil, attr, request, nil, pod, nil, config.NewDefaultConfiguration(false), nil)
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, patches)
			} else {
				require.NoError(t, err)
				require.Len(t, patches, 1)
				assert.Equal(t, "/spec/containers/0/image", patches[0].Path)
				assert.Equal(t, image+"@"+digest, patches[0].Value)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.tried, tried)
		})
	}
}
