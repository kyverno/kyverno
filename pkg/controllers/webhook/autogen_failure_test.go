package webhook

import (
	"errors"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func podsValidatingPolicy(name string) *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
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
			},
		},
	}
}

// failVpolAutogen makes the ValidatingPolicy autogen fail for the named policy only.
func failVpolAutogen(t *testing.T, failing string) {
	t.Helper()
	original := vpolAutogenFn
	vpolAutogenFn = func(policy policiesv1beta1.ValidatingPolicyLike) (map[string]policiesv1beta1.ValidatingPolicyAutogen, error) {
		if policy.GetName() == failing {
			return nil, errors.New("autogen failed")
		}
		return original(policy)
	}
	t.Cleanup(func() { vpolAutogenFn = original })
}

func policyRuleResources(webhooks []admissionregistrationv1.ValidatingWebhook) []string {
	var resources []string
	for _, w := range webhooks {
		for _, rule := range w.Rules {
			resources = append(resources, rule.Resources...)
		}
	}
	return resources
}

func TestBuildWebhookRules_AutogenFailureKeepsPolicyRules_FineGrained(t *testing.T) {
	failVpolAutogen(t, "failing")

	fine := podsValidatingPolicy("failing")
	fine.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "always-true", Expression: "true"}}
	cache := NewExpressionCache()
	cache.AddPolicyExpressions(fine.GetMatchConditions())

	webhooks, degraded := buildWebhookRules(
		config.NewDefaultConfiguration(false), "", config.ValidatingPolicyWebhookName, "/vpol",
		443, DefaultWebhookTimeout, []byte("ca"),
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(fine)},
		cache,
	)

	require.Len(t, degraded, 1)
	assert.Equal(t, "failing", degraded[0].GetName())
	// The policy must still reach Kyverno for its own resources. Losing the pod
	// controller expansions is acceptable; losing every rule is the bug.
	require.NotEmpty(t, webhooks)
	assert.Contains(t, policyRuleResources(webhooks), "pods")
	assert.Len(t, webhooks[0].Rules, 1, "only the policy's own rule should survive when autogen fails")
}

func TestBuildWebhookRules_AutogenFailureKeepsPolicyRules_Basic(t *testing.T) {
	failVpolAutogen(t, "failing")

	basic := podsValidatingPolicy("failing")

	webhooks, degraded := buildWebhookRules(
		config.NewDefaultConfiguration(false), "", config.ValidatingPolicyWebhookName, "/vpol",
		443, DefaultWebhookTimeout, []byte("ca"),
		[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(basic)},
		NewExpressionCache(),
	)

	require.Len(t, degraded, 1)
	assert.Equal(t, "failing", degraded[0].GetName())
	require.NotEmpty(t, webhooks)
	assert.Equal(t, []string{"pods"}, policyRuleResources(webhooks))
}

func TestBuildWebhookRules_AutogenFailureOnlyAffectsFailingPolicy(t *testing.T) {
	failVpolAutogen(t, "failing")

	failing := podsValidatingPolicy("failing")
	healthy := podsValidatingPolicy("healthy")

	webhooks, degraded := buildWebhookRules(
		config.NewDefaultConfiguration(false), "", config.ValidatingPolicyWebhookName, "/vpol",
		443, DefaultWebhookTimeout, []byte("ca"),
		[]engineapi.GenericPolicy{
			engineapi.NewValidatingPolicy(failing),
			engineapi.NewValidatingPolicy(healthy),
		},
		NewExpressionCache(),
	)

	require.Len(t, degraded, 1)
	assert.Equal(t, "failing", degraded[0].GetName())
	resources := policyRuleResources(webhooks)
	assert.Contains(t, resources, "pods")
	// The healthy policy still gets its pod controller expansions, so the basic
	// webhook carries more than the two own-rule entries.
	assert.Greater(t, len(resources), 2, "healthy policy should still get its autogen rules")
}

func TestRecordPolicyState_DegradedPolicyIsNotConfigured(t *testing.T) {
	recorder := NewStateRecorder(nil)
	c := &controller{stateRecorder: recorder}

	failing := engineapi.NewValidatingPolicy(podsValidatingPolicy("failing"))
	healthy := engineapi.NewValidatingPolicy(podsValidatingPolicy("healthy"))
	c.recordPolicyState(builtPolicies{
		policies: []engineapi.GenericPolicy{failing, healthy},
		degraded: []engineapi.GenericPolicy{failing},
	})

	ready, ok := recorder.Ready(BuildRecorderKey(ValidatingPolicyType, "failing", ""))
	assert.True(t, ok)
	assert.False(t, ready, "a degraded policy must not report WebhookConfigured=True")

	ready, ok = recorder.Ready(BuildRecorderKey(ValidatingPolicyType, "healthy", ""))
	assert.True(t, ok)
	assert.True(t, ready)
}

func TestRecorder_Forget(t *testing.T) {
	notify := make(chan string, 8)
	recorder := NewStateRecorder(notify)

	// An unseen key must become known-but-not-ready, so the status controller
	// writes WebhookConfigured=False instead of leaving the condition untouched.
	recorder.Forget("unseen")
	ready, ok := recorder.Ready("unseen")
	assert.True(t, ok)
	assert.False(t, ready)
	assert.Equal(t, "unseen", <-notify)

	recorder.Record("p")
	assert.Equal(t, "p", <-notify)
	recorder.Forget("p")
	ready, ok = recorder.Ready("p")
	assert.True(t, ok)
	assert.False(t, ready)
	assert.Equal(t, "p", <-notify)

	// Repeated Forget is a no-op and must not notify again.
	recorder.Forget("p")
	select {
	case key := <-notify:
		t.Fatalf("unexpected notification: %s", key)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestRecorder_ForgetAfterResetNotifies(t *testing.T) {
	notify := make(chan string, 8)
	recorder := NewStateRecorder(notify)

	recorder.Record("p")
	assert.Equal(t, "p", <-notify)
	recorder.Reset()
	recorder.Forget("p")
	assert.Equal(t, "p", <-notify)

	recorder.Forget("p")
	select {
	case key := <-notify:
		t.Fatalf("unexpected notification: %s", key)
	case <-time.After(50 * time.Millisecond):
	}
}
