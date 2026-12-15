package admissionpolicygenerator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/auth/checker"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
)

type delayRecorder struct {
	workqueue.TypedRateLimitingInterface[any]
	delays   map[any]time.Duration
	allCalls map[any][]time.Duration
}

func (r *delayRecorder) AddAfter(item any, delay time.Duration) {
	if r.delays != nil {
		r.delays[item] = delay
	}
	if r.allCalls == nil {
		r.allCalls = map[any][]time.Duration{}
	}
	r.allCalls[item] = append(r.allCalls[item], delay)
}

func TestLabelValueAndAutogenVAPName(t *testing.T) {
	labelTests := []struct {
		name  string
		input string
		exact string
	}{
		{name: "short label unchanged", input: "short-name", exact: "short-name"},
		{name: "long label truncated with hash", input: strings.Repeat("a", 70)},
		{name: "long label with trailing separator trimmed", input: strings.Repeat("a", 51) + "---" + strings.Repeat("b", 20)},
		{name: "all-hyphen prefix falls back to hash without leading hyphen", input: strings.Repeat("-", 64)},
	}
	for _, tt := range labelTests {
		t.Run(tt.name, func(t *testing.T) {
			got := labelValue(tt.input)
			assert.LessOrEqual(t, len(got), 63)
			assert.False(t, strings.HasPrefix(got, "-"), "must not start with leading hyphen: %s", got)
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
	// Explicit resource.version.group target forces extraction-mode autogen on release-1.20.
	vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"jobsets.v1alpha2.jobset.x-k8s.io"}

	staleBase := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-" + vpol.Name,
			UID:             types.UID("stale-base-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	staleBaseBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(staleBase.Name),
			UID:             types.UID("stale-base-binding-uid"),
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	staleAutogen := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            autogenVAPName(vpol.Name, "defaults"),
			UID:             types.UID("stale-autogen-uid"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}
	staleAutogenBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            constructBindingName(staleAutogen.Name),
			UID:             types.UID("stale-autogen-binding-uid"),
			Labels:          map[string]string{autogenSourceLabel: labelValue(vpol.Name)},
			OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
		},
	}

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, staleBase, staleBaseBinding, staleAutogen, staleAutogenBinding)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, vaps.Items, "extraction-mode policy must not leave native VAPs active")

	bindings, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, bindings.Items, "extraction-mode policy must not leave native VAPBindings active")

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
		require.Equal(t, 1, c.queue.Len(), "removing autogenSourceLabel on VAP must enqueue parent ValidatingPolicy")
		key, shutdown := c.queue.Get()
		require.False(t, shutdown)
		c.queue.Done(key)
		assert.Equal(t, "ValidatingPolicy/"+vpol.Name, key)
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
		require.Equal(t, 1, c.queue.Len(), "removing autogenSourceLabel on VAPBinding must enqueue parent ValidatingPolicy")
		key, shutdown := c.queue.Get()
		require.False(t, shutdown)
		c.queue.Done(key)
		assert.Equal(t, "ValidatingPolicy/"+vpol.Name, key)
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
		name             string
		initialGenerated bool
		statusConflict   bool
		shouldDelete     bool
		conflictOnUpdate bool
	}{
		{name: "autogen binding failure resets Generated=false and schedules retry", initialGenerated: false},
		{name: "autogen binding failure with status conflict propagates conflict error", initialGenerated: false, statusConflict: true},
		{name: "shouldDelete status failure propagates error", initialGenerated: true, shouldDelete: true, statusConflict: true},
		{name: "transient error on already-generated policy preserves status and VAPs", initialGenerated: true, conflictOnUpdate: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.UID = types.UID("vpol-entry-err-uid")
			vpol.Status.Generated = tt.initialGenerated
			if tt.shouldDelete {
				vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)
			}

			var existingObjects []runtime.Object
			if tt.shouldDelete || tt.conflictOnUpdate {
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
						Name:            constructBindingName(baseVAP.Name),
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
				existingObjects = append(existingObjects, baseVAP, baseBinding, autogenVAP, autogenBinding)
			}

			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, existingObjects...)
			queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
			c.queue = queue

			if !tt.shouldDelete && !tt.conflictOnUpdate {
				kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
					createAction := action.(k8stesting.CreateAction)
					b := createAction.GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
					if strings.HasPrefix(b.Name, "autogen-vpol-") {
						return true, nil, errors.New("autogen binding create failed")
					}
					return false, nil, nil
				})
			}

			if tt.conflictOnUpdate {
				kubeClient.PrependReactor("update", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
					upd := action.(k8stesting.UpdateAction).GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicy)
					if strings.HasPrefix(upd.Name, "autogen-vpol-") {
						return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, upd.Name, errors.New("stale conflict"))
					}
					return false, nil, nil
				})
			}

			var deleteActions []string
			if tt.statusConflict || tt.conflictOnUpdate {
				kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
					deleteActions = append(deleteActions, "vap/"+action.(k8stesting.DeleteAction).GetName())
					return false, nil, nil
				})
				kubeClient.PrependReactor("delete", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
					deleteActions = append(deleteActions, "binding/"+action.(k8stesting.DeleteAction).GetName())
					return false, nil, nil
				})
			}
			if tt.statusConflict {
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
				assert.Equal(t, tt.initialGenerated, updated.Status.Generated, "status.generated must remain unchanged after failed status write")
			} else if tt.conflictOnUpdate {
				assert.True(t, apierrors.IsConflict(err), "expected conflict error, got %v", err)
				assert.Empty(t, deleteActions, "working VAPs must not be deleted on transient error")
				updated, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
				require.NoError(t, getErr)
				assert.True(t, updated.Status.Generated, "status.generated must remain true on transient error")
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
	matchPolicy := admissionregistrationv1.Exact
	vpol.Spec.MatchConstraints.MatchPolicy = &matchPolicy
	vpol.Spec.MatchConstraints.NamespaceSelector = &metav1.LabelSelector{
		MatchLabels: map[string]string{"env": "prod"},
	}

	autogenSpec := vpol.Spec.DeepCopy()
	autogenSpec.MatchConstraints.MatchPolicy = nil
	autogenSpec.MatchConstraints.NamespaceSelector = nil
	autogenCfg := policiesv1beta1.ValidatingPolicyAutogen{
		Spec: autogenSpec,
	}

	t.Run("copies MatchPolicy and NamespaceSelector and passes through non-CEL exception", func(t *testing.T) {
		c, kubeClient, _ := newVAPTestController(t, vpol)
		nonCELEx := engineapi.NewCELPolicyException(nil)
		vapName := autogenVAPName(vpol.Name, "defaults")
		require.NoError(t, c.reconcileAutogenVAP(ctx, vpol, vapName, "defaults", autogenCfg, []engineapi.GenericException{nonCELEx}, nil))

		got, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, vpol.Spec.MatchConstraints.MatchPolicy, got.Spec.MatchConstraints.MatchPolicy)
		assert.Equal(t, vpol.Spec.MatchConstraints.NamespaceSelector, got.Spec.MatchConstraints.NamespaceSelector)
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
						ObjectMeta: metav1.ObjectMeta{
							Name:            "vpol-" + vpol.Name,
							UID:             types.UID("stale-base-uid"),
							OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
						},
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

	c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)
	_, createErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, foreignDefaultsVAP, metav1.CreateOptions{})
	require.NoError(t, createErr)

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

				c, kubeClient, _ := newVAPTestController(t, vpol)
				_, createErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, foreignDefaultsVAP, metav1.CreateOptions{})
				require.NoError(t, createErr)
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

