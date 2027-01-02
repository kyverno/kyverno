package admissionpolicygenerator

import (
	"context"
	"errors"
	"fmt"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/toggle"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var errForeignMAPOwnership = errors.New("resource is not owned by MutatingPolicy")

type mapObject[T any] interface {
	metav1.Object
	controllerutils.DeepCopy[T]
}

type mapResourceClient[T mapObject[T]] struct {
	resourceKind string
	listerGet    func(string) (T, error)
	liveGet      func(context.Context, string, metav1.GetOptions) (T, error)
	create       func(context.Context, T, metav1.CreateOptions) (T, error)
	update       func(context.Context, T, metav1.UpdateOptions) (T, error)
	delete       deleteFunc
	newEmpty     func(string) T
	build        func(T)
}

func (r mapResourceClient[T]) Update(ctx context.Context, obj T, opts metav1.UpdateOptions) (T, error) {
	return r.update(ctx, obj, opts)
}

// preferredMAPVersion returns the API version to use based on which listers are initialised.
// Both the policy and binding listers must be set for a version to be considered available.
func (c *controller) preferredMAPVersion() (admissionpolicy.MutatingAdmissionPolicyVersion, bool) {
	if c.mapV1Lister != nil && c.mapbindingV1Lister != nil {
		return admissionpolicy.MutatingAdmissionPolicyVersionV1, true
	}
	if c.mapBetaLister != nil && c.mapbindingBetaLister != nil {
		return admissionpolicy.MutatingAdmissionPolicyVersionV1beta1, true
	}
	if c.mapAlphaLister != nil && c.mapbindingAlphaLister != nil {
		return admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1, true
	}
	return "", false
}

func (c *controller) hasOwnedGeneratedMAP(mpol *policiesv1beta1.MutatingPolicy) bool {
	version, ok := c.preferredMAPVersion()
	if !ok {
		return false
	}
	mapName := "mpol-" + mpol.GetName()
	bindingName := constructBindingName(mapName)
	check := func(name string, get func(string) (metav1.Object, error)) bool {
		obj, err := get(name)
		return err == nil && isOwnedBy(obj, mpol.GetUID())
	}
	switch version {
	case admissionpolicy.MutatingAdmissionPolicyVersionV1:
		return check(mapName, func(n string) (metav1.Object, error) { return c.getMutatingAdmissionPolicyV1(n) }) ||
			check(bindingName, func(n string) (metav1.Object, error) { return c.getMutatingAdmissionPolicyBindingV1(n) })
	case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
		return check(mapName, func(n string) (metav1.Object, error) { return c.getMutatingAdmissionPolicyBeta(n) }) ||
			check(bindingName, func(n string) (metav1.Object, error) { return c.getMutatingAdmissionPolicyBindingBeta(n) })
	case admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1:
		return check(mapName, func(n string) (metav1.Object, error) { return c.getMutatingAdmissionPolicy(n) }) ||
			check(bindingName, func(n string) (metav1.Object, error) { return c.getMutatingAdmissionPolicyBinding(n) })
	default:
		return false
	}
}

func (c *controller) handleMAPGeneration(ctx context.Context, mpol *policiesv1beta1.MutatingPolicy) error {
	version, ok := c.preferredMAPVersion()
	if !ok {
		logger.V(2).Info("No MutatingAdmissionPolicy lister available, skipping MAP generation", "policy", mpol.GetName())
		if mpol.GetSpec().GenerateMutatingAdmissionPolicyEnabled() {
			genericPolicy := engineapi.NewMutatingPolicy(mpol)
			if err := c.updatePolicyStatus(ctx, genericPolicy, false, "skip generating MutatingAdmissionPolicy: requested but no MutatingAdmissionPolicy API/informers are available."); err != nil {
				if c.queue != nil {
					c.queue.AddAfter("MutatingPolicy/"+mpol.GetName(), 10*time.Second)
				}
				return err
			}
			return nil
		}
		return nil
	}
	logger.V(4).Info("Using MutatingAdmissionPolicy API", "version", version, "policy", mpol.GetName())
	return c.handleMAPGenerationWithVersion(ctx, mpol, version)
}

func (c *controller) handleMAPGenerationWithVersion(ctx context.Context, mpol *policiesv1beta1.MutatingPolicy, version admissionpolicy.MutatingAdmissionPolicyVersion) (err error) {
	defer func() {
		if err != nil && c.queue != nil {
			c.queue.AddAfter("MutatingPolicy/"+mpol.GetName(), 10*time.Second)
		}
	}()
	genericPolicy := engineapi.NewMutatingPolicy(mpol)
	// Build from a copy carrying the effective failure policy. The informer-cached policy must
	// not be mutated, and an unset field would be defaulted by the API server to Fail.
	failurePolicy := mpol.GetFailurePolicy(toggle.FromContext(ctx).ForceFailurePolicyIgnore())
	mpolCopy := *mpol
	mpolCopy.Spec = mpol.Spec
	mpolCopy.Spec.FailurePolicy = &failurePolicy
	buildMPol := &mpolCopy
	reason, err := mapGenerationSkipReason(mpol)
	if err != nil {
		return fmt.Errorf("failed to compute autogen configs for %s: %w", mpol.GetName(), err)
	}
	shouldDelete := reason != ""
	var celexceptions []policiesv1beta1.PolicyException
	if !shouldDelete {
		celexceptions, err = c.getCELExceptions(mpol.GetName(), mpol.GetKind(), mpol.GetNamespace())
		if err != nil {
			return fmt.Errorf("failed to get celexceptions by name %s: %v", mpol.GetName(), err)
		}
		c.requeueAtExpiry(mpol.GetName(), "MutatingPolicy", celexceptions)
		if ok, msg := admissionpolicy.CanGenerateNativeMutatingPolicy(celexceptions); !ok {
			shouldDelete = true
			reason = "skip generating MutatingAdmissionPolicy: " + msg
		}
	}
	mapName := "mpol-" + mpol.GetName()
	mapBindingName := constructBindingName(mapName)

	switch version {
	case admissionpolicy.MutatingAdmissionPolicyVersionV1:
		return reconcileMAPVersion(
			ctx,
			c,
			version,
			buildMPol,
			mapName,
			mapBindingName,
			shouldDelete,
			reason,
			genericPolicy,
			newMAPV1PolicyClient(c, buildMPol, celexceptions),
			newMAPV1BindingClient(c, buildMPol),
		)
	case admissionpolicy.MutatingAdmissionPolicyVersionV1beta1:
		return reconcileMAPVersion(
			ctx,
			c,
			version,
			buildMPol,
			mapName,
			mapBindingName,
			shouldDelete,
			reason,
			genericPolicy,
			newMAPV1Beta1PolicyClient(c, buildMPol, celexceptions),
			newMAPV1Beta1BindingClient(c, buildMPol),
		)
	case admissionpolicy.MutatingAdmissionPolicyVersionV1alpha1:
		return reconcileMAPVersion(
			ctx,
			c,
			version,
			buildMPol,
			mapName,
			mapBindingName,
			shouldDelete,
			reason,
			genericPolicy,
			newMAPV1Alpha1PolicyClient(c, buildMPol, celexceptions),
			newMAPV1Alpha1BindingClient(c, buildMPol),
		)
	default:
		return fmt.Errorf("unsupported MutatingAdmissionPolicy version: %s", version)
	}
}

func newMAPV1PolicyClient(c *controller, mpol *policiesv1beta1.MutatingPolicy, celexceptions []policiesv1beta1.PolicyException) mapResourceClient[*admissionregistrationv1.MutatingAdmissionPolicy] {
	api := c.client.AdmissionregistrationV1().MutatingAdmissionPolicies()
	return mapResourceClient[*admissionregistrationv1.MutatingAdmissionPolicy]{
		resourceKind: "mutatingadmissionpolicy",
		listerGet:    c.getMutatingAdmissionPolicyV1,
		liveGet:      api.Get,
		create:       api.Create,
		update:       api.Update,
		delete:       api.Delete,
		newEmpty: func(name string) *admissionregistrationv1.MutatingAdmissionPolicy {
			return &admissionregistrationv1.MutatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
		},
		build: func(observed *admissionregistrationv1.MutatingAdmissionPolicy) {
			admissionpolicy.BuildMutatingAdmissionPolicyV1(observed, mpol, celexceptions)
		},
	}
}

func newMAPV1BindingClient(c *controller, mpol *policiesv1beta1.MutatingPolicy) mapResourceClient[*admissionregistrationv1.MutatingAdmissionPolicyBinding] {
	api := c.client.AdmissionregistrationV1().MutatingAdmissionPolicyBindings()
	return mapResourceClient[*admissionregistrationv1.MutatingAdmissionPolicyBinding]{
		resourceKind: "mutatingadmissionpolicybinding",
		listerGet:    c.getMutatingAdmissionPolicyBindingV1,
		liveGet:      api.Get,
		create:       api.Create,
		update:       api.Update,
		delete:       api.Delete,
		newEmpty: func(name string) *admissionregistrationv1.MutatingAdmissionPolicyBinding {
			return &admissionregistrationv1.MutatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
		},
		build: func(observed *admissionregistrationv1.MutatingAdmissionPolicyBinding) {
			admissionpolicy.BuildMutatingAdmissionPolicyBindingV1(observed, mpol)
		},
	}
}

func newMAPV1Beta1PolicyClient(c *controller, mpol *policiesv1beta1.MutatingPolicy, celexceptions []policiesv1beta1.PolicyException) mapResourceClient[*admissionregistrationv1beta1.MutatingAdmissionPolicy] {
	api := c.client.AdmissionregistrationV1beta1().MutatingAdmissionPolicies()
	return mapResourceClient[*admissionregistrationv1beta1.MutatingAdmissionPolicy]{
		resourceKind: "mutatingadmissionpolicy",
		listerGet:    c.getMutatingAdmissionPolicyBeta,
		liveGet:      api.Get,
		create:       api.Create,
		update:       api.Update,
		delete:       api.Delete,
		newEmpty: func(name string) *admissionregistrationv1beta1.MutatingAdmissionPolicy {
			return &admissionregistrationv1beta1.MutatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
		},
		build: func(observed *admissionregistrationv1beta1.MutatingAdmissionPolicy) {
			admissionpolicy.BuildMutatingAdmissionPolicyBeta(observed, mpol, celexceptions)
		},
	}
}

func newMAPV1Beta1BindingClient(c *controller, mpol *policiesv1beta1.MutatingPolicy) mapResourceClient[*admissionregistrationv1beta1.MutatingAdmissionPolicyBinding] {
	api := c.client.AdmissionregistrationV1beta1().MutatingAdmissionPolicyBindings()
	return mapResourceClient[*admissionregistrationv1beta1.MutatingAdmissionPolicyBinding]{
		resourceKind: "mutatingadmissionpolicybinding",
		listerGet:    c.getMutatingAdmissionPolicyBindingBeta,
		liveGet:      api.Get,
		create:       api.Create,
		update:       api.Update,
		delete:       api.Delete,
		newEmpty: func(name string) *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding {
			return &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
		},
		build: func(observed *admissionregistrationv1beta1.MutatingAdmissionPolicyBinding) {
			admissionpolicy.BuildMutatingAdmissionPolicyBindingBeta(observed, mpol)
		},
	}
}

func newMAPV1Alpha1PolicyClient(c *controller, mpol *policiesv1beta1.MutatingPolicy, celexceptions []policiesv1beta1.PolicyException) mapResourceClient[*admissionregistrationv1alpha1.MutatingAdmissionPolicy] {
	api := c.client.AdmissionregistrationV1alpha1().MutatingAdmissionPolicies()
	return mapResourceClient[*admissionregistrationv1alpha1.MutatingAdmissionPolicy]{
		resourceKind: "mutatingadmissionpolicy",
		listerGet:    c.getMutatingAdmissionPolicy,
		liveGet:      api.Get,
		create:       api.Create,
		update:       api.Update,
		delete:       api.Delete,
		newEmpty: func(name string) *admissionregistrationv1alpha1.MutatingAdmissionPolicy {
			return &admissionregistrationv1alpha1.MutatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
		},
		build: func(observed *admissionregistrationv1alpha1.MutatingAdmissionPolicy) {
			admissionpolicy.BuildMutatingAdmissionPolicy(observed, mpol, celexceptions)
		},
	}
}

func newMAPV1Alpha1BindingClient(c *controller, mpol *policiesv1beta1.MutatingPolicy) mapResourceClient[*admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding] {
	api := c.client.AdmissionregistrationV1alpha1().MutatingAdmissionPolicyBindings()
	return mapResourceClient[*admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding]{
		resourceKind: "mutatingadmissionpolicybinding",
		listerGet:    c.getMutatingAdmissionPolicyBinding,
		liveGet:      api.Get,
		create:       api.Create,
		update:       api.Update,
		delete:       api.Delete,
		newEmpty: func(name string) *admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding {
			return &admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
		},
		build: func(observed *admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding) {
			admissionpolicy.BuildMutatingAdmissionPolicyBinding(observed, mpol)
		},
	}
}

func foreignOwnershipError(resourceKind, resourceName string, mpol *policiesv1beta1.MutatingPolicy) error {
	return fmt.Errorf("refusing to update %s %s: %w %s (UID %s)", resourceKind, resourceName, errForeignMAPOwnership, mpol.GetName(), mpol.GetUID())
}

func deleteLiveIfOwned[T mapObject[T]](ctx context.Context, name string, owner types.UID, res mapResourceClient[T]) error {
	obj, err := res.liveGet(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !isOwnedBy(obj, owner) {
		return nil
	}
	uid := obj.GetUID()
	rv := obj.GetResourceVersion()
	preconditions := &metav1.Preconditions{UID: &uid}
	if rv != "" {
		preconditions.ResourceVersion = &rv
	}
	opts := metav1.DeleteOptions{Preconditions: preconditions}
	if err := res.delete(ctx, name, opts); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

func ensureOwnedMAPResource[T mapObject[T]](
	ctx context.Context,
	name string,
	cachedErr error,
	mpol *policiesv1beta1.MutatingPolicy,
	res mapResourceClient[T],
) error {
	var observed T
	var exists bool

	if cachedErr == nil {
		live, err := res.liveGet(ctx, name, metav1.GetOptions{})
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get %s %s: %w", res.resourceKind, name, err)
			}
		} else {
			if !isOwnedBy(live, mpol.GetUID()) {
				return foreignOwnershipError(res.resourceKind, name, mpol)
			}
			observed = live
			exists = true
		}
	}

	updateOwned := func(existing T) error {
		if !isOwnedBy(existing, mpol.GetUID()) {
			return foreignOwnershipError(res.resourceKind, name, mpol)
		}
		if _, err := controllerutils.Update(ctx, existing, res, func(obj T) error {
			if !isOwnedBy(obj, mpol.GetUID()) {
				return foreignOwnershipError(res.resourceKind, name, mpol)
			}
			res.build(obj)
			return nil
		}); err != nil {
			return fmt.Errorf("failed to update %s %s: %w", res.resourceKind, name, err)
		}
		return nil
	}

	if !exists {
		toCreate := res.newEmpty(name)
		res.build(toCreate)
		if _, err := res.create(ctx, toCreate, metav1.CreateOptions{}); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("failed to create %s %s: %w", res.resourceKind, name, err)
			}
			existing, getErr := res.liveGet(ctx, name, metav1.GetOptions{})
			if getErr != nil {
				return fmt.Errorf("failed to get existing %s %s: %w", res.resourceKind, name, getErr)
			}
			return updateOwned(existing)
		}
		return nil
	}

	return updateOwned(observed)
}

