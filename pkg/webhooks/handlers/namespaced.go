package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	"github.com/kyverno/kyverno/pkg/toggle"
	admissionutils "github.com/kyverno/kyverno/pkg/utils/admission"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/sets"
)

const policiesGroup = "policies.kyverno.io"

// namespacedPolicyKinds are the tenant-authored policy kinds gated by the
// EnableNamespacedPolicies toggle. CEL PolicyException is deliberately not included: it has
// its own --enablePolicyException / --exceptionNamespace gates.
var namespacedPolicyKinds = sets.New(
	"NamespacedValidatingPolicy",
	"NamespacedMutatingPolicy",
	"NamespacedGeneratingPolicy",
	"NamespacedImageValidatingPolicy",
	"NamespacedDeletingPolicy",
)

// IsNamespacedPolicyKind reports whether group/kind is one of the namespaced policy kinds
// gated by the EnableNamespacedPolicies toggle.
func IsNamespacedPolicyKind(group, kind string) bool {
	return group == policiesGroup && namespacedPolicyKinds.Has(kind)
}

// WithNamespacedPolicyDenial denies creates, and updates that change spec, of namespaced
// policy kinds when the EnableNamespacedPolicies toggle is off. Deletes delegate to the inner
// handler. Updates that leave spec unchanged (labels, annotations, finalizers, no-op GitOps
// re-applies) are allowed without delegating, so the inactive spec is not revalidated and a
// policy that fails validation can still be relabeled or have its finalizers removed. It is
// chained inside WithSubResourceFilter(), so status subresource writes never reach it.
func (inner AdmissionHandler) WithNamespacedPolicyDenial(ctx context.Context) AdmissionHandler {
	return inner.withNamespacedPolicyDenial(toggle.FromContext(ctx).EnableNamespacedPolicies).WithTrace("NAMESPACED")
}

func (inner AdmissionHandler) withNamespacedPolicyDenial(enabled func() bool) AdmissionHandler {
	return func(ctx context.Context, logger logr.Logger, request AdmissionRequest, startTime time.Time) AdmissionResponse {
		allowed, err := decideNamespacedPolicyWrite(request.AdmissionRequest, enabled())
		if err != nil {
			logger.V(2).Info("namespaced policy write denied", "kind", request.Kind.Kind, "namespace", request.Namespace, "name", request.Name, "reason", err.Error())
			return admissionutils.Response(request.UID, err)
		}
		if allowed {
			return admissionutils.ResponseSuccess(request.UID)
		}
		return inner(ctx, logger, request, startTime)
	}
}

// decideNamespacedPolicyWrite returns a non-nil error when the request must be denied, and
// allowed=true when it must be answered with success without reaching the inner handler
// (an unchanged-spec update of a disabled namespaced policy). Otherwise the inner handler decides.
func decideNamespacedPolicyWrite(request admissionv1.AdmissionRequest, enabled bool) (allowed bool, err error) {
	if enabled || !IsNamespacedPolicyKind(request.Kind.Group, request.Kind.Kind) {
		return false, nil
	}
	switch request.Operation {
	case admissionv1.Delete, admissionv1.Connect:
		return false, nil
	}
	// Policies owned by another controller, such as Kyverno Authz, are not served by Kyverno and
	// are not gated. The policy webhook's match condition already filters them; this keeps the
	// gate correct if that condition is ever not applied.
	if !ownedByKyverno(request.Object.Raw) {
		return false, nil
	}
	switch request.Operation {
	case admissionv1.Update:
		if changed, err := specChanged(request); err == nil && !changed {
			return true, nil
		}
		// A decode error falls through to the same deny as a spec change.
	}
	return false, namespacedPolicyDisabledError(request.Kind.Kind)
}

func namespacedPolicyDisabledError(kind string) error {
	return fmt.Errorf(
		"namespaced policies are disabled: %s is not accepted for create, or for an update that changes spec; "+
			"to enable namespaced policies set the Helm value features.namespacedPolicies.enabled=true "+
			"(controller flag --%s=true)",
		kind, toggle.EnableNamespacedPoliciesFlagName,
	)
}

// ownedByKyverno reports whether Kyverno owns the policy's spec.evaluation.mode. An object that
// cannot be decoded is treated as owned, so it is gated rather than let through.
func ownedByKyverno(raw []byte) bool {
	var obj struct {
		Spec struct {
			Evaluation struct {
				Mode policiesv1beta1.EvaluationMode `json:"mode"`
			} `json:"evaluation"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return true
	}
	return celpolicies.IsKyvernoEvaluationMode(obj.Spec.Evaluation.Mode)
}

// specChanged compares the decoded spec of the old and new objects. Comparing decoded values
// rather than raw bytes makes the check independent of JSON key order and whitespace.
func specChanged(request admissionv1.AdmissionRequest) (bool, error) {
	type withSpec struct {
		Spec any `json:"spec"`
	}
	var oldObj, newObj withSpec
	if err := json.Unmarshal(request.OldObject.Raw, &oldObj); err != nil {
		return true, err
	}
	if err := json.Unmarshal(request.Object.Raw, &newObj); err != nil {
		return true, err
	}
	return !equality.Semantic.DeepEqual(oldObj.Spec, newObj.Spec), nil
}
