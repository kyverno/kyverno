package webhook

import (
	"errors"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationv1listers "k8s.io/client-go/listers/coordination/v1"
	"k8s.io/client-go/tools/cache"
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

func podMatchConstraints() *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
				},
			},
		}},
	}
}

// fineGrainedConditions gives a policy a valid match condition, which sends it down the
// fine-grained path of buildWebhookRules.
func fineGrainedConditions(fineGrained bool) []admissionregistrationv1.MatchCondition {
	if !fineGrained {
		return nil
	}
	return []admissionregistrationv1.MatchCondition{{Name: "always", Expression: "true"}}
}

type autogenWebhookCase struct {
	name      string
	webhook   string
	queryPath string
	policy    func(fineGrained bool) engineapi.GenericPolicy
}

func autogenWebhookCases() []autogenWebhookCase {
	return []autogenWebhookCase{{
		name:      "ValidatingPolicy",
		webhook:   config.ValidatingPolicyWebhookName,
		queryPath: "/vpol",
		policy: func(fineGrained bool) engineapi.GenericPolicy {
			return engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "require-labels"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: podMatchConstraints(),
					MatchConditions:  fineGrainedConditions(fineGrained),
				},
			})
		},
	}, {
		name:      "NamespacedValidatingPolicy",
		webhook:   config.NamespacedValidatingPolicyWebhookName,
		queryPath: "/nvpol",
		policy: func(fineGrained bool) engineapi.GenericPolicy {
			return engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "require-labels"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: podMatchConstraints(),
					MatchConditions:  fineGrainedConditions(fineGrained),
				},
			})
		},
	}, {
		name:      "ImageValidatingPolicy",
		webhook:   config.ImageValidatingPolicyValidateWebhookName,
		queryPath: "/ivpol/validate",
		policy: func(fineGrained bool) engineapi.GenericPolicy {
			return engineapi.NewImageValidatingPolicy(&policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "verify-images"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchConstraints: podMatchConstraints(),
					MatchConditions:  fineGrainedConditions(fineGrained),
				},
			})
		},
	}, {
		name:      "NamespacedImageValidatingPolicy",
		webhook:   config.NamespacedImageValidatingPolicyValidateWebhookName,
		queryPath: "/nivpol/validate",
		policy: func(fineGrained bool) engineapi.GenericPolicy {
			return engineapi.NewNamespacedImageValidatingPolicy(&policiesv1beta1.NamespacedImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "verify-images"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchConstraints: podMatchConstraints(),
					MatchConditions:  fineGrainedConditions(fineGrained),
				},
			})
		},
	}, {
		name:      "MutatingPolicy",
		webhook:   config.MutatingPolicyWebhookName,
		queryPath: "/mpol",
		policy: func(fineGrained bool) engineapi.GenericPolicy {
			return engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "add-labels"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: podMatchConstraints(),
					MatchConditions:  fineGrainedConditions(fineGrained),
				},
			})
		},
	}, {
		name:      "NamespacedMutatingPolicy",
		webhook:   config.NamespacedMutatingPolicyWebhookName,
		queryPath: "/nmpol",
		policy: func(fineGrained bool) engineapi.GenericPolicy {
			return engineapi.NewNamespacedMutatingPolicy(&policiesv1beta1.NamespacedMutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "add-labels"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: podMatchConstraints(),
					MatchConditions:  fineGrainedConditions(fineGrained),
				},
			})
		},
	}}
}

func buildAutogenCase(t *testing.T, tc autogenWebhookCase, fineGrained bool) ([]admissionregistrationv1.ValidatingWebhook, []engineapi.GenericPolicy) {
	t.Helper()
	policy := tc.policy(fineGrained)
	expressionCache := NewExpressionCache()
	expressionCache.AddPolicyExpressions(extractGenericPolicy(policy).GetMatchConditions())
	return buildWebhookRules(config.NewDefaultConfiguration(false), "", tc.webhook, tc.queryPath, 0, nil,
		[]engineapi.GenericPolicy{policy}, expressionCache)
}

