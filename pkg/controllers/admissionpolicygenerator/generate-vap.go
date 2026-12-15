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
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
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
	admissionEnabled := pol.GetSpec().AdmissionEnabled()
	shouldDelete := !wantVap || !admissionEnabled

	var celexceptions []policiesv1beta1.PolicyException
	var autogenConfigs map[string]policiesv1beta1.ValidatingPolicyAutogen
	var reason string
	if !wantVap {
		reason = "skip generating ValidatingAdmissionPolicy: not enabled."
	} else if !admissionEnabled {
		reason = "skip generating ValidatingAdmissionPolicy: admission evaluation is disabled."
	} else {
		// Read autogen from the spec: status.autogen is written later by the
		// policystatus controller and can still be empty on a new policy.
		autogenConfigs, err = vpolautogen.Autogen(pol)
		if err != nil {
			return fmt.Errorf("failed to compute autogen configs for %s: %w", pol.GetName(), err)
		}
		if _, hasExtract := autogenConfigs[vpolautogen.ExtractionReplacementsRef]; hasExtract {
			shouldDelete = true
			reason = "skip generating ValidatingAdmissionPolicy: extraction-mode autogen targets require Kyverno webhook."
		} else {
			celexceptions, err = c.getCELExceptions(policy.GetName(), pol.GetKind(), pol.GetNamespace())
			if err != nil {
				return fmt.Errorf("failed to get celexceptions by name %s: %v", policy.GetName(), err)
			}
			c.requeueAtExpiry(policy.GetName(), "ValidatingPolicy", celexceptions)
			if ok, msg := admissionpolicy.CanGenerateNativePolicy(celexceptions); !ok {
				shouldDelete = true
				reason = "skip generating ValidatingAdmissionPolicy: " + msg
			} else if ok, msg := canGenerateAutogenVAPs(autogenConfigs, celexceptions); !ok {
				shouldDelete = true
				reason = "skip generating ValidatingAdmissionPolicy: " + msg
			}
		}
	}

	vapName := "vpol-" + policy.GetName()
	vapBindingName := constructBindingName(vapName)
	// get the ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding if exists.
	observedVAP, vapErr := c.getValidatingAdmissionPolicy(vapName)
	observedVAPbinding, vapBindingErr := c.getValidatingAdmissionPolicyBinding(vapBindingName)

	if shouldDelete {
		// Mark status.generated=false first so the webhook controller is immediately
		// notified via its informer to restore webhook coverage for this policy.
		if err := c.updatePolicyStatus(ctx, policy, false, reason); err != nil {
			return err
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
		return c.deleteAutogenVAPs(ctx, pol.GetUID())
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

	if observedVAP.ResourceVersion == "" {
		err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, observedVAP, buildPolicy, genericExceptions)
		if err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
		}
		createdVAP, err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, observedVAP, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
		}
		observedVAP = createdVAP
	} else {
		updatedVAP, err := controllerutils.Update(
			ctx,
			observedVAP,
			c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies(),
			func(observed *admissionregistrationv1.ValidatingAdmissionPolicy) error {
				return admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, observed, buildPolicy, genericExceptions)
			})
		if err != nil {
			return fmt.Errorf("failed to update validatingadmissionpolicy %s: %v", observedVAP.GetName(), err)
		}
		observedVAP = updatedVAP
	}

	if observedVAPbinding.ResourceVersion == "" {
		err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(observedVAPbinding, policy)
		if err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
		}
		createdBinding, err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, observedVAPbinding, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
		}
		observedVAPbinding = createdBinding
	} else {
		updatedBinding, err := controllerutils.Update(
			ctx,
			observedVAPbinding,
			c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings(),
			func(observed *admissionregistrationv1.ValidatingAdmissionPolicyBinding) error {
				return admissionpolicy.BuildValidatingAdmissionPolicyBinding(observed, policy)
			})
		if err != nil {
			return fmt.Errorf("failed to update validatingadmissionpolicybinding %s: %v", observedVAPbinding.GetName(), err)
		}
		observedVAPbinding = updatedBinding
	}

	// Generate VAPs for each autogenerated pod-controller variant before marking
	// status.generated=true so the webhook controller does not drop coverage
	// before all autogen VAPs and bindings are in place.
	if buildVpol := buildPolicy.AsValidatingPolicy(); buildVpol != nil {
		createdAutogen, err := c.handleAutogenVAPs(ctx, buildVpol, autogenConfigs, genericExceptions)
		if err != nil {
			// Mark status.generated=false first so the webhook controller restores
			// webhook coverage before we remove the base and autogen VAPs.
			if updateErr := c.updatePolicyStatus(ctx, policy, false, err.Error()); updateErr != nil {
				return fmt.Errorf("failed to handle autogen VAPs: %w, failed to update policy status: %w", err, updateErr)
			}
			baseVAPRef := createdAutogenRef{name: vapName, uid: observedVAP.GetUID()}
			baseBindingRef := createdAutogenRef{name: vapBindingName, uid: observedVAPbinding.GetUID()}
			if cleanupErr := c.cleanupFailedAutogenVAPs(ctx, baseVAPRef, baseBindingRef, pol.GetUID(), createdAutogen); cleanupErr != nil {
				return fmt.Errorf("failed to handle autogen VAPs: %w, failed to clean up generated VAPs: %w", err, cleanupErr)
			}
			return err
		}
	}

	if err := c.updatePolicyStatus(ctx, policy, true, ""); err != nil {
		return err
	}
	c.eventGen.Add(event.NewValidatingAdmissionPolicyEvent(policy, observedVAP.Name, observedVAPbinding.Name)...)

	return nil
}
