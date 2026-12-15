package admissionpolicygenerator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
)

func TestLabelValueAndAutogenVAPName(t *testing.T) {
	labelTests := []struct {
		name  string
		input string
		exact string
	}{
		{name: "short label unchanged", input: "short-name", exact: "short-name"},
		{name: "long label truncated with hash", input: strings.Repeat("a", 70)},
		{name: "long label with trailing separator trimmed", input: strings.Repeat("a", 51) + "---" + strings.Repeat("b", 20)},
	}
	for _, tt := range labelTests {
		t.Run(tt.name, func(t *testing.T) {
			got := labelValue(tt.input)
			assert.LessOrEqual(t, len(got), 63)
			if tt.exact != "" {
				assert.Equal(t, tt.exact, got)
			} else {
				assert.NotContains(t, got, "--")
			}
		})
	}

	nameTests := []struct {
		name      string
		polName   string
		configKey string
		exact     string
	}{
		{name: "short name", polName: "disallow-priv", configKey: "deployments", exact: "autogen-vpol-disallow-priv-deployments"},
		{name: "long name truncated for binding headroom", polName: strings.Repeat("a", 50), configKey: "daemonsets,deployments,jobs,replicasets,replicationcontrollers,statefulsets"},
		{name: "empty sanitized segment uses hash fallback", polName: "disallow-priv", configKey: "---"},
	}
	for _, tt := range nameTests {
		t.Run(tt.name, func(t *testing.T) {
			got := autogenVAPName(tt.polName, tt.configKey)
			assert.LessOrEqual(t, len(got), maxAutogenVAPNameLength)
			assert.LessOrEqual(t, len(constructBindingName(got)), 63)
			assert.False(t, strings.HasSuffix(got, "-"), "must not end with trailing hyphen: %s", got)
			if tt.exact != "" {
				assert.Equal(t, tt.exact, got)
			}
		})
	}

	// Distinct raw config keys must not collide even after truncation or identical sanitization.
	assert.NotEqual(t,
		autogenVAPName(strings.Repeat("a", 50), "daemonsets,deployments"),
		autogenVAPName(strings.Repeat("a", 50), "cronjobs"),
	)
	assert.NotEqual(t,
		autogenVAPName(strings.Repeat("a", 50), "foo/bar"),
		autogenVAPName(strings.Repeat("a", 50), "foo_bar"),
	)
}

func TestHandleAutogenVAPs_PreservesSelectorsAndFailurePolicy(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-uid-1")
	vpol.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
	vpol.Spec.MatchConstraints.MatchPolicy = ptr.To(admissionregistrationv1.Exact)
	vpol.Spec.MatchConstraints.NamespaceSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"env": "prod"},
	}

	c, kubeClient, _ := newVAPTestController(t, vpol)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, vaps.Items, 3, "expected base VAP plus defaults and cronjobs autogen VAPs")

	var foundAutogen int
	for _, vap := range vaps.Items {
		if !strings.HasPrefix(vap.Name, "autogen-vpol-") {
			continue
		}
		foundAutogen++
		assert.Equal(t, labelValue(vpol.Name), vap.Labels[autogenSourceLabel])
		require.NotNil(t, vap.Spec.FailurePolicy)
		assert.Equal(t, admissionregistrationv1.Ignore, *vap.Spec.FailurePolicy)
		require.NotNil(t, vap.Spec.MatchConstraints)
		require.NotNil(t, vap.Spec.MatchConstraints.MatchPolicy)
		assert.Equal(t, admissionregistrationv1.Exact, *vap.Spec.MatchConstraints.MatchPolicy)
		assert.Equal(t, vpol.Spec.MatchConstraints.NamespaceSelector, vap.Spec.MatchConstraints.NamespaceSelector)

		binding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(vap.Name), metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, vap.Name, binding.Spec.PolicyName)
		assert.Equal(t, labelValue(vpol.Name), binding.Labels[autogenSourceLabel])
	}
	assert.Equal(t, 2, foundAutogen, "expected defaults and cronjobs autogen VAPs")
}