func webhookResources(webhooks []admissionregistrationv1.ValidatingWebhook) map[string]bool {
	resources := map[string]bool{}
	for _, webhook := range webhooks {
		for _, rule := range webhook.Rules {
			for _, resource := range rule.Resources {
				resources[resource] = true
			}
		}
	}
	return resources
}

func TestBuildWebhookRules_AutogenFailureKeepsPolicyRules(t *testing.T) {
	failAutogen(t)
	for _, tc := range autogenWebhookCases() {
		for _, fineGrained := range []bool{true, false} {
			name := tc.name + "/basic"
			if fineGrained {
				name = tc.name + "/fine-grained"
			}
			t.Run(name, func(t *testing.T) {
				webhooks, degraded := buildAutogenCase(t, tc, fineGrained)

				require.NotEmpty(t, webhooks, "a policy whose autogen fails must keep its webhook")
				resources := webhookResources(webhooks)
				assert.True(t, resources["pods"], "the policy's own Pod rule must stay registered")
				assert.False(t, resources["deployments"], "pod controller rules can't be built without autogen")
				require.Len(t, degraded, 1)
				assert.Equal(t, tc.policy(fineGrained).GetName(), degraded[0].GetName())
			})
		}
	}
}

func TestBuildWebhookRules_AutogenSuccessAddsPodControllerRules(t *testing.T) {
	t.Parallel()
	for _, tc := range autogenWebhookCases() {
		for _, fineGrained := range []bool{true, false} {
			name := tc.name + "/basic"
			if fineGrained {
				name = tc.name + "/fine-grained"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				webhooks, degraded := buildAutogenCase(t, tc, fineGrained)

				resources := webhookResources(webhooks)
				assert.True(t, resources["pods"])
				assert.True(t, resources["deployments"], "autogen must still expand to pod controllers")
				assert.Empty(t, degraded)
			})
		}
	}
}

func newValidatingPolicyTestController(t *testing.T, vpols ...*policiesv1beta1.ValidatingPolicy) *controller {
	t.Helper()
	newIndexer := func(objs ...any) cache.Indexer {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, obj := range objs {
			require.NoError(t, indexer.Add(obj))
		}
		return indexer
	}
	var objs []any
	for _, vpol := range vpols {
		objs = append(objs, vpol)
	}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "kyverno-health",
			Namespace:   config.KyvernoNamespace(),
			Annotations: map[string]string{AnnotationLastRequestTime: time.Now().Format(time.RFC3339)},
		},
	}
	return &controller{
		vpolLister:         policiesv1beta1listers.NewValidatingPolicyLister(newIndexer(objs...)),
		nvpolLister:        policiesv1beta1listers.NewNamespacedValidatingPolicyLister(newIndexer()),
		gpolLister:         policiesv1beta1listers.NewGeneratingPolicyLister(newIndexer()),
		ngpolLister:        policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(newIndexer()),
		mpolLister:         policiesv1beta1listers.NewMutatingPolicyLister(newIndexer()),
		nmpolLister:        policiesv1beta1listers.NewNamespacedMutatingPolicyLister(newIndexer()),
		ivpolLister:        policiesv1beta1listers.NewImageValidatingPolicyLister(newIndexer()),
		nivpolLister:       policiesv1beta1listers.NewNamespacedImageValidatingPolicyLister(newIndexer()),
		leaseLister:        coordinationv1listers.NewLeaseLister(newIndexer(lease)),
		stateRecorder:      NewStateRecorder(nil),
		celExpressionCache: NewExpressionCache(),
	}
}

