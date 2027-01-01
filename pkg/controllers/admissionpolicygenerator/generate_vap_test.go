package admissionpolicygenerator

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	celmatching "github.com/kyverno/kyverno/pkg/cel/matching"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	utils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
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

// pssBaselineVpol builds a ValidatingPolicy mirroring one of the
// PSS Baseline policies rendered by charts/kyverno-policies, with native
// ValidatingAdmissionPolicy generation enabled and pod-controller autogen
// disabled, as emitted by the kyverno-policies.vpolAutogen chart helper.
func pssBaselineVpol(name, expression, message string, resources []string) *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Enabled: ptr.To(false),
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
								Resources:   resources,
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: expression,
					Message:    message,
				},
			},
		},
	}
}

// isolatedViolatingPod is a Pod that violates exactly one clause of a
// generated validation, so the test fails if that clause is dropped from the
// generated CEL, even when the combined violating Pod still fails.
type isolatedViolatingPod struct {
	name string
	pod  string
}

// TestHandleVAPGeneration_PSSBaselinePolicies verifies that the three PSS
// Baseline policies in the first #18509 slice generate their native
// ValidatingAdmissionPolicy and binding, using the exact CEL from the chart
// templates.
func TestHandleVAPGeneration_PSSBaselinePolicies(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		message    string
		resources  []string
		isolated   []isolatedViolatingPod
	}{
		{
			name:      "disallow-privileged-containers",
			resources: []string{"pods", "pods/ephemeralcontainers"},
			isolated: []isolatedViolatingPod{
				{"privileged regular container only", privilegedContainerPodJSON},
				{"privileged init container only", privilegedInitContainerPodJSON},
				{"privileged ephemeral container only", privilegedEphemeralContainerPodJSON},
			},
			expression: `(!has(object.spec.containers) || object.spec.containers.all(c, !has(c.securityContext) || !has(c.securityContext.privileged) || c.securityContext.privileged == false)) && (!has(object.spec.initContainers) || object.spec.initContainers.all(c, !has(c.securityContext) || !has(c.securityContext.privileged) || c.securityContext.privileged == false)) && (!has(object.spec.ephemeralContainers) || object.spec.ephemeralContainers.all(c, !has(c.securityContext) || !has(c.securityContext.privileged) || c.securityContext.privileged == false))`,
			message:    "Privileged mode is disallowed. The fields spec.containers[*].securityContext.privileged and spec.initContainers[*].securityContext.privileged must be unset or set to `false`.",
		},
		{
			// disallow-host-path has a single clause (no hostPath volume),
			// so the combined violating Pod already isolates it; there is
			// no sub-clause an isolated case could add.
			name:       "disallow-host-path",
			resources:  []string{"pods"},
			expression: `!has(object.spec.volumes) || object.spec.volumes.all(v, !has(v.hostPath))`,
			message:    "HostPath volumes are forbidden. The field spec.volumes[*].hostPath must be unset.",
		},
		{
			name:      "disallow-host-namespaces",
			resources: []string{"pods"},
			isolated: []isolatedViolatingPod{
				{"hostNetwork only", hostNetworkPodJSON},
				{"hostPID only", hostPIDPodJSON},
				{"hostIPC only", hostIPCPodJSON},
			},
			expression: `(!has(object.spec.hostPID) || object.spec.hostPID == false) && (!has(object.spec.hostIPC) || object.spec.hostIPC == false) && (!has(object.spec.hostNetwork) || object.spec.hostNetwork == false)`,
			message:    "Sharing the host namespaces is disallowed. The fields spec.hostNetwork, spec.hostIPC, and spec.hostPID must be unset or set to `false`.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := pssBaselineVpol(tt.name, tt.expression, tt.message, tt.resources)
			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)

			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

			vap, vapErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+tt.name, metav1.GetOptions{})
			require.NoError(t, vapErr, "a ValidatingAdmissionPolicy is expected")
			binding, bindingErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, "vpol-"+tt.name+"-binding", metav1.GetOptions{})
			require.NoError(t, bindingErr, "a ValidatingAdmissionPolicyBinding is expected")
			// The generated VAP itself must enforce the policy: evaluating
			// its CEL against a violating Pod must fail and against a
			// compliant Pod must pass. Asserting only that the VAP exists
			// would still pass if a generated validation became `true`.
			require.Equal(t, []engineapi.RuleStatus{engineapi.RuleStatusFail}, evalGeneratedVAP(t, vap, binding, violatingPodJSON), "generated validation must deny a violating Pod")
			// Each isolated Pod violates exactly one clause of the
			// generated CEL, so dropping that clause fails the test even
			// though the combined violating Pod above still fails.
			for _, ip := range tt.isolated {
				require.Equal(t, []engineapi.RuleStatus{engineapi.RuleStatusFail}, evalGeneratedVAP(t, vap, binding, ip.pod), "generated validation must deny %s", ip.name)
			}
			// The generated VAP must match the pods/ephemeralcontainers
			// subresource for disallow-privileged-containers, whose CEL reads
			// spec.ephemeralContainers, and must stay pods-only for the other
			// two policies, whose CELs never read ephemeral containers.
			require.Len(t, vap.Spec.MatchConstraints.ResourceRules, 1, "generated VAP must have exactly one resource rule")
			assert.ElementsMatch(t, tt.resources, vap.Spec.MatchConstraints.ResourceRules[0].Resources, "generated VAP matchConstraints must mirror the source policy")
			require.Equal(t, []engineapi.RuleStatus{engineapi.RuleStatusPass}, evalGeneratedVAP(t, vap, binding, compliantPodJSON), "generated validation must pass a compliant Pod")
			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, tt.name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.True(t, updated.Status.Generated)
		})
	}
}

