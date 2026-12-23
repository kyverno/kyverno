package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	coordinationv1listers "k8s.io/client-go/listers/coordination/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	rbacv1listers "k8s.io/client-go/listers/rbac/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

// expiringLeaseLister serves a fresh health lease for the first healthyGets lookups and
// an expired one afterwards, so webhook health can expire in the middle of a reconcile.
type expiringLeaseLister struct {
	coordinationv1listers.LeaseLister
	healthyGets int
	gets        int
}

func (l *expiringLeaseLister) Leases(string) coordinationv1listers.LeaseNamespaceLister {
	return l
}

func (l *expiringLeaseLister) List(labels.Selector) ([]*coordinationv1.Lease, error) {
	return nil, nil
}

func (l *expiringLeaseLister) Get(name string) (*coordinationv1.Lease, error) {
	l.gets++
	last := time.Now()
	if l.gets > l.healthyGets {
		last = last.Add(-2 * IdleDeadline)
	}
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Namespace:   config.KyvernoNamespace(),
		Annotations: map[string]string{AnnotationLastRequestTime: last.Format(time.RFC3339)},
	}}, nil
}

// TestReconcile_KeepsWebhooksWhenHealthExpiresDuringBuild covers health that is confirmed
// by the guard in reconcile but has expired by the time the configuration is built. The
// build must not publish a configuration without policy webhooks, and the policies the
// stored configuration covers must stay ready.
func TestReconcile_KeepsWebhooksWhenHealthExpiresDuringBuild(t *testing.T) {
	ctx := context.Background()
	const policyKey = ValidatingPolicyType + "/check-labels"

	persistedVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.ValidatingWebhookConfigurationName},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{{Name: config.ValidatingPolicyWebhookName}},
	}
	persistedMWC := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.MutatingWebhookConfigurationName},
		Webhooks:   []admissionregistrationv1.MutatingWebhook{{Name: config.MutatingPolicyWebhookName}},
	}
	for _, name := range []string{config.ValidatingWebhookConfigurationName, config.MutatingWebhookConfigurationName} {
		t.Run(name, func(t *testing.T) {
			client := kubefake.NewClientset(persistedVWC.DeepCopy(), persistedMWC.DeepCopy())
			vwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, vwcs.Add(persistedVWC))
			mwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, mwcs.Add(persistedMWC))
			secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, secrets.Add(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "ca", Namespace: config.KyvernoNamespace()},
				Data:       map[string][]byte{corev1.TLSCertKey: []byte("ca")},
			}))
			baseQ := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
			defer baseQ.ShutDown()
			q := &recordingQueue{TypedRateLimitingInterface: baseQ}
			recorder := NewStateRecorder(nil)
			recorder.Record(policyKey)

			c := &controller{
				runtime:            fakeRuntime{},
				queue:              q,
				autoUpdateWebhooks: true,
				configuration:      config.NewDefaultConfiguration(false),
				caSecretName:       "ca",
				secretLister:       corev1listers.NewSecretLister(secrets),
				vwcClient:          client.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
				vwcLister:          admissionregistrationv1listers.NewValidatingWebhookConfigurationLister(vwcs),
				mwcClient:          client.AdmissionregistrationV1().MutatingWebhookConfigurations(),
				mwcLister:          admissionregistrationv1listers.NewMutatingWebhookConfigurationLister(mwcs),
				clusterroleLister:  rbacv1listers.NewClusterRoleLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
				// Healthy for the guard in reconcile, expired for the check in the build.
				leaseLister:   &expiringLeaseLister{healthyGets: 1},
				stateRecorder: recorder,
			}

			require.NoError(t, c.reconcile(ctx, logr.Discard(), name, "", name))

			vwc, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, persistedVWC.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, persistedVWC.Webhooks, vwc.Webhooks, "the validating webhooks must be kept")
			mwc, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, persistedMWC.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, persistedMWC.Webhooks, mwc.Webhooks, "the mutating webhooks must be kept")
			assert.Contains(t, q.added, name, "the resource webhooks should be requeued")
			ready, ok := recorder.Ready(policyKey)
			assert.True(t, ok && ready, "the policy must stay ready")
		})
	}
}
