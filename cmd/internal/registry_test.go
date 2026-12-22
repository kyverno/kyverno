package internal

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/kyverno/pkg/config"
	credentials "github.com/kyverno/kyverno/pkg/image/verification/credentials"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/kyverno/sdk/extensions/regcreds"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestRegistrySecretListerDirectFallbackAndScoping(t *testing.T) {
	t.Parallel()
	const installNamespace, policyNamespace = "kyverno", "tenant-a"

	newLister := func(t *testing.T) (corev1listers.SecretLister, *kubefake.Clientset) {
		t.Helper()
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		cached := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "regcred", Namespace: installNamespace},
			Data:       map[string][]byte{"source": []byte("cache")},
		}
		require.NoError(t, indexer.Add(cached))
		live := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "regcred", Namespace: policyNamespace},
			Data:       map[string][]byte{"source": []byte("live")},
		}
		client := kubefake.NewSimpleClientset(live)
		ms := &multiLister{
			client: client,
			listersMap: map[string]corev1listers.SecretLister{
				installNamespace: corev1listers.NewSecretLister(indexer),
			},
		}
		return ms, client
	}

	t.Run("configured namespace still resolves from the informer", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		secret, err := lister.Secrets(installNamespace).Get("regcred")
		require.NoError(t, err)
		assert.Equal(t, "cache", string(secret.Data["source"]))
		assert.Empty(t, client.Actions(), "a cache hit must not reach the API server")

		_, err = lister.Secrets(installNamespace).Get("missing")
		require.True(t, apierrors.IsNotFound(err))
		assert.Empty(t, client.Actions(), "a cache miss in a configured namespace must stay informer-only")
	})

	t.Run("unconfigured namespace falls back to direct live GET", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		secret, err := lister.Secrets(policyNamespace).Get("regcred")
		require.NoError(t, err)
		assert.Equal(t, "live", string(secret.Data["source"]))
		require.Len(t, client.Actions(), 1)
		getAction, ok := client.Actions()[0].(k8stesting.GetAction)
		require.True(t, ok)
		assert.Equal(t, "get", getAction.GetVerb())
		assert.Equal(t, policyNamespace, getAction.GetNamespace())
		assert.Equal(t, "regcred", getAction.GetName())
	})

	t.Run("empty secret name returns NotFound without calling the API server", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		_, err := lister.Secrets(policyNamespace).Get("")
		require.True(t, apierrors.IsNotFound(err))
		assert.Empty(t, client.Actions())
	})

	t.Run("unconfigured namespace without client stays NotFound", func(t *testing.T) {
		t.Parallel()
		ms := &multiLister{listersMap: map[string]corev1listers.SecretLister{}}
		_, err := ms.Secrets(policyNamespace).Get("regcred")
		require.True(t, apierrors.IsNotFound(err))
		secrets, err := ms.Secrets(policyNamespace).List(labels.Everything())
		require.NoError(t, err)
		assert.Nil(t, secrets)
	})

	t.Run("empty namespace returns NotFound without calling the API server", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		_, err := lister.Secrets("").Get("regcred")
		require.True(t, apierrors.IsNotFound(err))
		assert.Empty(t, client.Actions())
	})

	t.Run("direct live GET propagates Forbidden, NotFound, and transient server errors", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name         string
			secretName   string
			injectErr    error
			checkErr     func(error) bool
			errSubstring string
			description  string
		}{
			{
				name:        "NotFound",
				secretName:  "missing",
				checkErr:    apierrors.IsNotFound,
				description: "missing secret must return NotFound",
			},
			{
				name:         "Forbidden",
				secretName:   "regcred",
				injectErr:    apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "regcred", errors.New("rbac denied")),
				checkErr:     apierrors.IsForbidden,
				errSubstring: "rbac denied",
				description:  "RBAC Forbidden must propagate untouched",
			},
			{
				name:         "InternalError",
				secretName:   "regcred",
				injectErr:    apierrors.NewInternalError(errors.New("apiserver unavailable")),
				checkErr:     apierrors.IsInternalError,
				errSubstring: "apiserver unavailable",
				description:  "transient server error must propagate untouched",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				lister, client := newLister(t)
				if tc.injectErr != nil {
					client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, tc.injectErr
					})
				}
				_, err := lister.Secrets(policyNamespace).Get(tc.secretName)
				require.True(t, tc.checkErr(err), "%s, got %v", tc.description, err)
				if tc.errSubstring != "" {
					require.ErrorContains(t, err, tc.errSubstring)
				}
				require.Len(t, client.Actions(), 1)
				getAction, ok := client.Actions()[0].(k8stesting.GetAction)
				require.True(t, ok)
				assert.Equal(t, "get", getAction.GetVerb())
				assert.Equal(t, policyNamespace, getAction.GetNamespace())
				assert.Equal(t, tc.secretName, getAction.GetName())
			})
		}
	})

	t.Run("direct namespace lister List is a no-op", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		secrets, err := lister.Secrets(policyNamespace).List(labels.Everything())
		require.NoError(t, err)
		assert.Nil(t, secrets)
		assert.Empty(t, client.Actions())
	})

	t.Run("scoped lookup reaches the policy namespace via GetWithContext", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		scoped := kubeutils.ScopeSecretLister(lister, policyNamespace)
		secret, err := scoped.Secrets(policyNamespace).Get("regcred")
		require.NoError(t, err)
		assert.Equal(t, "live", string(secret.Data["source"]))
		require.Len(t, client.Actions(), 1)
		assert.Equal(t, "get", client.Actions()[0].GetVerb())
		assert.Equal(t, policyNamespace, client.Actions()[0].GetNamespace())
	})

	t.Run("scoped lookup respects cancelled context before live GET", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		scoped := kubeutils.ScopeSecretListerWithContext(ctx, lister, policyNamespace)
		_, err := scoped.Secrets(policyNamespace).Get("regcred")
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, client.Actions())
	})

	t.Run("direct GetWithContext respects expired deadline", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		contextual, ok := lister.Secrets(policyNamespace).(interface {
			GetWithContext(context.Context, string) (*corev1.Secret, error)
		})
		require.True(t, ok, "directSecretNamespaceLister must implement GetWithContext")
		_, err := contextual.GetWithContext(ctx, "regcred")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Empty(t, client.Actions())
	})

	t.Run("direct GetWithContext normalizes nil context", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		contextual, ok := lister.Secrets(policyNamespace).(interface {
			GetWithContext(context.Context, string) (*corev1.Secret, error)
		})
		require.True(t, ok, "directSecretNamespaceLister must implement GetWithContext")
		secret, err := contextual.GetWithContext(nil, "regcred") //nolint:staticcheck // intentionally testing nil context guard
		require.NoError(t, err)
		assert.Equal(t, "live", string(secret.Data["source"]))
		require.Len(t, client.Actions(), 1)
	})

	t.Run("scoped lookup rejects the installation namespace", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		_, err := kubeutils.ScopeSecretLister(lister, policyNamespace).Secrets(installNamespace).Get("regcred")
		require.True(t, apierrors.IsForbidden(err), "a namespaced policy must not borrow installation credentials, got %v", err)
		assert.Empty(t, client.Actions())
	})

	t.Run("cluster scoped policies are left unwrapped", func(t *testing.T) {
		t.Parallel()
		lister, client := newLister(t)
		secret, err := kubeutils.ScopeSecretLister(lister, "").Secrets(policyNamespace).Get("regcred")
		require.NoError(t, err)
		assert.Equal(t, "live", string(secret.Data["source"]))
		require.Len(t, client.Actions(), 1)
	})

	t.Run("multiLister List aggregates configured informers, filters by selector, and handles nil entries", func(t *testing.T) {
		t.Parallel()
		const extraNamespace = "operator-ns"
		lister, client := newLister(t)
		ms, ok := lister.(*multiLister)
		require.True(t, ok)

		extraIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		require.NoError(t, extraIndexer.Add(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "extra-cred",
				Namespace: extraNamespace,
				Labels:    map[string]string{"app": "extra"},
			},
		}))
		ms.listersMap[extraNamespace] = corev1listers.NewSecretLister(extraIndexer)
		ms.listersMap["nil-entry"] = nil

		allSecrets, err := lister.List(labels.Everything())
		require.NoError(t, err)
		require.Len(t, allSecrets, 2)
		assert.Empty(t, client.Actions(), "multiLister.List must not hit the API server")

		filtered, err := lister.List(labels.SelectorFromSet(labels.Set{"app": "extra"}))
		require.NoError(t, err)
		require.Len(t, filtered, 1)
		assert.Equal(t, extraNamespace, filtered[0].Namespace)
		assert.Equal(t, "extra-cred", filtered[0].Name)

		// nil map entry in listersMap must fall back safely without panicking.
		_, err = ms.Secrets("nil-entry").Get("missing")
		require.True(t, apierrors.IsNotFound(err))
		require.Len(t, client.Actions(), 1)
		assert.Equal(t, "nil-entry", client.Actions()[0].GetNamespace())

		nilClientLister := &multiLister{
			listersMap: map[string]corev1listers.SecretLister{"nil-entry": nil},
		}
		_, err = nilClientLister.Secrets("nil-entry").Get("missing")
		require.True(t, apierrors.IsNotFound(err))

		failing := &multiLister{
			listersMap: map[string]corev1listers.SecretLister{
				installNamespace: failingSecretLister{err: errors.New("informer list failed")},
			},
		}
		_, err = failing.List(labels.Everything())
		require.EqualError(t, err, "informer list failed")
	})

	t.Run("production SecretsKeychain resolves cached and direct fallback secrets via multiLister", func(t *testing.T) {
		t.Parallel()
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		require.NoError(t, indexer.Add(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cached-cred", Namespace: installNamespace},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(`{"auths":{"192.0.2.1":{"username":"cached-user","password":"secret"}}}`),
			},
		}))
		client := kubefake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-cred", Namespace: policyNamespace},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(`{"auths":{"192.0.2.1":{"username":"direct-user","password":"secret"}}}`),
			},
		})
		ms := &multiLister{
			client: client,
			listersMap: map[string]corev1listers.SecretLister{
				installNamespace: corev1listers.NewSecretLister(indexer),
			},
		}
		resource := name.MustParseReference("192.0.2.1/image:latest").Context()

		cachedKC := credentials.NewSecretsKeychain(ms, installNamespace, logr.Discard(), "cached-cred")
		auth, err := authn.Resolve(context.Background(), cachedKC, resource)
		require.NoError(t, err)
		cfg, err := auth.Authorization()
		require.NoError(t, err)
		assert.Equal(t, "cached-user", cfg.Username)
		assert.Empty(t, client.Actions())

		scopedKC := credentials.NewSecretsKeychain(kubeutils.ScopeSecretLister(ms, policyNamespace), policyNamespace, logr.Discard(), "tenant-cred")
		auth, err = authn.Resolve(context.Background(), scopedKC, resource)
		require.NoError(t, err)
		cfg, err = auth.Authorization()
		require.NoError(t, err)
		assert.Equal(t, "direct-user", cfg.Username)
		require.Len(t, client.Actions(), 1)
		assert.Equal(t, policyNamespace, client.Actions()[0].GetNamespace())
	})
}

