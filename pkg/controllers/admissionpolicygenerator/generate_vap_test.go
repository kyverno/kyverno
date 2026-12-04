package admissionpolicygenerator

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

type fakeVAPToggle struct {
	toggle.Toggles
	generateValidatingAdmissionPolicy bool
}

func (f fakeVAPToggle) GenerateValidatingAdmissionPolicy() bool {
	return f.generateValidatingAdmissionPolicy
}

// permissiveAuthChecker allows managing native admission policies and bindings.
type permissiveAuthChecker struct{}

func (permissiveAuthChecker) Check(ctx context.Context, group, version, resource, subresource, namespace, name, verb string) (*checker.AuthResult, error) {
	return &checker.AuthResult{Allowed: true}, nil
}

// newVAPTestController builds a controller backed by fake clientsets. Any existing
// ValidatingAdmissionPolicy or ValidatingAdmissionPolicyBinding passed in is served both by the
// fake clientset and by the lister, which the controller reads first.
func newVAPTestController(t *testing.T, vpol *policiesv1beta1.ValidatingPolicy, existingKubeObjects ...runtime.Object) (*controller, *kubefake.Clientset, *versionedfake.Clientset) {
	t.Helper()
	kubeClient := kubefake.NewSimpleClientset(existingKubeObjects...)
	var vpolObjects []runtime.Object
	if vpol != nil {
		vpolObjects = append(vpolObjects, vpol)
	}
	kyvernoClient := versionedfake.NewSimpleClientset(vpolObjects...)
	celpolexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, obj := range existingKubeObjects {
		switch o := obj.(type) {
		case *admissionregistrationv1.ValidatingAdmissionPolicy:
			require.NoError(t, vapIndexer.Add(o.DeepCopy()))
		case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
			require.NoError(t, vapBindingIndexer.Add(o.DeepCopy()))
		}
	}
	vpolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if vpol != nil {
		require.NoError(t, vpolIndexer.Add(vpol))
	}
	c := &controller{
		client:           kubeClient,
		kyvernoClient:    kyvernoClient,
		discoveryClient:  dclient.NewEmptyFakeClient().Discovery(),
		eventGen:         event.NewFake(),
		checker:          permissiveAuthChecker{},
		vpolLister:       policiesv1beta1listers.NewValidatingPolicyLister(vpolIndexer),
		celpolexLister:   policiesv1beta1listers.NewPolicyExceptionLister(celpolexIndexer),
		vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
		vapbindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
	}
	return c, kubeClient, kyvernoClient
}

// disallowPrivilegeEscalationVpol is a pods-only ValidatingPolicy with pod-controller autogen
// and VAP generation enabled.
func disallowPrivilegeEscalationVpol(statusAutogenConfigs map[string]policiesv1beta1.ValidatingPolicyAutogen) *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "disallow-privilege-escalation",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Controllers: []string{"deployments", "cronjobs"},
				},
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{
					Enabled: ptr.To(true),
				},
			},
			ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
							},
						},
					},
				},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{
					Name:       "check-prod-label",
					Expression: `has(object.metadata.labels) && has(object.metadata.labels.prod) && object.metadata.labels.prod == 'true'`,
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: `object.spec.containers.all(container, has(container.securityContext) && has(container.securityContext.allowPrivilegeEscalation) && container.securityContext.allowPrivilegeEscalation == false)`,
					Message:    "Privilege escalation is disallowed. The field spec.containers[*].securityContext.allowPrivilegeEscalation must be set to `false`.",
				},
			},
		},
		Status: policiesv1beta1.ValidatingPolicyStatus{
			Autogen: policiesv1beta1.ValidatingPolicyAutogenStatus{
				Configs: statusAutogenConfigs,
			},
		},
	}
}