func TestHandleVAPGeneration_ShouldDeleteOwnershipAndErrorJoining(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-del-uid")
	vpol.Spec.AutogenConfiguration.ValidatingAdmissionPolicy.Enabled = ptr.To(false)
	vpol.Status.Generated = true

	t.Run("leaves foreign base VAP and binding untouched while deleting owned autogen resources", func(t *testing.T) {
		foreignBaseVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				UID:             types.UID("foreign-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
			},
		}
		foreignBaseBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(foreignBaseVAP.Name),
				UID:             types.UID("foreign-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
			},
		}
		ownedAutogenVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            autogenVAPName(vpol.Name, "defaults"),
				UID:             types.UID("owned-autogen-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		c, kubeClient, _ := newVAPTestController(t, vpol, foreignBaseVAP, foreignBaseBinding, ownedAutogenVAP)
		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, foreignBaseVAP.Name, metav1.GetOptions{})
		assert.NoError(t, err, "foreign base VAP must remain untouched")
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, foreignBaseBinding.Name, metav1.GetOptions{})
		assert.NoError(t, err, "foreign base binding must remain untouched")
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, ownedAutogenVAP.Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "owned autogen VAP must be deleted")
	})

	t.Run("deletes autogen VAPs even when base VAP or binding delete fails", func(t *testing.T) {
		ownedBaseVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				UID:             types.UID("owned-base-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		ownedBaseBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(ownedBaseVAP.Name),
				UID:             types.UID("owned-base-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		ownedAutogenVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            autogenVAPName(vpol.Name, "defaults"),
				UID:             types.UID("owned-autogen-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		c, kubeClient, _ := newVAPTestController(t, vpol, ownedBaseVAP, ownedBaseBinding, ownedAutogenVAP)
		kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.DeleteAction).GetName() == ownedBaseVAP.Name {
				return true, nil, errors.New("base vap delete failed")
			}
			return false, nil, nil
		})
		kubeClient.PrependReactor("delete", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.DeleteAction).GetName() == ownedBaseBinding.Name {
				return true, nil, errors.New("base binding delete failed")
			}
			return false, nil, nil
		})

		err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "base vap delete failed")
		assert.Contains(t, err.Error(), "base binding delete failed")
		_, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, ownedAutogenVAP.Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(getErr), "autogen VAP must still be deleted when base delete fails")
	})
}

