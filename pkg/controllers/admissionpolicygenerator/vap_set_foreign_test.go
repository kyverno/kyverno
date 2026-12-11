package admissionpolicygenerator

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// foreignPair returns the VAP and binding vpol-x-defaults owned by the policy named x-defaults.
func foreignPair() (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	owners := []metav1.OwnerReference{{Kind: "ValidatingPolicy", Name: "x-defaults", UID: "uid-x-defaults"}}
	return &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "vpol-x-defaults", UID: "foreign-vap", OwnerReferences: owners}},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "vpol-x-defaults-binding", UID: "foreign-binding", OwnerReferences: owners}}
}

// assertForeignUntouched checks that the foreign pair still belongs to x-defaults and was never written.
func assertForeignUntouched(t *testing.T, kube *kubefake.Clientset) {
	t.Helper()
	ctx := context.Background()
	vap, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, "vpol-x-defaults", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, vap.OwnerReferences, 1)
	assert.Equal(t, "x-defaults", vap.OwnerReferences[0].Name)
	assert.Empty(t, vap.Spec.Validations, "the foreign policy must not be rewritten")
	binding, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, "vpol-x-defaults-binding", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, binding.OwnerReferences, 1)
	assert.Equal(t, "x-defaults", binding.OwnerReferences[0].Name)
	assert.Empty(t, binding.Spec.PolicyName, "the foreign binding must not be rewritten")
	for _, action := range kube.Actions() {
		if action.GetVerb() == "update" || action.GetVerb() == "delete" {
			t.Errorf("unexpected %s of %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
}

// TestHandleVAPGeneration_ForeignObjectChecks guards each place the foreign-owner rule is enforced.
func TestHandleVAPGeneration_ForeignObjectChecks(t *testing.T) {
	newPolicy := func() *policiesv1beta1.ValidatingPolicy {
		vpol := fanoutVpol([]string{"deployments", "cronjobs"})
		vpol.Name = "x"
		return vpol
	}
	t.Run("a foreign binding alone blocks generation", func(t *testing.T) {
		vpol := newPolicy()
		_, binding := foreignPair()
		c, kube, _ := newVAPTestController(t, vpol, binding)
		err := generate(c, vpol)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `name conflict: ValidatingAdmissionPolicyBinding "vpol-x-defaults-binding" is owned by ValidatingPolicy "x-defaults"`)
		assert.Empty(t, vapNames(t, kube), "nothing is created for x")
		assert.False(t, policyStatus(t, c, "x").Generated)
	})
	t.Run("a foreign live policy the informer has not seen is not taken over", func(t *testing.T) {
		vpol := newPolicy()
		vap, _ := foreignPair()
		c, kube, _ := newVAPTestController(t, vpol)
		_, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(context.Background(), vap, metav1.CreateOptions{})
		require.NoError(t, err)
		kube.ClearActions()
		err = generate(c, vpol)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `name conflict: ValidatingAdmissionPolicy "vpol-x-defaults" is owned by ValidatingPolicy "x-defaults"`)
		status := policyStatus(t, c, "x")
		assert.False(t, status.Generated)
		assert.Contains(t, status.GetConditionStatus().Message, "skip generating ValidatingAdmissionPolicy: name conflict")
		got, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), vap.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "x-defaults", got.OwnerReferences[0].Name)
		assert.Empty(t, got.Spec.Validations)
	})
	t.Run("a foreign live binding the informer has not seen is not taken over", func(t *testing.T) {
		vpol := newPolicy()
		_, binding := foreignPair()
		c, kube, _ := newVAPTestController(t, vpol)
		_, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(context.Background(), binding, metav1.CreateOptions{})
		require.NoError(t, err)
		kube.ClearActions()
		err = generate(c, vpol)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `name conflict: ValidatingAdmissionPolicyBinding "vpol-x-defaults-binding" is owned by ValidatingPolicy "x-defaults"`)
		got, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.Background(), binding.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "x-defaults", got.OwnerReferences[0].Name)
		assert.Empty(t, got.Spec.PolicyName)
	})
	t.Run("a foreign pair that reaches the informer mid-reconcile is not taken over", func(t *testing.T) {
		vpol := newPolicy()
		c, kube, _ := newVAPTestController(t, vpol)
		vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		c.vapLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer)
		c.vapbindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer)
		foreignVAP, foreignBinding := foreignPair()
		done := false
		kube.PrependReactor("create", "validatingadmissionpolicies", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if !done && action.(clienttesting.CreateAction).GetObject().(metav1.Object).GetName() == "vpol-x" {
				done = true
				// the other policy's objects were created just before and reach the informer now,
				// after the conflict check has run
				_ = kube.Tracker().Add(foreignVAP.DeepCopy())
				_ = kube.Tracker().Add(foreignBinding.DeepCopy())
				_ = vapIndexer.Add(foreignVAP.DeepCopy())
				_ = bindingIndexer.Add(foreignBinding.DeepCopy())
			}
			return false, nil, nil
		})
		err := generate(c, vpol)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "name conflict")
		status := policyStatus(t, c, "x")
		assert.False(t, status.Generated)
		// the write-site conflict takes the same skip path as findConflict. The lister has not seen
		// the objects created this reconcile, so they are collected once it catches up, which the
		// 10s requeue triggers.
		assert.Equal(t, "skip generating ValidatingAdmissionPolicy: name conflict: ValidatingAdmissionPolicy \"vpol-x-defaults\" is owned by ValidatingPolicy \"x-defaults\"", status.GetConditionStatus().Message)
		assertForeignUntouched(t, kube)
		refreshListers(t, c, kube)
		require.Error(t, generate(c, vpol))
		assert.Equal(t, []string{"vpol-x-defaults"}, vapNames(t, kube), "only the foreign policy remains")
	})
	t.Run("only a foreign binding reaches the informer mid-reconcile", func(t *testing.T) {
		vpol := newPolicy()
		c, kube, _ := newVAPTestController(t, vpol)
		bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		c.vapbindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer)
		_, foreignBinding := foreignPair()
		done := false
		kube.PrependReactor("create", "validatingadmissionpolicies", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if !done && action.(clienttesting.CreateAction).GetObject().(metav1.Object).GetName() == "vpol-x-defaults" {
				done = true
				_ = kube.Tracker().Add(foreignBinding.DeepCopy())
				_ = bindingIndexer.Add(foreignBinding.DeepCopy())
			}
			return false, nil, nil
		})
		err := generate(c, vpol)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `ValidatingAdmissionPolicyBinding "vpol-x-defaults-binding" is owned by ValidatingPolicy "x-defaults"`)
		got, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.Background(), foreignBinding.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "x-defaults", got.OwnerReferences[0].Name)
		assert.Empty(t, got.Spec.PolicyName)
	})
}