type failingSecretLister struct {
	corev1listers.SecretLister
	err error
}

func (f failingSecretLister) List(labels.Selector) ([]*corev1.Secret, error) {
	return nil, f.err
}

type blockingClientset struct {
	kubernetes.Interface
	coreV1 *blockingCoreV1
}

func (b *blockingClientset) CoreV1() corev1client.CoreV1Interface {
	return b.coreV1
}

type blockingCoreV1 struct {
	corev1client.CoreV1Interface
	started   chan context.Context
	immediate bool
}

func (b *blockingCoreV1) Secrets(string) corev1client.SecretInterface {
	return &blockingSecretsClient{started: b.started, immediate: b.immediate}
}

type blockingSecretsClient struct {
	corev1client.SecretInterface
	started   chan context.Context
	immediate bool
}

func (b *blockingSecretsClient) Get(ctx context.Context, _ string, _ metav1.GetOptions) (*corev1.Secret, error) {
	b.started <- ctx
	if b.immediate {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "regcred"}}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDirectSecretNamespaceListerDeadlineAndCancellation(t *testing.T) {
	t.Parallel()
	const policyNamespace = "tenant-a"

	t.Run("attaches bounded secretGetTimeout and aborts on in-flight cancellation", func(t *testing.T) {
		t.Parallel()
		started := make(chan context.Context, 1)
		ms := &multiLister{
			client:     &blockingClientset{coreV1: &blockingCoreV1{started: started}},
			listersMap: map[string]corev1listers.SecretLister{},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		scoped := kubeutils.ScopeSecretListerWithContext(ctx, ms, policyNamespace)
		finished := make(chan error, 1)
		go func() {
			_, err := scoped.Secrets(policyNamespace).Get("regcred")
			finished <- err
		}()
		select {
		case reqCtx := <-started:
			deadline, ok := reqCtx.Deadline()
			require.True(t, ok, "direct live GET must carry a bounded deadline")
			remaining := time.Until(deadline)
			assert.Greater(t, remaining, time.Duration(0))
			assert.LessOrEqual(t, remaining, secretGetTimeout)
		case <-time.After(5 * time.Second):
			t.Fatal("direct live GET did not start")
		}
		cancel()
		select {
		case err := <-finished:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("direct live GET ignored in-flight cancellation")
		}
	})

	t.Run("plain Get attaches bounded secretGetTimeout", func(t *testing.T) {
		t.Parallel()
		started := make(chan context.Context, 1)
		ms := &multiLister{
			client:     &blockingClientset{coreV1: &blockingCoreV1{started: started, immediate: true}},
			listersMap: map[string]corev1listers.SecretLister{},
		}
		secret, err := ms.Secrets(policyNamespace).Get("regcred")
		require.NoError(t, err)
		require.NotNil(t, secret)
		select {
		case reqCtx := <-started:
			deadline, ok := reqCtx.Deadline()
			require.True(t, ok, "plain direct Get must attach bounded secretGetTimeout")
			remaining := time.Until(deadline)
			assert.Greater(t, remaining, time.Duration(0))
			assert.LessOrEqual(t, remaining, secretGetTimeout)
		case <-time.After(5 * time.Second):
			t.Fatal("plain direct Get did not capture context")
		}
	})

	t.Run("preserves shorter caller deadline", func(t *testing.T) {
		t.Parallel()
		started := make(chan context.Context, 1)
		ms := &multiLister{
			client:     &blockingClientset{coreV1: &blockingCoreV1{started: started}},
			listersMap: map[string]corev1listers.SecretLister{},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		callerDeadline, hasCallerDeadline := ctx.Deadline()
		require.True(t, hasCallerDeadline)
		contextual, ok := ms.Secrets(policyNamespace).(interface {
			GetWithContext(context.Context, string) (*corev1.Secret, error)
		})
		require.True(t, ok)
		finished := make(chan error, 1)
		go func() {
			_, err := contextual.GetWithContext(ctx, "regcred")
			finished <- err
		}()
		select {
		case reqCtx := <-started:
			deadline, ok := reqCtx.Deadline()
			require.True(t, ok)
			assert.Equal(t, callerDeadline, deadline)
		case <-time.After(5 * time.Second):
			t.Fatal("direct live GET did not start")
		}
		select {
		case err := <-finished:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("direct live GET ignored shorter caller deadline")
		}
	})
}

func TestMultiListerConcurrentAccess(t *testing.T) {
	t.Parallel()
	const installNamespace, policyNamespace = "kyverno", "tenant-a"
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cached", Namespace: installNamespace}}))
	client := kubefake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "live", Namespace: policyNamespace}})
	ms := &multiLister{
		client: client,
		listersMap: map[string]corev1listers.SecretLister{
			installNamespace: corev1listers.NewSecretLister(indexer),
		},
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sec, err := ms.Secrets(installNamespace).Get("cached")
			assert.NoError(t, err)
			if sec != nil {
				assert.Equal(t, installNamespace, sec.Namespace)
			}

			liveSec, err := ms.Secrets(policyNamespace).Get("live")
			assert.NoError(t, err)
			if liveSec != nil {
				assert.Equal(t, policyNamespace, liveSec.Namespace)
			}

			list, err := ms.List(labels.Everything())
			assert.NoError(t, err)
			assert.Len(t, list, 1)
		}()
	}
	wg.Wait()
}

