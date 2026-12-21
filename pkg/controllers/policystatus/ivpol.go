package policystatus

import (
	"context"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (c controller) updateIvpolStatus(ctx context.Context, ivpol *policiesv1beta1.ImageValidatingPolicy) error {
	updateFunc := func(ivpol *policiesv1beta1.ImageValidatingPolicy) error {
		p := engineapi.NewImageValidatingPolicy(ivpol)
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
		// autogen: keep the previous configs when autogen fails, and still write the conditions
		rules, err := ivpolAutogenFn(ivpol)
		if err != nil {
			logger.Error(err, "failed to auto-generate image validating policy rules, keeping the previous autogen configs", "policy", ivpol.GetName())
			rules = ivpol.GetStatus().Autogen.Configs
		}
		autogenStatus := policiesv1beta1.ImageValidatingPolicyAutogenStatus{
			Configs: rules,
		}
		// assign
		ivpol.Status = policiesv1beta1.ImageValidatingPolicyStatus{
			ConditionStatus: *conditionStatus,
			Autogen:         autogenStatus,
		}
		return nil
	}
	err := controllerutils.UpdateStatus(ctx,
		ivpol,
		c.client.PoliciesV1beta1().ImageValidatingPolicies(),
		updateFunc,
		func(current, expect *policiesv1beta1.ImageValidatingPolicy) bool {
			return datautils.DeepEqual(current.Status, expect.Status)
		},
	)
	return err
}
