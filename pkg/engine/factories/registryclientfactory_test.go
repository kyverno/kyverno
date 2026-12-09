package factories

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	gcrremote "github.com/google/go-containerregistry/pkg/v1/remote"
	kyvernov1 "github.com/kyverno/kyverno/api/kyverno/v1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/engine/adapters"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/sdk/extensions/registryclient"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

func TestGetClient_NilSecretsLister(t *testing.T) {
	// Create a factory with nil secretsLister (simulating CLI usage)
	rclient := registryclient.New()
	factory := DefaultRegistryClientFactory(adapters.RegistryClient(rclient), nil)

	tests := []struct {
		name        string
		creds       *kyvernov1.ImageRegistryCredentials
		expectError bool
	}{
		{
			name:        "nil credentials should succeed",
			creds:       nil,
			expectError: false,
		},
		{
			name:        "empty credentials should succeed",
			creds:       &kyvernov1.ImageRegistryCredentials{},
			expectError: false,
		},
		{
			name: "providers only should succeed",
			creds: &kyvernov1.ImageRegistryCredentials{
				Providers: []kyvernov1.ImageRegistryCredentialsProvidersType{"default"},
			},
			expectError: false,
		},
		{
			name: "secrets with nil lister should succeed (secrets silently ignored)",
			creds: &kyvernov1.ImageRegistryCredentials{
				Secrets: []string{"my-secret"},
			},
			expectError: false,
		},
		{
			name: "multiple secrets with nil lister should succeed (secrets silently ignored)",
			creds: &kyvernov1.ImageRegistryCredentials{
				Secrets: []string{"secret1", "secret2"},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := factory.GetClient(context.Background(), tt.creds, "", []string{})
			if tt.expectError {
				if err == nil {
					t.Errorf("expected error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

// trackingSecretLister wraps a secret lister and tracks which secrets were accessed
type trackingSecretLister struct {
	corev1listers.SecretLister
	accessed map[string]bool // tracks namespace/name pairs that were accessed
}

type trackingSecretNamespaceLister struct {
	corev1listers.SecretNamespaceLister
	accessed  map[string]bool
	namespace string
}

func (t *trackingSecretNamespaceLister) Get(name string) (*corev1.Secret, error) {
	t.accessed[t.namespace+"/"+name] = true
	return t.SecretNamespaceLister.Get(name)
}

func (t *trackingSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &trackingSecretNamespaceLister{
		SecretNamespaceLister: t.SecretLister.Secrets(namespace),
		accessed:              t.accessed,
		namespace:             namespace,
	}
}

func TestRegistryClientFactory_GetClient(t *testing.T) {
	// Setup fake Kubernetes client with secrets
	clientset := fake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(clientset, 0)
	secretLister := informerFactory.Core().V1().Secrets().Lister()

	// Start informer and wait for cache sync
	stopCh := make(chan struct{})
	defer close(stopCh)
	informerFactory.Start(stopCh)
	informerFactory.WaitForCacheSync(stopCh)

	// Create a tracking secret lister
	trackingLister := &trackingSecretLister{
		SecretLister: secretLister,
		accessed:     make(map[string]bool),
	}

	tests := []struct {
		name               string
		creds              *kyvernov1.ImageRegistryCredentials
		resourceNamespace  string
		imagePullSecrets   []string
		expectGlobalClient bool
		expectedSecrets    []string
		description        string
	}{
		{
			name:               "no creds and no imagePullSecrets returns global client",
			creds:              nil,
			resourceNamespace:  "default",
			imagePullSecrets:   nil,
			expectGlobalClient: true,
			expectedSecrets:    nil,
			description:        "When no credentials or imagePullSecrets provided, should return global client",
		},
		{
			name: "explicit secrets only",
			creds: &kyvernov1.ImageRegistryCredentials{
				Secrets: []string{"kyverno-secret", "production/prod-secret"},
			},
			resourceNamespace:  "default",
			imagePullSecrets:   nil,
			expectGlobalClient: false,
			expectedSecrets:    []string{config.KyvernoNamespace() + "/kyverno-secret", "production/prod-secret"},
			description:        "When only explicit secrets provided, should create new client with kyverno namespace prefixed secret",
		},
		{
			name:               "imagePullSecrets with resource namespace",
			creds:              nil,
			resourceNamespace:  "production",
			imagePullSecrets:   []string{"prod-secret"},
			expectGlobalClient: false,
			expectedSecrets:    []string{"production/prod-secret"},
			description:        "ImagePullSecrets should be prefixed with resource namespace",
		},
		{
			name:               "imagePullSecrets with empty namespace falls back to Kyverno",
			creds:              nil,
			resourceNamespace:  "",
			imagePullSecrets:   []string{"kyverno-secret"},
			expectGlobalClient: false,
			expectedSecrets:    []string{config.KyvernoNamespace() + "/kyverno-secret"},
			description:        "When resource namespace is empty, should use Kyverno namespace",
		},
		{
			name:               "imagePullSecrets with namespace/name notation",
			creds:              nil,
			resourceNamespace:  "default",
			imagePullSecrets:   []string{"production/prod-secret"},
			expectGlobalClient: false,
			expectedSecrets:    []string{"production/prod-secret"},
			description:        "Should support namespace/name notation without modification",
		},
		{
			name: "merge explicit secrets and imagePullSecrets",
			creds: &kyvernov1.ImageRegistryCredentials{
				Secrets: []string{"kyverno-secret"},
			},
			resourceNamespace:  "production",
			imagePullSecrets:   []string{"prod-secret"},
			expectGlobalClient: false,
			expectedSecrets: []string{
				config.KyvernoNamespace() + "/kyverno-secret",
				"production/prod-secret",
			},
			description: "Should merge both explicit secrets and imagePullSecrets",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset tracking for each test
			trackingLister.accessed = make(map[string]bool)

			factory := DefaultRegistryClientFactory(&mockRegistryClient{}, trackingLister)

			client, err := factory.GetClient(context.Background(), tt.creds, tt.resourceNamespace, tt.imagePullSecrets)
			assert.NilError(t, err, tt.description)
			assert.Assert(t, client != nil, "client should not be nil")

			// Verify the correct client type was returned
			if tt.expectGlobalClient {
				_, ok := client.(*mockRegistryClient)
				assert.Assert(t, ok, "should return global client when no secrets provided")
			}

			client.FetchImageDescriptor(context.Background(), "test")

			// Verify the correct secrets were accessed
			accessed := trackingLister.accessed
			assert.Equal(t, len(accessed), len(tt.expectedSecrets),
				"should access %d secrets, accessed %d: %v", len(tt.expectedSecrets), len(accessed), accessed)
			for _, expectedSecret := range tt.expectedSecrets {
				assert.Assert(t, accessed[expectedSecret],
					"secret %s should have been accessed, accessed secrets: %v", expectedSecret, accessed)
			}
		})
	}
}

func TestRegistryClientFactory_GetClient_NamespacePrefixing(t *testing.T) {
	// This test specifically verifies the namespace prefixing logic
	clientset := fake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(clientset, 0)
	secretLister := informerFactory.Core().V1().Secrets().Lister()

	stopCh := make(chan struct{})
	defer close(stopCh)
	informerFactory.Start(stopCh)
	informerFactory.WaitForCacheSync(stopCh)

	tests := []struct {
		name              string
		resourceNamespace string
		imagePullSecrets  []string
		expectedSecrets   []string
		description       string
	}{
		{
			name:              "simple secret name gets namespace prefix",
			resourceNamespace: "production",
			imagePullSecrets:  []string{"my-secret"},
			expectedSecrets:   []string{"production/my-secret"},
			description:       "Simple secret name should be prefixed with resource namespace",
		},
		{
			name:              "namespace/name notation preserved",
			resourceNamespace: "default",
			imagePullSecrets:  []string{"production/my-secret"},
			expectedSecrets:   []string{"production/my-secret"},
			description:       "Secrets with namespace/name notation should not be modified",
		},
		{
			name:              "empty namespace uses Kyverno namespace",
			resourceNamespace: "",
			imagePullSecrets:  []string{"my-secret"},
			expectedSecrets:   []string{config.KyvernoNamespace() + "/my-secret"},
			description:       "Empty resource namespace should fallback to Kyverno namespace",
		},
		{
			name:              "mixed formats",
			resourceNamespace: "staging",
			imagePullSecrets:  []string{"local-secret", "production/prod-secret", "another-local"},
			expectedSecrets:   []string{"staging/local-secret", "production/prod-secret", "staging/another-local"},
			description:       "Should handle both simple and namespace/name notation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trackingLister := &trackingSecretLister{
				SecretLister: secretLister,
				accessed:     make(map[string]bool),
			}

			factory := DefaultRegistryClientFactory(&mockRegistryClient{}, trackingLister)

			client, err := factory.GetClient(context.Background(), nil, tt.resourceNamespace, tt.imagePullSecrets)
			assert.NilError(t, err, tt.description)
			assert.Assert(t, client != nil)
			// With imagePullSecrets provided, we should NOT get the global client
			_, isGlobal := client.(*mockRegistryClient)
			assert.Assert(t, !isGlobal, "should create new client with imagePullSecrets, not global client")

			client.FetchImageDescriptor(context.Background(), "test")

			// Verify the correct secrets were accessed
			accessed := trackingLister.accessed
			assert.Equal(t, len(accessed), len(tt.expectedSecrets),
				"should access %d secrets, accessed %d: %v", len(tt.expectedSecrets), len(accessed), accessed)
			for _, expectedSecret := range tt.expectedSecrets {
				assert.Assert(t, accessed[expectedSecret],
					"secret %s should have been accessed, accessed secrets: %v", expectedSecret, accessed)
			}
		})
	}
}

// fixedKeychain always resolves to the same authenticator, regardless of target.
type fixedKeychain struct {
	auth authn.Authenticator
}

func (k fixedKeychain) Resolve(_ authn.Resource) (authn.Authenticator, error) {
	return k.auth, nil
}

// testResource is a minimal authn.Resource implementation for exercising keychains in tests.
type testResource string

func (r testResource) String() string      { return string(r) }
func (r testResource) RegistryStr() string { return string(r) }

// mockGlobalClient is an engineapi.RegistryClient that also exposes a fixed keychain,
// simulating the admission controller's global registry client (IRSA, credential
// helpers, deployment pull secrets).
type mockGlobalClient struct {
	mockRegistryClient
	keychain authn.Keychain
}

func (m *mockGlobalClient) Keychain() authn.Keychain {
	return m.keychain
}

func TestGetClient_PreservesGlobalKeychain(t *testing.T) {
	globalAuth := &authn.Basic{Username: "global-user", Password: "global-pass"}
	global := &mockGlobalClient{keychain: fixedKeychain{auth: globalAuth}}

	factory := DefaultRegistryClientFactory(global, nil)

	// Force building a derived client via policy providers, which used to drop the
	// global keychain entirely.
	creds := &kyvernov1.ImageRegistryCredentials{
		Providers: []kyvernov1.ImageRegistryCredentialsProvidersType{"default"},
	}
	client, err := factory.GetClient(context.Background(), creds, "default", []string{"some-pull-secret"})
	assert.NilError(t, err)
	assert.Assert(t, client != nil)

	// The returned client should not be the global instance (a derived client was built)...
	_, isGlobal := client.(*mockGlobalClient)
	assert.Assert(t, !isGlobal, "should build a derived client, not return the global instance")

	// ...but it should still expose a composed keychain that resolves to the global
	// credentials first.
	kc, ok := client.(keychainSource)
	assert.Assert(t, ok, "derived client should expose a composed keychain")
	assert.Assert(t, kc.Keychain() != nil, "derived client should expose a composed keychain")

	resolved, err := kc.Keychain().Resolve(testResource("example.com/repo"))
	assert.NilError(t, err)
	assert.Equal(t, resolved, authn.Authenticator(globalAuth), "global keychain should win over policy/resource credentials")
}

func TestGetClient_PreservesGlobalKeychainWithOnlyImagePullSecrets(t *testing.T) {
	globalAuth := &authn.Basic{Username: "global-user", Password: "global-pass"}
	global := &mockGlobalClient{keychain: fixedKeychain{auth: globalAuth}}

	factory := DefaultRegistryClientFactory(global, nil)

	// nil policy credentials with resource imagePullSecrets is the path a Pod with
	// imagePullSecrets takes, which used to build a secrets-only client.
	client, err := factory.GetClient(context.Background(), nil, "default", []string{"some-pull-secret"})
	assert.NilError(t, err)
	assert.Assert(t, client != nil)

	_, isGlobal := client.(*mockGlobalClient)
	assert.Assert(t, !isGlobal, "should build a derived client, not return the global instance")

	kc, ok := client.(keychainSource)
	assert.Assert(t, ok, "derived client should expose a composed keychain")

	resolved, err := kc.Keychain().Resolve(testResource("example.com/repo"))
	assert.NilError(t, err)
	assert.Equal(t, resolved, authn.Authenticator(globalAuth), "global keychain should win over resource imagePullSecrets")
}

// registryKeychain resolves authenticators by exact registry host and returns
// authn.Anonymous for registries it does not know about.
type registryKeychain map[string]authn.Authenticator

func (k registryKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if auth, ok := k[target.RegistryStr()]; ok {
		return auth, nil
	}
	return authn.Anonymous, nil
}

func makeDockerConfigSecret(t *testing.T, namespace, secretName string, entries map[string]authn.Basic) *corev1.Secret {
	t.Helper()
	type authEntry struct {
		Auth string `json:"auth"`
	}
	auths := make(map[string]authEntry, len(entries))
	for registry, creds := range entries {
		encoded := base64.StdEncoding.EncodeToString([]byte(creds.Username + ":" + creds.Password))
		auths[registry] = authEntry{Auth: encoded}
	}
	payload, err := json.Marshal(struct {
		Auths map[string]authEntry `json:"auths"`
	}{Auths: auths})
	assert.NilError(t, err)

	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      secretName,
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: payload,
		},
	}
}

func TestGetClient_NilCredsRetainsGlobalKeychainWithResolvedImagePullSecrets(t *testing.T) {
	t.Parallel()

	prodSecret := makeDockerConfigSecret(t, "production", "prod-pull-secret", map[string]authn.Basic{
		"secret.example.com": {Username: "prod-user", Password: "prod-pass"},
		"shared.example.com": {Username: "secret-shared-user", Password: "secret-shared-pass"},
	})
	extraSecret := makeDockerConfigSecret(t, "shared-ns", "extra-pull-secret", map[string]authn.Basic{
		"extra.example.com": {Username: "extra-user", Password: "extra-pass"},
	})

	clientset := fake.NewSimpleClientset(prodSecret, extraSecret)
	informerFactory := informers.NewSharedInformerFactory(clientset, 0)
	secretLister := informerFactory.Core().V1().Secrets().Lister()

	stopCh := make(chan struct{})
	defer close(stopCh)
	informerFactory.Start(stopCh)
	informerFactory.WaitForCacheSync(stopCh)

	trackingLister := &trackingSecretLister{
		SecretLister: secretLister,
		accessed:     make(map[string]bool),
	}

	globalAuth := &authn.Basic{Username: "global-user", Password: "global-pass"}
	global := &mockGlobalClient{
		keychain: registryKeychain{
			"global.example.com": globalAuth,
			"shared.example.com": globalAuth,
		},
	}

	factory := DefaultRegistryClientFactory(global, trackingLister)

	// Nil policy credentials with lister-backed resource imagePullSecrets is the
	// Pod verification path fixed by #18796: pull secrets must resolve via the
	// secret lister while retaining the global keychain alongside them.
	client, err := factory.GetClient(
		context.Background(),
		nil,
		"production",
		[]string{"prod-pull-secret", "shared-ns/extra-pull-secret"},
	)
	assert.NilError(t, err)
	assert.Assert(t, client != nil)

	_, isGlobal := client.(*mockGlobalClient)
	assert.Assert(t, !isGlobal, "should build a derived client, not return the global instance")

	kc, ok := client.(keychainSource)
	assert.Assert(t, ok, "derived client should expose a composed keychain")
	assert.Assert(t, kc.Keychain() != nil, "derived client should expose a non-nil keychain")

	resolveAuthConfig := func(imageRepo string) *authn.AuthConfig {
		t.Helper()
		repo, err := name.NewRepository(imageRepo)
		assert.NilError(t, err)
		auth, err := kc.Keychain().Resolve(repo)
		assert.NilError(t, err)
		cfg, err := auth.Authorization()
		assert.NilError(t, err)
		return cfg
	}

	// Global keychain credentials must still resolve when creds == nil and
	// imagePullSecrets are present.
	globalCfg := resolveAuthConfig("global.example.com/team/app")
	assert.Equal(t, globalCfg.Username, "global-user")
	assert.Equal(t, globalCfg.Password, "global-pass")

	// Resource imagePullSecrets must also resolve via the secret lister
	// (both unqualified in resourceNamespace and explicit namespace/name).
	prodCfg := resolveAuthConfig("secret.example.com/team/app")
	assert.Equal(t, prodCfg.Username, "prod-user")
	assert.Equal(t, prodCfg.Password, "prod-pass")
	assert.Assert(t, trackingLister.accessed["production/prod-pull-secret"],
		"expected production/prod-pull-secret to be resolved via secret lister")

	extraCfg := resolveAuthConfig("extra.example.com/team/app")
	assert.Equal(t, extraCfg.Username, "extra-user")
	assert.Equal(t, extraCfg.Password, "extra-pass")
	assert.Assert(t, trackingLister.accessed["shared-ns/extra-pull-secret"],
		"expected shared-ns/extra-pull-secret to be resolved via secret lister")

	// When both keychains have credentials for a registry, the global keychain
	// takes precedence.
	sharedCfg := resolveAuthConfig("shared.example.com/team/app")
	assert.Equal(t, sharedCfg.Username, "global-user")
	assert.Equal(t, sharedCfg.Password, "global-pass")

	// Registries covered by neither keychain fall back to anonymous.
	unknownCfg := resolveAuthConfig("unknown.example.com/team/app")
	assert.Equal(t, *unknownCfg, authn.AuthConfig{})
}

func TestGetClient_FallsBackWhenGlobalKeychainIsAnonymous(t *testing.T) {
	global := &mockGlobalClient{keychain: fixedKeychain{auth: authn.Anonymous}}
	factory := DefaultRegistryClientFactory(global, nil)

	creds := &kyvernov1.ImageRegistryCredentials{
		Providers: []kyvernov1.ImageRegistryCredentialsProvidersType{"default"},
	}
	client, err := factory.GetClient(context.Background(), creds, "default", nil)
	assert.NilError(t, err)

	kc, ok := client.(keychainSource)
	assert.Assert(t, ok)

	resolved, err := kc.Keychain().Resolve(testResource("example.com/repo"))
	assert.NilError(t, err)
	// the default provider's keychain resolves anonymously in this test environment,
	// so the composed keychain should also resolve anonymously (no error, no panic).
	assert.Assert(t, resolved != nil)
}

// mockRegistryClient implements engineapi.RegistryClient for testing
type mockRegistryClient struct{}

func (m *mockRegistryClient) ForRef(ctx context.Context, ref string) (*engineapi.ImageData, error) {
	return &engineapi.ImageData{}, nil
}

func (m *mockRegistryClient) FetchImageDescriptor(ctx context.Context, ref string) (*gcrremote.Descriptor, error) {
	return &gcrremote.Descriptor{}, nil
}

func (m *mockRegistryClient) Keychain() authn.Keychain {
	// nil models a global client with no credentials to preserve, so GetClient's
	// `global.Keychain() != nil` guard skips WithKeychain and the secrets keychain
	// stays first. This isolates secret prefixing/lister access from ambient
	// credential resolution. The real-production global keychain path is covered
	// by mockGlobalClient, which overrides this method.
	return nil
}

func (m *mockRegistryClient) Options(ctx context.Context) ([]gcrremote.Option, []name.Option, error) {
	return []gcrremote.Option{}, []name.Option{}, nil
}

func (m *mockRegistryClient) NameOptions() []name.Option {
	return []name.Option{}
}

func (m *mockRegistryClient) RawAbsPath(ctx context.Context, path string, method string, dataReader io.Reader) ([]byte, error) {
	return nil, nil
}
