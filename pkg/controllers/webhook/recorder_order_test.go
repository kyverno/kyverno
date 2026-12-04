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
	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "vpol"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: match},
	}
	vpolKey := BuildRecorderKey(ValidatingPolicyType, vpol.Name, "")

	client := fake.NewSimpleClientset()
	webhooks := newTestIndexer(t)
	c := newResourceWebhookTestController(t, client, webhooks, []any{vpol}, nil)

	require.NoError(t, c.reconcileResourceValidatingWebhookConfiguration(t.Context()))
	ready, ok := c.stateRecorder.Ready(vpolKey)
	require.True(t, ok)
	require.True(t, ready)

	// Once VAP generation marks the policy Status.Generated=true, reconciling the webhook
	// configuration drops it from Kyverno's webhook and must clear its recorder readiness.
	generatedVPol := vpol.DeepCopy()
	generatedVPol.Status.Generated = true
	storedCfg, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(t.Context(), config.ValidatingWebhookConfigurationName, metav1.GetOptions{})
	require.NoError(t, err)

	client2 := fake.NewSimpleClientset(storedCfg.DeepCopy())
	webhooks2 := newTestIndexer(t, storedCfg.DeepCopy())
	c2 := newResourceWebhookTestController(t, client2, webhooks2, []any{generatedVPol}, nil)
	c2.stateRecorder = c.stateRecorder

	require.NoError(t, c2.reconcileResourceValidatingWebhookConfiguration(t.Context()))
	readyAfter, okAfter := c2.stateRecorder.Ready(vpolKey)
	require.True(t, okAfter)
	require.False(t, readyAfter, "recorder must clear readiness when policy is removed from webhook configuration")
}
