package policystatus

import (
	"context"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (c controller) updateNivpolStatus(ctx context.Context, nivpol *policiesv1beta1.NamespacedImageValidatingPolicy) error {
	updateFunc := func(nivpol *policiesv1beta1.NamespacedImageValidatingPolicy) error {
		p := engineapi.NewNamespacedImageValidatingPolicy(nivpol)
		// conditions
		conditionStatus := c.reconcileBeta1Conditions(ctx, p)
		ready := true
		for _, condition := range conditionStatus.Conditions {
			if condition.Status != metav1.ConditionTrue {
				ready = false
				break
			}
		}
		if conditionStatus.Ready == nil || conditionStatus.IsReady() != ready {
			conditionStatus.Ready = &ready
		}
		// autogen
		// On failure keep the last computed configs and still write the conditions, so a policy
		// the webhook registers without its pod controller rules reports WebhookConfigured=False.
		autogenStatus := nivpol.Status.Autogen
		if rules, err := ivpolAutogenFn(nivpol); err != nil {
			logger.Error(err, "failed to compute autogen configs, keeping the previous ones", "namespace", nivpol.GetNamespace(), "name", nivpol.GetName())
		} else {
			autogenStatus = policiesv1beta1.ImageValidatingPolicyAutogenStatus{Configs: rules}
		}
		// assign
		nivpol.Status = policiesv1beta1.ImageValidatingPolicyStatus{
			ConditionStatus: *conditionStatus,
			Autogen:         autogenStatus,
		}
		return nil
	}
	err := controllerutils.UpdateStatus(ctx,
		nivpol,
		c.client.PoliciesV1beta1().NamespacedImageValidatingPolicies(nivpol.GetNamespace()),
		updateFunc,
		func(current, expect *policiesv1beta1.NamespacedImageValidatingPolicy) bool {
			return datautils.DeepEqual(current.Status, expect.Status)
		},
	)
	return err
}