func TestSetupRegistryClientWiresDirectFallback(t *testing.T) {
	// Not parallel: reads package-level imagePullSecrets / allowInsecureRegistry / resyncPeriod
	// and initializes registryconfig.Setup's process-wide sync.Once singleton.
	installNamespace := config.KyvernoNamespace()
	const extraNamespace, tenantNamespace = "operator-setup", "tenant-setup"

	prevImagePullSecrets := imagePullSecrets
	imagePullSecrets = extraNamespace + "/extra-cred"
	t.Cleanup(func() {
		imagePullSecrets = prevImagePullSecrets
	})

	cached := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cached-cred", Namespace: installNamespace},
		Data:       map[string][]byte{"source": []byte("informer")},
	}
	extra := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "extra-cred", Namespace: extraNamespace},
		Data:       map[string][]byte{"source": []byte("extra-informer")},
	}
	tenant := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-cred", Namespace: tenantNamespace},
		Data:       map[string][]byte{"source": []byte("direct")},
	}
	client := kubefake.NewSimpleClientset(cached, extra, tenant)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	regCfg, secretLister := setupRegistryClient(ctx, logr.Discard(), client)
	require.NotNil(t, regCfg)
	require.NotNil(t, secretLister)

	// Configured installation and --imagePullSecrets namespaces resolve from informers with zero live GETs.
	client.ClearActions()
	gotCached, err := secretLister.Secrets(installNamespace).Get("cached-cred")
	require.NoError(t, err)
	assert.Equal(t, "informer", string(gotCached.Data["source"]))
	gotExtra, err := secretLister.Secrets(extraNamespace).Get("extra-cred")
	require.NoError(t, err)
	assert.Equal(t, "extra-informer", string(gotExtra.Data["source"]))
	for _, action := range client.Actions() {
		assert.NotEqual(t, "get", action.GetVerb(), "configured namespaces must not trigger live GET")
	}

	// Unconfigured tenant namespace falls back to direct live GET via the wired client.
	client.ClearActions()
	gotTenant, err := secretLister.Secrets(tenantNamespace).Get("tenant-cred")
	require.NoError(t, err)
	assert.Equal(t, "direct", string(gotTenant.Data["source"]))
	var getActions []k8stesting.Action
	for _, action := range client.Actions() {
		if action.GetVerb() == "get" {
			getActions = append(getActions, action)
		}
	}
	require.Len(t, getActions, 1)
	getAction, ok := getActions[0].(k8stesting.GetAction)
	require.True(t, ok)
	assert.Equal(t, tenantNamespace, getAction.GetNamespace())
	assert.Equal(t, "tenant-cred", getAction.GetName())

	// Scoping the wired lister confines reads to the policy namespace and rejects installation secrets.
	scoped := kubeutils.ScopeSecretLister(secretLister, tenantNamespace)
	_, err = scoped.Secrets(installNamespace).Get("cached-cred")
	require.True(t, apierrors.IsForbidden(err))
	require.ErrorContains(t, err, "does not match policy namespace")
}

