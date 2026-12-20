package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

// ScopeSecretLister confines a lister to a single namespace. Lookups for any
// other namespace are rejected with Forbidden; lookups in the allowed namespace
// delegate to the underlying lister (forwarding context when the underlying
// namespace lister implements GetWithContext).
//
// An empty namespace means the caller is not namespace-confined at all
// (cluster-scoped ImageValidatingPolicy, operator-configured global
// credentials) and the lister is returned untouched.
// Scoping is idempotent. compilerImpl.Compile scopes the lister and then hands
// the result to NewIvFuncs, which scopes it again for the same namespace.
// Wrapping twice with ScopeSecretLister would bind the outer lister to
// context.Background(), overwriting the inner lister's request context on
// plain Get(name) calls.
func ScopeSecretLister(lister corev1listers.SecretLister, namespace string) corev1listers.SecretLister {
	if namespace == "" || lister == nil {
		return lister
	}
	if scoped, ok := lister.(*scopedSecretLister); ok && scoped.namespace == namespace {
		return scoped
	}
	return &scopedSecretLister{inner: lister, ctx: context.Background(), namespace: namespace}
}

// ScopeSecretListerWithContext binds credential callbacks to the caller's
// context while retaining the same namespace boundary. An empty namespace or
// nil lister returns lister unchanged without binding ctx.
func ScopeSecretListerWithContext(ctx context.Context, lister corev1listers.SecretLister, namespace string) corev1listers.SecretLister {
	if namespace == "" || lister == nil {
		return lister
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if scoped, ok := lister.(*scopedSecretLister); ok && scoped.namespace == namespace {
		rebound := *scoped
		rebound.ctx = ctx
		return &rebound
	}
	return &scopedSecretLister{inner: lister, ctx: ctx, namespace: namespace}
}

// CredentialNamespace reports the namespace a scoped lister is confined to, so
// callers that resolve a bare Secret name default to the policy's own namespace
// instead of Kyverno's. fallback is returned when the lister is not confined,
// which is the cluster-scoped and global-credential case.
//
// Deriving this from the lister rather than passing it separately keeps the two
// from drifting: the namespace used to resolve a bare name is by construction
// the namespace the lookup is allowed to read.
func CredentialNamespace(lister corev1listers.SecretLister, fallback string) string {
	if scoped, ok := lister.(interface{ ScopedNamespace() string }); ok {
		if namespace := scoped.ScopedNamespace(); namespace != "" {
			return namespace
		}
	}
	return fallback
}

// scopedSecretLister confines every lookup to one namespace.
type scopedSecretLister struct {
	inner     corev1listers.SecretLister
	ctx       context.Context //nolint:containedctx // bridges SecretNamespaceLister.Get(name) to request-scoped GetWithContext
	namespace string
}

// ScopedNamespace implements the probe CredentialNamespace uses.
func (l *scopedSecretLister) ScopedNamespace() string {
	return l.namespace
}

func (l *scopedSecretLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	return l.Secrets(l.namespace).List(selector)
}

func (l *scopedSecretLister) Secrets(namespace string) corev1listers.SecretNamespaceLister {
	return &scopedSecretNamespaceLister{parent: l, namespace: namespace}
}

type scopedSecretNamespaceLister struct {
	parent    *scopedSecretLister
	namespace string
}

func (l *scopedSecretNamespaceLister) scopeError(name string) error {
	if l.namespace == l.parent.namespace {
		return nil
	}
	return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, name, fmt.Errorf("secret namespace %q does not match policy namespace %q", l.namespace, l.parent.namespace))
}

func (l *scopedSecretNamespaceLister) List(selector labels.Selector) ([]*corev1.Secret, error) {
	if err := l.scopeError(""); err != nil {
		return nil, err
	}
	return l.parent.inner.Secrets(l.namespace).List(selector)
}

func (l *scopedSecretNamespaceLister) Get(name string) (*corev1.Secret, error) {
	return l.GetWithContext(l.parent.ctx, name)
}

// GetWithContext lets context-aware credential clients propagate their request
// deadline to the underlying namespace lister.
func (l *scopedSecretNamespaceLister) GetWithContext(ctx context.Context, name string) (*corev1.Secret, error) {
	if err := l.scopeError(name); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Hand the request context down when the underlying lister understands it,
	// so a nested scope cannot degrade a live GET to the stored context.
	inner := l.parent.inner.Secrets(l.namespace)
	if contextual, ok := inner.(interface {
		GetWithContext(context.Context, string) (*corev1.Secret, error)
	}); ok {
		return contextual.GetWithContext(ctx, name)
	}
	return inner.Get(name)
}
