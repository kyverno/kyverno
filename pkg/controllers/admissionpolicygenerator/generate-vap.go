package admissionpolicygenerator

import (
	"context"
	"errors"
	"fmt"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	datautils "github.com/kyverno/kyverno/pkg/utils/data"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (c *controller) handleVAPGeneration(ctx context.Context, policy engineapi.GenericPolicy) (err error) {
	if c.vapLister == nil || c.vapbindingLister == nil {
		logger.V(2).Info("No ValidatingAdmissionPolicy lister available, skipping VAP generation", "policy", policy.GetName())
		pol := policy.AsValidatingPolicy()
		if pol != nil && pol.GetSpec().GenerateValidatingAdmissionPolicyEnabled() {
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
	wantVap := pol.GetSpec().GenerateValidatingAdmissionPolicyEnabled()
	shouldDelete := !wantVap

	var celexceptions []policiesv1beta1.PolicyException
	var reason string
	if wantVap {
		// Read autogen from the spec: status.autogen is written later by the
		// policystatus controller and can still be empty on a new policy.
		autogenConfigs, err := vpolautogen.Autogen(pol)
		if err != nil {
			return fmt.Errorf("failed to compute autogen configs for %s: %w", pol.GetName(), err)
		}
		isAutogen := len(autogenConfigs) > 0
		if isAutogen {
			shouldDelete = true
			reason = "skip generating ValidatingAdmissionPolicy: pod controllers autogen is enabled."
		} else {
			celexceptions, err = c.getCELExceptions(policy.GetName(), pol.GetKind(), pol.GetNamespace())
			if err != nil {
				return fmt.Errorf("failed to get celexceptions by name %s: %v", policy.GetName(), err)
			}
			c.requeueAtExpiry(policy.GetName(), "ValidatingPolicy", celexceptions)
			if ok, msg := admissionpolicy.CanGenerateNativePolicy(celexceptions); !ok {
				shouldDelete = true
				reason = "skip generating ValidatingAdmissionPolicy: " + msg
			}
		}
	} else {
		reason = "skip generating ValidatingAdmissionPolicy: not enabled."
	}

	vapName := "vpol-" + policy.GetName()
	vapBindingName := constructBindingName(vapName)
	// get the ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding if exists.
	observedVAP, vapErr := c.getValidatingAdmissionPolicy(vapName)
	observedVAPbinding, vapBindingErr := c.getValidatingAdmissionPolicyBinding(vapBindingName)

	if shouldDelete {
		hasGeneratedResources := vapErr == nil || vapBindingErr == nil
		if hasGeneratedResources && pol.GetStatus().Generated &&
			(pol.GetStatus().ConditionStatus.IsReady() || !admissionpolicy.IsWebhookConfiguredReconciling(&pol.GetStatus().ConditionStatus)) {
			updatedPol, statusErr := c.updateValidatingPolicyStatusWithResult(
				ctx,
				pol,
				true,
				pol.GetStatus().ConditionStatus.Message,
				false,
				"Removing generated ValidatingAdmissionPolicy; waiting for webhook reconciliation.",
				true,
			)
			if statusErr != nil {
				return statusErr
			}
			pol = updatedPol
		}
		// delete the ValidatingAdmissionPolicy if exist
		if vapErr == nil {
			if err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, vapName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		// delete the ValidatingAdmissionPolicyBinding if exist
		if vapBindingErr == nil {
			if err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, vapBindingName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		return c.updatePolicyStatus(ctx, engineapi.NewValidatingPolicy(pol), false, reason)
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
	genericExceptions := make([]engineapi.GenericException, 0)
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

	desiredVAP := observedVAP.DeepCopy()
	if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, desiredVAP, buildPolicy, genericExceptions); err != nil {
		return fmt.Errorf("failed to build validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
	}
	desiredBinding := observedVAPbinding.DeepCopy()
	if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(desiredBinding, policy); err != nil {
		return fmt.Errorf("failed to build validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
	}

	needVAPCreate := observedVAP.ResourceVersion == ""
	needVAPUpdate := !needVAPCreate && !datautils.DeepEqual(observedVAP, desiredVAP)
	vapSpecUpdated := !needVAPCreate && !datautils.DeepEqual(observedVAP.Spec, desiredVAP.Spec)
	needBindingCreate := observedVAPbinding.ResourceVersion == ""
	needBindingUpdate := !needBindingCreate && !datautils.DeepEqual(observedVAPbinding, desiredBinding)
	bindingSpecUpdated := !needBindingCreate && !datautils.DeepEqual(observedVAPbinding.Spec, desiredBinding.Spec)

	preservedWarnings := func(vap *admissionregistrationv1.ValidatingAdmissionPolicy) string {
		if needVAPCreate || vapSpecUpdated || vap == nil || vap.DeletionTimestamp != nil {
			return ""
		}
		if vap.Status.ObservedGeneration <= 0 || vap.Status.ObservedGeneration < vap.Generation {
			return ""
		}
		return admissionpolicy.FormatTypeCheckingWarnings(vap.Status.TypeChecking)
	}

	// Clear readiness with a durable Reconciling marker before mutating existing generated
	// VAP/binding resources so neither clients nor policystatus observe ready=true while a
	// new VAP generation or binding update is in flight (or retrying after an error).
	if pol.GetStatus().Generated &&
		(pol.GetStatus().ConditionStatus.IsReady() || !admissionpolicy.IsWebhookConfiguredReconciling(&pol.GetStatus().ConditionStatus)) &&
		(needVAPCreate || vapSpecUpdated || needBindingCreate || bindingSpecUpdated) {
		preMsg := fmt.Sprintf("Updating generated ValidatingAdmissionPolicy %q; waiting for API server observation.", vapName)
		updatedPol, statusErr := c.updateValidatingPolicyStatusWithResult(ctx, pol, true, preservedWarnings(observedVAP), false, preMsg, true)
		if statusErr != nil {
			return statusErr
		}
		pol = updatedPol
	}

	resultVAP := desiredVAP
	if needVAPCreate {
		var err error
		resultVAP, err = c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, desiredVAP, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create validatingadmissionpolicy %s: %v", desiredVAP.GetName(), err)
		}
	} else if needVAPUpdate {
		var err error
		resultVAP, err = c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(ctx, desiredVAP, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("failed to update validatingadmissionpolicy %s: %v", desiredVAP.GetName(), err)
		}
	}

	invalidateReadyOnBindingError := func(bindingErr error) error {
		if pol.GetStatus().Generated {
			var condMsg string
			switch {
			case vapSpecUpdated:
				condMsg = fmt.Sprintf("Generated ValidatingAdmissionPolicy %q spec was updated and has not yet been observed by the API server.", vapName)
			case resultVAP == nil || resultVAP.DeletionTimestamp != nil:
				condMsg = fmt.Sprintf("Generated ValidatingAdmissionPolicy %q is not yet available.", vapName)
			case resultVAP.Status.ObservedGeneration <= 0 || resultVAP.Status.ObservedGeneration < resultVAP.Generation:
				condMsg = fmt.Sprintf(
					"Generated ValidatingAdmissionPolicy %q has not yet been observed by the API server (observedGeneration=%d, generation=%d).",
					vapName,
					resultVAP.Status.ObservedGeneration,
					resultVAP.Generation,
				)
			default:
				condMsg = fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q failed to reconcile: %v", vapBindingName, bindingErr)
			}
			if _, statusErr := c.updateValidatingPolicyStatusWithResult(ctx, pol, true, preservedWarnings(resultVAP), false, condMsg, true); statusErr != nil {
				return errors.Join(bindingErr, statusErr)
			}
		}
		return bindingErr
	}

	resultBinding := desiredBinding
	if needBindingCreate {
		var err error
		resultBinding, err = c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, desiredBinding, metav1.CreateOptions{})
		if err != nil {
			return invalidateReadyOnBindingError(fmt.Errorf("failed to create validatingadmissionpolicybinding %s: %v", desiredBinding.GetName(), err))
		}
	} else if needBindingUpdate {
		var err error
		resultBinding, err = c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(ctx, desiredBinding, metav1.UpdateOptions{})
		if err != nil {
			return invalidateReadyOnBindingError(fmt.Errorf("failed to update validatingadmissionpolicybinding %s: %v", desiredBinding.GetName(), err))
		}
	}

	vapReady, condMsg, typeCheckMsg := admissionpolicy.EvaluateValidatingAdmissionPolicyStatus(policy.GetUID(), policy.GetName(), resultVAP, resultBinding)
	if (vapSpecUpdated || needBindingCreate || bindingSpecUpdated) && vapReady {
		vapReady = false
		if vapSpecUpdated {
			condMsg = fmt.Sprintf("Generated ValidatingAdmissionPolicy %q spec was updated and has not yet been observed by the API server.", vapName)
			typeCheckMsg = ""
		} else {
			condMsg = fmt.Sprintf("Generated ValidatingAdmissionPolicyBinding %q was updated and is awaiting observation.", vapBindingName)
		}
	}
	if err := c.updateValidatingPolicyStatus(ctx, pol, true, typeCheckMsg, vapReady, condMsg); err != nil {
		return err
	}
	c.eventGen.Add(event.NewValidatingAdmissionPolicyEvent(policy, observedVAP.Name, observedVAPbinding.Name)...)

	return nil
}
