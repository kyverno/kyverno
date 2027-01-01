package webhook

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	coordinationv1listers "k8s.io/client-go/listers/coordination/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	rbacv1listers "k8s.io/client-go/listers/rbac/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
)

// fakeRuntime is a runtimeutils.Runtime stub whose only meaningful answer is
// IsRollingUpdate() == false, so reconcile takes the normal (non rolling update)
// branch where the watchdog guard lives.
type fakeRuntime struct{}

func (fakeRuntime) IsDebug() bool                { return false }
func (fakeRuntime) IsReady(context.Context) bool { return true }
func (fakeRuntime) IsLive(context.Context) bool  { return true }
func (fakeRuntime) IsRollingUpdate() bool        { return false }
func (fakeRuntime) IsGoingDown() bool            { return false }

// recordingQueue wraps a real queue and records every AddAfter the controller
// makes, so a test can assert the reconcile requeued rather than rebuilt.
type recordingQueue struct {
	workqueue.TypedRateLimitingInterface[any]
	added []any
}

func (q *recordingQueue) AddAfter(item any, delay time.Duration) {
	q.added = append(q.added, item)
	q.TypedRateLimitingInterface.AddAfter(item, delay)
}

// TestReconcile_RequeuesInsteadOfPublishingEmptyWebhooksWhenWatchdogUnhealthy is
// the regression for guard B. When webhook health is not confirmed, reconcile must
// requeue the resource webhooks instead of rebuilding them: an unhealthy rebuild
// produces an empty webhook set, and publishing that would wipe the persisted
// configuration and drop enforcement for every policy at once. The controller is
// wired with NO webhook client and NO secret lister on purpose: if the guard ever
// regressed and the rebuild ran, it would reach those nil dependencies and panic,
// so this test fails loudly on regression in addition to asserting the requeue.
func TestReconcile_RequeuesInsteadOfPublishingEmptyWebhooksWhenWatchdogUnhealthy(t *testing.T) {
	ctx := context.Background()

	baseQ := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer baseQ.ShutDown()
	q := &recordingQueue{TypedRateLimitingInterface: baseQ}

	// No lease -> watchdogCheck() is false (health unknown). No webhook clients or
	// secret lister: the guard must keep the rebuild path from ever touching them.
	c := &controller{
		runtime:            fakeRuntime{},
		queue:              q,
		leaseLister:        coordinationv1listers.NewLeaseLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		autoUpdateWebhooks: true,
	}
	require.False(t, c.watchdogCheck(), "precondition: no lease -> watchdog unhealthy")

	for _, name := range []string{config.MutatingWebhookConfigurationName, config.ValidatingWebhookConfigurationName} {
		require.NoError(t, c.reconcile(ctx, logr.Discard(), name, "", name),
			"reconcile must not error (or panic on a nil webhook client) while unhealthy: %s", name)
	}

	// Each reconcile requeues both resource webhooks, so both config names are present.
	assert.Contains(t, q.added, config.MutatingWebhookConfigurationName,
		"unhealthy reconcile should requeue the mutating resource webhook, not rebuild it")
	assert.Contains(t, q.added, config.ValidatingWebhookConfigurationName,
		"unhealthy reconcile should requeue the validating resource webhook, not rebuild it")
}

// TestDefaultResourceWebhookConfigurations_NoLegacyCatchAll is a 1.20 regression
// guard: the static (autoUpdateWebhooks=false) default resource webhook
// configurations must never register a webhook targeting the removed legacy
// "/validate" or "/mutate" catch-all routes. Those routes no longer exist on the
// server mux, so a webhook pointed at them would make every create/update/delete
// of every resource fail (FailurePolicy: Fail) or silently no-op (Ignore).
func TestDefaultResourceWebhookConfigurations_NoLegacyCatchAll(t *testing.T) {
	c := &controller{
		defaultTimeout:    10,
		servicePort:       443,
		clusterroleLister: rbacv1listers.NewClusterRoleLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
	}
	cfg := config.NewDefaultConfiguration(false)

	mwc, err := c.buildDefaultResourceMutatingWebhookConfiguration(context.Background(), cfg, nil)
	require.NoError(t, err)
	for _, w := range mwc.Webhooks {
		require.NotNil(t, w.ClientConfig.Service)
		assert.NotEqual(t, config.MutatingWebhookServicePath, *w.ClientConfig.Service.Path,
			"default mutating webhook configuration must not target the legacy /mutate catch-all: %s", w.Name)
	}

	vwc, err := c.buildDefaultResourceValidatingWebhookConfiguration(context.Background(), cfg, nil)
	require.NoError(t, err)
	for _, w := range vwc.Webhooks {
		require.NotNil(t, w.ClientConfig.Service)
		assert.NotEqual(t, config.ValidatingWebhookServicePath, *w.ClientConfig.Service.Path,
			"default validating webhook configuration must not target the legacy /validate catch-all: %s", w.Name)
	}
}

