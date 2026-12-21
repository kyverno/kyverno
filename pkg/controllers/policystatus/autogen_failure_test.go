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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

var errAutogenFailed = errors.New("autogen failed")

// failPolicystatusAutogen makes every autogen entry point fail until the test ends.
// Tests using it mutate package variables and must not call t.Parallel.
func failPolicystatusAutogen(t *testing.T) {
	t.Helper()
	vpol, ivpol, mpol := vpolAutogenFn, ivpolAutogenFn, mpolAutogenFn
	vpolAutogenFn = func(policiesv1beta1.ValidatingPolicyLike) (map[string]policiesv1beta1.ValidatingPolicyAutogen, error) {
		return nil, errAutogenFailed
	}
	ivpolAutogenFn = func(policiesv1beta1.ImageValidatingPolicyLike) (map[string]policiesv1beta1.ImageValidatingPolicyAutogen, error) {
		return nil, errAutogenFailed
	}
	mpolAutogenFn = func(policiesv1beta1.MutatingPolicyLike) (map[string]policiesv1beta1.MutatingPolicyAutogen, error) {
		return nil, errAutogenFailed
	}
	t.Cleanup(func() {
		vpolAutogenFn, ivpolAutogenFn, mpolAutogenFn = vpol, ivpol, mpol
	})
}

func rolloutMatchResources() *admissionregistrationv1.MatchResources {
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

func newTestController(objects ...runtime.Object) (controller, *versionedfake.Clientset) {
	client := versionedfake.NewSimpleClientset(objects...)
	dc := dclient.NewEmptyFakeClient()
	return controller{
		dclient:          dc,
		client:           client,
		authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
		polStateRecorder: webhook.NewStateRecorder(nil),
	}, client
}

func TestUpdateStatus_AutogenFailureKeepsPreviousConfigsAndWritesConditions(t *testing.T) {
	ctx := context.Background()
	failPolicystatusAutogen(t)

	t.Run("ValidatingPolicy", func(t *testing.T) {
		prev := map[string]policiesv1beta1.ValidatingPolicyAutogen{"rollouts": {
			Spec: &policiesv1beta1.ValidatingPolicySpec{MatchConstraints: rolloutMatchResources()},
		}}
		pol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
			Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
			Status: policiesv1beta1.ValidatingPolicyStatus{
				Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: prev},
			},
		}
		c, client := newTestController(pol)
		c.polStateRecorder.Record(webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "test-vpol", ""))

		require.NoError(t, c.updateVpolStatus(ctx, pol))

		got, err := client.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "test-vpol", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, prev, got.Status.Autogen.Configs, "previous autogen configs must be kept")
		cond := findCondition(got.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond, "WebhookConfigured condition must still be written")
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})

	t.Run("NamespacedValidatingPolicy", func(t *testing.T) {
		prev := map[string]policiesv1beta1.ValidatingPolicyAutogen{"rollouts": {
			Spec: &policiesv1beta1.ValidatingPolicySpec{MatchConstraints: rolloutMatchResources()},
		}}
		pol := &policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nvpol", Namespace: "ns1"},
			Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
			Status: policiesv1beta1.ValidatingPolicyStatus{
				Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: prev},
			},
		}
		c, client := newTestController(pol)
		c.polStateRecorder.Record(webhook.BuildRecorderKey(webhook.NamespacedValidatingPolicyType, "test-nvpol", "ns1"))

		require.NoError(t, c.updateNVpolStatus(ctx, pol))

		got, err := client.PoliciesV1beta1().NamespacedValidatingPolicies("ns1").Get(ctx, "test-nvpol", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, prev, got.Status.Autogen.Configs)
		cond := findCondition(got.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})

	t.Run("ImageValidatingPolicy", func(t *testing.T) {
		prev := map[string]policiesv1beta1.ImageValidatingPolicyAutogen{"rollouts": {
			Spec: &policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: rolloutMatchResources()},
		}}
		pol := &policiesv1beta1.ImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources},
			Status: policiesv1beta1.ImageValidatingPolicyStatus{
				Autogen: policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: prev},
			},
		}
		c, client := newTestController(pol)
		c.polStateRecorder.Record(webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, "test-ivpol", ""))

		require.NoError(t, c.updateIvpolStatus(ctx, pol))

		got, err := client.PoliciesV1beta1().ImageValidatingPolicies().Get(ctx, "test-ivpol", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, prev, got.Status.Autogen.Configs)
		cond := findCondition(got.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})

	t.Run("NamespacedImageValidatingPolicy", func(t *testing.T) {
		prev := map[string]policiesv1beta1.ImageValidatingPolicyAutogen{"rollouts": {
			Spec: &policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: rolloutMatchResources()},
		}}
		pol := &policiesv1beta1.NamespacedImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nivpol", Namespace: "ns1"},
			Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources},
			Status: policiesv1beta1.ImageValidatingPolicyStatus{
				Autogen: policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: prev},
			},
		}
		c, client := newTestController(pol)
		c.polStateRecorder.Record(webhook.BuildRecorderKey(webhook.NamespacedImageValidatingPolicyType, "test-nivpol", "ns1"))

		require.NoError(t, c.updateNivpolStatus(ctx, pol))

		got, err := client.PoliciesV1beta1().NamespacedImageValidatingPolicies("ns1").Get(ctx, "test-nivpol", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, prev, got.Status.Autogen.Configs)
		cond := findCondition(got.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})

	t.Run("MutatingPolicy", func(t *testing.T) {
		prev := map[string]policiesv1beta1.MutatingPolicyAutogen{"rollouts": {
			Spec: &policiesv1beta1.MutatingPolicySpec{MatchConstraints: rolloutMatchResources()},
		}}
		pol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mpol"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints:        emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "HTTP"},
			},
			Status: policiesv1beta1.MutatingPolicyStatus{
				Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{Configs: prev},
			},
		}
		c, client := newTestController(pol)
		c.polStateRecorder.Record(webhook.BuildRecorderKey(webhook.MutatingPolicyType, "test-mpol", ""))

		require.NoError(t, c.updateMpolStatus(ctx, pol))

		got, err := client.PoliciesV1beta1().MutatingPolicies().Get(ctx, "test-mpol", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, prev, got.Status.Autogen.Configs)
		cond := findCondition(got.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})

	t.Run("NamespacedMutatingPolicy", func(t *testing.T) {
		prev := map[string]policiesv1beta1.MutatingPolicyAutogen{"rollouts": {
			Spec: &policiesv1beta1.MutatingPolicySpec{MatchConstraints: rolloutMatchResources()},
		}}
		pol := &policiesv1beta1.NamespacedMutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol", Namespace: "ns1"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints:        emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "HTTP"},
			},
			Status: policiesv1beta1.MutatingPolicyStatus{
				Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{Configs: prev},
			},
		}
		c, client := newTestController(pol)
		c.polStateRecorder.Record(webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, "test-nmpol", "ns1"))

		require.NoError(t, c.updateNMpolStatus(ctx, pol))

		got, err := client.PoliciesV1beta1().NamespacedMutatingPolicies("ns1").Get(ctx, "test-nmpol", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, prev, got.Status.Autogen.Configs)
		cond := findCondition(got.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
	})
}