func TestHandleVAPGeneration_UpfrontOwnershipAndUnresolvedController(t *testing.T) {
	ctx := context.Background()

	foreignCases := []struct {
		name           string
		foreignObject  func(vpol *policiesv1beta1.ValidatingPolicy) runtime.Object
		wantVAPCount   int
		wantVAPNameOpt string
	}{
		{
			name: "foreign base VAP takes shouldDelete without creating autogen resources",
			foreignObject: func(vpol *policiesv1beta1.ValidatingPolicy) runtime.Object {
				return &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "vpol-" + vpol.Name,
						UID:             types.UID("foreign-base-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
					},
				}
			},
			wantVAPCount:   1,
			wantVAPNameOpt: "vpol-disallow-privilege-escalation",
		},
		{
			name: "foreign autogen VAP takes shouldDelete without creating base VAP",
			foreignObject: func(vpol *policiesv1beta1.ValidatingPolicy) runtime.Object {
				return &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:            autogenVAPName(vpol.Name, "defaults"),
						UID:             types.UID("foreign-autogen-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
					},
				}
			},
			wantVAPCount:   1,
			wantVAPNameOpt: "autogen-vpol-disallow-privilege-escalation-defaults",
		},
		{
			name: "foreign base binding takes shouldDelete without creating base VAP",
			foreignObject: func(vpol *policiesv1beta1.ValidatingPolicy) runtime.Object {
				return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name:            constructBindingName("vpol-" + vpol.Name),
						UID:             types.UID("foreign-base-binding-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
					},
				}
			},
			wantVAPCount: 0,
		},
		{
			name: "foreign autogen binding takes shouldDelete without creating base VAP",
			foreignObject: func(vpol *policiesv1beta1.ValidatingPolicy) runtime.Object {
				return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name:            constructBindingName(autogenVAPName(vpol.Name, "defaults")),
						UID:             types.UID("foreign-autogen-binding-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
					},
				}
			},
			wantVAPCount: 0,
		},
	}

	for _, tt := range foreignCases {
		t.Run(tt.name, func(t *testing.T) {
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.UID = types.UID("vpol-upfront-uid")
			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, tt.foreignObject(vpol))
			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

			vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, vaps.Items, tt.wantVAPCount)
			if tt.wantVAPNameOpt != "" {
				assert.Equal(t, tt.wantVAPNameOpt, vaps.Items[0].Name)
			}

			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.False(t, updated.Status.Generated)
		})
	}

	controllerCases := []struct {
		name          string
		setup         func(vpol *policiesv1beta1.ValidatingPolicy)
		wantGenerated bool
		wantVAPCount  int
	}{
		{
			name: "unresolved bare controller name takes shouldDelete to preserve webhook coverage",
			setup: func(vpol *policiesv1beta1.ValidatingPolicy) {
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments", "nonexistentcustomcrd"}
			},
			wantGenerated: false,
			wantVAPCount:  0,
		},
		{
			name: "unresolved controller is ignored when pod-controller autogen is disabled",
			setup: func(vpol *policiesv1beta1.ValidatingPolicy) {
				vpol.Spec.AutogenConfiguration.PodControllers.Enabled = ptr.To(false)
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"nonexistentcustomcrd"}
			},
			wantGenerated: true,
			wantVAPCount:  1,
		},
		{
			name: "unresolved controller is ignored when ObjectSelector disables pod-controller autogen",
			setup: func(vpol *policiesv1beta1.ValidatingPolicy) {
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"nonexistentcustomcrd"}
				vpol.Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
			},
			wantGenerated: true,
			wantVAPCount:  1,
		},
		{
			name: "nil PodControllers autogen configuration generates base and default autogen VAPs",
			setup: func(vpol *policiesv1beta1.ValidatingPolicy) {
				vpol.Spec.AutogenConfiguration.PodControllers = nil
			},
			wantGenerated: true,
			wantVAPCount:  3,
		},
	}

	for _, tt := range controllerCases {
		t.Run(tt.name, func(t *testing.T) {
			vpol := disallowPrivilegeEscalationVpol(nil)
			vpol.UID = types.UID("vpol-ctrl-uid")
			tt.setup(vpol)

			c, kubeClient, kyvernoClient := newVAPTestController(t, vpol)
			require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

			vaps, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Len(t, vaps.Items, tt.wantVAPCount)

			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantGenerated, updated.Status.Generated)
		})
	}
}

func TestHandleVAPGeneration_RecreatesStaleCachedAutogenFromAPI(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-recreate-stale-uid")

	c, kubeClient, _ := newVAPTestController(t, vpol)
	require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	// Simulate out-of-band API deletion of an autogen VAP and binding while the informer cache still has them.
	autogenName := autogenVAPName(vpol.Name, "defaults")
	autogenBindingName := constructBindingName(autogenName)
	cachedVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, autogenName, metav1.GetOptions{})
	require.NoError(t, err)
	cachedVAP.ResourceVersion = "1"
	cachedBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, autogenBindingName, metav1.GetOptions{})
	require.NoError(t, err)
	cachedBinding.ResourceVersion = "1"

	// Recreate controller with cachedVAP & cachedBinding in informer listers, but NOT in kubeClient API.
	baseVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	baseVAP.ResourceVersion = "1"
	baseBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName(baseVAP.Name), metav1.GetOptions{})
	require.NoError(t, err)
	baseBinding.ResourceVersion = "1"

	c2, kubeClient2, kyvernoClient2 := newVAPTestController(t, vpol, baseVAP, baseBinding, cachedVAP, cachedBinding)
	require.NoError(t, kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, autogenName, metav1.DeleteOptions{}))
	require.NoError(t, kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, autogenBindingName, metav1.DeleteOptions{}))

	require.NoError(t, c2.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

	recreatedVAP, err := kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, autogenName, metav1.GetOptions{})
	require.NoError(t, err, "missing autogen VAP in API must be recreated despite stale informer cache")
	assert.NotEmpty(t, recreatedVAP.Name)

	recreatedBinding, err := kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, autogenBindingName, metav1.GetOptions{})
	require.NoError(t, err, "missing autogen binding in API must be recreated despite stale informer cache")
	assert.NotEmpty(t, recreatedBinding.Name)

	updated, err := kyvernoClient2.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updated.Status.Generated)

	t.Run("non-NotFound live Get errors on cached autogen VAP or binding are returned", func(t *testing.T) {
		for _, resource := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"} {
			t.Run(resource, func(t *testing.T) {
				cErr, kubeErrClient, _ := newVAPTestController(t, vpol, baseVAP, baseBinding, cachedVAP, cachedBinding)
				kubeErrClient.PrependReactor("get", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.(k8stesting.GetAction).GetName() == autogenName || action.(k8stesting.GetAction).GetName() == autogenBindingName {
						return true, nil, errors.New("injected live get error")
					}
					return false, nil, nil
				})
				err := cErr.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "injected live get error")
			})
		}
	})
}