// legacyShapedWebhookPaths returns the 1.19 catch-all and fine-grained path shapes a
// persisted webhook configuration could still carry under the given base, matching what
// registerLegacyCompatRoutes (pkg/webhooks/server.go) serves for backward compat.
func legacyShapedWebhookPaths(base string) []string {
	return []string{
		base,
		base + "/ignore",
		base + "/fail",
		base + "/ignore" + config.FineGrainedWebhookPath + "/some-policy",
	}
}

func webhookWithPath(name, path string) admissionregistrationv1.ValidatingWebhook {
	return admissionregistrationv1.ValidatingWebhook{
		Name:         name,
		ClientConfig: admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Path: &path}},
	}
}

func mutatingWebhookWithPath(name, path string) admissionregistrationv1.MutatingWebhook {
	return admissionregistrationv1.MutatingWebhook{
		Name:         name,
		ClientConfig: admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Path: &path}},
	}
}

// TestReconcileResourceWebhookConfigurations_PrunesLegacyEntries is the regression for
// step 4: a webhook configuration persisted by 1.19 (or managed externally with
// autoUpdateWebhooks=false) may still carry the removed legacy "/validate" and "/mutate"
// entries. Since the server answers those paths allow-only (step 1a) rather than 404,
// nothing breaks immediately, but the stale entries should still be pruned once the
// reconciler gets a chance to run, so 1.21 can retire the compat routes. Matching is by
// ClientConfig.Service.Path, not webhook name, since operators own names in this mode.
func TestReconcileResourceWebhookConfigurations_PrunesLegacyEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var validatingWebhooks []admissionregistrationv1.ValidatingWebhook
	for _, path := range legacyShapedWebhookPaths(config.ValidatingWebhookServicePath) {
		validatingWebhooks = append(validatingWebhooks, webhookWithPath("legacy-"+path, path))
	}
	validatingWebhooks = append(validatingWebhooks, admissionregistrationv1.ValidatingWebhook{Name: config.GenerationLabelProtectionWebhookName})
	observedVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.ValidatingWebhookConfigurationName},
		Webhooks:   validatingWebhooks,
	}

	var mutatingWebhooks []admissionregistrationv1.MutatingWebhook
	for _, path := range legacyShapedWebhookPaths(config.MutatingWebhookServicePath) {
		mutatingWebhooks = append(mutatingWebhooks, mutatingWebhookWithPath("legacy-"+path, path))
	}
	observedMWC := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.MutatingWebhookConfigurationName},
		Webhooks:   mutatingWebhooks,
	}

	client := kubefake.NewClientset(observedVWC.DeepCopy(), observedMWC.DeepCopy())
	vwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vwcs.Add(observedVWC))
	mwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, mwcs.Add(observedMWC))
	secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, secrets.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ca", Namespace: config.KyvernoNamespace()}, Data: map[string][]byte{corev1.TLSCertKey: []byte("ca")}}))

	c := &controller{
		defaultTimeout: 10, servicePort: 443, caSecretName: "ca", autoUpdateWebhooks: false,
		configuration:     config.NewDefaultConfiguration(false),
		vwcClient:         client.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
		vwcLister:         admissionregistrationv1listers.NewValidatingWebhookConfigurationLister(vwcs),
		mwcClient:         client.AdmissionregistrationV1().MutatingWebhookConfigurations(),
		mwcLister:         admissionregistrationv1listers.NewMutatingWebhookConfigurationLister(mwcs),
		secretLister:      corev1listers.NewSecretLister(secrets),
		clusterroleLister: rbacv1listers.NewClusterRoleLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
	}

	require.NoError(t, c.reconcileResourceValidatingWebhookConfiguration(ctx))
	updatedVWC, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, observedVWC.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, updatedVWC.Webhooks, 1, "only the generation-protection entry should survive")
	assert.Equal(t, config.GenerationLabelProtectionWebhookName, updatedVWC.Webhooks[0].Name)

	require.NoError(t, c.reconcileResourceMutatingWebhookConfiguration(ctx))
	updatedMWC, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, observedMWC.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, updatedMWC.Webhooks, "mutating webhooks have no reserved entry to keep, so all legacy entries are removed")
}