// violatingPodJSON violates all three PSS Baseline policies in the #18509
// slice: a privileged container, a hostPath volume, and host namespaces.
const violatingPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "violating-pod", "namespace": "default"},
  "spec": {
    "hostNetwork": true,
    "hostPID": true,
    "hostIPC": true,
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest",
      "securityContext": {"privileged": true}
    }],
    "volumes": [{"name": "v", "hostPath": {"path": "/"}}]
  }
}`

// privilegedContainerPodJSON violates only the regular-containers clause
// of disallow-privileged-containers: one privileged container, no
// init or ephemeral containers, no hostPath volume, no host namespaces.
const privilegedContainerPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "privileged-container-pod", "namespace": "default"},
  "spec": {
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest",
      "securityContext": {"privileged": true}
    }]
  }
}`

// privilegedInitContainerPodJSON violates only the initContainers clause
// of disallow-privileged-containers.
const privilegedInitContainerPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "privileged-init-container-pod", "namespace": "default"},
  "spec": {
    "initContainers": [{
      "name": "init",
      "image": "busybox:latest",
      "securityContext": {"privileged": true}
    }],
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest"
    }]
  }
}`

// privilegedEphemeralContainerPodJSON violates only the ephemeralContainers
// clause of disallow-privileged-containers.
const privilegedEphemeralContainerPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "privileged-ephemeral-container-pod", "namespace": "default"},
  "spec": {
    "ephemeralContainers": [{
      "name": "debugger",
      "image": "busybox:latest",
      "securityContext": {"privileged": true}
    }],
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest"
    }]
  }
}`

// hostNetworkPodJSON sets only hostNetwork of disallow-host-namespaces.
const hostNetworkPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "host-network-pod", "namespace": "default"},
  "spec": {
    "hostNetwork": true,
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest"
    }]
  }
}`

// hostPIDPodJSON sets only hostPID of disallow-host-namespaces.
const hostPIDPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "host-pid-pod", "namespace": "default"},
  "spec": {
    "hostPID": true,
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest"
    }]
  }
}`