func TestRegistryResponseHeaderTimeoutFlag(t *testing.T) {
	if flag.Lookup("registryResponseHeaderTimeout") == nil {
		initRegistryClientFlags()
	}
	f := flag.Lookup("registryResponseHeaderTimeout")
	require.NotNil(t, f)
	assert.Equal(t, "0s", f.DefValue)

	prev := registryResponseHeaderTimeout
	t.Cleanup(func() { registryResponseHeaderTimeout = prev })

	require.NoError(t, f.Value.Set("15s"))
	assert.Equal(t, 15*time.Second, registryResponseHeaderTimeout)
}

func setupRegistryTimeoutTest(t *testing.T) {
	t.Helper()
	prev := regcreds.DefaultTransport.ResponseHeaderTimeout
	prevOnce := setRegistryResponseHeaderTimeoutOnce
	t.Cleanup(func() {
		regcreds.DefaultTransport.ResponseHeaderTimeout = prev
		setRegistryResponseHeaderTimeoutOnce = prevOnce
		regcreds.DefaultTransport.CloseIdleConnections()
	})
	setRegistryResponseHeaderTimeoutOnce = new(sync.Once)
}

func TestSetRegistryResponseHeaderTimeout(t *testing.T) {
	// DefaultTransport is process-global, so this test must not run in parallel.
	setupRegistryTimeoutTest(t)

	err := setRegistryResponseHeaderTimeout(-time.Second)
	require.Error(t, err)

	require.NoError(t, setRegistryResponseHeaderTimeout(15*time.Second))
	assert.Equal(t, 15*time.Second, regcreds.DefaultTransport.ResponseHeaderTimeout)

	// sync.Once must prevent subsequent callers from overwriting the value.
	require.NoError(t, setRegistryResponseHeaderTimeout(30*time.Second))
	assert.Equal(t, 15*time.Second, regcreds.DefaultTransport.ResponseHeaderTimeout)

	setRegistryResponseHeaderTimeoutOnce = new(sync.Once)
	require.NoError(t, setRegistryResponseHeaderTimeout(0))
	assert.Equal(t, time.Duration(0), regcreds.DefaultTransport.ResponseHeaderTimeout)
}