// TestBuildResourceWebhookConfigurations_FoldMatchConditions covers the fold wired into the
// validating and mutating resource builders: a policy with more match conditions than the API
// server allows keeps its own webhook, and the overflowing conditions are conjoined with the
// preceding one. Non-autogen ConfigMap rules keep the webhook single-policy, so the only
// conditions on it are the policy's own.
func TestBuildResourceWebhookConfigurations_FoldMatchConditions(t *testing.T) {
	t.Parallel()
	conditions := conditionsWithExpressions(maxMatchConditionsPerWebhook+1, podConditions())
	matchConstraints := func() *admissionregistrationv1.MatchResources {
		return &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"configmaps"},
					},
				},
			}},
		}
	}
	newController := func(t *testing.T, policyName string, failurePolicy *admissionregistrationv1.FailurePolicyType, conditions []admissionregistrationv1.MatchCondition) *controller {
		return newResourceWebhookTestController(t, kubefake.NewClientset(), cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}),
			[]any{&policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: policyName},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					FailurePolicy:    failurePolicy,
					MatchConstraints: matchConstraints(),
					MatchConditions:  conditions,
				},
			}},
			[]any{&policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: policyName},
				Spec: policiesv1beta1.MutatingPolicySpec{
					FailurePolicy:    failurePolicy,
					MatchConstraints: matchConstraints(),
					MatchConditions:  conditions,
				},
			}},
		)
	}
	assertFolded := func(t *testing.T, actual []admissionregistrationv1.MatchCondition) {
		t.Helper()
		require.Len(t, actual, maxMatchConditionsPerWebhook)
		assert.Equal(t, conditions[0].Name, actual[0].Name)
		assert.Contains(t, actual[0].Expression, conditions[0].Expression)
		assert.Contains(t, actual[0].Expression, conditions[1].Expression)
	}

	validatingConditions := func(cfg *admissionregistrationv1.ValidatingWebhookConfiguration, policyName string) []admissionregistrationv1.MatchCondition {
		for _, webhook := range cfg.Webhooks {
			if strings.Contains(webhook.Name, policyName) {
				return webhook.MatchConditions
			}
		}
		return nil
	}
	mutatingConditions := func(cfg *admissionregistrationv1.MutatingWebhookConfiguration, policyName string) []admissionregistrationv1.MatchCondition {
		for _, webhook := range cfg.Webhooks {
			if strings.Contains(webhook.Name, policyName) {
				return webhook.MatchConditions
			}
		}
		return nil
	}

	ctx := t.Context()
	c := newController(t, "fold-policy", ptr.To(admissionregistrationv1.Fail), conditions)
	vcfg, _, err := c.buildResourceValidatingWebhookConfigurationWithPolicies(ctx, c.configuration, []byte("ca"))
	require.NoError(t, err)
	mcfg, _, err := c.buildResourceMutatingWebhookConfigurationWithPolicies(ctx, c.configuration, []byte("ca"))
	require.NoError(t, err)

	validating := validatingConditions(vcfg, "fold-policy")
	mutating := mutatingConditions(mcfg, "fold-policy")
	require.NotNil(t, validating, "validating configuration must contain the policy webhook")
	require.NotNil(t, mutating, "mutating configuration must contain the policy webhook")
	assertFolded(t, validating)
	assertFolded(t, mutating)

	// The bootstrap exclusion is appended before folding, so even a policy at exactly the
	// API server limit keeps the untouched exclusion in its reserved final slot. An Ignore
	// webhook never receives the exclusion and passes its conditions through unchanged.
	for _, tt := range []struct {
		name          string
		failurePolicy *admissionregistrationv1.FailurePolicyType
	}{
		{name: "fail", failurePolicy: ptr.To(admissionregistrationv1.Fail)},
		{name: "unset"},
		{name: "ignore", failurePolicy: ptr.To(admissionregistrationv1.Ignore)},
	} {
		t.Run("bootstrap-"+tt.name, func(t *testing.T) {
			t.Parallel()
			policyName := "bootstrap-" + tt.name
			source := conditionsWithExpressions(maxMatchConditionsPerWebhook, podConditions())
			bootstrap := newController(t, policyName, tt.failurePolicy, source)
			bootstrap.excludeBootstrapResources = true
			vcfg, _, err := bootstrap.buildResourceValidatingWebhookConfigurationWithPolicies(ctx, bootstrap.configuration, []byte("ca"))
			require.NoError(t, err)
			mcfg, _, err := bootstrap.buildResourceMutatingWebhookConfigurationWithPolicies(ctx, bootstrap.configuration, []byte("ca"))
			require.NoError(t, err)
			for _, actual := range [][]admissionregistrationv1.MatchCondition{
				validatingConditions(vcfg, policyName),
				mutatingConditions(mcfg, policyName),
			} {
				require.NotNil(t, actual, "both builders must contain the policy webhook")
				if tt.failurePolicy != nil && *tt.failurePolicy == admissionregistrationv1.Ignore {
					assert.Equal(t, source, actual)
					continue
				}
				require.Len(t, actual, maxMatchConditionsPerWebhook)
				assert.Equal(t, bootstrapExclusionMatchConditions(true)[0], actual[len(actual)-1])
			}
		})
	}

	// The fold reuses the chunk head's name, so duplicate names in the input can only be
	// caught by the fold's compile check; the builders must surface that error.
	duplicated := conditionsWithExpressions(maxMatchConditionsPerWebhook+1, podConditions())
	duplicated[2].Name = duplicated[0].Name
	dup := newController(t, "fold-duplicate", ptr.To(admissionregistrationv1.Fail), duplicated)
	_, _, err = dup.buildResourceValidatingWebhookConfigurationWithPolicies(ctx, dup.configuration, []byte("ca"))
	require.ErrorContains(t, err, "failed to fold match conditions for webhook")
	_, _, err = dup.buildResourceMutatingWebhookConfigurationWithPolicies(ctx, dup.configuration, []byte("ca"))
	require.ErrorContains(t, err, "failed to fold match conditions for webhook")
}

