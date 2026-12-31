package kube

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// contextualFallbackSecretLister is a test double that serves cached secrets
// and falls back to a context-aware live GET on cache miss so ScopeSecretLister
// can be tested for context propagation and namespace confinement.
type contextualFallbackSecretLister struct {
	cache  corev1listers.SecretLister
	client corev1client.SecretsGetter
}

func (l *contextualFallbackSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *contextualFallbackSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &contextualFallbackNamespaceLister{cache: l.cache.Secrets(namespace), client: l.client, namespace: namespace}
}

type contextualFallbackNamespaceLister struct {
	cache     corev1listers.SecretNamespaceLister
	client    corev1client.SecretsGetter
	namespace string
}

func (l *contextualFallbackNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *contextualFallbackNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return l.GetWithContext(context.Background(), name)
}

func (l *contextualFallbackNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
	if name == "" {
		return nil, apierrors.NewNotFound(corev1.Resource("secret"), name)
	}
	secret, err := l.cache.Get(name)
	if !apierrors.IsNotFound(err) || l.client == nil {
		return secret, err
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

func TestScopedSecretListerPreservesCachesAndPropagatesErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, namespace                    string
		scoped, cached, forbidden, foreign bool
	}{
		{name: "installation cache", namespace: "kyverno", cached: true},
		{name: "operator cache", namespace: "operator-registry", cached: true},
		{name: "tenant cache", namespace: "tenant-a", cached: true, scoped: true},
		{name: "tenant live GET", namespace: "tenant-a", scoped: true},
		{name: "Forbidden stops lookup", namespace: "tenant-a", scoped: true, forbidden: true},
		{name: "foreign namespace rejected", namespace: "tenant-b", scoped: true, foreign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			cached := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: tc.namespace}, Data: map[string][]byte{"source": []byte("cache")}}
			if tc.cached {
				require.NoError(t, indexer.Add(cached))
			}
			live := cached.DeepCopy()
			live.Data["source"] = []byte("live")
			client := kubefake.NewSimpleClientset(live)
			if tc.forbidden {
				client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "registry", errors.New("tenant credentials denied"))
				})
			}
			var lister corev1listers.SecretLister = &contextualFallbackSecretLister{
				cache:  corev1listers.NewSecretLister(indexer),
				client: client.CoreV1(),
			}
			scopeNamespace := ""
			if tc.scoped {
				scopeNamespace = "tenant-a"
			}
			lister = ScopeSecretLister(lister, scopeNamespace)
			result, err := lister.Secrets(tc.namespace).Get("registry")
			if tc.foreign {
				require.True(t, apierrors.IsForbidden(err))
				require.ErrorContains(t, err, "does not match policy namespace")
				assert.Empty(t, client.Actions())
				return
			}
			if tc.forbidden {
				require.True(t, apierrors.IsForbidden(err))
				require.ErrorContains(t, err, "tenant credentials denied")
			} else {
				require.NoError(t, err)
				if tc.cached {
					assert.Equal(t, "cache", string(result.Data["source"]))
				} else {
					assert.Equal(t, "live", string(result.Data["source"]))
				}
			}
			if tc.cached {
				assert.Empty(t, client.Actions())
			} else {
				require.Len(t, client.Actions(), 1)
				assert.Equal(t, "get", client.Actions()[0].GetVerb())
				assert.Equal(t, "tenant-a", client.Actions()[0].GetNamespace())
			}
		})
	}
}

func TestScopeSecretListerConfinesPlainLister(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, scope, lookup string
		forbidden           bool
	}{
		{name: "own namespace resolves from cache", scope: "tenant-a", lookup: "tenant-a"},
		{name: "foreign namespace is denied", scope: "tenant-a", lookup: "tenant-b", forbidden: true},
		{name: "installation namespace is denied", scope: "tenant-a", lookup: "kyverno", forbidden: true},
		{name: "empty scope leaves the lister alone", scope: "", lookup: "kyverno"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			for _, namespace := range []string{"tenant-a", "tenant-b", "kyverno"} {
				require.NoError(t, indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: namespace}}))
			}
			// A plain informer lister, exactly what the CLI passes.
			plain := corev1listers.NewSecretLister(indexer)
			scoped := ScopeSecretLister(plain, tc.scope)
			require.NotNil(t, scoped)
			secret, err := scoped.Secrets(tc.lookup).Get("registry")
			if tc.forbidden {
				require.True(t, apierrors.IsForbidden(err), "expected Forbidden, got %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.lookup, secret.Namespace)
		})
	}
}

// A nil lister stays nil: NewSecretsKeychain already fails closed on it, and
// turning it into a deny-all wrapper would change the error callers see.
func TestScopeSecretListerLeavesNilAlone(t *testing.T) {
	t.Parallel()
	assert.Nil(t, ScopeSecretLister(nil, "tenant-a"))
	assert.Nil(t, ScopeSecretListerWithContext(context.Background(), nil, "tenant-a"))
}

