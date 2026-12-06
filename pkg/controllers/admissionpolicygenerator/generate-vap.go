package admissionpolicygenerator

import (
	"context"
	"errors"
	"fmt"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (c *controller) handleVAPGeneration(ctx context.Context, policy engineapi.GenericPolicy) (err error) {
	if c.vapLister == nil || c.vapbindingLister == nil {
		logger.V(2).Info("No ValidatingAdmissionPolicy lister available, skipping VAP generation", "policy", policy.GetName())
		pol := policy.AsValidatingPolicy()
		if pol != nil && (pol.GetSpec().GenerateValidatingAdmissionPolicyEnabled() || pol.GetStatus().Generated) {
			if err := c.updatePolicyStatus(ctx, policy, false, "skip generating ValidatingAdmissionPolicy: requested but no ValidatingAdmissionPolicy API/informers are available."); err != nil {
				if c.queue != nil {
					c.queue.AddAfter("ValidatingPolicy/"+policy.GetName(), 10*time.Second)
				}
				return err
			}
			return nil
		}
		return nil
	}

	defer func() {
		if err != nil && c.queue != nil {
			c.queue.AddAfter("ValidatingPolicy/"+policy.GetName(), 10*time.Second)
		}
	}()
	pol := policy.AsValidatingPolicy()
	canGen, reason, celexceptions, err := admissionpolicy.CanGenerateVAP(pol, func() ([]policiesv1beta1.PolicyException, error) {
		exceptions, err := c.getCELExceptions(policy.GetName(), pol.GetKind(), pol.GetNamespace())
		if err != nil {
			return nil, err
		}
		c.requeueAtExpiry(policy.GetName(), admissionpolicy.ValidatingPolicyKind, exceptions)
		return exceptions, nil
	})
	if err != nil {
		return err
	}
	shouldDelete := !canGen

	vapName := admissionpolicy.GeneratedValidatingAdmissionPolicyName(policy.GetName())
	vapBindingName := admissionpolicy.GeneratedValidatingAdmissionPolicyBindingName(policy.GetName())
	// get the ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding if exists.
	observedVAP, vapErr := c.getValidatingAdmissionPolicy(vapName)
	observedVAPbinding, vapBindingErr := c.getValidatingAdmissionPolicyBinding(vapBindingName)

	if shouldDelete {
		if pol.GetUID() != "" {
			if err := c.deleteGeneratedVAP(ctx, policy.GetName(), pol.GetUID()); err != nil {
				return err
			}
		} else {
			if vapErr == nil {
				if err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, vapName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return err
				}
			}
			if vapBindingErr == nil {
				if err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, vapBindingName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return err
				}
			}
		}
		return c.updatePolicyStatus(ctx, policy, false, reason)
	}

	// Expiry is armed before these permission checks, which return an error so the workqueue retains a retry.
	// When generation or permission checks fail, also schedule a delayed retry to guarantee eventual recovery even if
	// the workqueue's immediate retry budget is exhausted.
	if !admissionpolicy.HasValidatingAdmissionPolicyPermission(c.checker) {
		logger.V(2).Info("insufficient permissions to generate ValidatingAdmissionPolicies")
		if err := c.updatePolicyStatus(ctx, policy, false, "insufficient permissions to generate ValidatingAdmissionPolicies"); err != nil {
			return err
		}
		return errors.New("insufficient permissions to generate ValidatingAdmissionPolicies")
	}
	if !admissionpolicy.HasValidatingAdmissionPolicyBindingPermission(c.checker) {
		logger.V(2).Info("insufficient permissions to generate ValidatingAdmissionPolicyBindings")
		if err := c.updatePolicyStatus(ctx, policy, false, "insufficient permissions to generate ValidatingAdmissionPolicyBindings"); err != nil {
			return err
		}
		return errors.New("insufficient permissions to generate ValidatingAdmissionPolicyBindings")
	}
	genericExceptions := make([]engineapi.GenericException, 0, len(celexceptions))
	for _, exception := range celexceptions {
		genericExceptions = append(genericExceptions, engineapi.NewCELPolicyException(&exception))
	}

	if vapErr != nil {
		if !apierrors.IsNotFound(vapErr) {
			return fmt.Errorf("failed to get validatingadmissionpolicy %s: %v", vapName, vapErr)
		}
		observedVAP = &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: vapName,
			},
		}
	}
	if vapBindingErr != nil {
		if !apierrors.IsNotFound(vapBindingErr) {
			return fmt.Errorf("failed to get validatingadmissionpolicybinding %s: %v", vapBindingName, vapBindingErr)
		}
		observedVAPbinding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name: vapBindingName,
			},
		}
	}

	// Build from a copy carrying the effective failure policy. The informer-cached policy must
	// not be mutated, and an unset field would be defaulted by the API server to Fail.
	buildPolicy := policy
	if vpol := policy.AsValidatingPolicy(); vpol != nil {
		failurePolicy := vpol.GetFailurePolicy(toggle.FromContext(ctx).ForceFailurePolicyIgnore())
		policyCopy := *vpol
		policyCopy.Spec = vpol.Spec
		policyCopy.Spec.FailurePolicy = &failurePolicy
		buildPolicy = engineapi.NewValidatingPolicy(&policyCopy)
	}

	if observedVAP.ResourceVersion == "" {
		if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, observedVAP, buildPolicy, genericExceptions); err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
		}
		admissionpolicy.DefaultValidatingAdmissionPolicy(observedVAP)
		if _, err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, observedVAP, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
		}
	} else {
		if _, err := controllerutils.Update(
			ctx,
			observedVAP,
			c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies(),
			func(observed *admissionregistrationv1.ValidatingAdmissionPolicy) error {
				if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, observed, buildPolicy, genericExceptions); err != nil {
					return err
				}
				admissionpolicy.DefaultValidatingAdmissionPolicy(observed)
				return nil
			},
		); err != nil {
			return fmt.Errorf("failed to update validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
		}
	}

	if observedVAPbinding.ResourceVersion == "" {
		if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(observedVAPbinding, policy); err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
		}
		admissionpolicy.DefaultValidatingAdmissionPolicyBinding(observedVAPbinding)
		if _, err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, observedVAPbinding, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
		}
	} else {
		if _, err := controllerutils.Update(
			ctx,
			observedVAPbinding,
			c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings(),
			func(observed *admissionregistrationv1.ValidatingAdmissionPolicyBinding) error {
				if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(observed, policy); err != nil {
					return err
				}
				admissionpolicy.DefaultValidatingAdmissionPolicyBinding(observed)
				return nil
			},
		); err != nil {
			return fmt.Errorf("failed to update validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
		}
	}

	if err := c.updatePolicyStatus(ctx, policy, true, ""); err != nil {
		return err
	}
	c.eventGen.Add(event.NewValidatingAdmissionPolicyEvent(policy, observedVAP.Name, observedVAPbinding.Name)...)

	return nil
}
