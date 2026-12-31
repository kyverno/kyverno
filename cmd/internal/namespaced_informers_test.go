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
	meta := metav1.ObjectMeta{Namespace: "tenant-a"}
	named := func(name string) metav1.ObjectMeta { m := meta; m.Name = name; return m }
	client := fake.NewSimpleClientset(
		&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: named("nvpol")},
		&policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: named("nmpol")},
		&policiesv1beta1.NamespacedGeneratingPolicy{ObjectMeta: named("ngpol")},
		&policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: named("nivpol")},
		&policiesv1beta1.NamespacedDeletingPolicy{ObjectMeta: named("ndpol")},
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
			nmpol := v1beta1.NamespacedMutatingPolicies()
			ngpol := v1beta1.NamespacedGeneratingPolicies()
			nivpol := v1beta1.NamespacedImageValidatingPolicies()
			ndpol := v1beta1.NamespacedDeletingPolicies()
			vpol := v1beta1.ValidatingPolicies()
			informers := []interface{ HasSynced() bool }{
				nvpol.Informer(), nmpol.Informer(), ngpol.Informer(), nivpol.Informer(), ndpol.Informer(), vpol.Informer(),
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer factory.Shutdown()
			defer cancel()
			factory.Start(ctx.Done())
			require.True(t, WaitForCacheSync(ctx, logr.Discard(), factory))
			for _, informer := range informers {
				require.True(t, informer.HasSynced())
			}

			// each kind is checked on its own, so a kind missing from DisableNamespacedPolicyInformers fails here
			counts := map[string]func() (int, error){
				"NamespacedValidatingPolicy": func() (int, error) {
					l, err := nvpol.Lister().List(labels.Everything())
					return len(l), err
				},
				"NamespacedMutatingPolicy": func() (int, error) {
					l, err := nmpol.Lister().List(labels.Everything())
					return len(l), err
				},
				"NamespacedGeneratingPolicy": func() (int, error) {
					l, err := ngpol.Lister().List(labels.Everything())
					return len(l), err
				},
				"NamespacedImageValidatingPolicy": func() (int, error) {
					l, err := nivpol.Lister().List(labels.Everything())
					return len(l), err
				},
				"NamespacedDeletingPolicy": func() (int, error) {
					l, err := ndpol.Lister().NamespacedDeletingPolicies("tenant-a").List(labels.Everything())
					return len(l), err
				},
			}
			for kind, count := range counts {
				got, err := count()
				require.NoError(t, err, kind)
				require.Equal(t, tc.want, got, kind)
			}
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
