package policystatus

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	"github.com/kyverno/kyverno/pkg/controllers"
	"github.com/kyverno/kyverno/pkg/toggle"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// NamespacedDisabledMarkerName is the name of the controller that marks namespaced policies as not ready
	// while they are disabled.
	NamespacedDisabledMarkerName = "namespaced-policies-disabled-marker"

	// ConditionTypeNamespacedPoliciesEnabled is set to False on every Kyverno-owned namespaced policy while
	// namespaced policies are disabled. Without it, the policy keeps the status written before it was
	// disabled (usually ready: true), because no controller loads it anymore.
	ConditionTypeNamespacedPoliciesEnabled policiesv1beta1.PolicyConditionType = "NamespacedPoliciesEnabled"

	namespacedPoliciesDisabledReason  = "NamespacedPoliciesDisabled"
	namespacedPoliciesDisabledMessage = "Not enforced: namespaced policies are disabled (--" + toggle.EnableNamespacedPoliciesFlagName + "=false)."
)

// markNamespacedDisabled sets the disabled condition and marks the policy as not ready.
func markNamespacedDisabled(status *policiesv1beta1.ConditionStatus) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               string(ConditionTypeNamespacedPoliciesEnabled),
		Status:             metav1.ConditionFalse,
		Reason:             namespacedPoliciesDisabledReason,
		Message:            namespacedPoliciesDisabledMessage,
		LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second)),
	})
	ready := false
	status.Ready = &ready
	status.Message = namespacedPoliciesDisabledMessage
}

// clearNamespacedDisabled removes what markNamespacedDisabled set, once namespaced policies are enabled again.
// It does not touch Ready: the caller recomputes it from the remaining conditions.
func clearNamespacedDisabled(status *policiesv1beta1.ConditionStatus) {
	meta.RemoveStatusCondition(&status.Conditions, string(ConditionTypeNamespacedPoliciesEnabled))
	if status.Message == namespacedPoliciesDisabledMessage {
		status.Message = ""
	}
}

type statusObject[T any] interface {
	metav1.Object
	controllerutils.DeepCopy[T]
}

