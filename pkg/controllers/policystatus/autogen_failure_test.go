package policystatus

import (
	"context"
	"errors"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	auth "github.com/kyverno/kyverno/pkg/auth/checker"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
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

// rolloutsMatch is the match constraints of a previously generated autogen config.
func rolloutsMatch() *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"argoproj.io"},
					APIVersions: []string{"v1alpha1"},
					Resources:   []string{"rollouts"},
				},
			},
		}},
	}
}

func rolloutsTargets() []policiesv1beta1.Target {
	return []policiesv1beta1.Target{{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts", Kind: "Rollout"}}
}

func previousVpolConfigs() map[string]policiesv1beta1.ValidatingPolicyAutogen {
	return map[string]policiesv1beta1.ValidatingPolicyAutogen{"rollouts": {
		Targets: rolloutsTargets(),
		Spec:    &policiesv1beta1.ValidatingPolicySpec{MatchConstraints: rolloutsMatch()},
	}}
}

func previousIvpolConfigs() map[string]policiesv1beta1.ImageValidatingPolicyAutogen {
	return map[string]policiesv1beta1.ImageValidatingPolicyAutogen{"rollouts": {
		Targets: rolloutsTargets(),
		Spec:    &policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: rolloutsMatch()},
	}}
}

func previousMpolConfigs() map[string]policiesv1beta1.MutatingPolicyAutogen {
	return map[string]policiesv1beta1.MutatingPolicyAutogen{"rollouts": {
		Targets: rolloutsTargets(),
		Spec:    &policiesv1beta1.MutatingPolicySpec{MatchConstraints: rolloutsMatch()},
	}}
}

// When autogen fails, the webhook controller registers the policy without its pod controller
// rules and marks it not configured. The status update must still be written, so the policy stops
// reporting ready, and it must keep the last autogen configs the reports controller scans with.
func TestUpdateStatus_AutogenFailureStillWritesConditions(t *testing.T) {
	failAutogen(t)
	ctx := context.Background()
	meta := func(namespace, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: name}
	}

	// each update writes the policy through its status function and returns what was persisted,
	// along with the configs it started with
	tests := []struct {
		name   string
		key    string
		update func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any)
	}{{
		name: "ValidatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "vpol", ""),
		update: func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any) {
			pol := &policiesv1beta1.ValidatingPolicy{ObjectMeta: meta("", "vpol"), Spec: policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources}}
			pol.Status = policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: webhookConfiguredTrue(), Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: previousVpolConfigs()}}
			_, err := client.PoliciesV1beta1().ValidatingPolicies().Create(ctx, pol, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.updateVpolStatus(ctx, pol), "an autogen failure must not block the status update")
			got, err := client.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "vpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, got.Status.Autogen.Configs, previousVpolConfigs()
		},
	}, {
		name: "NamespacedValidatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.NamespacedValidatingPolicyType, "nvpol", "team-a"),
		update: func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any) {
			pol := &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: meta("team-a", "nvpol"), Spec: policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources}}
			pol.Status = policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: webhookConfiguredTrue(), Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: previousVpolConfigs()}}
			_, err := client.PoliciesV1beta1().NamespacedValidatingPolicies("team-a").Create(ctx, pol, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.updateNVpolStatus(ctx, pol), "an autogen failure must not block the status update")
			got, err := client.PoliciesV1beta1().NamespacedValidatingPolicies("team-a").Get(ctx, "nvpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, got.Status.Autogen.Configs, previousVpolConfigs()
		},
	}, {
		name: "ImageValidatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, "ivpol", ""),
		update: func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any) {
			pol := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: meta("", "ivpol"), Spec: policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources}}
			pol.Status = policiesv1beta1.ImageValidatingPolicyStatus{ConditionStatus: webhookConfiguredTrue(), Autogen: policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: previousIvpolConfigs()}}
			_, err := client.PoliciesV1beta1().ImageValidatingPolicies().Create(ctx, pol, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.updateIvpolStatus(ctx, pol), "an autogen failure must not block the status update")
			got, err := client.PoliciesV1beta1().ImageValidatingPolicies().Get(ctx, "ivpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, got.Status.Autogen.Configs, previousIvpolConfigs()
		},
	}, {
		name: "NamespacedImageValidatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.NamespacedImageValidatingPolicyType, "nivpol", "team-a"),
		update: func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any) {
			pol := &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: meta("team-a", "nivpol"), Spec: policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources}}
			pol.Status = policiesv1beta1.ImageValidatingPolicyStatus{ConditionStatus: webhookConfiguredTrue(), Autogen: policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: previousIvpolConfigs()}}
			_, err := client.PoliciesV1beta1().NamespacedImageValidatingPolicies("team-a").Create(ctx, pol, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.updateNivpolStatus(ctx, pol), "an autogen failure must not block the status update")
			got, err := client.PoliciesV1beta1().NamespacedImageValidatingPolicies("team-a").Get(ctx, "nivpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, got.Status.Autogen.Configs, previousIvpolConfigs()
		},
	}, {
		name: "MutatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.MutatingPolicyType, "mpol", ""),
		update: func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any) {
			pol := &policiesv1beta1.MutatingPolicy{ObjectMeta: meta("", "mpol"), Spec: policiesv1beta1.MutatingPolicySpec{MatchConstraints: emptyMatchResources}}
			pol.Status = policiesv1beta1.MutatingPolicyStatus{ConditionStatus: webhookConfiguredTrue(), Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{Configs: previousMpolConfigs()}}
			_, err := client.PoliciesV1beta1().MutatingPolicies().Create(ctx, pol, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.updateMpolStatus(ctx, pol), "an autogen failure must not block the status update")
			got, err := client.PoliciesV1beta1().MutatingPolicies().Get(ctx, "mpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, got.Status.Autogen.Configs, previousMpolConfigs()
		},
	}, {
		name: "NamespacedMutatingPolicy",
		key:  webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, "nmpol", "team-a"),
		update: func(t *testing.T, c controller, client *versionedfake.Clientset) (policiesv1beta1.ConditionStatus, any, any) {
			pol := &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: meta("team-a", "nmpol"), Spec: policiesv1beta1.MutatingPolicySpec{MatchConstraints: emptyMatchResources}}
			pol.Status = policiesv1beta1.MutatingPolicyStatus{ConditionStatus: webhookConfiguredTrue(), Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{Configs: previousMpolConfigs()}}
			_, err := client.PoliciesV1beta1().NamespacedMutatingPolicies("team-a").Create(ctx, pol, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.updateNMpolStatus(ctx, pol), "an autogen failure must not block the status update")
			got, err := client.PoliciesV1beta1().NamespacedMutatingPolicies("team-a").Get(ctx, "nmpol", metav1.GetOptions{})
			require.NoError(t, err)
			return got.Status.ConditionStatus, got.Status.Autogen.Configs, previousMpolConfigs()
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotEmpty(t, tt.key)
			recorder := webhook.NewStateRecorder(nil)
			// the webhook controller registered the policy without its pod controller rules
			recorder.Forget(tt.key)
			client := versionedfake.NewSimpleClientset()
			dc := dclient.NewEmptyFakeClient()
			c := controller{
				dclient:          dc,
				client:           client,
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
				polStateRecorder: recorder,
			}

			status, persisted, previous := tt.update(t, c, client)

			cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.False(t, status.IsReady(), "the policy must stop reporting ready")
			assert.Equal(t, previous, persisted, "the last autogen configs must be kept, with their content, for background scans")
		})
	}
}