// hostIPCPodJSON sets only hostIPC of disallow-host-namespaces.
const hostIPCPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "host-ipc-pod", "namespace": "default"},
  "spec": {
    "hostIPC": true,
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest"
    }]
  }
}`

// compliantPodJSON violates none of the three PSS Baseline policies.
const compliantPodJSON = `{
  "apiVersion": "v1",
  "kind": "Pod",
  "metadata": {"name": "compliant-pod", "namespace": "default"},
  "spec": {
    "containers": [{
      "name": "nginx",
      "image": "nginx:latest"
    }],
    "volumes": [{"name": "v", "emptyDir": {}}]
  }
}`

// evalGeneratedVAP evaluates the generated ValidatingAdmissionPolicy against
// one Pod and returns the status of each generated rule, using the exported
// admissionpolicy.Validate path, the same evaluation the API server
// admission flow performs. The binding is passed so the evaluation sees the
// generated validationActions, exactly as the API server would.
func evalGeneratedVAP(t *testing.T, vap *admissionregistrationv1.ValidatingAdmissionPolicy, binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding, podJSON string) []engineapi.RuleStatus {
	t.Helper()
	resource, err := kubeutils.BytesToUnstructured([]byte(podJSON))
	require.NoError(t, err)
	gvk := resource.GroupVersionKind()
	restMapper, err := utils.GetRESTMapper(nil)
	require.NoError(t, err)
	mapping, err := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	require.NoError(t, err)
	policyData := engineapi.NewValidatingAdmissionPolicyData(vap, *binding)
	response, err := admissionpolicy.Validate(policyData, *resource, gvk, mapping.Resource, nil, nil, nil, true)
	require.NoError(t, err)
	statuses := make([]engineapi.RuleStatus, 0, len(response.PolicyResponse.Rules))
	for _, rule := range response.PolicyResponse.Rules {
		statuses = append(statuses, rule.Status())
	}
	return statuses
}

// TestHandleVAPGeneration_PSSBaselinePolicies_MatchEphemeralContainersSubresource
// proves the generated VAP for disallow-privileged-containers matches
// pods/ephemeralcontainers subresource requests, while the pods-only VAPs
// for the other two policies do not. It uses celmatching.NewMatcher, the
// same upstream matching logic the API server applies to
// ValidatingAdmissionPolicy matchConstraints. admissionpolicy.Validate
// itself takes no subresource (it always evaluates with subresource ""),
// so the live subresource assertion lives in the chainsaw test; this test
// proves the generated matchConstraints are what make that possible.
func TestHandleVAPGeneration_PSSBaselinePolicies_MatchEphemeralContainersSubresource(t *testing.T) {
	tests := []struct {
		name      string
		resources []string
		matches   bool
	}{
		{"disallow-privileged-containers", []string{"pods", "pods/ephemeralcontainers"}, true},
		{"disallow-host-path", []string{"pods"}, false},
		{"disallow-host-namespaces", []string{"pods"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := pssBaselineVpol(tt.name, "true", "test policy", tt.resources)
			c, kubeClient, _ := newVAPTestController(t, vpol)
			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))
			vap, vapErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+tt.name, metav1.GetOptions{})
			require.NoError(t, vapErr, "a ValidatingAdmissionPolicy is expected")
			resource, err := kubeutils.BytesToUnstructured([]byte(privilegedEphemeralContainerPodJSON))
			require.NoError(t, err)
			gvk := resource.GroupVersionKind()
			gvr := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
			subresourceAttr := admission.NewAttributesRecord(resource.DeepCopyObject(), nil, gvk, "default", "privileged-ephemeral-container-pod", gvr, "ephemeralcontainers", admission.Update, nil, false, &user.DefaultInfo{Name: "test"})
			isMatch, err := celmatching.NewMatcher().Match(&celmatching.MatchCriteria{Constraints: vap.Spec.MatchConstraints}, subresourceAttr, namespace)
			require.NoError(t, err)
			assert.Equal(t, tt.matches, isMatch, "generated VAP matchConstraints must match a pods/ephemeralcontainers request exactly when the policy covers the subresource")
			plainAttr := admission.NewAttributesRecord(resource.DeepCopyObject(), nil, gvk, "default", "privileged-ephemeral-container-pod", gvr, "", admission.Update, nil, false, &user.DefaultInfo{Name: "test"})
			plainMatch, err := celmatching.NewMatcher().Match(&celmatching.MatchCriteria{Constraints: vap.Spec.MatchConstraints}, plainAttr, namespace)
			require.NoError(t, err)
			assert.True(t, plainMatch, "generated VAP must still match plain pods requests")
		})
	}
}