func TestHandleAutogenVAPs_PrunesStaleAndForeignOwnership(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-uid-2")
	vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)

	staleVAPName := autogenVAPName(vpol.Name, "defaults")
	staleVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            staleVAPName,
			UID:             types.UID("vap-uid-1"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	staleBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(staleVAPName),
			UID:             types.UID("binding-uid-1"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	foreignBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "autogen-vpol-foreign-binding",
			UID:             types.UID("foreign-binding-uid"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: types.UID("other-uid")}},
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, staleVAP, staleBinding, foreignBinding)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, vaps.Items)

	bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, bindings.Items, 1)
	assert.Equal(t, foreignBinding.Name, bindings.Items[0].Name, "foreign-owned binding must not be deleted")

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, updated.Status.Generated)

	// Also verify foreign.go deleteGeneratedVAP cleans up autogen VAPs and bindings.
	c2, kubeClient2, _ := newVAPTestController(t, vpol, staleVAP, staleBinding)
	require.NoError(t, c2.deleteGeneratedVAP(ctx, vpol.Name, vpol.UID))
	vaps2, err := kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, vaps2.Items)
	bindings2, err := kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, bindings2.Items)
}

func TestHandleAutogenVAPs_UpdateRewritesExceptionsPreservingMetadata(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-uid-3")
	vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments"}

	autogenConfigs, err := vpolautogen.Autogen(vpol)
	require.NoError(t, err)
	require.Len(t, autogenConfigs, 1)
	var configKey string
	for k := range autogenConfigs {
		configKey = k
	}
	// Add synthetic extraction-mode and nil-spec configs to verify both are skipped.
	autogenConfigs[vpolautogen.ExtractionReplacementsRef] = policiesv1beta1.ValidatingPolicyAutogen{}
	autogenConfigs["nil-spec"] = policiesv1beta1.ValidatingPolicyAutogen{}

	vapName := autogenVAPName(vpol.Name, configKey)
	existingVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            vapName,
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	existingBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(vapName),
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	orphanBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(autogenVAPName(vpol.Name, "cronjobs")),
			UID:             types.UID("orphan-uid"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	foreignVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "autogen-vpol-foreign",
			UID:             types.UID("foreign-vap-uid"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: types.UID("other-uid")}},
		},
	}

	polex := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-exempt"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			MatchConditions: []admissionregistrationv1.MatchCondition{
				{Name: "exempt-ns", Expression: "object.metadata.namespace == 'kube-system' && object.spec.serviceAccountName == 'exempt'"},
			},
		},
	}

	c, kubeClient, _ := newVAPTestController(t, vpol, existingVAP, existingBinding, orphanBinding, foreignVAP)
	_, err = c.handleAutogenVAPs(ctx, vpol, autogenConfigs, []engineapi.GenericException{engineapi.NewCELPolicyException(polex)})
	require.NoError(t, err)

	updatedVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
	require.NoError(t, err)
	var foundRewritten bool
	for _, mc := range updatedVAP.Spec.MatchConditions {
		if strings.Contains(mc.Expression, "object.spec.template.spec.serviceAccountName") {
			foundRewritten = true
			assert.Contains(t, mc.Expression, "object.metadata.namespace == 'kube-system'", "controller metadata paths must be preserved")
			assert.NotContains(t, mc.Expression, "spec.template.metadata.namespace", "must not rewrite metadata.namespace into pod template")
		}
	}
	assert.True(t, foundRewritten, "expected PolicyException matchCondition spec path to be rewritten for deployments")

	updatedBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(vapName), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, vapName, updatedBinding.Spec.PolicyName)

	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, orphanBinding.Name, metav1.GetOptions{})
	assert.Error(t, err, "expected orphaned binding to be pruned")

	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, foreignVAP.Name, metav1.GetOptions{})
	assert.NoError(t, err, "expected foreign VAP owned by different UID to remain")
}

func TestHandleVAPGeneration_ExtractionModeSkipsAndCleansUp(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-extract-uid")
	// Aliasing `object` via a variable forces extraction-mode autogen.
	vpol.Spec.Variables = []admissionregistrationv1.Variable{
		{Name: "obj", Expression: "object"},
	}

	staleBase := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + vpol.Name},
	}
	staleAutogen := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            autogenVAPName(vpol.Name, "defaults"),
			UID:             types.UID("stale-autogen-uid"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, staleBase, staleAutogen)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, vaps.Items, "extraction-mode policy must not leave native VAPs active")

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, updated.Status.Generated)
}