// When autogen fails, the status keeps the previous autogen configs and the reports controller keeps
// scanning them, so the RBAC check must still cover their targets instead of only the policy's own
// rules.
func TestReconcileBeta1Conditions_AutogenFailureChecksRBACForPreviousTargets(t *testing.T) {
	failAutogen(t)
	ctx := context.Background()
	podsRule := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
				},
			},
		}},
	}
	tests := []struct {
		name   string
		policy engineapi.GenericPolicy
	}{{
		name: "ValidatingPolicy",
		policy: engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "vpol"},
			Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: podsRule},
			Status:     policiesv1beta1.ValidatingPolicyStatus{Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: previousVpolConfigs()}},
		}),
	}, {
		name: "ImageValidatingPolicy",
		policy: engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ivpol"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: podsRule},
			Status:     policiesv1beta1.ImageValidatingPolicyStatus{Autogen: policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: previousIvpolConfigs()}},
		}),
	}, {
		name: "MutatingPolicy",
		policy: engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "mpol"},
			Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: podsRule},
			Status:     policiesv1beta1.MutatingPolicyStatus{Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{Configs: previousMpolConfigs()}},
		}),
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc := dclient.NewEmptyFakeClient()
			// the reports controller may read pods but not rollouts
			kube := dc.GetKubeClient().(*kubefake.Clientset)
			kube.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				return true, &authorizationv1.SubjectAccessReview{
					Status: authorizationv1.SubjectAccessReviewStatus{Allowed: sar.Spec.ResourceAttributes.Resource == "pods", Reason: "test"},
				}, nil
			})
			c := controller{
				dclient:          dc,
				client:           versionedfake.NewSimpleClientset(),
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "system:serviceaccount:kyverno:reports-controller", nil),
				polStateRecorder: webhook.NewStateRecorder(nil),
			}

			var status *policiesv1beta1.ConditionStatus
			if tt.policy.AsMutatingPolicy() != nil {
				status = c.reconcileConditions(ctx, tt.policy)
			} else {
				status = c.reconcileBeta1Conditions(ctx, tt.policy)
			}

			cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted)
			require.NotNil(t, cond)
			assert.Equal(t, metav1.ConditionFalse, cond.Status, "the missing permission on the previous autogen target must be reported")
			assert.Contains(t, cond.Message, "rollouts")
		})
	}
}