// compilerImpl.Compile scopes the lister and then hands the result to
// NewIvFuncs, which scopes it again for the same namespace. If that second call
// wrapped instead of returning the existing scope, the outer ScopeSecretLister
// would bind context.Background() and overwrite the inner lister's request
// context on plain Get(name) calls - so a cancelled request would no longer
// abort the API call.
func TestDoubleScopingKeepsTheRequestContext(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	client := &blockingScopeSecretClient{started: make(chan context.Context, 1)}
	lister := &contextualFallbackSecretLister{cache: corev1listers.NewSecretLister(indexer), client: client}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	once := ScopeSecretListerWithContext(ctx, lister, "tenant-a")
	// The second scope, exactly as NewIvFuncs applies it.
	twice := ScopeSecretLister(once, "tenant-a")
	assert.Same(t, once, twice, "re-scoping the same namespace must not wrap again")

	finished := make(chan error, 1)
	go func() { _, err := twice.Secrets("tenant-a").Get("registry"); finished <- err }()
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("credential GET did not start")
	}
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled, "the live GET must observe the request context")
	case <-time.After(5 * time.Second):
		t.Fatal("double-scoped credential GET ignored cancellation")
	}
}

func TestCredentialNamespace(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	plain := corev1listers.NewSecretLister(indexer)

	t.Run("confined lister reports its own namespace", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "tenant-a", CredentialNamespace(ScopeSecretLister(plain, "tenant-a"), "kyverno"))
		assert.Equal(t, "tenant-a", CredentialNamespace(ScopeSecretListerWithContext(context.Background(), plain, "tenant-a"), "kyverno"))
	})

	t.Run("cluster scoped falls back to the installation namespace", func(t *testing.T) {
		t.Parallel()
		// An empty scope is a cluster-scoped policy, which must keep resolving
		// bare names in Kyverno's namespace.
		assert.Equal(t, "kyverno", CredentialNamespace(ScopeSecretLister(plain, ""), "kyverno"))
		assert.Equal(t, "kyverno", CredentialNamespace(plain, "kyverno"))
		assert.Equal(t, "kyverno", CredentialNamespace(nil, "kyverno"))
	})
}

type blockingScopeSecretClient struct {
	corev1client.SecretsGetter
	started chan context.Context
}
type blockingScopeNamespaceClient struct {
	corev1client.SecretInterface
	started chan context.Context
}