func TestHandleAutogenVAPs_ErrorPaths(t *testing.T) {
	tests := []struct {
		name     string
		verb     string
		resource string
		existing bool
	}{
		{name: "create VAP error", verb: "create", resource: "validatingadmissionpolicies"},
		{name: "update VAP error", verb: "update", resource: "validatingadmissionpolicies", existing: true},
		{name: "create VAPBinding error", verb: "create", resource: "validatingadmissionpolicybindings"},
		{name: "update VAPBinding error", verb: "update", resource: "validatingadmissionpolicybindings", existing: true},
		{name: "delete stale VAP error", verb: "delete", resource: "validatingadmissionpolicies", existing: true},
		{name: "delete stale VAPBinding error", verb: "delete", resource: "validatingadmissionpolicybindings", existing: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.UID = types.UID("vpol-err-uid")
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments"}

			autogenConfigs, err := vpolautogen.Autogen(vpol)
			require.NoError(t, err)
			var configKey string
			for k := range autogenConfigs {
				configKey = k
			}
			vapName := autogenVAPName(vpol.Name, configKey)

			var objs []runtime.Object
			if tt.existing {
				if tt.verb == "delete" {
					objs = append(objs,
						&admissionregistrationv1.ValidatingAdmissionPolicy{
							ObjectMeta: metav1.ObjectMeta{
								Name:            autogenVAPName(vpol.Name, "cronjobs"),
								UID:             types.UID("stale-vap-uid"),
								Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
								OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
							},
						},
						&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
							ObjectMeta: metav1.ObjectMeta{
								Name:            constructBindingName(autogenVAPName(vpol.Name, "cronjobs")),
								UID:             types.UID("stale-binding-uid"),
								Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
								OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
							},
						},
					)
				} else {
					objs = append(objs,
						&admissionregistrationv1.ValidatingAdmissionPolicy{
							ObjectMeta: metav1.ObjectMeta{
								Name:            vapName,
								ResourceVersion: "1",
								OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
							},
						},
						&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
							ObjectMeta: metav1.ObjectMeta{
								Name:            constructBindingName(vapName),
								ResourceVersion: "1",
								OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
							},
						},
					)
				}
			}

			c, kubeClient, _ := newVAPTestController(t, vpol, objs...)
			kubeClient.PrependReactor(tt.verb, tt.resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("injected api error")
			})

			_, err = c.handleAutogenVAPs(ctx, vpol, autogenConfigs, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "injected api error")
		})
	}
}

func TestUpdateVAPAndBinding_ReenqueuesOnAutogenLabelChange(t *testing.T) {
	vpol := disallowPrivilegeEscalationVpol(nil)

	t.Run("VAP label drift enqueues parent ValidatingPolicy", func(t *testing.T) {
		c, _, _ := newVAPTestController(t, vpol)
		c.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
		defer c.queue.ShutDown()
		require.Equal(t, 0, c.queue.Len())

		oldVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "autogen-vpol-test",
				Labels:          map[string]string{autogenSourceLabel: vpol.Name},
				OwnerReferences: []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: vpol.Name}},
			},
		}
		newVAP := oldVAP.DeepCopy()
		delete(newVAP.Labels, autogenSourceLabel)

		c.updateVAP(oldVAP, newVAP)
		assert.Equal(t, 1, c.queue.Len(), "removing autogenSourceLabel on VAP must enqueue parent ValidatingPolicy")
	})

	t.Run("VAPBinding label drift enqueues parent ValidatingPolicy", func(t *testing.T) {
		c, _, _ := newVAPTestController(t, vpol)
		c.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
		defer c.queue.ShutDown()
		require.Equal(t, 0, c.queue.Len())

		oldBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "autogen-vpol-test-binding",
				Labels:          map[string]string{autogenSourceLabel: vpol.Name},
				OwnerReferences: []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: vpol.Name}},
			},
		}
		newBinding := oldBinding.DeepCopy()
		delete(newBinding.Labels, autogenSourceLabel)

		c.updateVAPbinding(oldBinding, newBinding)
		assert.Equal(t, 1, c.queue.Len(), "removing autogenSourceLabel on VAPBinding must enqueue parent ValidatingPolicy")
	})
}

func TestHandleAutogenVAPs_RejectsForeignOwnerCollision(t *testing.T) {
	tests := []struct {
		name           string
		foreignBinding bool
	}{
		{name: "rejects foreign-owned VAP at deterministic name", foreignBinding: false},
		{name: "rejects foreign-owned VAPBinding at deterministic name", foreignBinding: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.UID = types.UID("vpol-owner-uid")
			vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments"}

			autogenConfigs, err := vpolautogen.Autogen(vpol)
			require.NoError(t, err)
			var configKey string
			for k := range autogenConfigs {
				configKey = k
			}
			vapName := autogenVAPName(vpol.Name, configKey)

			foreignUID := types.UID("foreign-owner-uid")
			var objs []runtime.Object
			if tt.foreignBinding {
				objs = append(objs,
					&admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            vapName,
							ResourceVersion: "1",
							OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
						},
					},
					&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{
							Name:            constructBindingName(vapName),
							ResourceVersion: "1",
							OwnerReferences: []metav1.OwnerReference{{Name: "other-policy", UID: foreignUID}},
						},
					},
				)
			} else {
				objs = append(objs, &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:            vapName,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: "other-policy", UID: foreignUID}},
					},
				})
			}

			c, kubeClient, _ := newVAPTestController(t, vpol, objs...)
			_, err = c.handleAutogenVAPs(ctx, vpol, autogenConfigs, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not owned by ValidatingPolicy")

			// Verify foreign owner was not overwritten.
			if tt.foreignBinding {
				b, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(vapName), metav1.GetOptions{})
				require.NoError(t, getErr)
				assert.True(t, isOwnedBy(b, foreignUID))
			} else {
				v, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
				require.NoError(t, getErr)
				assert.True(t, isOwnedBy(v, foreignUID))
			}
		})
	}
}

