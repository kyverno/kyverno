package engine

import (
	"context"
	"strings"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// maxPolicyCachedMessageLength bounds the compile error copied into the condition message, so a
	// policy with many failing expressions can't push the status update past the API server limits.
	maxPolicyCachedMessageLength = 1024
	policyCachedMessage          = "Policy compiled and cached."
)

// UpdatePolicyCachedCondition records the result of compiling a policy in its PolicyCached
// condition. Every admission controller replica compiles policies on its own, so any replica that
// fails to compile a policy sets the condition to False, and a replica that later compiles it
// sets the condition back to True.
//
// The function writes only when the condition changes. A successful compile of a policy that has
// no PolicyCached condition writes nothing, which keeps the number of status writes from growing
// with the number of replicas.
//
// On a failure, the function also sets status.ready to false. On recovery, it leaves status.ready
// to the policy status controller, which recomputes it from all conditions when it sees the update.
//
// conditionStatus returns the ConditionStatus of the given object, which must be of the same type
// as policy. A conflict error is returned to the caller, so the reconcile is retried.
func UpdatePolicyCachedCondition(
	ctx context.Context,
	c client.Client,
	policy client.Object,
	conditionStatus func(client.Object) *policiesv1beta1.ConditionStatus,
	compileErr error,
) error {
	status := metav1.ConditionTrue
	message := policyCachedMessage
	if compileErr != nil {
		status = metav1.ConditionFalse
		message = "Policy failed to compile: " + compileErr.Error()
		if len(message) > maxPolicyCachedMessageLength {
			message = strings.ToValidUTF8(message[:maxPolicyCachedMessageLength-3], "") + "..."
		}
	}
	current := meta.FindStatusCondition(conditionStatus(policy).Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	if current == nil {
		if compileErr == nil {
			return nil
		}
	} else if current.Status == status && current.Message == message {
		return nil
	}
	// the policy usually comes from the manager cache, never modify it in place
	updated, ok := policy.DeepCopyObject().(client.Object)
	if !ok {
		return nil
	}
	updatedStatus := conditionStatus(updated)
	updatedStatus.SetReadyByCondition(policiesv1beta1.PolicyConditionTypePolicyCached, status, message)
	if compileErr != nil {
		ready := false
		updatedStatus.Ready = &ready
	}
	return c.Status().Update(ctx, updated)
}
