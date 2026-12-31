package policyinfo

import (
	"context"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/cache"
)

type fakeMetrics struct {
	callback metric.Callback
	info     []string
	ready    map[string]bool
}

func (f *fakeMetrics) ObserveInfo(_ context.Context, _ metric.Observer, kind, ns, name, validation, background string) {
	f.info = append(f.info, kind+"|"+ns+"/"+name+"|"+validation+"|"+background)
}

func (f *fakeMetrics) ObserveReady(_ context.Context, _ metric.Observer, kind, ns, name string, ready bool) {
	f.ready[kind+"|"+ns+"/"+name] = ready
}

func (f *fakeMetrics) RegisterCallback(c metric.Callback) (metric.Registration, error) {
	f.callback = c
	return nil, nil
}

type fakeDiscovery struct {
	discovery.ServerResourcesInterfaceWithContext
	resources []string
	err       error
}

func (d *fakeDiscovery) ServerResourcesForGroupVersionWithContext(context.Context, string) (*metav1.APIResourceList, error) {
	if d.err != nil {
		return nil, d.err
	}
	list := &metav1.APIResourceList{}
	for _, name := range d.resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: name})
	}
	return list, nil
}

type blockingDiscovery struct {
	discovery.ServerResourcesInterfaceWithContext
	cancelled chan struct{}
}

func (b *blockingDiscovery) ServerResourcesForGroupVersionWithContext(ctx context.Context, _ string) (*metav1.APIResourceList, error) {
	<-ctx.Done()
	close(b.cancelled)
	return nil, ctx.Err()
}

func informersFor(factory kyvernoinformer.SharedInformerFactory) Informers {
	policies := factory.Policies().V1beta1()
	return Informers{
		"validatingpolicies":                policies.ValidatingPolicies().Informer,
		"namespacedvalidatingpolicies":      policies.NamespacedValidatingPolicies().Informer,
		"imagevalidatingpolicies":           policies.ImageValidatingPolicies().Informer,
		"namespacedimagevalidatingpolicies": policies.NamespacedImageValidatingPolicies().Informer,
		"mutatingpolicies":                  policies.MutatingPolicies().Informer,
		"namespacedmutatingpolicies":        policies.NamespacedMutatingPolicies().Informer,
		"generatingpolicies":                policies.GeneratingPolicies().Informer,
		"namespacedgeneratingpolicies":      policies.NamespacedGeneratingPolicies().Informer,
		"deletingpolicies":                  policies.DeletingPolicies().Informer,
		"namespaceddeletingpolicies":        policies.NamespacedDeletingPolicies().Informer,
	}
}

func resourcesOf(informers Informers) []string {
	var resources []string
	for resource := range informers {
		resources = append(resources, resource)
	}
	return resources
}

func status(ready *bool) policiesv1beta1.ConditionStatus {
	return policiesv1beta1.ConditionStatus{Ready: ready}
}

