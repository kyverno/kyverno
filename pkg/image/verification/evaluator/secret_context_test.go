package evaluator

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/registryconfig"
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

type evaluatorDirectSecretLister struct {
	cache  corev1listers.SecretLister
	client corev1client.SecretsGetter
}

func (l *evaluatorDirectSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *evaluatorDirectSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &evaluatorDirectNamespaceLister{cache: l.cache.Secrets(namespace), client: l.client, namespace: namespace}
}

type evaluatorDirectNamespaceLister struct {
	cache     corev1listers.SecretNamespaceLister
	client    corev1client.SecretsGetter
	namespace string
}

func (l *evaluatorDirectNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *evaluatorDirectNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return l.GetWithContext(context.Background(), name)
}

func (l *evaluatorDirectNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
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

func TestCompiledCredentialGETUsesRequestContext(t *testing.T) {
	libs.GetLibsCtx()
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	client := &requestSecretClient{started: make(chan context.Context, 1)}
	lister := &evaluatorDirectSecretLister{cache: corev1listers.NewSecretLister(indexer), client: client}
	policy := &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant"}, Spec: policiesv1beta1.ImageValidatingPolicySpec{Credentials: &policiesv1beta1.Credentials{Secrets: []string{"registry"}}}}
	compiled, errs := NewCompiler(lister).Compile(policy, nil)
	require.Empty(t, errs)
	cp := compiled.(*compiledPolicy)
	// Retaining the same compiled options must not retain either request's context.
	for range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		transport := &requestForbiddenTransport{}
		finished := make(chan error, 1)
		go func() {
			options, _, err := registryconfig.RemoteOptions(ctx, "192.0.2.1/image:latest", cp.nameOpts, transport, cp.keychains...)
			if err != nil {
				finished <- err
				return
			}
			options = append(options, remote.WithContext(ctx))
			_, err = remote.Get(name.MustParseReference("192.0.2.1/image:latest"), options...)
			finished <- err
		}()
		var requestCtx context.Context
		select {
		case requestCtx = <-client.started:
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
		case <-requestCtx.Done():
			assert.ErrorIs(t, requestCtx.Err(), context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("live Secret GET context ignored request cancellation")
		}
		select {
		case err := <-finished:
			// the cancelled secret lookup is skipped, so the fetch goes on anonymously
			require.ErrorContains(t, err, "unexpected registry request")
		case <-time.After(5 * time.Second):
			t.Fatal("live Secret GET ignored registry request cancellation")
		}
		assert.Positive(t, transport.calls)
	}
}

func TestCompiledCredentialOptionsRejectMissingSecretBackend(t *testing.T) {
	libs.GetLibsCtx()
	t.Parallel()
	for _, namespace := range []string{"", "tenant"} {
		t.Run("namespace="+namespace, func(t *testing.T) {
			t.Parallel()
			spec := policiesv1beta1.ImageValidatingPolicySpec{Credentials: &policiesv1beta1.Credentials{Secrets: []string{"registry"}}}
			var policy policiesv1beta1.ImageValidatingPolicyLike = &policiesv1beta1.ImageValidatingPolicy{Spec: spec}
			if namespace != "" {
				policy = &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: spec}
			}
			// Offline CLI evaluation compiles policies without a Kubernetes lister.
			compiled, errs := NewCompiler(nil).Compile(policy, nil)
			require.Empty(t, errs)
			transport := &requestForbiddenTransport{}
			cp := compiled.(*compiledPolicy)
			options, _, err := registryconfig.RemoteOptions(context.Background(), "192.0.2.1/image:latest", cp.nameOpts, transport, cp.keychains...)
			require.NoError(t, err)
			options = append(options, remote.WithContext(context.Background()))
			require.NotPanics(t, func() {
				_, err = remote.Get(name.MustParseReference("192.0.2.1/image:latest"), options...)
			})
			// the secret lookup fails without a lister and is skipped, so the fetch goes on anonymously
			require.ErrorContains(t, err, "unexpected registry request")
			assert.Positive(t, transport.calls)
		})
	}
}