// TestReconcileResourceWebhookConfigurations_FoldFailurePreservesConfiguration is the
// reconciliation regression for an invalid match condition fold: both resource reconcilers
// must abort on the builder error before writing anything, leaving the persisted
// configuration intact, so a corrected policy recovers on the next reconcile and publishes
// the folded conditions.
func TestReconcileResourceWebhookConfigurations_FoldFailurePreservesConfiguration(t *testing.T) {
	t.Parallel()
	const policyName = "fold-policy"
	valid := conditionsWithExpressions(maxMatchConditionsPerWebhook+1, podConditions())
	invalid := conditionsWithExpressions(maxMatchConditionsPerWebhook+1, podConditions())
	// The fold reuses the chunk head's name, so duplicate names only surface once the
	// fold compiles its result.
	invalid[2].Name = invalid[0].Name

	for _, tt := range []struct {
		name     string
		mutating bool
	}{
		{name: "validating"},
		{name: "mutating", mutating: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			var stored runtime.Object
			if tt.mutating {
				stored = &admissionregistrationv1.MutatingWebhookConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: config.MutatingWebhookConfigurationName},
					Webhooks:   []admissionregistrationv1.MutatingWebhook{mutatingWebhookWithPath("user-managed", "/some/unrelated/path")},
				}
			} else {
				stored = &admissionregistrationv1.ValidatingWebhookConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: config.ValidatingWebhookConfigurationName},
					Webhooks:   []admissionregistrationv1.ValidatingWebhook{webhookWithPath("user-managed", "/some/unrelated/path")},
				}
			}
			client := kubefake.NewClientset(stored.DeepCopyObject())
			webhooks := newTestIndexer(t, stored.DeepCopyObject())

			matchConstraints := func() *admissionregistrationv1.MatchResources {
				return &admissionregistrationv1.MatchResources{
					ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					}},
				}
			}
			reconcile := func(t *testing.T, conditions []admissionregistrationv1.MatchCondition) error {
				c := newResourceWebhookTestController(t, client, webhooks,
					[]any{&policiesv1beta1.ValidatingPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: policyName},
						Spec: policiesv1beta1.ValidatingPolicySpec{
							FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
							MatchConstraints: matchConstraints(),
							MatchConditions:  conditions,
						},
					}},
					[]any{&policiesv1beta1.MutatingPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: policyName},
						Spec: policiesv1beta1.MutatingPolicySpec{
							FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
							MatchConstraints: matchConstraints(),
							MatchConditions:  conditions,
						},
					}},
				)
				if tt.mutating {
					return c.reconcileResourceMutatingWebhookConfiguration(ctx)
				}
				return c.reconcileResourceValidatingWebhookConfiguration(ctx)
			}

			client.ClearActions()
			err := reconcile(t, invalid)
			require.ErrorContains(t, err, "failed to fold match conditions for webhook")
			assert.Empty(t, client.Actions(), "a failed fold must not create or update the webhook configuration")
			if tt.mutating {
				current, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, config.MutatingWebhookConfigurationName, metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, stored, current, "a failed fold must leave the stored configuration unchanged")
			} else {
				current, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, config.ValidatingWebhookConfigurationName, metav1.GetOptions{})
				require.NoError(t, err)
				assert.Equal(t, stored, current, "a failed fold must leave the stored configuration unchanged")
			}

			// Correcting the policy lets the next reconcile publish the folded configuration.
			client.ClearActions()
			require.NoError(t, reconcile(t, valid))
			actions := client.Actions()
			require.Len(t, actions, 1)
			require.Equal(t, "update", actions[0].GetVerb())
			var conditions []admissionregistrationv1.MatchCondition
			switch obj := actions[0].(clienttesting.UpdateAction).GetObject().(type) {
			case *admissionregistrationv1.ValidatingWebhookConfiguration:
				for _, webhook := range obj.Webhooks {
					if strings.Contains(webhook.Name, policyName) {
						conditions = webhook.MatchConditions
					}
				}
			case *admissionregistrationv1.MutatingWebhookConfiguration:
				for _, webhook := range obj.Webhooks {
					if strings.Contains(webhook.Name, policyName) {
						conditions = webhook.MatchConditions
					}
				}
			}
			require.Len(t, conditions, maxMatchConditionsPerWebhook, "the corrected policy must publish the folded conditions")
			assert.Equal(t, valid[0].Name, conditions[0].Name)
			assert.Contains(t, conditions[0].Expression, valid[0].Expression)
			assert.Contains(t, conditions[0].Expression, valid[1].Expression)
		})
	}
}