func TestResolveAutogenMatchConstraints_AutogenFailureFallsBackToPreviousConfigs(t *testing.T) {
	failPolicystatusAutogen(t)
	c := controller{}

	vpol := &policiesv1beta1.ValidatingPolicy{
		Status: policiesv1beta1.ValidatingPolicyStatus{
			Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{Configs: map[string]policiesv1beta1.ValidatingPolicyAutogen{"rollouts": {
				Spec: &policiesv1beta1.ValidatingPolicySpec{MatchConstraints: rolloutMatchResources()},
			}}},
		},
	}
	got := c.resolveVpolAutogenMatchConstraints(vpol)
	require.Len(t, got, 1)
	assert.Equal(t, []string{"rollouts"}, got[0].ResourceRules[0].Resources)

	ivpol := &policiesv1beta1.ImageValidatingPolicy{
		Status: policiesv1beta1.ImageValidatingPolicyStatus{
			Autogen: policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: map[string]policiesv1beta1.ImageValidatingPolicyAutogen{"rollouts": {
				Spec: &policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: rolloutMatchResources()},
			}}},
		},
	}
	got = c.resolveIvpolAutogenMatchConstraints(ivpol)
	require.Len(t, got, 1)
	assert.Equal(t, []string{"rollouts"}, got[0].ResourceRules[0].Resources)

	mpol := &policiesv1beta1.MutatingPolicy{
		Status: policiesv1beta1.MutatingPolicyStatus{
			Autogen: policiesv1beta1.MutatingPolicyAutogenStatus{Configs: map[string]policiesv1beta1.MutatingPolicyAutogen{"rollouts": {
				Spec: &policiesv1beta1.MutatingPolicySpec{MatchConstraints: rolloutMatchResources()},
			}}},
		},
	}
	got = c.resolveMpolAutogenMatchConstraints(mpol)
	require.Len(t, got, 1)
	assert.Equal(t, []string{"rollouts"}, got[0].ResourceRules[0].Resources)
}
