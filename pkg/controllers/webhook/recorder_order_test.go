package webhook

import (
	"errors"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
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
// configuration, and not at all when the write fails.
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

	for _, tt := range []struct {
		name     string
		mutating bool
		resource string
		key      string
		failure  bool
	}{
		{name: "validating", resource: "validatingwebhookconfigurations", key: BuildRecorderKey(ValidatingPolicyType, "vpol", "")},
		{name: "validating write fails", resource: "validatingwebhookconfigurations", key: BuildRecorderKey(ValidatingPolicyType, "vpol", ""), failure: true},
		{name: "mutating", mutating: true, resource: "mutatingwebhookconfigurations", key: BuildRecorderKey(MutatingPolicyType, "mpol", "")},
		{name: "mutating write fails", mutating: true, resource: "mutatingwebhookconfigurations", key: BuildRecorderKey(MutatingPolicyType, "mpol", ""), failure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := fake.NewSimpleClientset()
			c := newResourceWebhookTestController(t, client, newTestIndexer(t), vpols, mpols)
			var recordedBeforeWrite bool
			client.PrependReactor("create", tt.resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				_, recordedBeforeWrite = c.stateRecorder.Ready(tt.key)
				if tt.failure {
					return true, nil, errors.New("write failed")
				}
				return false, nil, nil
			})
			reconcile := c.reconcileResourceValidatingWebhookConfiguration
			if tt.mutating {
				reconcile = c.reconcileResourceMutatingWebhookConfiguration
			}

			err := reconcile(t.Context())

			require.False(t, recordedBeforeWrite, "policy recorded before the webhook configuration was written")
			ready, _ := c.stateRecorder.Ready(tt.key)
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