// TestReconcileResourceWebhookConfigurations_NoChurnWithoutLegacyEntries is the no-churn
// control for the prune above: a configuration that has nothing to prune must not trigger
// an Update call at all.
func TestReconcileResourceWebhookConfigurations_NoChurnWithoutLegacyEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	observedVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.ValidatingWebhookConfigurationName},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{Name: config.GenerationLabelProtectionWebhookName},
		},
	}
	observedMWC := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.MutatingWebhookConfigurationName},
		Webhooks: []admissionregistrationv1.MutatingWebhook{
			mutatingWebhookWithPath("user-managed", "/some/unrelated/path"),
		},
	}

	client := kubefake.NewClientset(observedVWC.DeepCopy(), observedMWC.DeepCopy())
	vwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vwcs.Add(observedVWC))
	mwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, mwcs.Add(observedMWC))
	secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, secrets.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ca", Namespace: config.KyvernoNamespace()}, Data: map[string][]byte{corev1.TLSCertKey: []byte("ca")}}))

	c := &controller{
		defaultTimeout: 10, servicePort: 443, caSecretName: "ca", autoUpdateWebhooks: false,
		configuration:     config.NewDefaultConfiguration(false),
		vwcClient:         client.AdmissionregistrationV1().ValidatingWebhookConfigurations(),
		vwcLister:         admissionregistrationv1listers.NewValidatingWebhookConfigurationLister(vwcs),
		mwcClient:         client.AdmissionregistrationV1().MutatingWebhookConfigurations(),
		mwcLister:         admissionregistrationv1listers.NewMutatingWebhookConfigurationLister(mwcs),
		secretLister:      corev1listers.NewSecretLister(secrets),
		clusterroleLister: rbacv1listers.NewClusterRoleLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
	}

	// First reconcile populates the generation-protection entry's full content
	// (the bare stub above isn't byte-for-byte what the builder produces). Once the
	// lister reflects that, a second reconcile should write nothing further: that's
	// the actual no-churn assertion for the legacy-prune path, since there's no
	// legacy entry here to begin with.
	require.NoError(t, c.reconcileResourceValidatingWebhookConfiguration(ctx))
	require.NoError(t, c.reconcileResourceMutatingWebhookConfiguration(ctx))
	refreshedVWC, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, observedVWC.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, vwcs.Update(refreshedVWC))
	refreshedMWC, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, observedMWC.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, mwcs.Update(refreshedMWC))

	client.ClearActions()
	require.NoError(t, c.reconcileResourceValidatingWebhookConfiguration(ctx))
	require.NoError(t, c.reconcileResourceMutatingWebhookConfiguration(ctx))
	for _, action := range client.Actions() {
		assert.NotEqual(t, "update", action.GetVerb(), "a configuration with nothing to prune must not be written back")
	}
}