type denyVAPAuthChecker struct {
	permissiveAuthChecker
	denyVAP     bool
	denyBinding bool
}

func (d denyVAPAuthChecker) Check(ctx context.Context, group, version, resource, subresource, namespace, name, verb string) (*checker.AuthResult, error) {
	if d.denyVAP && resource == "validatingadmissionpolicies" {
		return &checker.AuthResult{Allowed: false}, nil
	}
	if d.denyBinding && resource == "validatingadmissionpolicybindings" {
		return &checker.AuthResult{Allowed: false}, nil
	}
	return d.permissiveAuthChecker.Check(ctx, group, version, resource, subresource, namespace, name, verb)
}

func TestHandleVAPGeneration_ListerAndPermissionFailurePaths(t *testing.T) {
	ctx := context.Background()

	t.Run("nil vapLister status update failure returns error and schedules retry", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		c, _, kyvernoClient := newVAPTestController(t, vpol)
		c.vapLister = nil
		c.vapbindingLister = nil
		queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
		c.queue = queue

		kyvernoClient.PrependReactor("update", "validatingpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "status" {
				return true, nil, errors.New("status update failed")
			}
			return false, nil, nil
		})

		err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "status update failed")
		assert.Contains(t, queue.allCalls["ValidatingPolicy/"+vpol.Name], 10*time.Second)
	})

	permTests := []struct {
		name        string
		checker     denyVAPAuthChecker
		wantMessage string
	}{
		{
			name:        "insufficient VAP permissions writes status and schedules retry",
			checker:     denyVAPAuthChecker{denyVAP: true},
			wantMessage: "insufficient permissions to generate ValidatingAdmissionPolicies",
		},
		{
			name:        "insufficient VAPBinding permissions writes status and schedules retry",
			checker:     denyVAPAuthChecker{denyBinding: true},
			wantMessage: "insufficient permissions to generate ValidatingAdmissionPolicyBindings",
		},
	}
	for _, tt := range permTests {
		t.Run(tt.name, func(t *testing.T) {
			vpol := disallowPrivilegeEscalationVpol(nil)
			c, _, kyvernoClient := newVAPTestController(t, vpol)
			c.checker = tt.checker
			queue := &delayRecorder{delays: map[any]time.Duration{}, allCalls: map[any][]time.Duration{}}
			c.queue = queue

			err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMessage)
			assert.Contains(t, queue.allCalls["ValidatingPolicy/"+vpol.Name], 10*time.Second)

			updated, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			assert.False(t, updated.Status.Generated)
		})
	}
}

