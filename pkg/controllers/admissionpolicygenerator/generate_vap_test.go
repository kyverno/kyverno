package admissionpolicygenerator

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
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

// TestHandleVAPGeneration_ResourceRuleWithoutOperations checks that no ValidatingAdmissionPolicy
// is generated, and stale base and pod-controller autogen policies are removed, when a resource
// rule or an excluded rule has no operations. The API server would reject that policy. A pods
// rule with no operations also makes autogen produce no controller rules, so generation must not
// fall through to a base ValidatingAdmissionPolicy.
func TestHandleVAPGeneration_ResourceRuleWithoutOperations(t *testing.T) {
	tests := []struct {
		name            string
		disableAutogen  bool
		existingVAP     bool
		existingAutogen bool
		laterRule       bool
		excludedRule    bool
	}{{
		name: "pod-controller autogen in the spec",
	}, {
		name:           "autogen turned off",
		disableAutogen: true,
	}, {
		name:           "stale ValidatingAdmissionPolicy is removed",
		disableAutogen: true,
		existingVAP:    true,
	}, {
		name:            "stale autogen ValidatingAdmissionPolicies are removed",
		existingVAP:     true,
		existingAutogen: true,
	}, {
		name:           "a later resource rule has no operations",
		disableAutogen: true,
		laterRule:      true,
	}, {
		name:      "a later resource rule has no operations while pod-controller autogen is configured",
		laterRule: true,
	}, {
		name:           "an excluded resource rule has no operations",
		disableAutogen: true,
		excludedRule:   true,
	}, {
		name:         "an excluded resource rule has no operations while pod-controller autogen is configured",
		excludedRule: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(nil)
			if tt.laterRule {
				// the first rule keeps its operations, only the second one has none
				rules := vpol.Spec.MatchConstraints.ResourceRules
				second := *rules[0].DeepCopy()
				second.Operations = nil
				second.Resources = []string{"pods/ephemeralcontainers"}
				vpol.Spec.MatchConstraints.ResourceRules = append(rules, second)
			} else if tt.excludedRule {
				// the resource rule keeps its operations, only the excluded rule has none
				excluded := *vpol.Spec.MatchConstraints.ResourceRules[0].DeepCopy()
				excluded.Operations = nil
				excluded.Resources = []string{"pods/ephemeralcontainers"}
				vpol.Spec.MatchConstraints.ExcludeResourceRules = append(vpol.Spec.MatchConstraints.ExcludeResourceRules, excluded)
			} else {
				vpol.Spec.MatchConstraints.ResourceRules[0].Operations = nil
			}
			if tt.disableAutogen {
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
			}
			var existingKubeObjects []runtime.Object
			if tt.existingVAP {
				// Deletion is ownership-checked: only policies this ValidatingPolicy generated are removed.
				vpol.UID = types.UID("vpol-no-operations-uid")
				vpol.Status.Generated = true
				owner := []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}}
				existingKubeObjects = append(existingKubeObjects,
					&admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "vpol-" + vpol.Name,
							UID:             types.UID("existing-vap-uid"),
							OwnerReferences: owner,
						},
					},
					&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "vpol-" + vpol.Name + "-binding",
							UID:             types.UID("existing-binding-uid"),
							OwnerReferences: owner,
						},
					},
				)
				if tt.existingAutogen {
					autogenName := autogenVAPName(vpol.Name, "deployments")
					existingKubeObjects = append(existingKubeObjects,
						&admissionregistrationv1.ValidatingAdmissionPolicy{
							ObjectMeta: metav1.ObjectMeta{
								Name:            autogenName,
								UID:             types.UID("existing-autogen-vap-uid"),
								OwnerReferences: owner,
							},
						},
						&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
							ObjectMeta: metav1.ObjectMeta{
								Name:            constructBindingName(autogenName),
								UID:             types.UID("existing-autogen-binding-uid"),
								OwnerReferences: owner,
							},
						},
					)
				}
			}
			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, existingKubeObjects...)

			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

			vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, vaps.Items, "no ValidatingAdmissionPolicy expected, including pod-controller autogen policies")
			assert.Empty(t, bindings.Items, "no ValidatingAdmissionPolicyBinding expected")
			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, "disallow-privilege-escalation", metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
			assert.Equal(t, "skip generating ValidatingAdmissionPolicy: a resource rule has no operations.", updated.Status.GetConditionStatus().Message)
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
