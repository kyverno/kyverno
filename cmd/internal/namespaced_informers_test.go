package internal

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
)

func TestNewKyvernoInformerFactoryNamespacedPolicies(t *testing.T) {
	client := fake.NewSimpleClientset(
		&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "nvpol", Namespace: "tenant-a"}},
		&policiesv1beta1.NamespacedDeletingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ndpol", Namespace: "tenant-a"}},
		&policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol"}},
	)
	for _, tc := range []struct {
		name    string
		enabled string
		want    int
	}{
		{name: "disabled hides namespaced policies", enabled: "false", want: 0},
		{name: "enabled lists namespaced policies", enabled: "true", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, toggle.EnableNamespacedPolicies.Parse(tc.enabled))
			t.Cleanup(func() { _ = toggle.EnableNamespacedPolicies.Parse("") })

			factory := NewKyvernoInformerFactory(client, 0)
			v1beta1 := factory.Policies().V1beta1()
			nvpol := v1beta1.NamespacedValidatingPolicies()
			ndpol := v1beta1.NamespacedDeletingPolicies()
			vpol := v1beta1.ValidatingPolicies()
			nvpolInformer, ndpolInformer, vpolInformer := nvpol.Informer(), ndpol.Informer(), vpol.Informer()

			ctx, cancel := context.WithCancel(context.Background())
			defer factory.Shutdown()
			defer cancel()
			factory.Start(ctx.Done())
			require.True(t, WaitForCacheSync(ctx, logr.Discard(), factory))
			require.True(t, nvpolInformer.HasSynced() && ndpolInformer.HasSynced() && vpolInformer.HasSynced())

			gotN, err := nvpol.Lister().List(labels.Everything())
			require.NoError(t, err)
			require.Len(t, gotN, tc.want)
			gotD, err := ndpol.Lister().NamespacedDeletingPolicies("tenant-a").List(labels.Everything())
			require.NoError(t, err)
			require.Len(t, gotD, tc.want)
			gotV, err := vpol.Lister().List(labels.Everything())
			require.NoError(t, err)
			require.Len(t, gotV, 1, "cluster-scoped policies are unaffected")
		})
	}
}

// Disabled informers must sync and then stay quiet: no short-watch errors and no watch retries.
func TestDisabledNamespacedInformersDoNotRetryWatch(t *testing.T) {
	require.NoError(t, toggle.EnableNamespacedPolicies.Parse("false"))
	t.Cleanup(func() { _ = toggle.EnableNamespacedPolicies.Parse("") })

	var mu sync.Mutex
	var lines []string
	klog.SetLogger(funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 10}))
	t.Cleanup(klog.ClearLogger)

	factory := NewKyvernoInformerFactory(fake.NewSimpleClientset(), 0)
	informer := factory.Policies().V1beta1().NamespacedValidatingPolicies().Informer()
	ctx, cancel := context.WithCancel(context.Background())
	factory.Start(ctx.Done())
	require.True(t, WaitForCacheSync(ctx, logr.Discard(), factory))
	require.True(t, informer.HasSynced())

	// the reflector's first retry backoff is about 800ms
	time.Sleep(1500 * time.Millisecond)
	cancel()
	factory.Shutdown()

	mu.Lock()
	defer mu.Unlock()
	for _, l := range lines {
		require.NotContains(t, l, "very short watch")
		require.NotContains(t, l, "Unexpected watch close")
		require.NotContains(t, l, "Watch close")
		require.NotContains(t, l, "Failed to watch")
	}
}