func TestHandleVAPGeneration_BaseStaleCacheAndPruneResilience(t *testing.T) {
	ctx := context.Background()

	t.Run("recreates base VAP and binding deleted out-of-band despite stale cache", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-base-stale-uid")
		vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}

		staleBaseVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				UID:             types.UID("stale-base-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		staleBaseBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(staleBaseVAP.Name),
				UID:             types.UID("stale-base-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		c, kubeClient, _ := newVAPTestController(t, vpol, staleBaseVAP, staleBaseBinding)
		require.NoError(t, kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, staleBaseVAP.Name, metav1.DeleteOptions{}))
		require.NoError(t, kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, staleBaseBinding.Name, metav1.DeleteOptions{}))

		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))

		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, staleBaseVAP.Name, metav1.GetOptions{})
		assert.NoError(t, err, "base VAP deleted out-of-band must be recreated")
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, staleBaseBinding.Name, metav1.GetOptions{})
		assert.NoError(t, err, "base binding deleted out-of-band must be recreated")
	})

	t.Run("AlreadyExists fallback updates owned base VAP and binding when cache lags", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-base-already-exists-uid")
		vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}

		c, kubeClient, _ := newVAPTestController(t, vpol)
		uncachedVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				UID:             types.UID("uncached-base-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		uncachedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(uncachedVAP.Name),
				UID:             types.UID("uncached-base-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, uncachedVAP, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, uncachedBinding, metav1.CreateOptions{})
		require.NoError(t, err)

		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol)))
		gotVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, uncachedVAP.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, gotVAP.Spec.MatchConstraints)
		assert.NotEmpty(t, gotVAP.Spec.MatchConstraints.ResourceRules, "AlreadyExists fallback must update base VAP matchConstraints")
		gotBinding, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, uncachedBinding.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, uncachedVAP.Name, gotBinding.Spec.PolicyName, "AlreadyExists fallback must update base binding PolicyName")
	})

	t.Run("AlreadyExists foreign base VAP or binding is refused", func(t *testing.T) {
		for _, resource := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"} {
			t.Run(resource, func(t *testing.T) {
				vpol := disallowPrivilegeEscalationVpol(nil)
				vpol.UID = types.UID("vpol-base-foreign-race-uid")
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}

				c, kubeClient, _ := newVAPTestController(t, vpol)
				if resource == "validatingadmissionpolicies" {
					_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
						ObjectMeta: metav1.ObjectMeta{
							Name:            "vpol-" + vpol.Name,
							UID:             types.UID("foreign-race-vap-uid"),
							ResourceVersion: "1",
							OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
						},
					}, metav1.CreateOptions{})
					require.NoError(t, err)
				} else {
					_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{
							Name:            constructBindingName("vpol-" + vpol.Name),
							UID:             types.UID("foreign-race-binding-uid"),
							ResourceVersion: "1",
							OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
						},
					}, metav1.CreateOptions{})
					require.NoError(t, err)
				}

				err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
				assert.ErrorIs(t, err, errForeignOwnership)
				if resource == "validatingadmissionpolicies" {
					gotVAP, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+vpol.Name, metav1.GetOptions{})
					require.NoError(t, getErr)
					assert.Equal(t, types.UID("foreign-race-vap-uid"), gotVAP.UID)
					assert.Equal(t, []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}}, gotVAP.OwnerReferences)
				} else {
					gotBinding, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, constructBindingName("vpol-"+vpol.Name), metav1.GetOptions{})
					require.NoError(t, getErr)
					assert.Equal(t, types.UID("foreign-race-binding-uid"), gotBinding.UID)
					assert.Equal(t, []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}}, gotBinding.OwnerReferences)
				}
			})
		}
	})

	t.Run("non-NotFound live Get errors on cached base VAP or binding are returned", func(t *testing.T) {
		for _, resource := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"} {
			t.Run(resource, func(t *testing.T) {
				vpol := disallowPrivilegeEscalationVpol(nil)
				vpol.UID = types.UID("vpol-base-liveget-err-uid")
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
				cachedVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "vpol-" + vpol.Name,
						UID:             types.UID("cached-base-vap-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
					},
				}
				cachedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{
						Name:            constructBindingName(cachedVAP.Name),
						UID:             types.UID("cached-base-binding-uid"),
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
					},
				}
				c, kubeClient, _ := newVAPTestController(t, vpol, cachedVAP, cachedBinding)
				kubeClient.PrependReactor("get", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("injected base live get error")
				})
				err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "injected base live get error")
			})
		}
	})

	t.Run("pruneStaleAutogenVAPs ignores 409 Conflict on UID precondition and joins errors", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-prune-resilience-uid")
		staleVAP1 := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            autogenVAPName(vpol.Name, "stale1"),
				UID:             types.UID("stale1-uid"),
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		staleVAP2 := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            autogenVAPName(vpol.Name, "stale2"),
				UID:             types.UID("stale2-uid"),
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		staleBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(staleVAP2.Name),
				UID:             types.UID("stale-binding-uid"),
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}

		c, kubeClient, _ := newVAPTestController(t, vpol, staleVAP1, staleVAP2, staleBinding)
		kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			name := action.(k8stesting.DeleteAction).GetName()
			if name == staleVAP1.Name {
				return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, name, errors.New("uid mismatch"))
			}
			if name == staleVAP2.Name {
				return true, nil, errors.New("stale2 delete failed")
			}
			return false, nil, nil
		})

		err := c.pruneStaleAutogenVAPs(ctx, vpol.UID, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), staleVAP1.Name, "409 Conflict on UID precondition must be ignored")
		assert.Contains(t, err.Error(), "stale2 delete failed")
		_, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, staleBinding.Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(getErr), "remaining stale binding must still be deleted after earlier VAP delete error")
	})

	t.Run("teardownForeignBase preserves unverified foreign VAP and deletes owned base binding", func(t *testing.T) {
		// Case 1: Cache misses base VAP, API actually holds a foreign VAP, and cached owned binding was replaced by a foreign one in API -> foreign VAP must NOT be deleted.
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-teardown-unverified-vap-uid")
		vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
		cachedOwnedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName("vpol-" + vpol.Name),
				UID:             types.UID("cached-owned-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		c, kubeClient, _ := newVAPTestController(t, vpol, cachedOwnedBinding)
		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				UID:             types.UID("uncached-foreign-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cachedOwnedBinding.Name,
				UID:             types.UID("foreign-binding-uid"),
				ResourceVersion: "2",
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
			},
		}, metav1.UpdateOptions{})
		require.NoError(t, err)

		err = c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.Error(t, err)
		assert.ErrorIs(t, err, errForeignOwnership)
		gotVAP, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+vpol.Name, metav1.GetOptions{})
		require.NoError(t, getErr, "unverified foreign VAP missed by cache must not be deleted")
		assert.Equal(t, types.UID("uncached-foreign-vap-uid"), gotVAP.UID)

		// Case 2: Cached owned base VAP was replaced by a foreign VAP in API while this policy still owns its base binding -> owned base binding must be deleted.
		vpol2 := disallowPrivilegeEscalationVpol(nil)
		vpol2.Name = "test-vpol-foreign-vap-owned-binding"
		vpol2.UID = types.UID("vpol-owned-binding-uid")
		vpol2.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
		cachedOwnedVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol2.Name,
				UID:             types.UID("cached-owned-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol2.Name, UID: vpol2.UID}},
			},
		}
		ownedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(cachedOwnedVAP.Name),
				UID:             types.UID("owned-base-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol2.Name, UID: vpol2.UID}},
			},
		}
		c2, kubeClient2, _ := newVAPTestController(t, vpol2, cachedOwnedVAP, ownedBinding)
		_, err = kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cachedOwnedVAP.Name,
				UID:             types.UID("foreign-vap-uid"),
				ResourceVersion: "2",
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
			},
		}, metav1.UpdateOptions{})
		require.NoError(t, err)
		err = c2.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol2))
		require.Error(t, err)
		assert.ErrorIs(t, err, errForeignOwnership)
		_, getErr = kubeClient2.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, ownedBinding.Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(getErr), "owned base binding must be deleted when base VAP is foreign")
	})

	t.Run("adding new autogen target on already-generated policy falls back to generated=false on Create failure", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments", "cronjobs"}
		vpol.UID = types.UID("vpol-new-target-fail-uid")
		vpol.Status.Generated = true

		// Existing deployments autogen VAP + binding are already present, but cronjobs is newly added and missing.
		depVAPName := autogenVAPName(vpol.Name, "deployments")
		depVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            depVAPName,
				UID:             types.UID("dep-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		depBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName(depVAPName),
				UID:             types.UID("dep-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		c, kubeClient, kyvernoClient := newVAPTestController(t, vpol, depVAP, depBinding)
		cronBindingName := constructBindingName(autogenVAPName(vpol.Name, "cronjobs"))
		kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
			if obj.Name == cronBindingName {
				return true, nil, errors.New("injected cronjob binding create failure")
			}
			return false, nil, nil
		})

		err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "injected cronjob binding create failure")

		updatedVpol, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, getErr)
		assert.False(t, updatedVpol.Status.Generated, "status.generated must flip to false so webhook covers the new target")
	})

	t.Run("cleanupFailedAutogenVAPs skips Delete when base refs are empty", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-empty-refs-uid")
		c, kubeClient, _ := newVAPTestController(t, vpol)

		var deleteCalls int
		kubeClient.PrependReactor("delete", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
			deleteCalls++
			return false, nil, nil
		})

		err := c.cleanupFailedAutogenVAPs(ctx, createdAutogenRef{}, createdAutogenRef{}, vpol.UID, createdAutogenResources{})
		require.NoError(t, err)
		assert.Equal(t, 0, deleteCalls, "empty base refs must not trigger Delete calls")
	})

	t.Run("teardownForeignBase deletes owned base VAP missed by cache when binding is foreign", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-teardown-owned-vap-uid")
		vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
		cachedOwnedBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            constructBindingName("vpol-" + vpol.Name),
				UID:             types.UID("cached-owned-binding-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}
		c, kubeClient, _ := newVAPTestController(t, vpol, cachedOwnedBinding)
		// Seed owned base VAP only in API (missed by informer cache) and replace binding in API with foreign.
		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "vpol-" + vpol.Name,
				UID:             types.UID("uncached-owned-vap-uid"),
				ResourceVersion: "1",
				OwnerReferences: []metav1.OwnerReference{{Name: vpol.Name, UID: vpol.UID}},
			},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cachedOwnedBinding.Name,
				UID:             types.UID("foreign-binding-uid"),
				ResourceVersion: "2",
				OwnerReferences: []metav1.OwnerReference{{Name: "other", UID: types.UID("other-uid")}},
			},
		}, metav1.UpdateOptions{})
		require.NoError(t, err)

		err = c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.Error(t, err)
		assert.ErrorIs(t, err, errForeignOwnership)
		_, getErr := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-"+vpol.Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(getErr), "owned base VAP missed by cache must be deleted")
	})

	t.Run("base VAP and binding Create and AlreadyExists Get errors are returned", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			resource string
			react    func(kubeClient *kubefake.Clientset)
		}{
			{
				name:     "base VAP Create error",
				resource: "validatingadmissionpolicies",
				react: func(kubeClient *kubefake.Clientset) {
					kubeClient.PrependReactor("create", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, errors.New("injected base vap create error")
					})
				},
			},
			{
				name:     "base VAP AlreadyExists Get error",
				resource: "validatingadmissionpolicies",
				react: func(kubeClient *kubefake.Clientset) {
					kubeClient.PrependReactor("create", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "validatingadmissionpolicies"}, "vpol-test")
					})
					kubeClient.PrependReactor("get", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, errors.New("injected base vap get error")
					})
				},
			},
			{
				name:     "base binding Create error",
				resource: "validatingadmissionpolicybindings",
				react: func(kubeClient *kubefake.Clientset) {
					kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, errors.New("injected base binding create error")
					})
				},
			},
			{
				name:     "base binding AlreadyExists Get error",
				resource: "validatingadmissionpolicybindings",
				react: func(kubeClient *kubefake.Clientset) {
					kubeClient.PrependReactor("create", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "validatingadmissionpolicybindings"}, "vpol-test-binding")
					})
					kubeClient.PrependReactor("get", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, errors.New("injected base binding get error")
					})
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vpol := disallowPrivilegeEscalationVpol(nil)
				vpol.UID = types.UID("vpol-base-err-uid")
				vpol.Spec.AutogenConfiguration.PodControllers.Controllers = []string{}
				c, kubeClient, _ := newVAPTestController(t, vpol)
				tc.react(kubeClient)
				err := c.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
				require.Error(t, err)
			})
		}
	})

	t.Run("hasMissingAutogenChild detects missing VAP and missing binding", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-has-missing-uid")
		c, kubeClient, _ := newVAPTestController(t, vpol)

		depVAPName := autogenVAPName(vpol.Name, "deployments")
		configs := map[string]policiesv1beta1.ValidatingPolicyAutogen{
			vpolautogen.ExtractionReplacementsRef: {},
			"nil-spec":                            {},
			"deployments": {
				Spec: &policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: &admissionregistrationv1.MatchResources{},
				},
			},
		}
		assert.True(t, c.hasMissingAutogenChild(ctx, vpol, configs), "missing VAP must be detected")

		_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: depVAPName},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		assert.True(t, c.hasMissingAutogenChild(ctx, vpol, configs), "missing binding must be detected")

		_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: constructBindingName(depVAPName)},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		assert.False(t, c.hasMissingAutogenChild(ctx, vpol, configs), "all present must return false")
	})

	t.Run("pruneStaleAutogenVAPs joins vapLister and vapbindingLister list errors", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		vpol.UID = types.UID("vpol-lister-err-uid")
		c, _, _ := newVAPTestController(t, vpol)
		c.vapLister = errVAPLister{err: errors.New("vap list failed")}
		c.vapbindingLister = errVAPBindingLister{err: errors.New("binding list failed")}

		err := c.pruneStaleAutogenVAPs(ctx, vpol.UID, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "vap list failed")
		assert.Contains(t, err.Error(), "binding list failed")
	})
}

