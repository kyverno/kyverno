package imageverify

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/sdk/extensions/imagedataloader"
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

type runtimeDirectSecretLister struct {
	cache  corev1listers.SecretLister
	client corev1client.SecretsGetter
}

func (l *runtimeDirectSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *runtimeDirectSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &runtimeDirectNamespaceLister{cache: l.cache.Secrets(namespace), client: l.client, namespace: namespace}
}

type runtimeDirectNamespaceLister struct {
	cache     corev1listers.SecretNamespaceLister
	client    corev1client.SecretsGetter
	namespace string
}

func (l *runtimeDirectNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *runtimeDirectNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return l.GetWithContext(context.Background(), name)
}

func (l *runtimeDirectNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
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

type runtimeSecretClient struct {
	corev1client.SecretsGetter
	started chan context.Context
}

type runtimeSecretNamespaceClient struct {
	corev1client.SecretInterface
	started chan context.Context
}

func (c *runtimeSecretClient) Secrets(string) corev1client.SecretInterface {
	return &runtimeSecretNamespaceClient{started: c.started}
}

func (c *runtimeSecretNamespaceClient) Get(ctx context.Context, _ string, _ metav1.GetOptions) (*corev1.Secret, error) {
	// don't block when nobody is listening for the start signal
	select {
	case c.started <- ctx:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

type runtimeForbiddenTransport struct{}

func (runtimeForbiddenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected registry request")
}

type runtimeSuccessfulImages struct{ imagedataloader.ImageContext }

func (runtimeSuccessfulImages) Get(context.Context, string, []remote.Option, []name.Option) (*imagedataloader.ImageData, error) {
	image := &imagedataloader.ImageData{}
	image.AddVerifiedIntotoPayloads("proof", []byte(`{"valid":true}`))
	return image, nil
}

func TestRuntimeSecretGETUsesEvaluationContext(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		expr string
	}{
		{name: "verifyImageSignatures", expr: `verifyImageSignatures("192.0.2.1/image:latest", [])`},
		{name: "verifyAttestationSignatures", expr: `verifyAttestationSignatures("192.0.2.1/image:latest", "proof", [])`},
		{name: "getImageData", expr: `getImageData("192.0.2.1/image:latest")`},
		{name: "extractPayload", expr: `extractPayload("192.0.2.1/image:latest", "proof")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			client := &runtimeSecretClient{started: make(chan context.Context, 1)}
			lister := &runtimeDirectSecretLister{cache: corev1listers.NewSecretLister(indexer), client: client}
			policy := &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant"}, Spec: policiesv1beta1.ImageValidatingPolicySpec{
				Credentials:  &policiesv1beta1.Credentials{Secrets: []string{"registry"}},
				Attestations: []policiesv1beta1.Attestation{{Name: "proof", InToto: &policiesv1beta1.InToto{Type: "proof"}}},
			}}
			env, err := cel.NewEnv(Lib(), ext.NativeTypes(reflect.TypeFor[imagedataloader.ImageData]()))
			require.NoError(t, err)
			functions, err := NewIvFuncs(logr.Discard(), policy, lister, env.CELTypeAdapter(), nil)
			require.NoError(t, err)
			functions.transport = runtimeForbiddenTransport{}
			ast, issues := env.Compile(tc.expr)
			require.NoError(t, issues.Err())
			program, err := env.Program(ast)
			require.NoError(t, err)
			for range 2 {
				images, err := imagedataloader.NewImageContext(nil, nil, nil)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				bound := NewRuntimeForPolicy(ctx, functions, images, nil, NewImageVerificationResults(), nil, "")
				if tc.name == "extractPayload" {
					bound.functions.storeVerifiedIntoto(pendingKey("192.0.2.1/image:latest", "proof"), map[string]any{"valid": true})
				}
				finished := make(chan error, 1)
				go func() {
					_, _, err := program.ContextEval(ctx, map[string]any{RuntimeKey: bound})
					finished <- err
				}()
				select {
				case requestCtx := <-client.started:
					deadline, ok := requestCtx.Deadline()
					assert.True(t, ok)
					remaining := time.Until(deadline)
					assert.Greater(t, remaining, time.Duration(0))
					assert.LessOrEqual(t, remaining, 5*time.Second)
				case <-time.After(5 * time.Second):
					cancel()
					t.Fatal("runtime Secret GET did not start")
				}
				// Reused compiled functions must keep other requests independent.
				var concurrent sync.WaitGroup
				for range 2 {
					concurrent.Go(func() {
						// bound the secret lookup so it fails fast and is skipped
						secretCtx, cancelSecret := context.WithTimeout(context.Background(), 10*time.Millisecond)
						defer cancelSecret()
						runtime := NewRuntimeForPolicy(secretCtx, functions, runtimeSuccessfulImages{}, nil, NewImageVerificationResults(), nil, "")
						if tc.name == "extractPayload" {
							runtime.functions.storeVerifiedIntoto(pendingKey("192.0.2.1/image:latest", "proof"), map[string]any{"valid": true})
						}
						_, _, err := program.ContextEval(context.Background(), map[string]any{RuntimeKey: runtime})
						assert.NoError(t, err)
					})
				}
				concurrent.Wait()
				for len(client.started) > 0 {
					<-client.started
				}
				cancel()
				select {
				case err := <-finished:
					// the cancelled secret lookup is skipped, so the fetch goes on anonymously
					require.ErrorContains(t, err, "unexpected registry request")
				case <-time.After(5 * time.Second):
					t.Fatal("runtime Secret GET ignored evaluation cancellation")
				}
			}
		})
	}
}