func reconcileMAPVersion[P mapObject[P], B mapObject[B]](
	ctx context.Context,
	c *controller,
	version admissionpolicy.MutatingAdmissionPolicyVersion,
	mpol *policiesv1beta1.MutatingPolicy,
	mapName, mapBindingName string,
	shouldDelete bool,
	reason string,
	genericPolicy engineapi.GenericPolicy,
	policyClient mapResourceClient[P],
	bindingClient mapResourceClient[B],
) error {
	cleanupGenerated := func(statusReason string, observedMAPErr, observedBindingErr error) error {
		// Mark status.generated=false first so webhook coverage is restored before any owned resource is deleted.
		if err := c.updatePolicyStatus(ctx, genericPolicy, false, statusReason); err != nil {
			return err
		}
		var errs []error
		if observedMAPErr == nil {
			errs = append(errs, deleteLiveIfOwned(ctx, mapName, mpol.GetUID(), policyClient))
		}
		if observedBindingErr == nil {
			errs = append(errs, deleteLiveIfOwned(ctx, mapBindingName, mpol.GetUID(), bindingClient))
		}
		return errors.Join(errs...)
	}

	if shouldDelete {
		_, mapErr := policyClient.listerGet(mapName)
		_, mapBindingErr := bindingClient.listerGet(mapBindingName)
		return cleanupGenerated(reason, mapErr, mapBindingErr)
	}

	// Expiry is armed before these permission checks, which return an error so the workqueue retains a retry.
	// When generation or permission checks fail, also schedule a delayed retry to guarantee eventual recovery even if
	// the workqueue's immediate retry budget is exhausted.
	if !admissionpolicy.HasMutatingAdmissionPolicyPermissionForVersion(version, c.checker) {
		logger.V(2).Info("insufficient permissions to generate MutatingAdmissionPolicies")
		if err := c.updatePolicyStatus(ctx, genericPolicy, false, "insufficient permissions to generate MutatingAdmissionPolicies"); err != nil {
			return err
		}
		return errors.New("insufficient permissions to generate MutatingAdmissionPolicies")
	}
	if !admissionpolicy.HasMutatingAdmissionPolicyBindingPermissionForVersion(version, c.checker) {
		logger.V(2).Info("insufficient permissions to generate MutatingAdmissionPolicyBindings")
		if err := c.updatePolicyStatus(ctx, genericPolicy, false, "insufficient permissions to generate MutatingAdmissionPolicyBindings"); err != nil {
			return err
		}
		return errors.New("insufficient permissions to generate MutatingAdmissionPolicyBindings")
	}

	observedMAP, mapErr := policyClient.listerGet(mapName)
	if mapErr != nil && !apierrors.IsNotFound(mapErr) {
		return fmt.Errorf("failed to get mutatingadmissionpolicy %s: %w", mapName, mapErr)
	}
	observedBinding, mapBindingErr := bindingClient.listerGet(mapBindingName)
	if mapBindingErr != nil && !apierrors.IsNotFound(mapBindingErr) {
		return fmt.Errorf("failed to get mutatingadmissionpolicybinding %s: %w", mapBindingName, mapBindingErr)
	}

	// Verify live ownership when the informer cache holds a foreign object so deleted collisions recover
	// immediately and any owned sibling teardown uses live OwnerReferences + ResourceVersion preconditions.
	verifyLiveOwnership := func(name string, cachedErr error, cachedObj metav1.Object, resKind string, liveGet func(context.Context, string, metav1.GetOptions) (metav1.Object, error)) (bool, error) {
		if cachedErr != nil || isOwnedBy(cachedObj, mpol.GetUID()) {
			return false, nil
		}
		live, getErr := liveGet(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			if apierrors.IsNotFound(getErr) {
				return true, nil
			}
			return false, fmt.Errorf("failed to get %s %s: %w", resKind, name, getErr)
		}
		if !isOwnedBy(live, mpol.GetUID()) {
			skipReason := fmt.Sprintf("skip generating MutatingAdmissionPolicy: %s %s is not owned by this policy.", resKind, name)
			if err := c.updatePolicyStatus(ctx, genericPolicy, false, skipReason); err != nil {
				return false, err
			}
			if cleanupErr := errors.Join(
				deleteLiveIfOwned(ctx, mapName, mpol.GetUID(), policyClient),
				deleteLiveIfOwned(ctx, mapBindingName, mpol.GetUID(), bindingClient),
			); cleanupErr != nil {
				return false, cleanupErr
			}
			if c.queue != nil {
				c.queue.AddAfter("MutatingPolicy/"+mpol.GetName(), 10*time.Second)
			}
			return false, errForeignMAPOwnership
		}
		return false, nil
	}

	if gone, err := verifyLiveOwnership(mapName, mapErr, observedMAP, policyClient.resourceKind, func(ctx context.Context, name string, opts metav1.GetOptions) (metav1.Object, error) {
		return policyClient.liveGet(ctx, name, opts)
	}); err != nil {
		if errors.Is(err, errForeignMAPOwnership) {
			return nil
		}
		return err
	} else if gone {
		mapErr = apierrors.NewNotFound(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "mutatingadmissionpolicies"}, mapName)
	}

	if gone, err := verifyLiveOwnership(mapBindingName, mapBindingErr, observedBinding, bindingClient.resourceKind, func(ctx context.Context, name string, opts metav1.GetOptions) (metav1.Object, error) {
		return bindingClient.liveGet(ctx, name, opts)
	}); err != nil {
		if errors.Is(err, errForeignMAPOwnership) {
			return nil
		}
		return err
	} else if gone {
		mapBindingErr = apierrors.NewNotFound(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "mutatingadmissionpolicybindings"}, mapBindingName)
	}

	teardownForeign := func(cause error) error {
		if updateErr := c.updatePolicyStatus(ctx, genericPolicy, false, cause.Error()); updateErr != nil {
			return fmt.Errorf("failed to handle MAP ownership: %w, failed to update policy status: %w", cause, updateErr)
		}
		if cleanupErr := errors.Join(
			deleteLiveIfOwned(ctx, mapName, mpol.GetUID(), policyClient),
			deleteLiveIfOwned(ctx, mapBindingName, mpol.GetUID(), bindingClient),
		); cleanupErr != nil {
			return fmt.Errorf("failed to handle MAP ownership: %w, failed to clean up generated MAP resources: %w", cause, cleanupErr)
		}
		return cause
	}

	if err := ensureOwnedMAPResource(ctx, mapName, mapErr, mpol, policyClient); err != nil {
		if errors.Is(err, errForeignMAPOwnership) {
			return teardownForeign(err)
		}
		return err
	}

	if err := ensureOwnedMAPResource(ctx, mapBindingName, mapBindingErr, mpol, bindingClient); err != nil {
		if errors.Is(err, errForeignMAPOwnership) {
			return teardownForeign(err)
		}
		return err
	}

	return c.updatePolicyStatus(ctx, genericPolicy, true, "")
}