type errVAPLister struct {
	err error
}

func (e errVAPLister) List(labels.Selector) ([]*admissionregistrationv1.ValidatingAdmissionPolicy, error) {
	return nil, e.err
}

func (e errVAPLister) Get(string) (*admissionregistrationv1.ValidatingAdmissionPolicy, error) {
	return nil, e.err
}

type errVAPBindingLister struct {
	err error
}

func (e errVAPBindingLister) List(labels.Selector) ([]*admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
	return nil, e.err
}

func (e errVAPBindingLister) Get(string) (*admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
	return nil, e.err
}

type addRecorder struct {
	workqueue.TypedRateLimitingInterface[any]
	items []any
}

func (r *addRecorder) Add(item any) {
	r.items = append(r.items, item)
}

func TestVAPEventHandlers_AutogenSourceLabel(t *testing.T) {
	vpol := disallowPrivilegeEscalationVpol(nil)
	c, _, _ := newVAPTestController(t, vpol)
	rec := &addRecorder{}
	c.queue = rec

	ownerRef := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: vpol.Name}}
	oldVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "autogen-vpol-test",
			Labels:          map[string]string{autogenSourceLabel: vpol.Name},
			OwnerReferences: ownerRef,
		},
	}
	sameVAP := oldVAP.DeepCopy()
	driftedVAP := oldVAP.DeepCopy()
	driftedVAP.Labels[autogenSourceLabel] = "tampered"

	c.updateVAP(oldVAP, sameVAP)
	assert.Empty(t, rec.items, "identical spec and autogenSourceLabel must not enqueue")

	c.updateVAP(oldVAP, driftedVAP)
	assert.Equal(t, []any{"ValidatingPolicy/" + vpol.Name}, rec.items)

	rec.items = nil
	c.addVAP(oldVAP)
	c.deleteVAP(oldVAP)
	assert.Len(t, rec.items, 2)

	oldBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "autogen-vpol-test-binding",
			Labels:          map[string]string{autogenSourceLabel: vpol.Name},
			OwnerReferences: ownerRef,
		},
	}
	sameBinding := oldBinding.DeepCopy()
	driftedBinding := oldBinding.DeepCopy()
	driftedBinding.Labels[autogenSourceLabel] = "tampered"

	rec.items = nil
	c.updateVAPbinding(oldBinding, sameBinding)
	assert.Empty(t, rec.items, "identical spec and autogenSourceLabel must not enqueue")

	c.updateVAPbinding(oldBinding, driftedBinding)
	assert.Equal(t, []any{"ValidatingPolicy/" + vpol.Name}, rec.items)

	rec.items = nil
	c.addVAPbinding(oldBinding)
	c.deleteVAPbinding(oldBinding)
	assert.Len(t, rec.items, 2)

	// Missing owner policy in lister is a safe no-op.
	rec.items = nil
	missingVAP := oldVAP.DeepCopy()
	missingVAP.OwnerReferences[0].Name = "does-not-exist"
	missingBinding := oldBinding.DeepCopy()
	missingBinding.OwnerReferences[0].Name = "does-not-exist"
	c.enqueueVAP(missingVAP)
	c.enqueueVAPbinding(missingBinding)
	assert.Empty(t, rec.items)
}