// TestReconcileResourceMutatingWebhookConfiguration_NoChurnWhenAlreadyEmpty is the regression for
// the empty-config no-op-update bug: an already-pruned (or never-populated) mutating webhook
// configuration has Webhooks == nil on the wire (omitempty), but pruneLegacyMutatingWebhooks used
// to always allocate and return a non-nil empty slice, so reflect.DeepEqual in controllerutils.Update
// never matched and every reconcile wrote the same empty list back to the API server.
func TestReconcileResourceMutatingWebhookConfiguration_NoChurnWhenAlreadyEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	observedMWC := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: config.MutatingWebhookConfigurationName},
		Webhooks:   nil,
	}
	client := kubefake.NewClientset(observedMWC.DeepCopy())
	mwcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, mwcs.Add(observedMWC))
	secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, secrets.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ca", Namespace: config.KyvernoNamespace()}, Data: map[string][]byte{corev1.TLSCertKey: []byte("ca")}}))

	c := &controller{
		defaultTimeout: 10, servicePort: 443, caSecretName: "ca", autoUpdateWebhooks: false,
		configuration:     config.NewDefaultConfiguration(false),
		mwcClient:         client.AdmissionregistrationV1().MutatingWebhookConfigurations(),
		mwcLister:         admissionregistrationv1listers.NewMutatingWebhookConfigurationLister(mwcs),
		secretLister:      corev1listers.NewSecretLister(secrets),
		clusterroleLister: rbacv1listers.NewClusterRoleLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
	}

	client.ClearActions()
	require.NoError(t, c.reconcileResourceMutatingWebhookConfiguration(ctx))
	for _, action := range client.Actions() {
		assert.NotEqual(t, "update", action.GetVerb(), "an already-empty mutating webhook configuration must not be rewritten every reconcile")
	}
}

// TestPruneLegacyWebhooks_PreservesIdentityWhenNothingMatches is a direct regression for the
// no-op-update bug: pruning must return the input unchanged, nil included, when nothing matches,
// rather than allocating a new (possibly non-nil) slice that would compare unequal to nil under
// reflect.DeepEqual.
func TestPruneLegacyWebhooks_PreservesIdentityWhenNothingMatches(t *testing.T) {
	t.Parallel()
	assert.Nil(t, pruneLegacyWebhooks(nil, config.ValidatingWebhookServicePath))
	assert.Nil(t, pruneLegacyMutatingWebhooks(nil, config.MutatingWebhookServicePath))

	unrelated := []admissionregistrationv1.ValidatingWebhook{{Name: "user-managed"}}
	assert.Same(t, &unrelated[0], &pruneLegacyWebhooks(unrelated, config.ValidatingWebhookServicePath)[0],
		"must return the same backing array when nothing is pruned")

	// The legacy entry sits first, so a naive "copy once we've seen the first match" accumulator
	// (the actual bug) can mistake "no entries copied yet" for "nothing removed yet" and silently
	// resurrect the first removed entry.
	withLeadingLegacy := []admissionregistrationv1.ValidatingWebhook{
		webhookWithPath("legacy", config.ValidatingWebhookServicePath),
		{Name: "user-managed"},
	}
	pruned := pruneLegacyWebhooks(withLeadingLegacy, config.ValidatingWebhookServicePath)
	require.Len(t, pruned, 1)
	assert.Equal(t, "user-managed", pruned[0].Name)
}
