package credentials

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type rotationDirectSecretLister struct {
	cache  corev1listers.SecretLister
	client corev1client.SecretsGetter
}

func (l *rotationDirectSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *rotationDirectSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &rotationDirectNamespaceLister{cache: l.cache.Secrets(namespace), client: l.client, namespace: namespace}
}

type rotationDirectNamespaceLister struct {
	cache     corev1listers.SecretNamespaceLister
	client    corev1client.SecretsGetter
	namespace string
}

func (l *rotationDirectNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.cache.List(selector)
}

func (l *rotationDirectNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return l.GetWithContext(context.Background(), name)
}

func (l *rotationDirectNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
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

func TestSecretKeychainRefreshesTenantCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "tenant"}, Type: corev1.SecretTypeDockerConfigJson}
	secret.Data = map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"192.0.2.1":{"username":"first","password":"test"}}}`)}
	client := kubefake.NewSimpleClientset(secret)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	lister := &rotationDirectSecretLister{cache: corev1listers.NewSecretLister(indexer), client: client.CoreV1()}
	resource := name.MustParseReference("192.0.2.1/image:latest").Context()
	scoped := NewSecretsKeychain(kubeutils.ScopeSecretLister(lister, "tenant"), "tenant", logr.Discard(), "registry")
	check := func(expected string) {
		t.Helper()
		authenticator, err := authn.Resolve(ctx, scoped, resource)
		require.NoError(t, err)
		config, err := authenticator.Authorization()
		require.NoError(t, err)
		assert.Equal(t, expected, config.Username)
	}
	check("first")
	rotated := secret.DeepCopy()
	rotated.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"192.0.2.1":{"username":"second","password":"test"}}}`)
	_, err := client.CoreV1().Secrets("tenant").Update(ctx, rotated, metav1.UpdateOptions{})
	require.NoError(t, err)
	check("second")
	gets := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "get" {
			gets++
		}
		assert.NotEqual(t, "list", action.GetVerb())
	}
	assert.Equal(t, 2, gets)
}