func (c *blockingScopeSecretClient) Secrets(string) corev1client.SecretInterface {
	return &blockingScopeNamespaceClient{started: c.started}
}
func (c *blockingScopeNamespaceClient) Get(ctx context.Context, _ string, _ metav1.GetOptions) (*corev1.Secret, error) {
	c.started <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestScopedSecretListerBindsRequestContext(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	client := &blockingScopeSecretClient{started: make(chan context.Context, 1)}
	lister := &contextualFallbackSecretLister{cache: corev1listers.NewSecretLister(indexer), client: client}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scoped := ScopeSecretListerWithContext(ctx, lister, "tenant-a")
	finished := make(chan error, 1)
	go func() { _, err := scoped.Secrets("tenant-a").Get("registry"); finished <- err }()
	select {
	case requestCtx := <-client.started:
		deadline, ok := requestCtx.Deadline()
		require.True(t, ok)
		remaining := time.Until(deadline)
		assert.Greater(t, remaining, time.Duration(0))
		assert.LessOrEqual(t, remaining, 5*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("credential GET did not start")
	}
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("credential GET ignored cancellation")
	}
}

func TestScopeSecretListerWithContextRebindAndEdges(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "tenant-a"}}))
	require.NoError(t, indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "tenant-b"}}))
	plain := corev1listers.NewSecretLister(indexer)

	t.Run("empty namespace returns lister untouched", func(t *testing.T) {
		t.Parallel()
		assert.Same(t, plain, ScopeSecretListerWithContext(context.Background(), plain, ""))
	})

	t.Run("rebind returns a shallow copy without mutating original context", func(t *testing.T) {
		t.Parallel()
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ctx2, cancel2 := context.WithCancel(context.Background())
		cancel2()

		first := ScopeSecretListerWithContext(ctx1, plain, "tenant-a")
		rebound := ScopeSecretListerWithContext(ctx2, first, "tenant-a")
		assert.NotSame(t, first, rebound)

		// Rebound lister observes cancelled ctx2.
		_, err := rebound.Secrets("tenant-a").Get("registry")
		require.ErrorIs(t, err, context.Canceled)

		// Original lister still observes active ctx1.
		secret, err := first.Secrets("tenant-a").Get("registry")
		require.NoError(t, err)
		assert.Equal(t, "tenant-a", secret.Namespace)
	})

	t.Run("nil context is normalized without panic", func(t *testing.T) {
		t.Parallel()
		scoped := ScopeSecretListerWithContext(nil, plain, "tenant-a") //nolint:staticcheck // intentionally testing nil context guard
		secret, err := scoped.Secrets("tenant-a").Get("registry")
		require.NoError(t, err)
		assert.Equal(t, "tenant-a", secret.Namespace)

		contextual, ok := scoped.Secrets("tenant-a").(interface {
			GetWithContext(context.Context, string) (*corev1.Secret, error)
		})
		require.True(t, ok)
		secret, err = contextual.GetWithContext(nil, "registry") //nolint:staticcheck // intentionally testing nil context guard
		require.NoError(t, err)
		assert.Equal(t, "tenant-a", secret.Namespace)
	})

	t.Run("List enforces namespace confinement", func(t *testing.T) {
		t.Parallel()
		scoped := ScopeSecretLister(plain, "tenant-a")

		secrets, err := scoped.List(labels.Everything())
		require.NoError(t, err)
		require.Len(t, secrets, 1)
		assert.Equal(t, "tenant-a", secrets[0].Namespace)

		secrets, err = scoped.Secrets("tenant-a").List(labels.Everything())
		require.NoError(t, err)
		require.Len(t, secrets, 1)
		assert.Equal(t, "tenant-a", secrets[0].Namespace)

		_, err = scoped.Secrets("tenant-b").List(labels.Everything())
		require.True(t, apierrors.IsForbidden(err), "expected Forbidden on foreign namespace List, got %v", err)
	})

	t.Run("GetWithContext enforces scope and cancellation before delegating", func(t *testing.T) {
		t.Parallel()
		client := kubefake.NewSimpleClientset()
		lister := &contextualFallbackSecretLister{
			cache:  corev1listers.NewSecretLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})),
			client: client.CoreV1(),
		}
		scoped := ScopeSecretLister(lister, "tenant-a")

		foreign, ok := scoped.Secrets("tenant-b").(interface {
			GetWithContext(context.Context, string) (*corev1.Secret, error)
		})
		require.True(t, ok)
		_, err := foreign.GetWithContext(context.Background(), "registry")
		require.True(t, apierrors.IsForbidden(err), "expected Forbidden on foreign GetWithContext, got %v", err)
		assert.Empty(t, client.Actions())

		own, ok := scoped.Secrets("tenant-a").(interface {
			GetWithContext(context.Context, string) (*corev1.Secret, error)
		})
		require.True(t, ok)
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		// Authorization boundary takes precedence over context cancellation.
		_, err = foreign.GetWithContext(canceled, "registry")
		require.True(t, apierrors.IsForbidden(err), "expected Forbidden to take precedence over canceled context, got %v", err)
		require.ErrorContains(t, err, "does not match policy namespace")
		assert.Empty(t, client.Actions())

		_, err = own.GetWithContext(canceled, "registry")
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, client.Actions())
	})

	t.Run("re-scoping to a different namespace fails closed for both", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			nested corev1listers.SecretLister
		}{
			{
				name:   "ScopeSecretLister",
				nested: ScopeSecretLister(ScopeSecretLister(plain, "tenant-a"), "tenant-b"),
			},
			{
				name:   "ScopeSecretListerWithContext",
				nested: ScopeSecretListerWithContext(context.Background(), ScopeSecretListerWithContext(context.Background(), plain, "tenant-a"), "tenant-b"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := tc.nested.Secrets("tenant-a").Get("registry")
				require.True(t, apierrors.IsForbidden(err), "outer scope must deny tenant-a, got %v", err)
				_, err = tc.nested.Secrets("tenant-b").Get("registry")
				require.True(t, apierrors.IsForbidden(err), "inner scope must deny tenant-b, got %v", err)
			})
		}
	})
}

func TestScopedSecretListerConcurrentAccess(t *testing.T) {
	t.Parallel()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "tenant-a"}}))
	client := kubefake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "live", Namespace: "tenant-a"}})
	base := &contextualFallbackSecretLister{
		cache:  corev1listers.NewSecretLister(indexer),
		client: client.CoreV1(),
	}
	scoped := ScopeSecretLister(base, "tenant-a")

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			rebound := ScopeSecretListerWithContext(ctx, scoped, "tenant-a")
			sec, err := rebound.Secrets("tenant-a").Get("registry")
			assert.NoError(t, err)
			if sec != nil {
				assert.Equal(t, "tenant-a", sec.Namespace)
			}

			liveSec, err := rebound.Secrets("tenant-a").Get("live")
			assert.NoError(t, err)
			if liveSec != nil {
				assert.Equal(t, "live", liveSec.Name)
			}

			list, err := rebound.List(labels.Everything())
			assert.NoError(t, err)
			assert.Len(t, list, 1)

			_, err = rebound.Secrets("tenant-b").Get("registry")
			assert.True(t, apierrors.IsForbidden(err))
		}()
	}
	wg.Wait()
}
