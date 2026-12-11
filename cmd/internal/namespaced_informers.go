package internal

import (
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/toggle"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

// NewKyvernoInformerFactory returns a factory whose namespaced policy informers are
// permanently empty unless --enableNamespacedPolicies is set.
func NewKyvernoInformerFactory(client versioned.Interface, resync time.Duration) kyvernoinformer.SharedInformerFactory {
	factory := kyvernoinformer.NewSharedInformerFactory(client, resync)
	if !toggle.EnableNamespacedPolicies.Enabled() {
		DisableNamespacedPolicyInformers(factory)
	}
	return factory
}

// DisableNamespacedPolicyInformers registers empty informers for the namespaced policy kinds
// so every typed lister and event handler obtained from the factory sees no objects.
// It must run before the first typed informer is requested from the factory.
func DisableNamespacedPolicyInformers(factory kyvernoinformer.SharedInformerFactory) {
	empty := func(obj, list runtime.Object) {
		factory.InformerFor(obj, func(_ versioned.Interface, resync time.Duration) cache.SharedIndexInformer {
			return cache.NewSharedIndexInformer(
				&emptyListerWatcher{&cache.ListWatch{
					ListFunc: func(metav1.ListOptions) (runtime.Object, error) { return list.DeepCopyObject(), nil },
					// A fake watcher stays open until the reflector stops it, so it never counts as a short watch.
					WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return watch.NewFake(), nil },
				}},
				obj, resync, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
			)
		})
	}
	empty(&policiesv1beta1.NamespacedValidatingPolicy{}, &policiesv1beta1.NamespacedValidatingPolicyList{})
	empty(&policiesv1beta1.NamespacedMutatingPolicy{}, &policiesv1beta1.NamespacedMutatingPolicyList{})
	empty(&policiesv1beta1.NamespacedGeneratingPolicy{}, &policiesv1beta1.NamespacedGeneratingPolicyList{})
	empty(&policiesv1beta1.NamespacedImageValidatingPolicy{}, &policiesv1beta1.NamespacedImageValidatingPolicyList{})
	empty(&policiesv1beta1.NamespacedDeletingPolicy{}, &policiesv1beta1.NamespacedDeletingPolicyList{})
}

// emptyListerWatcher opts out of WatchList semantics: the synthetic source never sends the initial bookmark.
type emptyListerWatcher struct{ *cache.ListWatch }

func (*emptyListerWatcher) IsWatchListSemanticsUnSupported() bool { return true }
