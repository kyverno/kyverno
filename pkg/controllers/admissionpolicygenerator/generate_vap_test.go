package admissionpolicygenerator

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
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

// TestHandleVAPGeneration_PodControllerAutogen checks that ValidatingAdmissionPolicies
// (both the base policy and pod-controller autogen variants) are generated when pod-controller
// autogen is enabled, including right after the policy is created before status.autogen is written.
func TestHandleVAPGeneration_PodControllerAutogen(t *testing.T) {
	tests := []struct {
		name           string
		statusConfigs  map[string]policiesv1beta1.ValidatingPolicyAutogen
		disableAutogen bool
		wantAutogenVAP bool
	}{{
		name:           "autogen in the spec, status.autogen not written yet",
		wantAutogenVAP: true,
	}, {
		name:           "autogen in the spec and in status.autogen",
		statusConfigs:  map[string]policiesv1beta1.ValidatingPolicyAutogen{"deployments": {}},
		wantAutogenVAP: true,
	}, {
		// autogen is on by default for pod-shaped policies, so an empty controllers list turns it off
		name:           "autogen turned off",
		disableAutogen: true,
		wantAutogenVAP: false,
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
			assert.NoError(t, vapErr, "a base ValidatingAdmissionPolicy is expected")
			assert.NoError(t, bindingErr, "a base ValidatingAdmissionPolicyBinding is expected")
			assert.True(t, updated.Status.Generated)

			vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			if tt.wantAutogenVAP {
				assert.Len(t, vaps.Items, 3, "expected base VAP plus defaults and cronjobs autogen VAPs")
			} else {
				assert.Len(t, vaps.Items, 1, "expected only the base VAP when autogen is disabled")
			}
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
				vpol.UID = types.UID("vpol-per-policy-uid")
				vpol.Status.Generated = true
				existingKubeObjects = append(existingKubeObjects,
					&admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "vpol-" + vpol.Name,
							UID:             types.UID("existing-vap-uid"),
							OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
						},
					},
					&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "vpol-" + vpol.Name + "-binding",
							UID:             types.UID("existing-binding-uid"),
							OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
						},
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
		name             string
		vapGenEnabled    bool
		initialGenerated bool
		wantMessage      string
	}{{
		name:          "VAP generation disabled and VAP listers unavailable",
		vapGenEnabled: false,
	}, {
		name:          "VAP generation enabled and VAP listers unavailable",
		vapGenEnabled: true,
		wantMessage:   "skip generating ValidatingAdmissionPolicy: requested but no ValidatingAdmissionPolicy API/informers are available.",
	}, {
		name:             "VAP generation disabled with stale Generated=true and VAP listers unavailable",
		vapGenEnabled:    false,
		initialGenerated: true,
		wantMessage:      "skip generating ValidatingAdmissionPolicy: requested but no ValidatingAdmissionPolicy API/informers are available.",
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
			vpol.Status.Generated = tt.initialGenerated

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

// TestHandleVAPGeneration_NoSpuriousUpdateOnServerDefaultedVAP verifies that an unchanged
// ValidatingPolicy whose generated ValidatingAdmissionPolicy and binding in the informer cache
// carry API-server defaults (matchPolicy, namespaceSelector, objectSelector, rule scope,
// failurePolicy) produces zero API Update or UpdateStatus calls on reconciliation.
func TestHandleVAPGeneration_NoSpuriousUpdateOnServerDefaultedVAP(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = "vpol-uid-1"
	vpol.Generation = 3
	vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
	vpol.Status.Generated = true
	vpol.Status.ConditionStatus.SetReadyByCondition(
		policiesv1beta1.PolicyConditionTypeWebhookConfigured,
		metav1.ConditionTrue,
		admissionpolicy.VAPEnforcedMessage,
	)
	vpol.Status.ConditionStatus.Ready = ptr.To(true)
	vpol.Status.ConditionStatus.Message = admissionpolicy.TypeCheckingWarningsPrefix + "spec.validations[0].expression: sample warning"

	// Simulate the exact object stored by the Kubernetes API server (with all API-server defaults
	// filled in, while the source ValidatingPolicy leaves matchPolicy, selectors, rule scope, and
	// failurePolicy nil).
	serverDefaultedVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            admissionpolicy.GeneratedValidatingAdmissionPolicyName(vpol.Name),
			ResourceVersion: "10",
			Generation:      1,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "kyverno",
			},
			Annotations: map[string]string{
				admissionpolicy.AnnotationPolicyGeneration: "3",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: policiesv1beta1.GroupVersion.String(),
				Kind:       admissionpolicy.ValidatingPolicyKind,
				Name:       vpol.Name,
				UID:        vpol.UID,
			}},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				MatchPolicy:       ptr.To(admissionregistrationv1.Equivalent),
				NamespaceSelector: &metav1.LabelSelector{},
				ObjectSelector:    &metav1.LabelSelector{},
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
							Scope:       ptr.To(admissionregistrationv1.AllScopes),
						},
					},
				}},
			},
			MatchConditions: vpol.Spec.MatchConditions,
			Validations:     vpol.Spec.Validations,
		},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
			ObservedGeneration: 1,
		},
	}

	serverDefaultedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            admissionpolicy.GeneratedValidatingAdmissionPolicyBindingName(vpol.Name),
			ResourceVersion: "10",
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "kyverno",
			},
			Annotations: map[string]string{
				admissionpolicy.AnnotationPolicyGeneration: "3",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: policiesv1beta1.GroupVersion.String(),
				Kind:       admissionpolicy.ValidatingPolicyKind,
				Name:       vpol.Name,
				UID:        vpol.UID,
			}},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        admissionpolicy.GeneratedValidatingAdmissionPolicyName(vpol.Name),
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, serverDefaultedVAP, serverDefaultedBinding)
	kubeClient.ClearActions()
	kyvernoClient.ClearActions()

	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "create" || action.GetVerb() == "update" || action.GetVerb() == "delete" {
			t.Fatalf("unexpected mutating kubeClient action on server-defaulted VAP/binding: %#v", action)
		}
	}
	assert.Empty(t, statusUpdates(kyvernoClient.Actions()), "generator must not issue redundant status updates or clobber policystatus fields")

	stored, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, stored.Status.ConditionStatus.IsReady())
	assert.Equal(t, vpol.Status.ConditionStatus.Message, stored.Status.ConditionStatus.Message)

	t.Run("active autogen controller with server-defaulted autogen VAP and binding", func(t *testing.T) {
		t.Parallel()
		autogenVPol := vpol.DeepCopy()
		autogenVPol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments"}

		canGen, _, autogenConfigs, _, err := admissionpolicy.CanGenerateVAP(autogenVPol, nil)
		require.NoError(t, err)
		require.True(t, canGen)
		activeKeys := admissionpolicy.ActiveAutogenVAPConfigKeys(autogenConfigs)
		require.Len(t, activeKeys, 1)
		configKey := activeKeys[0]
		autogenSpec := autogenConfigs[configKey].Spec.DeepCopy()
		autogenName := admissionpolicy.GeneratedAutogenValidatingAdmissionPolicyName(autogenVPol.Name, configKey)

		// Fill API-server defaults explicitly (matching kube-apiserver storage) so removing
		// DefaultValidatingAdmissionPolicy in reconcileAutogenVAP fails with an update action.
		autogenMC := autogenSpec.MatchConstraints.DeepCopy()
		autogenMC.MatchPolicy = ptr.To(admissionregistrationv1.Equivalent)
		autogenMC.NamespaceSelector = &metav1.LabelSelector{}
		autogenMC.ObjectSelector = &metav1.LabelSelector{}
		for i := range autogenMC.ResourceRules {
			autogenMC.ResourceRules[i].Scope = ptr.To(admissionregistrationv1.AllScopes)
		}
		serverDefaultedAutogenVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            autogenName,
				ResourceVersion: "10",
				Generation:      1,
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "kyverno",
					autogenSourceLabel:             labelValue(autogenVPol.Name),
				},
				Annotations: map[string]string{
					admissionpolicy.AnnotationPolicyGeneration: "3",
				},
				OwnerReferences: serverDefaultedVAP.OwnerReferences,
			},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
				FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
				MatchConstraints: autogenMC,
				MatchConditions:  autogenSpec.MatchConditions,
				Validations:      autogenSpec.Validations,
			},
			Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
				ObservedGeneration: 1,
			},
		}
		serverDefaultedAutogenBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(autogenName),
				ResourceVersion: "10",
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "kyverno",
					autogenSourceLabel:             labelValue(autogenVPol.Name),
				},
				Annotations: map[string]string{
					admissionpolicy.AnnotationPolicyGeneration: "3",
				},
				OwnerReferences: serverDefaultedBinding.OwnerReferences,
			},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        autogenName,
				ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
			},
		}

		cAuto, kubeAuto, kyvernoAuto := newVAPTestController(
			t,
			autogenVPol,
			serverDefaultedVAP.DeepCopy(),
			serverDefaultedBinding.DeepCopy(),
			serverDefaultedAutogenVAP,
			serverDefaultedAutogenBinding,
		)
		kubeAuto.ClearActions()
		kyvernoAuto.ClearActions()

		require.NoError(t, cAuto.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(autogenVPol)))
		for _, action := range kubeAuto.Actions() {
			if action.GetVerb() == "create" || action.GetVerb() == "update" || action.GetVerb() == "delete" {
				t.Fatalf("unexpected mutating kubeClient action on server-defaulted autogen VAP/binding: %#v", action)
			}
		}
		assert.Empty(t, statusUpdates(kyvernoAuto.Actions()))
	})
}