// TestHandleVAPGeneration_StaleListerConflict checks that a resource-version conflict from a stale
// cached copy is retried against the live object and does not mark a generated policy not generated.
func TestHandleVAPGeneration_StaleListerConflict(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kube, kyvernoClient := generatedController(t, vpol)
	// the cached copies differ from what the controller wants, so every VAP is written
	vaps, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	stale := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for i := range vaps.Items {
		vaps.Items[i].Spec.Validations = nil
		// the live object differs too, so the retry has something to write
		vaps.Items[i].ResourceVersion = "live"
		_, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(context.Background(), &vaps.Items[i], metav1.UpdateOptions{})
		require.NoError(t, err)
		cached := vaps.Items[i].DeepCopy()
		cached.ResourceVersion = "stale"
		require.NoError(t, stale.Add(cached))
	}
	c.vapLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(stale)
	updates := map[string]int{}
	// only an update carrying the cached resource version is rejected, so the retry must use the live object
	kube.PrependReactor("update", "validatingadmissionpolicies", func(action clienttesting.Action) (bool, runtime.Object, error) {
		obj := action.(clienttesting.UpdateAction).GetObject().(metav1.Object)
		updates[obj.GetName()]++
		if obj.GetResourceVersion() == "stale" {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, obj.GetName(), nil)
		}
		return false, nil, nil
	})
	kyvernoClient.ClearActions()

	require.NoError(t, generate(c, cachedAs(vpol, true)))

	for _, name := range allVAPNames() {
		assert.Equal(t, 2, updates[name], "the conflicting update of %s is retried once against the live object", name)
		got, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, got.Spec.Validations, "the retry stores the desired spec of %s", name)
	}
	for _, update := range statusUpdates(kyvernoClient.Actions()) {
		got := update.(clienttesting.UpdateAction).GetObject().(*policiesv1beta1.ValidatingPolicy)
		assert.True(t, got.Status.Generated, "a stale cache must not flip the status")
	}
}

// TestHandleVAPGeneration_StaleListerConflictBinding is the binding counterpart of
// TestHandleVAPGeneration_StaleListerConflict.
func TestHandleVAPGeneration_StaleListerConflictBinding(t *testing.T) {
	vpol := fanoutVpol([]string{"deployments", "cronjobs"})
	c, kube, kyvernoClient := generatedController(t, vpol)
	bindings, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	stale := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for i := range bindings.Items {
		bindings.Items[i].Spec.ValidationActions = nil
		// the live object differs too, so the retry has something to write
		bindings.Items[i].ResourceVersion = "live"
		_, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(context.Background(), &bindings.Items[i], metav1.UpdateOptions{})
		require.NoError(t, err)
		cached := bindings.Items[i].DeepCopy()
		cached.ResourceVersion = "stale"
		require.NoError(t, stale.Add(cached))
	}
	c.vapbindingLister = admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(stale)
	updates := map[string]int{}
	// only an update carrying the cached resource version is rejected, so the retry must use the live object
	kube.PrependReactor("update", "validatingadmissionpolicybindings", func(action clienttesting.Action) (bool, runtime.Object, error) {
		obj := action.(clienttesting.UpdateAction).GetObject().(metav1.Object)
		updates[obj.GetName()]++
		if obj.GetResourceVersion() == "stale" {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings"}, obj.GetName(), nil)
		}
		return false, nil, nil
	})
	kyvernoClient.ClearActions()

	require.NoError(t, generate(c, cachedAs(vpol, true)))

	for _, name := range allVAPNames() {
		binding := constructBindingName(name)
		assert.Equal(t, 2, updates[binding], "the conflicting update of %s is retried once against the live object", binding)
		got, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(context.Background(), binding, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, got.Spec.ValidationActions, "the retry stores the desired spec of %s", binding)
	}
	for _, update := range statusUpdates(kyvernoClient.Actions()) {
		got := update.(clienttesting.UpdateAction).GetObject().(*policiesv1beta1.ValidatingPolicy)
		assert.True(t, got.Status.Generated, "a stale cache must not flip the status")
	}
}