func TestPruneStaleAutogenVAPs_FindsOwnedChildrenWithoutLabel(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-unlabeled-uid")
	vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)

	vapName := autogenVAPName(vpol.Name, "defaults")
	// Owned autogen VAP and binding with autogenSourceLabel intentionally stripped.
	unlabeledVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            vapName,
			UID:             types.UID("unlabeled-vap-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	unlabeledBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(vapName),
			UID:             types.UID("unlabeled-binding-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	// Non-autogen VAP owned by the same policy must not be touched by pruneStaleAutogenVAPs.
	nonAutogenVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "custom-other-vap",
			UID:             types.UID("other-vap-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}

	c, kubeClient, _ := newVAPTestController(t, vpol, unlabeledVAP, unlabeledBinding, nonAutogenVAP)
	require.NoError(t, c.deleteAutogenVAPs(ctx, vpol.UID))

	_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "unlabeled owned autogen VAP must be deleted")

	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(vapName), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "unlabeled owned autogen VAPBinding must be deleted")

	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, nonAutogenVAP.Name, metav1.GetOptions{})
	assert.NoError(t, err, "non-autogen VAP must remain untouched")
}

func TestHandleVAPGeneration_AutogenFailureAndStatusConflict(t *testing.T) {
	tests := []struct {
		name           string
		statusConflict bool
		shouldDelete   bool
	}{
		{name: "autogen binding failure resets Generated=false and schedules retry"},
		{name: "autogen binding failure with status conflict propagates conflict error", statusConflict: true},
		{name: "shouldDelete status failure propagates error", shouldDelete: true, statusConflict: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.UID = types.UID("vpol-entry-err-uid")
			vpol.Status.Generated = true
			if tt.shouldDelete {
				vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)
			}

			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)
			queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
			c.queue = queue

			if !tt.shouldDelete {
				kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
					createAction := action.(k8stesting.CreateAction)
					b := createAction.GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
					if strings.HasPrefix(b.Name, "autogen-vpol-") {
						return true, nil, errors.New("autogen binding create failed")
					}
					return false, nil, nil
				})
			}

			var deleteActions []string
			if tt.statusConflict {
				kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
					deleteActions = append(deleteActions, "vap/"+action.(k8stesting.DeleteAction).GetName())
					return false, nil, nil
				})
				kubeClient.PrependReactor("delete", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
					deleteActions = append(deleteActions, "binding/"+action.(k8stesting.DeleteAction).GetName())
					return false, nil, nil
				})
				conflictErr := apierrors.NewConflict(schema.GroupResource{Group: "policies.kyverno.io", Resource: "validatingpolicies"}, vpol.Name, errors.New("status conflict"))
				kyvernoClient.PrependReactor("update", "validatingpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() == "status" {
						return true, nil, conflictErr
					}
					return false, nil, nil
				})
			}

			err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
			require.Error(t, err)
			if tt.statusConflict {
				assert.True(t, apierrors.IsConflict(err), "expected conflict error to be unwrapped, got %v", err)
				assert.Empty(t, deleteActions, "cleanup must not run when status.generated=false update fails")
				updated, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
				require.NoError(t, getErr)
				assert.True(t, updated.Status.Generated, "status.generated must remain true after failed status write")
			} else {
				assert.Contains(t, err.Error(), "autogen binding create failed")
				updated, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
				require.NoError(t, getErr)
				assert.False(t, updated.Status.Generated, "status.generated must be reset to false on autogen failure")
			}
			assert.Contains(t, queue.allCalls["ValidatingPolicy/"+vpol.Name], 10*time.Second, "expected delayed retry to be scheduled")
		})
	}
}

