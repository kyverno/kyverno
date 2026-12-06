package webhook

import (
	"errors"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// TestReconcileResourceWebhooksRecordsPolicyStateAfterWrite checks that a policy is
// recorded as configured, which the policy status controller reports as
// WebhookConfigured=True, only once the API server has stored the webhook
// configuration, and not at all when the write fails. It covers both the create
// path (no configuration yet) and the update path (an outdated configuration).
func TestReconcileResourceWebhooksRecordsPolicyStateAfterWrite(t *testing.T) {
	t.Parallel()
	match := &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
		},
	}}}
	vpols := []any{&policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol"}, Spec: policiesv1beta1.ValidatingPolicySpec{MatchConstraints: match}}}
	mpols := []any{&policiesv1beta1.MutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "mpol"}, Spec: policiesv1beta1.MutatingPolicySpec{MatchConstraints: match}}}
	vpolKey := BuildRecorderKey(ValidatingPolicyType, "vpol", "")
	mpolKey := BuildRecorderKey(MutatingPolicyType, "mpol", "")

	for _, kind := range []struct {
		name     string
		mutating bool
		resource string
		key      string
		existing runtime.Object
	}{
		{
			name:     "validating",
			resource: "validatingwebhookconfigurations",
			key:      vpolKey,
			existing: &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: config.ValidatingWebhookConfigurationName}},
		},
		{
			name:     "mutating",
			mutating: true,
			resource: "mutatingwebhookconfigurations",
			key:      mpolKey,
			existing: &admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: config.MutatingWebhookConfigurationName}},
		},
	} {
		for _, tt := range []struct {
			name     string
			existing bool
			failure  bool
		}{
			{name: "create"},
			{name: "create fails", failure: true},
			{name: "update", existing: true},
			{name: "update fails", existing: true, failure: true},
		} {
			t.Run(kind.name+" "+tt.name, func(t *testing.T) {
				t.Parallel()
				client := fake.NewSimpleClientset()
				webhooks := newTestIndexer(t)
				verb := "create"
				if tt.existing {
					// An outdated configuration without webhooks, so the reconciler must update it.
					client = fake.NewSimpleClientset(kind.existing.DeepCopyObject())
					webhooks = newTestIndexer(t, kind.existing.DeepCopyObject())
					verb = "update"
				}
				c := newResourceWebhookTestController(t, client, webhooks, vpols, mpols)
				var written, recordedBeforeWrite bool
				client.PrependReactor(verb, kind.resource, func(clienttesting.Action) (bool, runtime.Object, error) {
					written = true
					_, recordedBeforeWrite = c.stateRecorder.Ready(kind.key)
					if tt.failure {
						return true, nil, errors.New("write failed")
					}
					return false, nil, nil
				})
				reconcile := c.reconcileResourceValidatingWebhookConfiguration
				if kind.mutating {
					reconcile = c.reconcileResourceMutatingWebhookConfiguration
				}

				err := reconcile(t.Context())

				require.True(t, written, "the reconciler did not %s the webhook configuration", verb)
				require.False(t, recordedBeforeWrite, "policy recorded before the webhook configuration was written")
				ready, _ := c.stateRecorder.Ready(kind.key)
				if tt.failure {
					require.Error(t, err)
					require.False(t, ready, "policy recorded although the write failed")
					return
				}
				require.NoError(t, err)
				require.True(t, ready, "policy not recorded after the write succeeded")
			})
		}
	}
}

func TestReconcileResourceWebhooksClearsRemovedPolicyState(t *testing.T) {
	t.Parallel()
	match := &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
		},
	}}}

	for _, kind := range []struct {
		name     string
		mutating bool
		resource string
		key      string
	}{
		{
			name:     "validating",
			resource: "validatingwebhookconfigurations",
			key:      BuildRecorderKey(ValidatingPolicyType, "vpol", ""),
		},
		{
			name:     "mutating",
			mutating: true,
			resource: "mutatingwebhookconfigurations",
			key:      BuildRecorderKey(MutatingPolicyType, "mpol", ""),
		},
	} {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "vpol"},
				Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: match},
			}
			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "mpol"},
				Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: match},
			}

			client := fake.NewSimpleClientset()
			webhooks := newTestIndexer(t)
			c := newResourceWebhookTestController(t, client, webhooks, []any{vpol}, []any{mpol})
			reconcile := c.reconcileResourceValidatingWebhookConfiguration
			if kind.mutating {
				reconcile = c.reconcileResourceMutatingWebhookConfiguration
			}

			require.NoError(t, reconcile(t.Context()))
			ready, ok := c.stateRecorder.Ready(kind.key)
			require.True(t, ok)
			require.True(t, ready)

			// Mark the policy Status.Generated=true so reconciling the webhook configuration drops it.
			generatedVPol := vpol.DeepCopy()
			generatedVPol.Status.Generated = true
			generatedMPol := mpol.DeepCopy()
			generatedMPol.Status.Generated = true

			var stored runtime.Object
			if kind.mutating {
				cfg, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(t.Context(), config.MutatingWebhookConfigurationName, metav1.GetOptions{})
				require.NoError(t, err)
				stored = cfg.DeepCopy()
			} else {
				cfg, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(t.Context(), config.ValidatingWebhookConfigurationName, metav1.GetOptions{})
				require.NoError(t, err)
				stored = cfg.DeepCopy()
			}

			client2 := fake.NewSimpleClientset(stored.DeepCopyObject())
			webhooks2 := newTestIndexer(t, stored.DeepCopyObject())
			c2 := newResourceWebhookTestController(t, client2, webhooks2, []any{generatedVPol}, []any{generatedMPol})
			c2.stateRecorder = c.stateRecorder
			reconcile2 := c2.reconcileResourceValidatingWebhookConfiguration
			if kind.mutating {
				reconcile2 = c2.reconcileResourceMutatingWebhookConfiguration
			}

			// If the removal update fails, the ready entry must remain intact until a retry succeeds.
			failing := true
			client2.PrependReactor("update", kind.resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				if failing {
					return true, nil, errors.New("removal write failed")
				}
				return false, nil, nil
			})
			require.Error(t, reconcile2(t.Context()))
			readyFailed, okFailed := c2.stateRecorder.Ready(kind.key)
			require.True(t, okFailed)
			require.True(t, readyFailed, "recorder must retain ready entry when webhook removal write fails")

			failing = false
			require.NoError(t, reconcile2(t.Context()))
			readyAfter, okAfter := c2.stateRecorder.Ready(kind.key)
			require.False(t, okAfter)
			require.False(t, readyAfter, "recorder must delete entry once webhook removal write succeeds")
		})
	}
}