// TestHandleVAPGeneration_PodControllerAutogen checks that no ValidatingAdmissionPolicy is
// generated for a policy with pod-controller autogen, including right after the policy is
// created, before the policystatus controller has written status.autogen.
func TestHandleVAPGeneration_PodControllerAutogen(t *testing.T) {
	tests := []struct {
		name           string
		statusConfigs  map[string]policiesv1beta1.ValidatingPolicyAutogen
		disableAutogen bool
		wantGenerated  bool
	}{{
		name: "autogen in the spec, status.autogen not written yet",
	}, {
		name:          "autogen in the spec and in status.autogen",
		statusConfigs: map[string]policiesv1beta1.ValidatingPolicyAutogen{"deployments": {}},
	}, {
		// autogen is on by default for pod-shaped policies, so an empty controllers list turns it off
		name:           "autogen turned off",
		disableAutogen: true,
		wantGenerated:  true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(tt.statusConfigs)
			if tt.disableAutogen {
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
			}
			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)

			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

			_, vapErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-disallow-privilege-escalation", metav1.GetOptions{})
			_, bindingErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, "vpol-disallow-privilege-escalation-binding", metav1.GetOptions{})
			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "disallow-privilege-escalation", metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantGenerated {
				assert.NoError(t, vapErr, "a ValidatingAdmissionPolicy is expected")
				assert.NoError(t, bindingErr, "a ValidatingAdmissionPolicyBinding is expected")
			} else {
				assert.True(t, apierrors.IsNotFound(vapErr), "no ValidatingAdmissionPolicy expected: got err=%v", vapErr)
				assert.True(t, apierrors.IsNotFound(bindingErr), "no ValidatingAdmissionPolicyBinding expected: got err=%v", bindingErr)
			}
			assert.Equal(t, tt.wantGenerated, updated.Status.Generated)
		})
	}
}

// TestReconcile_ValidatingPolicy_PerPolicyVAPGeneration verifies that when the global
// --generateValidatingAdmissionPolicy toggle is disabled, ValidatingPolicy resources
// that explicitly enable VAP generation via their spec are still reconciled and have their native
// ValidatingAdmissionPolicy and binding generated, while disabled policies clean up stale VAPs.
func TestReconcile_ValidatingPolicy_PerPolicyVAPGeneration(t *testing.T) {
	tests := []struct {
		name          string
		vapGenEnabled bool
		existingVAP   bool
		wantGenerated bool
	}{{
		name:          "per-policy VAP generation disabled",
		vapGenEnabled: false,
		wantGenerated: false,
	}, {
		name:          "per-policy VAP generation enabled while global toggle is disabled",
		vapGenEnabled: true,
		wantGenerated: true,
	}, {
		name:          "cleanup stale VAP when per-policy VAP generation disabled while global toggle is disabled",
		vapGenEnabled: false,
		existingVAP:   true,
		wantGenerated: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := toggle.NewContext(context.Background(), fakeVAPToggle{
				Toggles:                           toggle.FromContext(context.Background()),
				generateValidatingAdmissionPolicy: false,
			})
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
			vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(tt.vapGenEnabled)

			var existingKubeObjects []runtime.Object
			if tt.existingVAP {
				vpol.Status.Generated = true
				existingKubeObjects = append(existingKubeObjects,
					&admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + vpol.Name},
					},
					&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + vpol.Name + "-binding"},
					},
				)
			}

			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, existingKubeObjects...)

			require.NoError(t, c.reconcile(ctx, logr.Discard(), "ValidatingPolicy/"+vpol.Name, "", vpol.Name))

			_, vapErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-disallow-privilege-escalation", metav1.GetOptions{})
			_, bindingErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, "vpol-disallow-privilege-escalation-binding", metav1.GetOptions{})
			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "disallow-privilege-escalation", metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantGenerated {
				assert.NoError(t, vapErr, "a ValidatingAdmissionPolicy is expected")
				assert.NoError(t, bindingErr, "a ValidatingAdmissionPolicyBinding is expected")
				assert.True(t, updated.Status.Generated)
			} else {
				assert.True(t, apierrors.IsNotFound(vapErr), "no ValidatingAdmissionPolicy expected: got err=%v", vapErr)
				assert.True(t, apierrors.IsNotFound(bindingErr), "no ValidatingAdmissionPolicyBinding expected: got err=%v", bindingErr)
				assert.False(t, updated.Status.Generated)
			}
		})
	}
}