func TestReconcileAutogenVAP_CopiesSelectorsAndHandlesBuildError(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-sel-uid")
	vpol.Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"tier": "backend"},
	}
	vpol.Spec.MatchConstraints.ExcludeResourceRules = []admissionregistrationv1.NamedRuleWithOperations{
		{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"pods"},
				},
			},
		},
	}

	autogenSpec := vpol.Spec.DeepCopy()
	autogenSpec.MatchConstraints.ObjectSelector = nil
	autogenSpec.MatchConstraints.ExcludeResourceRules = nil
	autogenCfg := policiesv1beta1.ValidatingPolicyAutogen{
		Spec: autogenSpec,
	}

	t.Run("copies ObjectSelector and ExcludeResourceRules and passes through non-CEL exception", func(t *testing.T) {
		c, kubeClient, _ := newVAPTestController(t, vpol)
		nonCELEx := engineapi.NewCELPolicyException(nil)
		vapName := autogenVAPName(vpol.Name, "defaults")
		require.NoError(t, c.reconcileAutogenVAP(ctx, vpol, vapName, "defaults", autogenCfg, []engineapi.GenericException{nonCELEx}, nil))

		got, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, vpol.Spec.MatchConstraints.ObjectSelector, got.Spec.MatchConstraints.ObjectSelector)
		assert.Equal(t, vpol.Spec.MatchConstraints.ExcludeResourceRules, got.Spec.MatchConstraints.ExcludeResourceRules)
	})

	t.Run("returns error when BuildValidatingAdmissionPolicy fails on oversized exception", func(t *testing.T) {
		c, _, _ := newVAPTestController(t, vpol)
		hugePolex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "huge-polex"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{Name: "huge", Expression: strings.Repeat("a", 100001)},
				},
			},
		}
		err := c.reconcileAutogenVAP(ctx, vpol, autogenVAPName(vpol.Name, "defaults"), "defaults", autogenCfg, []engineapi.GenericException{engineapi.NewCELPolicyException(hugePolex)}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to build autogen validatingadmissionpolicy")
	})
}

func TestHandleVAPGeneration_ExpandedExceptionExceedsLimit(t *testing.T) {
	tests := []struct {
		name          string
		repeatCount   int
		wantGenerated bool
	}{
		{
			name:          "exactly 100000 code points after CronJob rewrite and negation is accepted",
			repeatCount:   99930,
			wantGenerated: true,
		},
		{
			name:          "100001 code points after CronJob rewrite and negation routes through shouldDelete",
			repeatCount:   99931,
			wantGenerated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.Kind = "ValidatingPolicy"
			vpol.UID = types.UID("vpol-expand-limit-uid")
			vpol.Status.Generated = true

			borderlineExpr := "object.spec.serviceAccountName == '" + strings.Repeat("a", tt.repeatCount) + "'"
			polex := &policiesv1beta1.PolicyException{
				ObjectMeta: metav1.ObjectMeta{Name: "borderline-polex"},
				Spec: policiesv1beta1.PolicyExceptionSpec{
					PolicyRefs: []policiesv1beta1.PolicyRef{
						{Name: vpol.Name, Kind: "ValidatingPolicy"},
					},
					MatchConditions: []admissionregistrationv1.MatchCondition{
						{Name: "borderline", Expression: borderlineExpr},
					},
				},
			}

			var existing []runtime.Object
			if !tt.wantGenerated {
				existing = append(existing,
					&admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{Name: "vpol-" + vpol.Name},
					},
					&admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            autogenVAPName(vpol.Name, "cronjobs"),
							UID:             types.UID("stale-cron-uid"),
							OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
						},
					},
				)
			}

			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, existing...)
			c.polexEnabled = true
			c.exceptionNamespace = "*"
			polexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, polexIndexer.Add(polex))
			c.celpolexLister = policiesv1beta1listers.NewPolicyExceptionLister(polexIndexer)

			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

			vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, err)

			assert.Equal(t, tt.wantGenerated, updated.Status.Generated)
			if tt.wantGenerated {
				assert.Len(t, vaps.Items, 3, "expected base VAP plus defaults and cronjobs autogen VAPs")
				assert.Len(t, bindings.Items, 3, "expected base binding plus defaults and cronjobs autogen bindings")
			} else {
				assert.Empty(t, vaps.Items, "oversized expanded exception must route through shouldDelete and remove stale VAPs")
				assert.Empty(t, bindings.Items, "oversized expanded exception must not leave stale bindings")
			}
		})
	}
}