func TestBuildForJSONPoliciesValidation_AutogenFailureIsNotReportedConfigured(t *testing.T) {
	failAutogen(t)
	broken := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "broken-autogen"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: podMatchConstraints()},
	}
	c := newValidatingPolicyTestController(t, broken)
	key := BuildRecorderKey(engineapi.NewValidatingPolicy(broken).GetKind(), broken.Name, "")
	require.NotEmpty(t, key)
	// the policy was configured before autogen started failing for it
	c.stateRecorder.Record(key)

	result := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	built, err := c.buildForJSONPoliciesValidation(config.NewDefaultConfiguration(false), nil, result)
	require.NoError(t, err)

	assert.True(t, webhookResources(result.Webhooks)["pods"], "the policy must stay in the webhook configuration")
	require.Len(t, built.degraded, 1)
	assert.Empty(t, built.configured(), "a degraded policy must not be reported as configured")

	c.recordPolicyState(built)
	ready, known := c.stateRecorder.Ready(key)
	assert.True(t, known)
	assert.False(t, ready, "WebhookConfigured must turn False when autogen fails")
}

func TestBuiltPoliciesConfigured(t *testing.T) {
	t.Parallel()
	vpol := func(name string) engineapi.GenericPolicy {
		return engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	nvpol := func(namespace, name string) engineapi.GenericPolicy {
		return engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})
	}
	built := builtPolicies{
		policies: []engineapi.GenericPolicy{vpol("a"), vpol("b"), nvpol("team-a", "b"), nvpol("team-b", "b")},
		degraded: []engineapi.GenericPolicy{vpol("b"), nvpol("team-a", "b")},
	}
	var names []string
	for _, policy := range built.configured() {
		names = append(names, policy.GetNamespace()+"/"+policy.GetName())
	}
	assert.Equal(t, []string{"/a", "team-b/b"}, names, "only the exact degraded policies are excluded")
}

func TestRecorderForget(t *testing.T) {
	t.Parallel()
	notify := make(chan string, 4)
	recorder := NewStateRecorder(notify)

	recorder.Forget("unknown")
	ready, known := recorder.Ready("unknown")
	assert.True(t, known, "a forgotten policy must be known, so its status gets WebhookConfigured=False")
	assert.False(t, ready)
	assert.Equal(t, "unknown", receive(notify))

	recorder.Record("ready")
	assert.Equal(t, "ready", receive(notify))
	recorder.Forget("ready")
	ready, _ = recorder.Ready("ready")
	assert.False(t, ready)
	assert.Equal(t, "ready", receive(notify))

	recorder.Forget("ready")
	assert.Empty(t, notify, "forgetting a policy that is already not configured must not notify again")
}

// Reset turns every key false without notifying. A degraded policy forgotten after a Reset must
// still be notified, or its persisted status keeps saying WebhookConfigured=True.
func TestRecorderForgetAfterReset(t *testing.T) {
	t.Parallel()
	notify := make(chan string, 4)
	recorder := NewStateRecorder(notify)

	recorder.Record("policy")
	assert.Equal(t, "policy", receive(notify))
	recorder.Reset()
	assert.Empty(t, notify, "Reset does not notify")

	recorder.Forget("policy")
	assert.Equal(t, "policy", receive(notify), "the first Forget after a Reset must notify")
	recorder.Forget("policy")
	assert.Empty(t, notify, "a repeated Forget must not notify again")

	recorder.Reset()
	recorder.Forget("policy")
	assert.Empty(t, notify, "a Reset of a key that was already not configured changes nothing")

	recorder.Record("policy")
	assert.Equal(t, "policy", receive(notify))
	recorder.Reset()
	recorder.Record("policy")
	assert.Equal(t, "policy", receive(notify), "Record after a Reset still notifies")
	recorder.Forget("policy")
	assert.Equal(t, "policy", receive(notify))
}

// receive returns the next notification, or "" when none arrives, so a missing one fails the test
// instead of hanging it.
func receive(notify <-chan string) string {
	select {
	case key := <-notify:
		return key
	case <-time.After(time.Second):
		return ""
	}
}