// mapGenerationSkipReason returns a non-empty reason when a MutatingAdmissionPolicy must not be
// generated for the policy, in which case any previously generated policy is deleted instead.
// useServerSideApply mutates atomic fields that a native MutatingAdmissionPolicy rejects, so a
// generated MAP (which becomes the sole admission path once status.generated is set) would drop the
// mutation. Pod-controller autogen is likewise incompatible with MAP generation.
func mapGenerationSkipReason(mpol *policiesv1beta1.MutatingPolicy) (string, error) {
	if !mpol.GetSpec().GenerateMutatingAdmissionPolicyEnabled() {
		return "skip generating MutatingAdmissionPolicy: not enabled.", nil
	}
	if ec := mpol.GetSpec().EvaluationConfiguration; ec != nil && ec.UseServerSideApply {
		return "skip generating MutatingAdmissionPolicy: useServerSideApply is enabled, which mutates atomic fields that a native MutatingAdmissionPolicy rejects.", nil
	}
	// Read autogen from the spec: status.autogen is written later by the
	// policystatus controller and can still be empty on a new policy.
	autogenConfigs, err := mpolautogen.Autogen(mpol)
	if err != nil {
		return "", err
	}
	if len(autogenConfigs) > 0 {
		return "skip generating MutatingAdmissionPolicy: pod controllers autogen is enabled.", nil
	}
	return "", nil
}