// TestReconcile_ValidatingPolicy_VAPListersUnavailable verifies that when VAP listers are unavailable
// (e.g. cluster does not support the VAP API), reconcile does not retry or fail.
func TestReconcile_ValidatingPolicy_VAPListersUnavailable(t *testing.T) {
	tests := []struct {
		name          string
		vapGenEnabled bool
		wantMessage   string
	}{{
		name:          "VAP generation disabled and VAP listers unavailable",
		vapGenEnabled: false,
	}, {
		name:          "VAP generation enabled and VAP listers unavailable",
		vapGenEnabled: true,
		wantMessage:   "skip generating ValidatingAdmissionPolicy: requested but no ValidatingAdmissionPolicy API/informers are available.",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := toggle.NewContext(context.Background(), fakeVAPToggle{
				Toggles:                           toggle.FromContext(context.Background()),
				generateValidatingAdmissionPolicy: false,
			})
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
			vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(tt.vapGenEnabled)

			c, _, kyvernoClient := newVAPTestController(t, vpol)
			c.vapLister = nil
			c.vapbindingLister = nil

			require.NoError(t, c.reconcile(ctx, logr.Discard(), "ValidatingPolicy/"+vpol.Name, "", vpol.Name))

			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
			if tt.wantMessage != "" {
				assert.Equal(t, tt.wantMessage, updated.Status.GetConditionStatus().Message)
			}
		})
	}
}

// TestHandleVAPGeneration_ClearsStaleReadyUntilVAPObserved verifies that when a ValidatingPolicy
// previously marked ready by Kyverno's own webhook transitions to generated=true before the API
// server has observed the generated ValidatingAdmissionPolicy (observedGeneration=0), the status
// update atomically clears ready=false and WebhookConfigured=False so clients never observe
// generated=true with ready=true before native enforcement is active.
func TestHandleVAPGeneration_ClearsStaleReadyUntilVAPObserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
	vpol.Status.ConditionStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, "Webhook configured.")
	vpol.Status.ConditionStatus.Ready = ptr.To(true)

	c, _, kyvernoClient := newVAPTestController(t, vpol)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updated.Status.Generated)
	assert.False(t, updated.Status.ConditionStatus.IsReady(), "ready must be false until the API server observes the generated VAP")

	var webhookCond *metav1.Condition
	for i := range updated.Status.ConditionStatus.Conditions {
		if updated.Status.ConditionStatus.Conditions[i].Type == string(policiesv1beta1.PolicyConditionTypeWebhookConfigured) {
			webhookCond = &updated.Status.ConditionStatus.Conditions[i]
			break
		}
	}
	require.NotNil(t, webhookCond)
	assert.Equal(t, metav1.ConditionFalse, webhookCond.Status)

	// Simulate an already-observed VAP with a type-checking warning on a no-op reconcile,
	// verifying that ready=true and the type-checking warning are preserved.
	readyVPol := updated.DeepCopy()
	readyVPol.Status.ConditionStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, admissionpolicy.VAPEnforcedMessage)
	readyVPol.Status.ConditionStatus.Ready = ptr.To(true)

	observedVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-" + vpol.Name,
			ResourceVersion: "2",
			Generation:      1,
		},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
			ObservedGeneration: 1,
			TypeChecking: &admissionregistrationv1.TypeChecking{
				ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
					{FieldRef: "spec.validations[0].expression", Warning: "sample warning"},
				},
			},
		},
	}
	buildCopy := *readyVPol
	failurePolicy := readyVPol.GetFailurePolicy(false)
	buildCopy.Spec.FailurePolicy = &failurePolicy
	require.NoError(t, admissionpolicy.BuildValidatingAdmissionPolicy(
		dclient.NewEmptyFakeClient().Discovery(),
		observedVAP,
		engineapi.NewValidatingPolicy(&buildCopy),
		nil,
	))

	observedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-" + vpol.Name + "-binding",
			ResourceVersion: "2",
		},
	}
	require.NoError(t, admissionpolicy.BuildValidatingAdmissionPolicyBinding(observedBinding, engineapi.NewValidatingPolicy(readyVPol)))

	cNoop, _, kyvernoNoop := newVAPTestController(t, readyVPol, observedVAP, observedBinding)
	require.NoError(t, cNoop.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(readyVPol)))
	afterNoop, err := kyvernoNoop.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, afterNoop.Status.ConditionStatus.IsReady())
	assert.Equal(t, "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: sample warning", afterNoop.Status.ConditionStatus.Message)

	// Now mutate the ValidatingPolicy spec so the generated VAP spec is updated, and verify
	// ready is cleared until the API server observes the updated VAP generation.
	specChangedVPol := afterNoop.DeepCopy()
	specChangedVPol.Spec.MatchConditions = append(specChangedVPol.Spec.MatchConditions, admissionregistrationv1.MatchCondition{
		Name:       "extra-condition",
		Expression: "true",
	})
	cSpecChange, _, kyvernoSpecChange := newVAPTestController(t, specChangedVPol, observedVAP, observedBinding)
	require.NoError(t, cSpecChange.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(specChangedVPol)))
	afterSpecChange, err := kyvernoSpecChange.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, afterSpecChange.Status.ConditionStatus.IsReady(), "ready must be cleared when generated VAP spec changes until re-observed")
	assert.Empty(t, afterSpecChange.Status.ConditionStatus.Message)

	// Also verify the reverse transition (generated=true -> generated=false) clears stale VAP readiness
	// AND invalidates any stale webhook StateRecorder entry until the webhook controller re-records it.
	recorder := webhook.NewStateRecorder(nil)
	recorderKey := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
	recorder.Record(recorderKey)

	updated.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)
	updated.Status.ConditionStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, "Admission is enforced by the generated ValidatingAdmissionPolicy.")
	updated.Status.ConditionStatus.Ready = ptr.To(true)
	c2, _, kyvernoClient2 := newVAPTestController(t, updated)
	c2.stateRecorder = recorder
	require.NoError(t, c2.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(updated)))

	reverted, err := kyvernoClient2.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, reverted.Status.Generated)
	assert.False(t, reverted.Status.ConditionStatus.IsReady(), "ready must be cleared when deleting generated VAP before webhook re-registers")
	recReady, recOK := recorder.Ready(recorderKey)
	assert.True(t, recOK)
	assert.False(t, recReady, "webhook StateRecorder entry must be invalidated during handoff back to Kyverno webhook")
}