func TestHandleVAPGeneration_StaleCacheAlreadyExistsFallsBackToUpdate(t *testing.T) {
	t.Run("owned autogen VAP and binding missing from cache update in place without flipping generated=false", func(t *testing.T) {
		ctx := context.Background()
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-stale-cache-uid")
		vpol.Spec.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
		vpol.Status.Generated = true

		// Controller starts with empty VAP/binding informer caches, simulating informer lag.
		c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)

		// Pre-create owned autogen VAPs and bindings directly in the API server so Create returns AlreadyExists.
		for _, configKey := range []string{"cronjobs", "defaults"} {
			vapName := autogenVAPName(vpol.Name, configKey)
			_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            vapName,
					UID:             types.UID("uid-vap-" + configKey),
					ResourceVersion: "1",
					OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
				},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:            constructBindingName(vapName),
					UID:             types.UID("uid-binding-" + configKey),
					ResourceVersion: "1",
					OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
				},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
		}

		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.Generated)

		// Verify status.generated was never flipped to false during reconcile.
		for _, action := range kyvernoClient.Actions() {
			if updateAction, ok := action.(k8stesting.UpdateAction); ok && action.GetSubresource() == "status" {
				polObj, ok := updateAction.GetObject().(*policiesv1beta1.ValidatingPolicy)
				require.True(t, ok)
				assert.True(t, polObj.Status.Generated, "stale cache AlreadyExists must not flip status.generated=false")
			}
		}

		// Verify the pre-existing autogen VAPs and bindings were updated with current spec and labels.
		for _, configKey := range []string{"cronjobs", "defaults"} {
			vapName := autogenVAPName(vpol.Name, configKey)
			vap, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, labelValue(vpol.Name), vap.Labels[autogenSourceLabel])
			require.NotNil(t, vap.Spec.FailurePolicy)
			assert.Equal(t, admissionregistrationv1.Ignore, *vap.Spec.FailurePolicy)

			binding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(vapName), metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, vapName, binding.Spec.PolicyName)
			assert.Equal(t, labelValue(vpol.Name), binding.Labels[autogenSourceLabel])
		}
	})

	t.Run("foreign autogen VAP or binding missing from cache is refused and cleans up owned VAPs", func(t *testing.T) {
		for _, foreignBinding := range []bool{false, true} {
			name := "foreign VAP"
			if foreignBinding {
				name = "foreign binding"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				vpol := disallowPrivilegeEscalationVpol(nil)
				vpol.UID = types.UID("vpol-stale-foreign-uid")
				vpol.Status.Generated = true
				foreignUID := types.UID("foreign-owner-uid")

				// Informer cache is empty; foreign object exists only in API server.
				c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)
				defaultsVAPName := autogenVAPName(vpol.Name, "defaults")
				if foreignBinding {
					_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{
							Name:            constructBindingName(defaultsVAPName),
							UID:             types.UID("foreign-binding-uid"),
							ResourceVersion: "1",
							OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: foreignUID}},
						},
					}, metav1.CreateOptions{})
					require.NoError(t, err)
				} else {
					_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            defaultsVAPName,
							UID:             types.UID("foreign-vap-uid"),
							ResourceVersion: "1",
							OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: foreignUID}},
						},
					}, metav1.CreateOptions{})
					require.NoError(t, err)
				}

				err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "not owned by ValidatingPolicy")

				updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
				require.NoError(t, err)
				assert.False(t, updated.Status.Generated)

				// Base VAP/binding and any newly created owned autogen VAPs/bindings must be cleaned up.
				vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
				require.NoError(t, err)
				bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
				require.NoError(t, err)

				if foreignBinding {
					assert.Empty(t, vaps.Items, "base and owned autogen VAPs must be cleaned up on foreign binding collision")
					require.Len(t, bindings.Items, 1)
					assert.Equal(t, constructBindingName(defaultsVAPName), bindings.Items[0].Name)
					assert.True(t, isOwnedBy(&bindings.Items[0], foreignUID))
				} else {
					require.Len(t, vaps.Items, 1)
					assert.Equal(t, defaultsVAPName, vaps.Items[0].Name)
					assert.True(t, isOwnedBy(&vaps.Items[0], foreignUID))
					assert.Empty(t, bindings.Items, "base and owned autogen bindings must be cleaned up on foreign VAP collision")
				}
			})
		}
	})
}