func TestReport(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	deny := []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}
	audit := []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
	noBackground := &policiesv1beta1.EvaluationConfiguration{Background: &policiesv1beta1.BackgroundConfiguration{Enabled: &no}}
	cluster := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name} }
	namespaced := func(ns string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: "p"} }
	objects := []runtime.Object{
		&policiesv1beta1.ValidatingPolicy{
			ObjectMeta: cluster("deny"),
			Spec:       policiesv1beta1.ValidatingPolicySpec{ValidationAction: deny, EvaluationConfiguration: noBackground},
			Status:     policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: status(&no)},
		},
		&policiesv1beta1.ValidatingPolicy{ObjectMeta: cluster("no-status")},
		&policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: namespaced("a"),
			Spec:       policiesv1beta1.ValidatingPolicySpec{ValidationAction: audit},
			Status:     policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: status(&yes)},
		},
		&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: namespaced("skip"), Status: policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: status(&yes)}},
		&policiesv1beta1.ImageValidatingPolicy{
			ObjectMeta: cluster("p"),
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{ValidationAction: deny},
			Status:     policiesv1beta1.ImageValidatingPolicyStatus{ConditionStatus: status(&yes)},
		},
		&policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: namespaced("a"), Spec: policiesv1beta1.ImageValidatingPolicySpec{ValidationAction: audit}},
		&policiesv1beta1.MutatingPolicy{ObjectMeta: cluster("p"), Status: policiesv1beta1.MutatingPolicyStatus{ConditionStatus: status(&yes)}},
		&policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: namespaced("a")},
		&policiesv1beta1.GeneratingPolicy{ObjectMeta: cluster("p"), Status: policiesv1beta1.GeneratingPolicyStatus{ConditionStatus: status(&no)}},
		&policiesv1beta1.NamespacedGeneratingPolicy{ObjectMeta: namespaced("a")},
		&policiesv1beta1.DeletingPolicy{ObjectMeta: cluster("p")},
		&policiesv1beta1.NamespacedDeletingPolicy{ObjectMeta: namespaced("a"), Status: policiesv1beta1.DeletingPolicyStatus{ConditionStatus: status(&no)}},
	}
	client := fake.NewSimpleClientset(objects...)
	factory := kyvernoinformer.NewSharedInformerFactory(client, 0)
	informers := informersFor(factory)
	m := &fakeMetrics{}
	newController(&fakeDiscovery{resources: resourcesOf(informers)}, informers, m, func(ns string) bool { return ns != "skip" })
	require.NotNil(t, m.callback)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory.Start(ctx.Done())
	for informer, synced := range factory.WaitForCacheSync(ctx.Done()) {
		require.True(t, synced, informer)
	}
	scrape := func() error {
		m.info, m.ready = nil, map[string]bool{}
		return m.callback(ctx, nil)
	}
	require.NoError(t, scrape())
	assert.ElementsMatch(t, []string{
		"ValidatingPolicy|/deny|Deny|false",
		"ValidatingPolicy|/no-status|Deny|true", // Deny is the default action
		"NamespacedValidatingPolicy|a/p|Audit|true",
		"ImageValidatingPolicy|/p|Deny|true",
		"NamespacedImageValidatingPolicy|a/p|Audit|true",
		"MutatingPolicy|/p||true",
		"NamespacedMutatingPolicy|a/p||true",
		"GeneratingPolicy|/p||",
		"NamespacedGeneratingPolicy|a/p||",
		"DeletingPolicy|/p||",
		"NamespacedDeletingPolicy|a/p||",
	}, m.info)
	assert.Equal(t, map[string]bool{
		"ValidatingPolicy|/deny":         false,
		"NamespacedValidatingPolicy|a/p": true,
		"ImageValidatingPolicy|/p":       true,
		"MutatingPolicy|/p":              true,
		"GeneratingPolicy|/p":            false,
		"NamespacedDeletingPolicy|a/p":   false,
	}, m.ready)

	// A deleted policy disappears once the informer observes the delete.
	require.NoError(t, client.PoliciesV1beta1().ValidatingPolicies().Delete(ctx, "deny", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		return scrape() == nil && len(m.info) == 10
	}, 10*time.Second, 10*time.Millisecond)
	assert.NotContains(t, m.info, "ValidatingPolicy|/deny|Deny|false")
	assert.NotContains(t, m.ready, "ValidatingPolicy|/deny")
}

func TestNewController(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		discovery *fakeDiscovery
		want      []string
	}{
		{"all served", &fakeDiscovery{resources: []string{"validatingpolicies", "mutatingpolicies"}}, []string{"validatingpolicies", "mutatingpolicies"}},
		{"only the served resource gets an informer", &fakeDiscovery{resources: []string{"mutatingpolicies", "policyexceptions"}}, []string{"mutatingpolicies"}},
		{"none served", &fakeDiscovery{resources: []string{"policyexceptions"}}, nil},
		{"group version not found", &fakeDiscovery{err: apierrors.NewNotFound(schema.GroupResource{}, "")}, nil},
		{"discovery error", &fakeDiscovery{err: apierrors.NewServiceUnavailable("down")}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var requested []string
			informer := func(resource string) func() cache.SharedIndexInformer {
				return func() cache.SharedIndexInformer {
					requested = append(requested, resource)
					return cache.NewSharedIndexInformer(&cache.ListWatch{}, &policiesv1beta1.ValidatingPolicy{}, 0, nil)
				}
			}
			m := &fakeMetrics{}
			newController(tt.discovery, Informers{
				"validatingpolicies": informer("validatingpolicies"),
				"mutatingpolicies":   informer("mutatingpolicies"),
			}, m, nil)
			assert.ElementsMatch(t, tt.want, requested)
			assert.Equal(t, len(tt.want) > 0, m.callback != nil)
		})
	}
}

func TestServedResources_Timeout(t *testing.T) {
	t.Parallel()
	b := &blockingDiscovery{cancelled: make(chan struct{})}
	assert.Empty(t, servedResources(b, 50*time.Millisecond))
	select {
	case <-b.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery request was not cancelled")
	}
}