// TestRegistryResponseHeaderTimeoutAppliesToDefaultOpts covers registry calls that
// use regcreds.DefaultOpts(). TestSetupRegistryClientAppliesResponseHeaderTimeout
// covers the client that setupRegistryClient builds.
func TestRegistryResponseHeaderTimeoutAppliesToDefaultOpts(t *testing.T) {
	// DefaultTransport is process-global, so this test must not run in parallel.
	setupRegistryTimeoutTest(t)

	t.Run("times out stalled response headers on the DefaultOpts path", func(t *testing.T) {
		setRegistryResponseHeaderTimeoutOnce = new(sync.Once)
		require.NoError(t, setRegistryResponseHeaderTimeout(50*time.Millisecond))

		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			close(unblock)
			srv.Close()
		})

		imageRef := strings.TrimPrefix(srv.URL, "http://") + "/test/image:latest"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ref, err := name.ParseReference(imageRef, name.Insecure)
		require.NoError(t, err)
		defaultOpts := regcreds.DefaultOpts()
		remoteOpts := append(defaultOpts[:], remote.WithContext(ctx))
		_, err = remote.Get(ref, remoteOpts...)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timeout awaiting response headers")
	})

	t.Run("zero disables response header timeout", func(t *testing.T) {
		setRegistryResponseHeaderTimeoutOnce = new(sync.Once)
		require.NoError(t, setRegistryResponseHeaderTimeout(0))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(100 * time.Millisecond):
				w.WriteHeader(http.StatusNotFound)
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)

		imageRef := strings.TrimPrefix(srv.URL, "http://") + "/test/image:latest"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ref, err := name.ParseReference(imageRef, name.Insecure)
		require.NoError(t, err)
		defaultOpts := regcreds.DefaultOpts()
		_, err = remote.Get(ref, append(defaultOpts[:], remote.WithContext(ctx))...)
		require.Error(t, err)
		require.NoError(t, ctx.Err())
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.NotContains(t, err.Error(), "timeout awaiting response headers")
		assert.Contains(t, err.Error(), "404")
	})
}

func TestSetupRegistryClientAppliesResponseHeaderTimeout(t *testing.T) {
	// DefaultTransport is process-global, so this test must not run in parallel.
	setupRegistryTimeoutTest(t)

	prevTimeout := registryResponseHeaderTimeout
	t.Cleanup(func() { registryResponseHeaderTimeout = prevTimeout })
	registryResponseHeaderTimeout = 15 * time.Second

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg, lister := setupRegistryClient(ctx, logr.Discard(), kubefake.NewSimpleClientset())
	require.NotNil(t, cfg)
	require.NotNil(t, lister)
	assert.Equal(t, 15*time.Second, regcreds.DefaultTransport.ResponseHeaderTimeout)
}
