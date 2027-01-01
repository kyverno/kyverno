//go:build integration

package dpol_test

import (
	"context"
	"testing"
	"time"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/test/integration/framework"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A team keeps one ConfigMap out of a scheduled cleanup with a PolicyException whose
// matchConditions select it by name. The other ConfigMaps are deleted, the selected one is kept.
func TestDeletingPolicy_PolicyExceptionKeepsMatchingResource(t *testing.T) {
	ns := "dpol-polex-keep"
	framework.CreateNamespace(t, testEnv.KubeClient, ns)

	createConfigMap(t, "protected", ns, nil)
	createConfigMap(t, "stale-1", ns, nil)
	createConfigMap(t, "stale-2", ns, nil)

	policy := namespaceCleanupDpol("dpol-polex-keep", ns)
	createPolexWithCleanup(t, &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "keep-protected", Namespace: ns},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1alpha1.PolicyRef{{Name: policy.Name, Kind: "DeletingPolicy"}},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "only-protected",
				Expression: `object.metadata.name == "protected"`,
			}},
		},
	})
	createDpolWithCleanup(t, policy)
	triggerDpolExecution(t, policy.Name)

	requireConfigMapDeleted(t, ns, "stale-1")
	requireConfigMapDeleted(t, ns, "stale-2")
	waitForDpolRun(t, policy.Name)
	requireConfigMapExists(t, ns, "protected")
}

// An exception that names another policy must not shield resources from this one.
func TestDeletingPolicy_PolicyExceptionForOtherPolicyIsIgnored(t *testing.T) {
	ns := "dpol-polex-other"
	framework.CreateNamespace(t, testEnv.KubeClient, ns)

	createConfigMap(t, "target", ns, nil)

	policy := namespaceCleanupDpol("dpol-polex-other", ns)
	createPolexWithCleanup(t, &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "for-another-policy", Namespace: ns},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1alpha1.PolicyRef{{Name: "some-other-policy", Kind: "DeletingPolicy"}},
		},
	})
	createDpolWithCleanup(t, policy)
	triggerDpolExecution(t, policy.Name)

	requireConfigMapDeleted(t, ns, "target")
}

// An exception past its expiresAt no longer applies, so the resource it used to cover is deleted.
func TestDeletingPolicy_ExpiredPolicyExceptionDoesNotKeepResource(t *testing.T) {
	ns := "dpol-polex-expired"
	framework.CreateNamespace(t, testEnv.KubeClient, ns)

	createConfigMap(t, "formerly-protected", ns, nil)

	policy := namespaceCleanupDpol("dpol-polex-expired", ns)
	expired := metav1.NewTime(time.Now().Add(-time.Hour))
	createPolexWithCleanup(t, &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "expired-exception", Namespace: ns},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1alpha1.PolicyRef{{Name: policy.Name, Kind: "DeletingPolicy"}},
			ExpiresAt:  &expired,
		},
	})
	createDpolWithCleanup(t, policy)
	triggerDpolExecution(t, policy.Name)

	requireConfigMapDeleted(t, ns, "formerly-protected")
}

// A NamespacedDeletingPolicy takes an exception from its own namespace when the exception
// lists that namespace in spec.namespaces.
func TestNamespacedDeletingPolicy_PolicyExceptionKeepsMatchingResource(t *testing.T) {
	ns := "ndpol-polex-keep"
	framework.CreateNamespace(t, testEnv.KubeClient, ns)

	createConfigMap(t, "protected", ns, nil)
	createConfigMap(t, "stale", ns, nil)

	policy := &policiesv1beta1.NamespacedDeletingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ndpol-polex-keep", Namespace: ns},
		Spec: policiesv1beta1.DeletingPolicySpec{
			Schedule:         "* * * * *",
			MatchConstraints: configMapMatchRules(),
		},
	}
	createPolexWithCleanup(t, &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "keep-protected", Namespace: ns},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1alpha1.PolicyRef{{Name: policy.Name, Kind: "NamespacedDeletingPolicy"}},
			Namespaces: []string{ns},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "only-protected",
				Expression: `object.metadata.name == "protected"`,
			}},
		},
	})
	createNdpolWithCleanup(t, policy)
	triggerNdpolExecution(t, ns, policy.Name)

	requireConfigMapDeleted(t, ns, "stale")
	waitForNdpolRun(t, ns, policy.Name)
	requireConfigMapExists(t, ns, "protected")
}

// namespaceCleanupDpol returns a DeletingPolicy that deletes every ConfigMap in ns.
func namespaceCleanupDpol(name, ns string) *policiesv1beta1.DeletingPolicy {
	return &policiesv1beta1.DeletingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.DeletingPolicySpec{
			Schedule:         "* * * * *",
			MatchConstraints: configMapMatchRules(),
			Conditions: []admissionregistrationv1.MatchCondition{{
				Name:       "in-namespace",
				Expression: `object.metadata.namespace == "` + ns + `"`,
			}},
		},
	}
}

// createPolexWithCleanup creates a PolicyException, waits for the controller's exception
// lister to see it (the policy is compiled with its exceptions when it is reconciled), and
// registers cleanup.
func createPolexWithCleanup(t *testing.T, polex *policiesv1beta1.PolicyException) {
	t.Helper()
	client := testEnv.KyvernoClient.PoliciesV1beta1().PolicyExceptions(polex.Namespace)
	_, err := client.Create(context.Background(), polex, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = client.Delete(context.Background(), polex.Name, metav1.DeleteOptions{})
	})
	require.Eventually(t, func() bool {
		_, err := polexLister.PolicyExceptions(polex.Namespace).Get(polex.Name)
		return err == nil
	}, 5*time.Second, 100*time.Millisecond, "exception %s/%s not found in lister", polex.Namespace, polex.Name)
}

// waitForDpolRun waits until the controller has finished a run of the policy, which it
// records by setting a recent LastExecutionTime once every listed resource was processed.
// triggerDpolExecution sets that field to 2020, so a recent value means the run completed.
func waitForDpolRun(t *testing.T, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		pol, err := testEnv.KyvernoClient.PoliciesV1beta1().DeletingPolicies().Get(context.Background(), name, metav1.GetOptions{})
		return err == nil && time.Since(pol.Status.LastExecutionTime.Time) < time.Minute
	}, 15*time.Second, 200*time.Millisecond, "dpol %q did not finish a run", name)
}

// waitForNdpolRun is waitForDpolRun for a NamespacedDeletingPolicy.
func waitForNdpolRun(t *testing.T, namespace, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		pol, err := testEnv.KyvernoClient.PoliciesV1beta1().NamespacedDeletingPolicies(namespace).Get(context.Background(), name, metav1.GetOptions{})
		return err == nil && time.Since(pol.Status.LastExecutionTime.Time) < time.Minute
	}, 15*time.Second, 200*time.Millisecond, "ndpol %s/%s did not finish a run", namespace, name)
}

func requireConfigMapDeleted(t *testing.T, namespace, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := testEnv.KubeClient.CoreV1().ConfigMaps(namespace).Get(context.Background(), name, metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}, 15*time.Second, 200*time.Millisecond, "%s/%s should be deleted", namespace, name)
}

func requireConfigMapExists(t *testing.T, namespace, name string) {
	t.Helper()
	_, err := testEnv.KubeClient.CoreV1().ConfigMaps(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err, "%s/%s should have been kept", namespace, name)
}
