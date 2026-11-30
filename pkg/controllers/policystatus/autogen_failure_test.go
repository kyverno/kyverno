package policystatus

import (
	"context"
	"errors"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var errAutogen = errors.New("autogen failed")

// failAutogen makes every autogen entry point fail until the test ends. Tests that call it swap
// package variables, so they must not call t.Parallel.
func failAutogen(t *testing.T) {
	t.Helper()
	vpol, ivpol, mpol := vpolAutogenFn, ivpolAutogenFn, mpolAutogenFn
	vpolAutogenFn = func(policiesv1beta1.ValidatingPolicyLike) (map[string]policiesv1beta1.ValidatingPolicyAutogen, error) {
		return nil, errAutogen
	}
	ivpolAutogenFn = func(policiesv1beta1.ImageValidatingPolicyLike) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
		return nil, errAutogen
	}
	mpolAutogenFn = func(policiesv1beta1.MutatingPolicyLike) (map[string]policiesv1beta1.MutatingPolicyAutogen, error) {
		return nil, errAutogen
	}
	t.Cleanup(func() {
		vpolAutogenFn, ivpolAutogenFn, mpolAutogenFn = vpol, ivpol, mpol
	})
}

// webhookConfiguredTrue is the condition a policy carries before autogen starts failing for it.
func webhookConfiguredTrue() policiesv1beta1.ConditionStatus {
	return policiesv1beta1.ConditionStatus{
		Ready: boolPtr(true),
		Conditions: []metav1.Condition{{
			Type:               string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
			Status:             metav1.ConditionTrue,
			Reason:             "Succeeded",
			Message:            "Webhook configured.",
			LastTransitionTime: metav1.Now(),
		}},
	}
}

// When autogen fails, the webhook controller registers the policy without its pod controller
// rules and marks it not configured. The status update must still be written, so the policy stops
// reporting ready, and it must keep the last autogen configs the reports controller scans with.
func TestUpdateStatus_AutogenFailureStillWritesConditions(t *testing.T) {
	failAutogen(t)
	ctx := context.Background()
	previous := map[string]string{"deployments": "kept"}

	tests := []struct {
		name   string
		key    string
		update func(c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, map[string]string, error)
	}{{
		name: "ValidatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "vpol", ""),
		update: func(c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, map[string]string, error) {
			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "vpol"},
				Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
				Status: policiesv1beta1.ValidatingPolicyStatus{
					ConditionStatus: webhookConfiguredTrue(),
					Autogen:         policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: map[string]policiesv1beta1.ValidatingPolicyAutogen{"deployments": {}}},
				},
			}
			_, err := client.PoliciesV1beta1().ValidatingPolicies().Create(ctx, vpol, metav1.CreateOptions{})
			require.NoError(t, err)
			if err := c.updateVpolStatus(ctx, vpol); err != nil {
				return policiesv1beta1.ConditionStatus{}, nil, err
			}
			got, err := client.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "vpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, keys(got.Status.Autogen.Configs), nil
		},
	}, {
		name: "ImageValidatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, "ivpol", ""),
		update: func(c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, map[string]string, error) {
			ivpol := &policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ivpol"},
				Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources},
				Status: policiesv1beta1.ImageValidatingPolicyStatus{
					ConditionStatus: webhookConfiguredTrue(),
					Autogen:         policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: map[string]policiesv1beta1.ImageValidatingPolicyAutogen{"deployments": {}}},
				},
			}
			_, err := client.PoliciesV1beta1().ImageValidatingPolicies().Create(ctx, ivpol, metav1.CreateOptions{})
			require.NoError(t, err)
			if err := c.updateIvpolStatus(ctx, ivpol); err != nil {
				return policiesv1beta1.ConditionStatus{}, nil, err
			}
			got, err := client.PoliciesV1beta1().ImageValidatingPolicies().Get(ctx, "ivpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, keys(got.Status.Autogen.Configs), nil
		},
	}, {
		name: "MutatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.MutatingPolicyType, "mpol", ""),
		update: func(c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, map[string]string, error) {
			mpol := &policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "mpol"},
				Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: emptyMatchResources},
				Status: policiesv1beta1.MutatingPolicyStatus{
					ConditionStatus: webhookConfiguredTrue(),
					Autogen:         policiesv1beta1.MutatingPolicyAutogenStatus{Configs: map[string]policiesv1beta1.MutatingPolicyAutogen{"deployments": {}}},
				},
			}
			_, err := client.PoliciesV1beta1().MutatingPolicies().Create(ctx, mpol, metav1.CreateOptions{})
			require.NoError(t, err)
			if err := c.updateMpolStatus(ctx, mpol); err != nil {
				return policiesv1beta1.ConditionStatus{}, nil, err
			}
			got, err := client.PoliciesV1beta1().MutatingPolicies().Get(ctx, "mpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, keys(got.Status.Autogen.Configs), nil
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := webhook.NewStateRecorder(nil)
			// the webhook controller registered the policy without its pod controller rules
			recorder.Forget(tt.key)
			client := versionedfake.NewSimpleClientset()
			c := controller{dclient: dclient.NewEmptyFakeClient(), client: client, polStateRecorder: recorder}

			status, autogen, err := tt.update(c, client)
			require.NoError(t, err, "an autogen failure must not block the status update")

			cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.False(t, status.IsReady(), "the policy must stop reporting ready")
			assert.Equal(t, keys(previous), autogen, "the last autogen configs must be kept for background scans")
		})
	}
}

func keys[T any](m map[string]T) map[string]string {
	out := map[string]string{}
	for k := range m {
		out[k] = "kept"
	}
	return out
}