func TestDeleteGeneratedVAP_ErrorPaths(t *testing.T) {
	ctx := context.Background()
	vpol := disallowPrivilegeEscalationVpol(nil)
	vpol.UID = types.UID("vpol-del-err-uid")
	vapName := "vpol-" + vpol.Name
	bindingName := constructBindingName(vapName)

	existingVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            vapName,
			UID:             types.UID("vap-uid"),
			OwnerReferences: []metav1.OwnerReference{{UID: vpol.UID}},
		},
	}
	existingBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            bindingName,
			UID:             types.UID("binding-uid"),
			OwnerReferences: []metav1.OwnerReference{{UID: vpol.UID}},
		},
	}

	t.Run("VAP delete error", func(t *testing.T) {
		c, kubeClient, _ := newVAPTestController(t, vpol, existingVAP, existingBinding)
		kubeClient.PrependReactor("delete", "validatingadmissionpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("vap delete failed")
		})
		err := c.deleteGeneratedVAP(ctx, vpol.Name, vpol.UID)
		require.ErrorContains(t, err, "vap delete failed")
	})

	t.Run("binding delete error", func(t *testing.T) {
		c, kubeClient, _ := newVAPTestController(t, vpol, existingVAP, existingBinding)
		kubeClient.PrependReactor("delete", "validatingadmissionpolicybindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("binding delete failed")
		})
		err := c.deleteGeneratedVAP(ctx, vpol.Name, vpol.UID)
		require.ErrorContains(t, err, "binding delete failed")
	})
}