func TestHandleVAPGeneration_BindingFailureAfterVAPUpdateClearsReady(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newFixtures := func(t *testing.T) (*policiesv1beta1.ValidatingPolicy, *admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
		t.Helper()
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
		vpol.Status.Generated = true
		vpol.Status.ConditionStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypeWebhookConfigured, metav1.ConditionTrue, admissionpolicy.VAPEnforcedMessage)
		vpol.Status.ConditionStatus.Ready = ptr.To(true)
		vpol.Status.ConditionStatus.Message = "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: existing warning"

		observedVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				ResourceVersion: "2",
				Generation:      1,
			},
			Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
				ObservedGeneration: 1,
				TypeChecking: &admissionregistrationv1.TypeChecking{
					ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
						{FieldRef: "spec.validations[0].expression", Warning: "existing warning"},
					},
				},
			},
		}
		buildCopy := *vpol
		failurePolicy := vpol.GetFailurePolicy(false)
		buildCopy.Spec.FailurePolicy = &failurePolicy
		require.NoError(t, admissionpolicy.BuildValidatingAdmissionPolicy(
			dclient.NewEmptyFakeClient().Discovery(),
			observedVAP,
			engineapi.NewValidatingPolicy(&buildCopy),
			nil,
		))

		observedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name + "-binding",
				ResourceVersion: "2",
			},
		}
		require.NoError(t, admissionpolicy.BuildValidatingAdmissionPolicyBinding(observedBinding, engineapi.NewValidatingPolicy(vpol)))
		return vpol, observedVAP, observedBinding
	}

	t.Run("VAP spec update + binding failure clears ready before VAP write and clears stale warnings", func(t *testing.T) {
		t.Parallel()
		vpol, observedVAP, observedBinding := newFixtures(t)
		specChanged := vpol.DeepCopy()
		specChanged.Spec.MatchConditions = append(specChanged.Spec.MatchConditions, admissionregistrationv1.MatchCondition{
			Name:       "extra-condition",
			Expression: "true",
		})
		specChanged.Spec.ValidationAction = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}

		c, kubeClient, kyvernoClient := newVAPTestController(t, specChanged, observedVAP, observedBinding)
		var vapUpdateCalled bool
		var readyWhenVAPUpdated bool
		kubeClient.PrependReactor("update", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			vapUpdateCalled = true
			cur, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			readyWhenVAPUpdated = cur.Status.ConditionStatus.IsReady()
			return false, nil, nil
		})
		kubeClient.PrependReactor("update", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(errors.New("simulated binding update failure"))
		})

		err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(specChanged))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "simulated binding update failure")
		require.True(t, vapUpdateCalled, "expected ValidatingAdmissionPolicy update reactor to run")
		assert.False(t, readyWhenVAPUpdated, "readiness must be cleared before updating the live VAP in the API server")

		afterErr, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.True(t, afterErr.Status.Generated)
		assert.False(t, afterErr.Status.ConditionStatus.IsReady(), "ready must remain false when binding write fails")
		assert.Empty(t, afterErr.Status.ConditionStatus.Message, "stale warnings must be cleared when VAP spec changed")
	})

	t.Run("binding failure + status conflict retains both errors", func(t *testing.T) {
		t.Parallel()
		vpol, observedVAP, observedBinding := newFixtures(t)
		specChanged := vpol.DeepCopy()
		specChanged.Spec.MatchConditions = append(specChanged.Spec.MatchConditions, admissionregistrationv1.MatchCondition{
			Name:       "extra-condition",
			Expression: "true",
		})
		specChanged.Spec.ValidationAction = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}

		c, kubeClient, kyvernoClient := newVAPTestController(t, specChanged, observedVAP, observedBinding)
		bindingFailed := false
		kubeClient.PrependReactor("update", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			bindingFailed = true
			return true, nil, apierrors.NewInternalError(errors.New("simulated binding update failure"))
		})
		kyvernoClient.PrependReactor("update", "validatingpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "status" && bindingFailed {
				return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), vpol.Name, errors.New("status conflict"))
			}
			return false, nil, nil
		})

		err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(specChanged))
		require.Error(t, err)
		assert.ErrorContains(t, err, "simulated binding update failure")
		assert.True(t, apierrors.IsConflict(err), "returned error must retain the status conflict alongside the binding failure")
	})

	t.Run("binding-only failure on unchanged observed VAP preserves existing warnings", func(t *testing.T) {
		t.Parallel()
		vpol, observedVAP, observedBinding := newFixtures(t)
		bindingOnlyChanged := vpol.DeepCopy()
		bindingOnlyChanged.Spec.ValidationAction = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}

		c, kubeClient, kyvernoClient := newVAPTestController(t, bindingOnlyChanged, observedVAP, observedBinding)
		kubeClient.PrependReactor("update", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(errors.New("simulated binding update failure"))
		})

		err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(bindingOnlyChanged))
		require.Error(t, err)
		assert.ErrorContains(t, err, "simulated binding update failure")

		afterErr, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.False(t, afterErr.Status.ConditionStatus.IsReady())
		assert.Equal(t, "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: existing warning", afterErr.Status.ConditionStatus.Message)
	})

	t.Run("binding-only spec update keeps ready false until observed and preserves warnings", func(t *testing.T) {
		t.Parallel()
		vpol, observedVAP, observedBinding := newFixtures(t)
		bindingOnlyChanged := vpol.DeepCopy()
		bindingOnlyChanged.Spec.ValidationAction = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}

		c, kubeClient, kyvernoClient := newVAPTestController(t, bindingOnlyChanged, observedVAP, observedBinding)
		var bindingUpdateCalled bool
		var readyWhenBindingUpdated bool
		kubeClient.PrependReactor("update", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			bindingUpdateCalled = true
			cur, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			readyWhenBindingUpdated = cur.Status.ConditionStatus.IsReady()
			return false, nil, nil
		})

		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(bindingOnlyChanged)))
		require.True(t, bindingUpdateCalled, "expected ValidatingAdmissionPolicyBinding update reactor to run")
		assert.False(t, readyWhenBindingUpdated, "readiness must be cleared before updating the live binding")

		afterUpdate, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.False(t, afterUpdate.Status.ConditionStatus.IsReady(), "ready must remain false until policystatus observes the updated binding")
		assert.Equal(t, "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: existing warning", afterUpdate.Status.ConditionStatus.Message)
	})

	t.Run("deleting generated VAP clears ready before deleting live VAP", func(t *testing.T) {
		t.Parallel()
		vpol, observedVAP, observedBinding := newFixtures(t)
		disabled := vpol.DeepCopy()
		disabled.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)

		c, kubeClient, kyvernoClient := newVAPTestController(t, disabled, observedVAP, observedBinding)
		var vapDeleteCalled bool
		var readyWhenVAPDeleted bool
		kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			vapDeleteCalled = true
			cur, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			readyWhenVAPDeleted = cur.Status.ConditionStatus.IsReady()
			return false, nil, nil
		})

		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(disabled)))
		require.True(t, vapDeleteCalled, "expected ValidatingAdmissionPolicy delete reactor to run")
		assert.False(t, readyWhenVAPDeleted, "readiness must be cleared before deleting the live VAP")

		reverted, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.False(t, reverted.Status.Generated)
		assert.False(t, reverted.Status.ConditionStatus.IsReady())
	})
}