// updateConditionStatus applies fn to the condition status of each item and writes the status back when it changed.
func updateConditionStatus[T statusObject[T]](
	ctx context.Context,
	items []T,
	client func(namespace string) controllerutils.ObjectStatusClient[T],
	owned func(T) bool,
	conditionStatus func(T) *policiesv1beta1.ConditionStatus,
	fn func(*policiesv1beta1.ConditionStatus),
) error {
	var errs []error
	for _, item := range items {
		if !owned(item) {
			continue
		}
		err := controllerutils.UpdateStatus(ctx, item, client(item.GetNamespace()),
			func(p T) error {
				fn(conditionStatus(p))
				return nil
			},
			func(current, expect T) bool {
				return datautils.DeepEqual(*conditionStatus(current), *conditionStatus(expect))
			},
		)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func ptrs[T any](items []T) []*T {
	out := make([]*T, 0, len(items))
	for i := range items {
		out = append(out, &items[i])
	}
	return out
}

func ownedByKyverno(mode policiesv1beta1.EvaluationMode) bool {
	return celpolicies.IsKyvernoEvaluationMode(mode)
}

func always[T any](T) bool { return true }

// markNamespacedPoliciesDisabled marks every Kyverno-owned NamespacedValidatingPolicy,
// NamespacedImageValidatingPolicy, NamespacedMutatingPolicy and NamespacedGeneratingPolicy as not ready.
func markNamespacedPoliciesDisabled(ctx context.Context, client versioned.Interface) error {
	c := client.PoliciesV1beta1()
	list := metav1.ListOptions{}
	var errs []error
	if l, err := c.NamespacedValidatingPolicies("").List(ctx, list); err != nil {
		errs = append(errs, err)
	} else {
		errs = append(errs, updateConditionStatus(ctx, ptrs(l.Items),
			func(ns string) controllerutils.ObjectStatusClient[*policiesv1beta1.NamespacedValidatingPolicy] {
				return c.NamespacedValidatingPolicies(ns)
			},
			func(p *policiesv1beta1.NamespacedValidatingPolicy) bool {
				return ownedByKyverno(p.Spec.EvaluationMode())
			},
			func(p *policiesv1beta1.NamespacedValidatingPolicy) *policiesv1beta1.ConditionStatus {
				return &p.Status.ConditionStatus
			},
			markNamespacedDisabled,
		))
	}
	if l, err := c.NamespacedImageValidatingPolicies("").List(ctx, list); err != nil {
		errs = append(errs, err)
	} else {
		errs = append(errs, updateConditionStatus(ctx, ptrs(l.Items),
			func(ns string) controllerutils.ObjectStatusClient[*policiesv1beta1.NamespacedImageValidatingPolicy] {
				return c.NamespacedImageValidatingPolicies(ns)
			},
			func(p *policiesv1beta1.NamespacedImageValidatingPolicy) bool {
				return ownedByKyverno(p.Spec.EvaluationMode())
			},
			func(p *policiesv1beta1.NamespacedImageValidatingPolicy) *policiesv1beta1.ConditionStatus {
				return &p.Status.ConditionStatus
			},
			markNamespacedDisabled,
		))
	}
	if l, err := c.NamespacedMutatingPolicies("").List(ctx, list); err != nil {
		errs = append(errs, err)
	} else {
		errs = append(errs, updateConditionStatus(ctx, ptrs(l.Items),
			func(ns string) controllerutils.ObjectStatusClient[*policiesv1beta1.NamespacedMutatingPolicy] {
				return c.NamespacedMutatingPolicies(ns)
			},
			func(p *policiesv1beta1.NamespacedMutatingPolicy) bool { return ownedByKyverno(p.Spec.EvaluationMode()) },
			func(p *policiesv1beta1.NamespacedMutatingPolicy) *policiesv1beta1.ConditionStatus {
				return &p.Status.ConditionStatus
			},
			markNamespacedDisabled,
		))
	}
	if l, err := c.NamespacedGeneratingPolicies("").List(ctx, list); err != nil {
		errs = append(errs, err)
	} else {
		errs = append(errs, updateConditionStatus(ctx, ptrs(l.Items),
			func(ns string) controllerutils.ObjectStatusClient[*policiesv1beta1.NamespacedGeneratingPolicy] {
				return c.NamespacedGeneratingPolicies(ns)
			},
			always[*policiesv1beta1.NamespacedGeneratingPolicy],
			func(p *policiesv1beta1.NamespacedGeneratingPolicy) *policiesv1beta1.ConditionStatus {
				return &p.Status.ConditionStatus
			},
			markNamespacedDisabled,
		))
	}
	return errors.Join(errs...)
}

// syncNamespacedDeletingPolicies marks every NamespacedDeletingPolicy as not ready while namespaced policies are
// disabled, and removes the mark once they are enabled again. The deleting controller only rewrites this status
// when a policy runs, so the mark must also be cleared here, or it would stay until the next scheduled run.
func syncNamespacedDeletingPolicies(ctx context.Context, client versioned.Interface, enabled bool) error {
	c := client.PoliciesV1beta1()
	l, err := c.NamespacedDeletingPolicies("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	fn := markNamespacedDisabled
	if enabled {
		fn = func(status *policiesv1beta1.ConditionStatus) {
			if meta.FindStatusCondition(status.Conditions, string(ConditionTypeNamespacedPoliciesEnabled)) == nil {
				return
			}
			clearNamespacedDisabled(status)
			// deleting policies have no other readiness conditions
			status.Ready = nil
		}
	}
	return updateConditionStatus(ctx, ptrs(l.Items),
		func(ns string) controllerutils.ObjectStatusClient[*policiesv1beta1.NamespacedDeletingPolicy] {
			return c.NamespacedDeletingPolicies(ns)
		},
		always[*policiesv1beta1.NamespacedDeletingPolicy],
		func(p *policiesv1beta1.NamespacedDeletingPolicy) *policiesv1beta1.ConditionStatus {
			return &p.Status.ConditionStatus
		},
		fn,
	)
}

type namespacedDisabledMarker struct {
	logger       logr.Logger
	sync         func(context.Context) error
	initialDelay time.Duration
	maxDelay     time.Duration
}

// NewNamespacedDisabledMarker returns a controller for the admission controller. While namespaced policies are
// disabled, it marks the namespaced validating, image validating, mutating and generating policies as not ready.
// Once they are enabled again, the policy status controller removes the mark.
func NewNamespacedDisabledMarker(client versioned.Interface) controllers.Controller {
	return namespacedDisabledMarker{
		logger:       logger.WithName(NamespacedDisabledMarkerName),
		sync:         func(ctx context.Context) error { return markNamespacedPoliciesDisabled(ctx, client) },
		initialDelay: time.Second,
		maxDelay:     time.Minute,
	}
}

// NewNamespacedDeletingDisabledMarker returns the same controller for NamespacedDeletingPolicy, run by the
// cleanup controller, which owns that kind. It runs whether or not namespaced policies are enabled.
func NewNamespacedDeletingDisabledMarker(client versioned.Interface) controllers.Controller {
	return namespacedDisabledMarker{
		logger: logger.WithName(NamespacedDisabledMarkerName),
		sync: func(ctx context.Context) error {
			return syncNamespacedDeletingPolicies(ctx, client, toggle.EnableNamespacedPolicies.Enabled())
		},
		initialDelay: time.Second,
		maxDelay:     time.Minute,
	}
}

// Run syncs once, retrying at a capped interval until it succeeds or ctx is done. Disabling namespaced policies
// restarts the controllers, and no namespaced policy can be created while they are disabled, so one pass is enough.
func (m namespacedDisabledMarker) Run(ctx context.Context, _ int) {
	delay := m.initialDelay
	for {
		err := m.sync(ctx)
		if err == nil {
			return
		}
		m.logger.Error(err, "failed to update the status of namespaced policies, retrying", "after", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, m.maxDelay)
	}
}
