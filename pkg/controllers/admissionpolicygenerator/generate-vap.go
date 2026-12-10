package admissionpolicygenerator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/toggle"
	"k8s.io/apimachinery/pkg/util/sets"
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

	var set []generatedVAP
	var reason string
	// conflict is set when the skip reason is a name collision with another policy's objects. It is
	// returned as an error so the delayed requeue keeps polling until the collision is gone.
	var conflict bool
	if wantVap {
		celexceptions, err := c.getCELExceptions(policy.GetName(), pol.GetKind(), pol.GetNamespace())
		if err != nil {
			return fmt.Errorf("failed to get celexceptions by name %s: %v", policy.GetName(), err)
		}
		// armed before any gate: an exception expiring can make a skipped policy generatable
		c.requeueAtExpiry(policy.GetName(), "ValidatingPolicy", celexceptions)
		failurePolicy := pol.GetFailurePolicy(toggle.FromContext(ctx).ForceFailurePolicyIgnore())
		var skip string
		set, skip, err = desiredVAPs(pol, failurePolicy, celexceptions)
		if err != nil {
			return err
		}
		if skip == "" {
			if skip = c.findConflict(pol.GetName(), set); skip != "" {
				conflict = true
			}
		}
		if skip != "" {
			reason = "skip generating ValidatingAdmissionPolicy: " + skip
		}
	} else {
		reason = "skip generating ValidatingAdmissionPolicy: not enabled."
	}

	if !wantVap || reason != "" {
		return c.skipVAPGeneration(ctx, policy, reason, conflict)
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

	// Apply the whole set. generated stays false until every member exists, so a failure part-way
	// leaves Kyverno enforcing the policy and the members created so far only double-enforce.
	applyErr := c.buildVAPSet(policy, set)
	for _, entry := range set {
		if applyErr != nil {
			break
		}
		applyErr = c.applyVAP(ctx, policy, entry)
	}
	if applyErr != nil {
		// A foreign object that reached the informer after the conflict check is the same
		// condition findConflict reports: skip, clean up this policy's objects, and poll.
		var nameConflict *nameConflictError
		if errors.As(applyErr, &nameConflict) {
			return c.skipVAPGeneration(ctx, policy, "skip generating ValidatingAdmissionPolicy: "+nameConflict.Error(), true)
		}
		// Written unconditionally, not only when the cached status says generated: the cache can lag
		// this controller's own previous write. An AlreadyExists from a lagging informer never gets
		// here, because applyVAP falls back to updating the live object.
		if statusErr := c.updatePolicyStatus(ctx, policy, false, "failed to generate ValidatingAdmissionPolicy: "+applyErr.Error()); statusErr != nil {
			return errors.Join(applyErr, statusErr)
		}
		return applyErr
	}

	keep := sets.New[string]()
	for _, entry := range set {
		keep.Insert(entry.name, entry.bindingName)
	}
	// A failed collection leaves the status as it is: the set is complete, so a stale variant only
	// over-enforces a controller that was removed.
	if err := c.deleteGeneratedVAPs(ctx, pol.GetUID(), keep); err != nil {
		return err
	}

	// the status message stays empty on success, which is how the API documents a generated policy
	if err := c.updatePolicyStatus(ctx, policy, true, ""); err != nil {
		return err
	}
	for _, entry := range set {
		c.eventGen.Add(event.NewValidatingAdmissionPolicyEvent(policy, entry.name, entry.bindingName)...)
	}

	return nil
}

// skipVAPGeneration removes every ValidatingAdmissionPolicy and binding generated for the policy and
// records why in its status. A conflict is returned as an error so the delayed requeue keeps polling
// until the colliding object is gone.
func (c *controller) skipVAPGeneration(ctx context.Context, policy engineapi.GenericPolicy, reason string, conflict bool) error {
	pol := policy.AsValidatingPolicy()
	// Write generated=false before deleting when the policy is currently marked generated: a
	// failed delete part-way through the set must not leave Kyverno not enforcing it.
	statusFirst := pol.Status.Generated
	if statusFirst {
		if err := c.updatePolicyStatus(ctx, policy, false, reason); err != nil {
			return err
		}
	}
	// delete the base objects by name, which also removes objects left by an earlier incarnation
	// of the policy, then everything else owned by this policy, such as autogen variants
	if err := c.deleteBaseVAPByName(ctx, pol.GetName()); err != nil {
		return err
	}
	if err := c.deleteGeneratedVAPs(ctx, pol.GetUID(), nil); err != nil {
		return err
	}
	if !statusFirst {
		if err := c.updatePolicyStatus(ctx, policy, false, reason); err != nil {
			return err
		}
	}
	if conflict {
		return errors.New(reason)
	}
	return nil
}
