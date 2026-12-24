package cosign

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/registryconfig"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type cosignDirectSecretLister struct {
	cache  corev1listers.SecretLister
	client corev1client.SecretsGetter
}

func (l *cosignDirectSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *cosignDirectSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &cosignDirectNamespaceLister{cache: l.cache.Secrets(namespace), client: l.client, namespace: namespace}
}

type cosignDirectNamespaceLister struct {
	cache     corev1listers.SecretNamespaceLister
	client    corev1client.SecretsGetter
	namespace string
}

func (l *cosignDirectNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *cosignDirectNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return l.GetWithContext(context.Background(), name)
}

func (l *cosignDirectNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
	if name == "" {
		return nil, apierrors.NewNotFound(corev1.Resource("secret"), name)
	}
	secret, err := l.cache.Get(name)
	if !apierrors.IsNotFound(err) {
		return secret, err
	}
	if l.client == nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return l.client.Secrets(l.namespace).Get(ctx, name, metav1.GetOptions{})
}

type requestSecretClient struct {
	corev1client.SecretsGetter
	started chan context.Context
}

type requestSecretNamespaceClient struct {
	corev1client.SecretInterface
	started chan context.Context
}

func (c *requestSecretClient) Secrets(string) corev1client.SecretInterface {
	return &requestSecretNamespaceClient{started: c.started}
}

func (c *requestSecretNamespaceClient) Get(ctx context.Context, _ string, _ metav1.GetOptions) (*corev1.Secret, error) {
	c.started <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

type requestForbiddenTransport struct{ calls int }

func (r *requestForbiddenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls++
	return nil, errors.New("unexpected registry request")
}

func TestSignatureCredentialGETUsesRequestContext(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	client := &requestSecretClient{started: make(chan context.Context, 1)}
	var lister corev1listers.SecretLister = &cosignDirectSecretLister{cache: corev1listers.NewSecretLister(indexer), client: client}
	lister = kubeutils.ScopeSecretLister(lister, "tenant")
	authOpts, err := sourceRemoteOpts(lister, &policiesv1beta1.Source{SignaturePullSecrets: []corev1.LocalObjectReference{{Name: "tenant/registry"}}})
	require.NoError(t, err)
	// Retaining the same compiled options must not retain either request's context.
	for range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		transport := &requestForbiddenTransport{}
		options := append([]remote.Option{}, authOpts...)
		options = append(options, remote.WithTransport(transport), remote.WithContext(ctx))
		finished := make(chan error, 1)
		go func() {
			_, err := remote.Get(name.MustParseReference("192.0.2.1/image:latest"), options...)
			finished <- err
		}()
		select {
		case requestCtx := <-client.started:
			deadline, bounded := requestCtx.Deadline()
			assert.True(t, bounded)
			remaining := time.Until(deadline)
			assert.Greater(t, remaining, time.Duration(0))
			assert.LessOrEqual(t, remaining, 5*time.Second)
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("live Secret GET did not start")
		}
		cancel()
		select {
		case err := <-finished:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("live Secret GET ignored registry request cancellation")
		}
		assert.Zero(t, transport.calls)
	}
}

func TestCheckOptionsPreservesSharedRemoteOptions(t *testing.T) {
	t.Parallel()
	backing := make([]remote.Option, 8)
	backing[0] = remote.WithContext(context.Background())
	baseOpts := backing[:1]
	attestor := &policiesv1beta1.Cosign{
		Key:   &policiesv1beta1.Key{Data: testPublicKey},
		CTLog: &policiesv1beta1.CTLog{InsecureIgnoreTlog: true},
		Source: &policiesv1beta1.Source{
			SignaturePullSecrets: []corev1.LocalObjectReference{{Name: "tenant/registry"}},
		},
	}
	const evaluations = 4
	start := make(chan struct{})
	finished := make(chan error, evaluations)
	for range evaluations {
		go func() {
			<-start
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := checkOptions(ctx, attestor, "", baseOpts, nil, nil)
			finished <- err
		}()
	}
	close(start)
	for range evaluations {
		require.NoError(t, <-finished)
	}
	for _, option := range backing[1:] {
		assert.Nil(t, option, "verification changed the shared option slice's spare capacity")
	}
}

func TestSignatureCredentialOptionsRejectMissingSecretBackend(t *testing.T) {
	t.Parallel()
	options, err := sourceRemoteOpts(nil, &policiesv1beta1.Source{SignaturePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}}})
	require.NoError(t, err)
	transport := &requestForbiddenTransport{}
	options = append(options, remote.WithTransport(transport), remote.WithContext(context.Background()))
	require.NotPanics(t, func() {
		_, err = remote.Get(name.MustParseReference("192.0.2.1/image:latest"), options...)
	})
	require.ErrorContains(t, err, "secret lister is not configured")
	assert.Zero(t, transport.calls)
}

// The signature pull secrets must replace the image's credentials for signature fetches: the image's
// credentials neither overwrite them nor stand in for a rejected one.
func TestSignatureCredentialsTakePrecedenceOverImageCredentials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		signatureUser string
		wantErr       bool
	}{
		{"valid signature credential is used", "signature", false},
		{"rejected signature credential does not fall back to the image credential", "rejected", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			accepted := map[string]bool{"image": true, "signature": true}
			var mu sync.Mutex
			var seen []string
			backend := registry.New()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, _, ok := r.BasicAuth()
				if ok {
					mu.Lock()
					seen = append(seen, user)
					mu.Unlock()
				}
				if !ok || !accepted[user] {
					w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				backend.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			host := strings.TrimPrefix(server.URL, "http://")
			ref, err := name.ParseReference(host + "/signatures:latest")
			require.NoError(t, err)
			img, err := random.Image(64, 1)
			require.NoError(t, err)
			require.NoError(t, remote.Write(ref, img, remote.WithAuth(&authn.Basic{Username: "image", Password: "pw"})))
			mu.Lock()
			seen = nil
			mu.Unlock()

			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "tenant"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(fmt.Sprintf(
					`{"auths":{%q:{"username":%q,"password":"pw"}}}`, host, tt.signatureUser))},
			}))
			imageKeychain := staticKeychain{authn.FromConfig(authn.AuthConfig{Username: "image", Password: "pw"})}
			options, _, err := registryconfig.RemoteOptions(t.Context(), ref.String(), nil, nil, imageKeychain)
			require.NoError(t, err)
			sourceOptions, err := sourceRemoteOpts(corev1listers.NewSecretLister(indexer), &policiesv1beta1.Source{
				SignaturePullSecrets: []corev1.LocalObjectReference{{Name: "tenant/registry"}},
			})
			require.NoError(t, err)
			options = append(options, sourceOptions...)

			_, err = remote.Get(ref, options...)
			if tt.wantErr {
				require.ErrorContains(t, err, "401 Unauthorized")
			} else {
				require.NoError(t, err)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Contains(t, seen, tt.signatureUser)
			assert.NotContains(t, seen, "image")
		})
	}
}

type staticKeychain struct{ authn.Authenticator }

func (k staticKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return k.Authenticator, nil
}
