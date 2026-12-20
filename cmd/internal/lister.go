package internal

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

// secretGetTimeout bounds direct live Secret GETs so a credential lookup cannot
// hold an admission request open on a slow API server.
const secretGetTimeout = 5 * time.Second

// multiLister resolves registry credentials from per-namespace informers for
// configured namespaces (avoiding a cluster-wide Secret informer) and falls
// back to bounded direct API GETs for unconfigured namespaces.
type multiLister struct {
	client     kubernetes.Interface
	listersMap map[string]corev1listers.SecretLister
	corev1listers.SecretListerExpansion
}

func (m *multiLister) Secrets(ns string) corev1listers.SecretNamespaceLister {
	if lister, ok := m.listersMap[ns]; ok && lister != nil {
		return lister.Secrets(ns)
	}
	if ns == "" || m.client == nil {
		return emptySecretNamespaceLister{}
	}
	// Namespaces not covered by informers (e.g. a Pod's own namespace where
	// imagePullSecrets live, or a namespaced policy's own namespace) fall back
	// to a bounded direct API GET.
	return &directSecretNamespaceLister{
		client:    m.client,
		namespace: ns,
	}
}

func (m *multiLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	ret := []*corev1.Secret{}
	for _, lister := range m.listersMap {
		if lister == nil {
			continue
		}
		listerSecrets, err := lister.List(selector)
		if err != nil {
			return nil, err
		}
		ret = append(ret, listerSecrets...)
	}
	return ret, nil
}

type emptySecretNamespaceLister struct{}

func (emptySecretNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	_ = selector
	return nil, nil
}

func (emptySecretNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
}

// directSecretNamespaceLister uses the Kubernetes API directly to look up
// secrets in a namespace that is not covered by any informer-backed lister.
type directSecretNamespaceLister struct {
	client    kubernetes.Interface
	namespace string
}

func (d *directSecretNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	_ = selector
	return nil, nil
}

func (d *directSecretNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return d.GetWithContext(context.Background(), name)
}

// GetWithContext propagates the caller's request context and bounds the live
// API GET so cancelled admission requests do not issue API calls.
func (d *directSecretNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
	if name == "" {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, secretGetTimeout)
	defer cancel()
	return d.client.CoreV1().Secrets(d.namespace).Get(ctx, name, metav1.GetOptions{})
}