// TestHandleVAPGeneration_WritesOnlyGeneratedStatusAndAnnotation verifies the single-owner split:
// admissionpolicy-generator writes status.generated and the policy-generation annotation on the
// VAP and binding without mutating WebhookConfigured conditions owned by policystatus.
func TestHandleVAPGeneration_WritesOnlyGeneratedStatusAndAnnotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.Generation = 4
	vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
	vpol.Status.ConditionStatus.Message = "skip generating ValidatingAdmissionPolicy: previous transient message"

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	createdVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(
		ctx,
		admissionpolicy.GeneratedValidatingAdmissionPolicyName(vpol.Name),
		metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "4", createdVAP.Annotations[admissionpolicy.AnnotationPolicyGeneration])

	createdBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(
		ctx,
		admissionpolicy.GeneratedValidatingAdmissionPolicyBindingName(vpol.Name),
		metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "4", createdBinding.Annotations[admissionpolicy.AnnotationPolicyGeneration])

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updated.Status.Generated)
	assert.Empty(t, updated.Status.ConditionStatus.Message, "stale skip message should be cleared on false->true transition")
	assert.Empty(t, updated.Status.ConditionStatus.Conditions, "generator must not write WebhookConfigured directly")

	// When generation is later disabled on a policy with a UID, same-named foreign VAP/binding
	// objects (not owned by this policy UID) must be left untouched.
	foreignVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: admissionpolicy.GeneratedValidatingAdmissionPolicyName(vpol.Name),
			UID:  "foreign-vap-uid",
		},
	}
	foreignBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: admissionpolicy.GeneratedValidatingAdmissionPolicyBindingName(vpol.Name),
			UID:  "foreign-binding-uid",
		},
	}
	disabledVPol := updated.DeepCopy()
	disabledVPol.UID = "vpol-uid-owned"
	disabledVPol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)
	cForeign, kubeForeign, kyvernoForeign := newVAPTestController(t, disabledVPol, foreignVAP, foreignBinding)
	require.NoError(t, cForeign.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(disabledVPol)))

	_, vapGetErr := kubeForeign.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, foreignVAP.Name, metav1.GetOptions{})
	assert.NoError(t, vapGetErr, "foreign unowned ValidatingAdmissionPolicy must not be deleted")
	_, bindGetErr := kubeForeign.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, foreignBinding.Name, metav1.GetOptions{})
	assert.NoError(t, bindGetErr, "foreign unowned ValidatingAdmissionPolicyBinding must not be deleted")
	clearedPol, err := kyvernoForeign.PoliciesV1beta1().ValidatingPolicies().Get(ctx, disabledVPol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, clearedPol.Status.Generated)

	// Disabling spec.evaluation.admission.enabled while validatingAdmissionPolicy.enabled remains true
	// must also delete the owned VAP/binding and clear status.generated.
	admissionOffVPol := updated.DeepCopy()
	admissionOffVPol.UID = "vpol-uid-adm-off"
	admissionOffVPol.Spec.EvaluationConfiguration = &policiesv1beta1.EvaluationConfiguration{
		Admission: &policiesv1beta1.AdmissionConfiguration{Enabled: ptr.To(false)},
	}
	ownedVAP := createdVAP.DeepCopy()
	ownedVAP.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: policiesv1beta1.GroupVersion.String(),
		Kind:       admissionpolicy.ValidatingPolicyKind,
		Name:       admissionOffVPol.Name,
		UID:        admissionOffVPol.UID,
	}}
	ownedBinding := createdBinding.DeepCopy()
	ownedBinding.OwnerReferences = ownedVAP.OwnerReferences
	cAdmOff, kubeAdmOff, kyvernoAdmOff := newVAPTestController(t, admissionOffVPol, ownedVAP, ownedBinding)
	require.NoError(t, cAdmOff.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(admissionOffVPol)))

	_, vapErr := kubeAdmOff.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, ownedVAP.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(vapErr), "owned VAP must be deleted when admission evaluation is disabled")
	_, bindErr := kubeAdmOff.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, ownedBinding.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(bindErr), "owned VAPBinding must be deleted when admission evaluation is disabled")
	admOffPol, err := kyvernoAdmOff.PoliciesV1beta1().ValidatingPolicies().Get(ctx, admissionOffVPol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, admOffPol.Status.Generated)
}