func TestHandleVAPGeneration_AutogenFailureCleansUpBaseAndPartialAutogen(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-partial-fail-uid")
	vpol.Status.Generated = true
	foreignUID := types.UID("foreign-defaults-uid")

	defaultsVAPName := autogenVAPName(vpol.Name, "defaults")
	foreignDefaultsVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            defaultsVAPName,
			UID:             types.UID("foreign-defaults-vap-uid"),
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{Name: "other-policy", UID: foreignUID}},
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, foreignDefaultsVAP)

	// Simulate Kubernetes API server assigning UIDs on Create so delete preconditions are exercised.
	kubeClient.PrependReactor("create", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicy)
		if obj.UID == "" {
			obj.UID = types.UID("created-vap-" + obj.Name)
		}
		return false, nil, nil
	})
	kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
		if obj.UID == "" {
			obj.UID = types.UID("created-binding-" + obj.Name)
		}
		return false, nil, nil
	})

	var eventOrder []string
	deletedVAPPreconditions := make(map[string]types.UID)
	deletedBindingPreconditions := make(map[string]types.UID)
	kyvernoClient.PrependReactor("update", "validatingpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "status" {
			eventOrder = append(eventOrder, "status-update")
		}
		return false, nil, nil
	})
	kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		eventOrder = append(eventOrder, "delete-vap")
		delAction := action.(k8stesting.DeleteAction)
		if opts := delAction.GetDeleteOptions(); opts.Preconditions != nil && opts.Preconditions.UID != nil {
			deletedVAPPreconditions[delAction.GetName()] = *opts.Preconditions.UID
		}
		return false, nil, nil
	})
	kubeClient.PrependReactor("delete", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
		eventOrder = append(eventOrder, "delete-binding")
		delAction := action.(k8stesting.DeleteAction)
		if opts := delAction.GetDeleteOptions(); opts.Preconditions != nil && opts.Preconditions.UID != nil {
			deletedBindingPreconditions[delAction.GetName()] = *opts.Preconditions.UID
		}
		return false, nil, nil
	})

	err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not owned by ValidatingPolicy")

	// status.generated=false must be written before deleting VAPs/bindings.
	require.NotEmpty(t, eventOrder)
	assert.Equal(t, "status-update", eventOrder[0], "status.generated=false must happen before VAP/binding cleanup")

	// Base and newly created autogen VAP/binding deletes must carry UID preconditions.
	baseVAPName := "vpol-" + vpol.Name
	cronVAPName := autogenVAPName(vpol.Name, "cronjobs")
	assert.Equal(t, types.UID("created-vap-"+baseVAPName), deletedVAPPreconditions[baseVAPName])
	assert.Equal(t, types.UID("created-vap-"+cronVAPName), deletedVAPPreconditions[cronVAPName])
	assert.Equal(t, types.UID("created-binding-"+constructBindingName(baseVAPName)), deletedBindingPreconditions[constructBindingName(baseVAPName)])
	assert.Equal(t, types.UID("created-binding-"+constructBindingName(cronVAPName)), deletedBindingPreconditions[constructBindingName(cronVAPName)])

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, updated.Status.Generated)

	// Only the foreign-owned defaults VAP should remain; base VAP/binding and cronjobs autogen VAP/binding must be gone.
	vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, vaps.Items, 1)
	assert.Equal(t, defaultsVAPName, vaps.Items[0].Name)
	assert.True(t, isOwnedBy(&vaps.Items[0], foreignUID))

	bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, bindings.Items)
}

