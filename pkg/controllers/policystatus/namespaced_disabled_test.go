package policystatus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func readyStatus() policiesv1beta1.ConditionStatus {
	ready := true
	return policiesv1beta1.ConditionStatus{
		Ready: &ready,
		Conditions: []metav1.Condition{{
			Type:   string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
			Status: metav1.ConditionTrue,
			Reason: "Succeeded",
		}},
	}
}

func assertMarked(t *testing.T, status policiesv1beta1.ConditionStatus) {
	t.Helper()
	require.NotNil(t, status.Ready)
	assert.False(t, *status.Ready)
	assert.Equal(t, namespacedPoliciesDisabledMessage, status.Message)
	c := meta.FindStatusCondition(status.Conditions, string(ConditionTypeNamespacedPoliciesEnabled))
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, namespacedPoliciesDisabledReason, c.Reason)
	// the conditions set before the policy was disabled are kept
	assert.NotNil(t, meta.FindStatusCondition(status.Conditions, string(policiesv1beta1.PolicyConditionTypeWebhookConfigured)))
}

func TestMarkNamespacedPoliciesDisabled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	meta1 := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "team-a"} }
	nvpol := &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: meta1("nvpol"), Status: policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: readyStatus()}}
	authz := &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: meta1("authz"), Status: policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: readyStatus()}}
	authz.Spec.EvaluationConfiguration = &policiesv1beta1.EvaluationConfiguration{Mode: "Envoy"}
	nivpol := &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: meta1("nivpol"), Status: policiesv1beta1.ImageValidatingPolicyStatus{ConditionStatus: readyStatus()}}
	nmpol := &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: meta1("nmpol"), Status: policiesv1beta1.MutatingPolicyStatus{ConditionStatus: readyStatus()}}
	ngpol := &policiesv1beta1.NamespacedGeneratingPolicy{ObjectMeta: meta1("ngpol"), Status: policiesv1beta1.GeneratingPolicyStatus{ConditionStatus: readyStatus()}}
	client := fake.NewSimpleClientset(nvpol, authz, nivpol, nmpol, ngpol)

	require.NoError(t, markNamespacedPoliciesDisabled(ctx, client))
	c := client.PoliciesV1beta1()

	got, err := c.NamespacedValidatingPolicies("team-a").Get(ctx, "nvpol", metav1.GetOptions{})
	require.NoError(t, err)
	assertMarked(t, got.Status.ConditionStatus)

	gotAuthz, err := c.NamespacedValidatingPolicies("team-a").Get(ctx, "authz", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, readyStatus(), gotAuthz.Status.ConditionStatus, "policies owned by Kyverno Authz must not be touched")

	gotNivpol, err := c.NamespacedImageValidatingPolicies("team-a").Get(ctx, "nivpol", metav1.GetOptions{})
	require.NoError(t, err)
	assertMarked(t, gotNivpol.Status.ConditionStatus)

	gotNmpol, err := c.NamespacedMutatingPolicies("team-a").Get(ctx, "nmpol", metav1.GetOptions{})
	require.NoError(t, err)
	assertMarked(t, gotNmpol.Status.ConditionStatus)

	gotNgpol, err := c.NamespacedGeneratingPolicies("team-a").Get(ctx, "ngpol", metav1.GetOptions{})
	require.NoError(t, err)
	assertMarked(t, gotNgpol.Status.ConditionStatus)

	// a second pass, as after a restart, is a no-op
	before := len(client.Actions())
	require.NoError(t, markNamespacedPoliciesDisabled(ctx, client))
	for _, action := range client.Actions()[before:] {
		assert.NotEqual(t, "update", action.GetVerb(), "unchanged status must not be written again")
	}
}

func TestSyncNamespacedDeletingPolicies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ndpol := &policiesv1beta1.NamespacedDeletingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ndpol", Namespace: "team-a"}}
	client := fake.NewSimpleClientset(ndpol)
	c := client.PoliciesV1beta1().NamespacedDeletingPolicies("team-a")

	require.NoError(t, syncNamespacedDeletingPolicies(ctx, client, false))
	got, err := c.Get(ctx, "ndpol", metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, got.Status.ConditionStatus.Ready)
	assert.False(t, *got.Status.ConditionStatus.Ready)
	assert.NotNil(t, meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(ConditionTypeNamespacedPoliciesEnabled)))

	require.NoError(t, syncNamespacedDeletingPolicies(ctx, client, true))
	got, err = c.Get(ctx, "ndpol", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, policiesv1beta1.ConditionStatus{Conditions: []metav1.Condition{}}, got.Status.ConditionStatus)
}

func TestClearNamespacedDisabled(t *testing.T) {
	t.Parallel()
	status := readyStatus()
	markNamespacedDisabled(&status)
	clearNamespacedDisabled(&status)
	assert.Nil(t, meta.FindStatusCondition(status.Conditions, string(ConditionTypeNamespacedPoliciesEnabled)))
	assert.Empty(t, status.Message)
	assert.Len(t, status.Conditions, 1)

	other := policiesv1beta1.ConditionStatus{Message: "something else"}
	clearNamespacedDisabled(&other)
	assert.Equal(t, "something else", other.Message, "a message Kyverno did not set for this must be kept")
}

func TestReconcileClearsNamespacedDisabledMark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := controller{
		dclient:          dclient.NewEmptyFakeClient(),
		client:           fake.NewSimpleClientset(),
		polStateRecorder: webhook.NewStateRecorder(nil),
	}
	status := readyStatus()
	markNamespacedDisabled(&status)

	nvpol := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "nvpol", Namespace: "team-a"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
		Status:     policiesv1beta1.ValidatingPolicyStatus{ConditionStatus: status},
	}
	got := c.reconcileBeta1Conditions(ctx, engineapi.NewNamespacedValidatingPolicy(nvpol))
	assert.Nil(t, meta.FindStatusCondition(got.Conditions, string(ConditionTypeNamespacedPoliciesEnabled)))
	assert.Empty(t, got.Message)

	ngpol := &policiesv1beta1.NamespacedGeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ngpol", Namespace: "team-a"},
		Spec:       policiesv1beta1.GeneratingPolicySpec{MatchConstraints: emptyMatchResources},
		Status:     policiesv1beta1.GeneratingPolicyStatus{ConditionStatus: status},
	}
	got = c.reconcileConditions(ctx, engineapi.NewNamespacedGeneratingPolicy(ngpol))
	assert.Nil(t, meta.FindStatusCondition(got.Conditions, string(ConditionTypeNamespacedPoliciesEnabled)))
}

func TestNamespacedDisabledMarkerRetriesUntilSuccess(t *testing.T) {
	t.Parallel()
	calls := 0
	m := namespacedDisabledMarker{
		logger: logr.Discard(),
		sync: func(context.Context) error {
			calls++
			if calls < 15 {
				return errors.New("api server unavailable")
			}
			return nil
		},
		initialDelay: time.Microsecond,
		maxDelay:     time.Millisecond,
	}
	m.Run(context.Background(), 1)
	// more attempts than the previous finite backoff allowed: retries continue past the capped interval
	assert.Equal(t, 15, calls)
}

func TestNamespacedDisabledMarkerStopsWithContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	m := namespacedDisabledMarker{
		logger: logr.Discard(),
		sync: func(context.Context) error {
			calls++
			cancel()
			return errors.New("api server unavailable")
		},
		initialDelay: time.Hour,
		maxDelay:     time.Hour,
	}
	m.Run(ctx, 1)
	assert.Equal(t, 1, calls)
}
