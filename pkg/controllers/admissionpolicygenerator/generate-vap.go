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
	if pol == nil {
		return nil
	}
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
		} else if unresolvedCtrl, ok := hasUnresolvedAutogenController(pol); ok {
			shouldDelete = true
			reason = "skip generating ValidatingAdmissionPolicy: autogen controller " + unresolvedCtrl + " cannot be resolved."
		} else {
			celexceptions, err = c.getCELExceptions(policy.GetName(), pol.GetKind(), pol.GetNamespace())
			if err != nil {
				return fmt.Errorf("failed to get celexceptions by name %s: %w", policy.GetName(), err)
			}
			c.requeueAtExpiry(policy.GetName(), admissionpolicy.ValidatingPolicyKind, celexceptions)
			if ok, msg := admissionpolicy.CanGenerateNativePolicy(celexceptions); !ok {
				shouldDelete = true
				reason = "skip generating ValidatingAdmissionPolicy: " + msg
			} else if ok, msg := canGenerateAutogenVAPs(autogenConfigs, celexceptions); !ok {
				shouldDelete = true
				reason = "skip generating ValidatingAdmissionPolicy: " + msg
			}
		}
	}

	vapName := admissionpolicy.GeneratedValidatingAdmissionPolicyName(policy.GetName())
	vapBindingName := admissionpolicy.GeneratedValidatingAdmissionPolicyBindingName(policy.GetName())
	// get the ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding if exists.
	observedVAP, vapErr := c.getValidatingAdmissionPolicy(vapName)
	observedVAPbinding, vapBindingErr := c.getValidatingAdmissionPolicyBinding(vapBindingName)

	if !shouldDelete {
		if vapErr == nil && !isOwnedBy(observedVAP, pol.GetUID()) {
			shouldDelete = true
			reason = fmt.Sprintf("skip generating ValidatingAdmissionPolicy: validatingadmissionpolicy %s is not owned by this policy.", vapName)
		} else if vapBindingErr == nil && !isOwnedBy(observedVAPbinding, pol.GetUID()) {
			shouldDelete = true
			reason = fmt.Sprintf("skip generating ValidatingAdmissionPolicy: validatingadmissionpolicybinding %s is not owned by this policy.", vapBindingName)
		} else if len(autogenConfigs) > 0 {
			foreignName, checkErr := c.checkAutogenOwnership(pol.GetName(), pol.GetUID(), autogenConfigs)
			if checkErr != nil {
				return checkErr
			}
			if foreignName != "" {
				shouldDelete = true
				reason = fmt.Sprintf("skip generating ValidatingAdmissionPolicy: autogen resource %s is not owned by this policy.", foreignName)
			}
		}
	}

	if shouldDelete {
		// Mark status.generated=false first so the webhook controller is immediately
		// notified via its informer to restore webhook coverage for this policy.
		if err := c.updatePolicyStatus(ctx, policy, false, reason); err != nil {
			return err
		}
		var errs []error
		// Delete the ValidatingAdmissionPolicy if owned by this policy.
		if vapErr == nil {
			if err := deleteIfGenerated(ctx, vapName, pol.GetUID(), c.getValidatingAdmissionPolicy, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
				return c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, name, opts)
			}); err != nil {
				errs = append(errs, err)
			}
		}
		// Delete the ValidatingAdmissionPolicyBinding if owned by this policy.
		if vapBindingErr == nil {
			if err := deleteIfGenerated(ctx, vapBindingName, pol.GetUID(), c.getValidatingAdmissionPolicyBinding, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
				return c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, name, opts)
			}); err != nil {
				errs = append(errs, err)
			}
		}
		// Autogen VAPs must be removed even when a base delete fails.
		errs = append(errs, c.deleteAutogenVAPs(ctx, pol.GetUID()))
		return errors.Join(errs...)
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

	teardownForeignBase := func(cause error, baseVAPRef, baseBindingRef createdAutogenRef, checkOwnedBinding bool) error {
		if updateErr := c.updatePolicyStatus(ctx, policy, false, cause.Error()); updateErr != nil {
			return fmt.Errorf("failed to handle base VAP ownership: %w, failed to update policy status: %w", cause, updateErr)
		}
		// Never delete a base VAP without a verified owner and UID precondition; if the
		// caller passed a name-only ref (cache miss) or omitted the binding ref (foreign VAP),
		// verify ownership via a live Get first.
		if baseVAPRef.name != "" && baseVAPRef.uid == "" {
			liveVAP, getErr := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, baseVAPRef.name, metav1.GetOptions{})
			if getErr != nil {
				if !apierrors.IsNotFound(getErr) {
					return fmt.Errorf("failed to handle base VAP ownership: %w, failed to verify base validatingadmissionpolicy %s: %w", cause, baseVAPRef.name, getErr)
				}
				baseVAPRef = createdAutogenRef{}
			} else if isOwnedBy(liveVAP, pol.GetUID()) && liveVAP.GetUID() != "" {
				baseVAPRef.uid = liveVAP.GetUID()
			} else {
				baseVAPRef = createdAutogenRef{}
			}
		}
		if checkOwnedBinding && baseBindingRef.name == "" {
			liveBinding, getErr := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, vapBindingName, metav1.GetOptions{})
			if getErr != nil {
				if !apierrors.IsNotFound(getErr) {
					return fmt.Errorf("failed to handle base VAP ownership: %w, failed to verify base validatingadmissionpolicybinding %s: %w", cause, vapBindingName, getErr)
				}
			} else if isOwnedBy(liveBinding, pol.GetUID()) && liveBinding.GetUID() != "" {
				baseBindingRef = createdAutogenRef{name: liveBinding.GetName(), uid: liveBinding.GetUID()}
			}
		}
		if cleanupErr := c.cleanupFailedAutogenVAPs(ctx, baseVAPRef, baseBindingRef, pol.GetUID(), createdAutogenResources{}); cleanupErr != nil {
			return fmt.Errorf("failed to handle base VAP ownership: %w, failed to clean up generated VAPs: %w", cause, cleanupErr)
		}
		return cause
	}

	if vapErr != nil {
		if !apierrors.IsNotFound(vapErr) {
			return fmt.Errorf("failed to get validatingadmissionpolicy %s: %w", vapName, vapErr)
		}
		observedVAP = &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name: vapName,
			},
		}
	} else {
		liveVAP, getErr := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
		if getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				return fmt.Errorf("failed to get validatingadmissionpolicy %s: %w", vapName, getErr)
			}
			observedVAP = &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: vapName},
			}
		} else if !isOwnedBy(liveVAP, pol.GetUID()) {
			return teardownForeignBase(fmt.Errorf("refusing to update validatingadmissionpolicy %s: %w %s (UID %s)", vapName, errForeignOwnership, pol.GetName(), pol.GetUID()), createdAutogenRef{}, createdAutogenRef{}, true)
		} else {
			observedVAP = liveVAP
		}
	}
	if vapBindingErr != nil {
		if !apierrors.IsNotFound(vapBindingErr) {
			return fmt.Errorf("failed to get validatingadmissionpolicybinding %s: %w", vapBindingName, vapBindingErr)
		}
		observedVAPbinding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name: vapBindingName,
			},
		}
	} else {
		liveBinding, getErr := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, vapBindingName, metav1.GetOptions{})
		if getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				return fmt.Errorf("failed to get validatingadmissionpolicybinding %s: %w", vapBindingName, getErr)
			}
			observedVAPbinding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: vapBindingName},
			}
		} else if !isOwnedBy(liveBinding, pol.GetUID()) {
			return teardownForeignBase(fmt.Errorf("refusing to update validatingadmissionpolicybinding %s: %w %s (UID %s)", vapBindingName, errForeignOwnership, pol.GetName(), pol.GetUID()), createdAutogenRef{name: vapName, uid: observedVAP.GetUID()}, createdAutogenRef{}, false)
		} else {
			observedVAPbinding = liveBinding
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

	updateBaseVAP := func(existing *admissionregistrationv1.ValidatingAdmissionPolicy) (*admissionregistrationv1.ValidatingAdmissionPolicy, error) {
		if !isOwnedBy(existing, pol.GetUID()) {
			return nil, fmt.Errorf("refusing to update validatingadmissionpolicy %s: %w %s (UID %s)", vapName, errForeignOwnership, pol.GetName(), pol.GetUID())
		}
		updatedVAP, err := controllerutils.Update(
			ctx,
			existing,
			c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies(),
			func(observed *admissionregistrationv1.ValidatingAdmissionPolicy) error {
				if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, observed, buildPolicy, genericExceptions); err != nil {
					return err
				}
				admissionpolicy.DefaultValidatingAdmissionPolicy(observed)
				return nil
			})
		if err != nil {
			return nil, fmt.Errorf("failed to update validatingadmissionpolicy %s: %w", existing.GetName(), err)
		}
		return updatedVAP, nil
	}

	if observedVAP.ResourceVersion == "" {
		err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, observedVAP, buildPolicy, genericExceptions)
		if err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicy %s: %w", observedVAP.GetName(), err)
		}
		admissionpolicy.DefaultValidatingAdmissionPolicy(observedVAP)
		createdVAP, err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, observedVAP, metav1.CreateOptions{})
		if err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("failed to create validatingadmissionpolicy %s: %w", observedVAP.GetName(), err)
			}
			existing, getErr := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
			if getErr != nil {
				return fmt.Errorf("failed to get existing validatingadmissionpolicy %s: %w", vapName, getErr)
			}
			updatedVAP, updErr := updateBaseVAP(existing)
			if updErr != nil {
				if errors.Is(updErr, errForeignOwnership) {
					return teardownForeignBase(updErr, createdAutogenRef{}, createdAutogenRef{}, true)
				}
				return updErr
			}
			observedVAP = updatedVAP
		} else {
			observedVAP = createdVAP
		}
	} else {
		updatedVAP, err := updateBaseVAP(observedVAP)
		if err != nil {
			return err
		}
		observedVAP = updatedVAP
	}

	updateBaseBinding := func(existing *admissionregistrationv1.ValidatingAdmissionPolicyBinding) (*admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
		if !isOwnedBy(existing, pol.GetUID()) {
			return nil, fmt.Errorf("refusing to update validatingadmissionpolicybinding %s: %w %s (UID %s)", vapBindingName, errForeignOwnership, pol.GetName(), pol.GetUID())
		}
		updatedBinding, err := controllerutils.Update(
			ctx,
			existing,
			c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings(),
			func(observed *admissionregistrationv1.ValidatingAdmissionPolicyBinding) error {
				if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(observed, policy); err != nil {
					return err
				}
				admissionpolicy.DefaultValidatingAdmissionPolicyBinding(observed)
				return nil
			})
		if err != nil {
			return nil, fmt.Errorf("failed to update validatingadmissionpolicybinding %s: %w", existing.GetName(), err)
		}
		return updatedBinding, nil
	}

	if observedVAPbinding.ResourceVersion == "" {
		err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(observedVAPbinding, policy)
		if err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicybinding %s: %w", observedVAPbinding.GetName(), err)
		}
		admissionpolicy.DefaultValidatingAdmissionPolicyBinding(observedVAPbinding)
		createdBinding, err := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, observedVAPbinding, metav1.CreateOptions{})
		if err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("failed to create validatingadmissionpolicybinding %s: %w", observedVAPbinding.GetName(), err)
			}
			existing, getErr := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, vapBindingName, metav1.GetOptions{})
			if getErr != nil {
				return fmt.Errorf("failed to get existing validatingadmissionpolicybinding %s: %w", vapBindingName, getErr)
			}
			updatedBinding, updErr := updateBaseBinding(existing)
			if updErr != nil {
				if errors.Is(updErr, errForeignOwnership) {
					return teardownForeignBase(updErr, createdAutogenRef{name: vapName, uid: observedVAP.GetUID()}, createdAutogenRef{}, false)
				}
				return updErr
			}
			observedVAPbinding = updatedBinding
		} else {
			observedVAPbinding = createdBinding
		}
	} else {
		updatedBinding, err := updateBaseBinding(observedVAPbinding)
		if err != nil {
			return err
		}
		observedVAPbinding = updatedBinding
	}

	// Generate VAPs for each autogenerated pod-controller variant before marking
	// status.generated=true so the webhook controller does not drop coverage
	// before all autogen VAPs and bindings are in place.
	if buildVpol := buildPolicy.AsValidatingPolicy(); buildVpol != nil {
		createdAutogen, err := c.handleAutogenVAPs(ctx, buildVpol, autogenConfigs, genericExceptions)
		if err != nil {
			// Preserve working native enforcement on transient errors when the policy is
			// already generated and all required autogen children exist; tear down on initial
			// generation, permanent ownership failure, or when a new autogen target is missing.
			if !pol.Status.Generated || errors.Is(err, errForeignOwnership) || errors.Is(err, errMissingAutogenChild) || c.hasMissingAutogenChild(ctx, buildVpol, autogenConfigs) {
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