func TestHandleVAPGeneration_AlreadyExistsGetErrorAndCleanupErrors(t *testing.T) {
	t.Run("AlreadyExists followed by live Get error propagates error", func(t *testing.T) {
		tests := []struct {
			name       string
			resource   string
			wantErrSub string
		}{
			{
				name:       "VAP live Get error",
				resource:   "validatingadmissionpolicies",
				wantErrSub: "failed to get existing autogen validatingadmissionpolicy",
			},
			{
				name:       "binding live Get error",
				resource:   "validatingadmissionpolicybindings",
				wantErrSub: "failed to get existing autogen validatingadmissionpolicybinding",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ctx := context.Background()
				vpol := disallowPrivilegeEscalationVpol(nil)
				vpol.UID = types.UID("vpol-get-err-uid")
				c, kubeClient, _ := newVAPTestController(t, vpol)

				kubeClient.PrependReactor("create", tt.resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					createAction := action.(k8stesting.CreateAction)
					var name string
					switch o := createAction.GetObject().(type) {
					case *admissionregistrationv1.ValidatingAdmissionPolicy:
						name = o.Name
					case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
						name = o.Name
					}
					if strings.HasPrefix(name, "autogen-vpol-") {
						return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: tt.resource}, name)
					}
					return false, nil, nil
				})
				kubeClient.PrependReactor("get", tt.resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("injected live get error")
				})

				err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrSub)
				assert.Contains(t, err.Error(), "injected live get error")
			})
		}
	})

	t.Run("cleanup errors after autogen failure are wrapped and returned", func(t *testing.T) {
		tests := []struct {
			name       string
			resource   string
			targetName func(polName string) string
			wantErrSub string
		}{
			{
				name:       "base VAP delete error",
				resource:   "validatingadmissionpolicies",
				targetName: func(polName string) string { return "vpol-" + polName },
				wantErrSub: "failed to delete base validatingadmissionpolicy",
			},
			{
				name:       "base binding delete error",
				resource:   "validatingadmissionpolicybindings",
				targetName: func(polName string) string { return constructBindingName("vpol-" + polName) },
				wantErrSub: "failed to delete base validatingadmissionpolicybinding",
			},
			{
				name:       "created autogen VAP delete error",
				resource:   "validatingadmissionpolicies",
				targetName: func(polName string) string { return autogenVAPName(polName, "cronjobs") },
				wantErrSub: "failed to delete autogen validatingadmissionpolicy",
			},
			{
				name:       "created autogen binding delete error",
				resource:   "validatingadmissionpolicybindings",
				targetName: func(polName string) string { return constructBindingName(autogenVAPName(polName, "cronjobs")) },
				wantErrSub: "failed to delete autogen validatingadmissionpolicybinding",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ctx := context.Background()
				vpol := disallowPrivilegeEscalationVpol(nil)
				vpol.UID = types.UID("vpol-cleanup-err-uid")
				foreignDefaultsVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:            autogenVAPName(vpol.Name, "defaults"),
						UID:             types.UID("foreign-defaults-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
					},
				}

				c, kubeClient, _ := newVAPTestController(t, vpol, foreignDefaultsVAP)
				target := tt.targetName(vpol.Name)
				kubeClient.PrependReactor("delete", tt.resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.(k8stesting.DeleteAction).GetName() == target {
						return true, nil, errors.New("injected delete error")
					}
					return false, nil, nil
				})

				err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "failed to clean up generated VAPs")
				assert.Contains(t, err.Error(), tt.wantErrSub)
				assert.Contains(t, err.Error(), "injected delete error")
			})
		}
	})

	t.Run("AlreadyExists owned live Get followed by Update error still cleans up uncached resource", func(t *testing.T) {
		ctx := context.Background()
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-update-fail-uid")
		c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)

		cronVAPName := autogenVAPName(vpol.Name, "cronjobs")
		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cronVAPName,
				UID:             types.UID("owned-uncached-cron-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		kubeClient.PrependReactor("update", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			upd := action.(k8stesting.UpdateAction).GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicy)
			if upd.Name == cronVAPName {
				return true, nil, errors.New("injected update error")
			}
			return false, nil, nil
		})

		err = c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "injected update error")

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.Generated)

		vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, vaps.Items, "uncached owned autogen VAP must be cleaned up when fallback Update fails")
		bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, bindings.Items)
	})
}

func TestHandleVAPGeneration_AdmissionDisabledSkipsAndCleansUp(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-admission-disabled-uid")
	vpol.Spec.ValidationAction = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}
	vpol.Spec.EvaluationConfiguration = &policiesv1beta1.EvaluationConfiguration{
		Admission: &policiesv1beta1.AdmissionConfiguration{
			Enabled: ptr.To(false),
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)

	// First verify no base or autogen VAP/binding is created when admission is disabled.
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, vaps.Items)

	bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, bindings.Items)

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, updated.Status.Generated)

	// Now seed existing base + autogen VAPs/bindings and verify disabling admission cleans them up.
	baseVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-" + vpol.Name,
			UID:             types.UID("base-vap-uid"),
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	baseBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName("vpol-" + vpol.Name),
			UID:             types.UID("base-binding-uid"),
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	autogenVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            autogenVAPName(vpol.Name, "defaults"),
			UID:             types.UID("autogen-vap-uid"),
			ResourceVersion: "1",
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	autogenBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(autogenVAP.Name),
			UID:             types.UID("autogen-binding-uid"),
			ResourceVersion: "1",
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	vpol.Status.Generated = true

	c2, kubeClient2, kyvernoClient2 := newVAPTestController(t, vpol, baseVAP, baseBinding, autogenVAP, autogenBinding)
	require.NoError(t, c2.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	vaps2, err := kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, vaps2.Items)

	bindings2, err := kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, bindings2.Items)

	updated2, err := kyvernoClient2.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, updated2.Status.Generated)
}