func TestVAPAutogen_CoverageBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("checkExceptionCELCodePoints multi-condition overflow", func(t *testing.T) {
		ex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "multi-overflow"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{Name: "c1", Expression: strings.Repeat("a", 50000)},
					{Name: "c2", Expression: strings.Repeat("b", 50000)},
				},
			},
		}
		err := checkExceptionCELCodePoints(ex)
		require.ErrorContains(t, err, "exceeds CEL code point limit")
	})

	t.Run("canGenerateAutogenVAPs skips extraction and nil-spec configs", func(t *testing.T) {
		configs := map[string]policiesv1beta1.ValidatingPolicyAutogen{
			vpolautogen.ExtractionReplacementsRef: {Spec: &policiesv1beta1.ValidatingPolicySpec{}},
			"nil-spec":                            {},
		}
		ex := policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "ok-ex"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{Name: "m", Expression: "object.metadata.name == 'test'"},
				},
			},
		}
		ok, msg := canGenerateAutogenVAPs(configs, []policiesv1beta1.PolicyException{ex})
		assert.True(t, ok, msg)
	})

	t.Run("checkAutogenOwnership returns lister errors", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		configs, err := vpolautogen.Autogen(vpol)
		require.NoError(t, err)

		c, _, _ := newVAPTestController(t, vpol)
		c.vapLister = errVAPLister{err: errors.New("vap get err")}
		_, err = c.checkAutogenOwnership(vpol.Name, types.UID("uid"), configs)
		require.ErrorContains(t, err, "vap get err")

		c2, _, _ := newVAPTestController(t, vpol)
		c2.vapbindingLister = errVAPBindingLister{err: errors.New("binding get err")}
		_, err = c2.checkAutogenOwnership(vpol.Name, types.UID("uid"), configs)
		require.ErrorContains(t, err, "binding get err")
	})

	t.Run("cleanupFailedAutogenVAPs surfaces deleteAutogenVAPs error", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		c, _, _ := newVAPTestController(t, vpol)
		c.vapLister = errVAPLister{err: errors.New("autogen list err")}
		err := c.cleanupFailedAutogenVAPs(ctx, createdAutogenRef{}, createdAutogenRef{}, types.UID("uid"), createdAutogenResources{})
		require.ErrorContains(t, err, "autogen list err")
	})

	t.Run("handleVAPGeneration non-ValidatingPolicy and lister errors", func(t *testing.T) {
		vpol := disallowPrivilegeEscalationVpol(nil)
		c, _, _ := newVAPTestController(t, vpol)
		require.NoError(t, c.handleVAPGeneration(ctx, engineapi.NewMutatingPolicy(&policiesv1beta1.MutatingPolicy{})))

		cErrVAP, _, _ := newVAPTestController(t, vpol)
		cErrVAP.vapLister = errVAPLister{err: errors.New("vap lister boom")}
		err := cErrVAP.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.ErrorContains(t, err, "vap lister boom")

		cErrBinding, _, _ := newVAPTestController(t, vpol)
		cErrBinding.vapbindingLister = errVAPBindingLister{err: errors.New("binding lister boom")}
		err = cErrBinding.handleVAPGeneration(ctx, engineapi.NewValidatingPolicy(vpol))
		require.ErrorContains(t, err, "binding lister boom")
	})
}
