package admissionpolicygenerator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	controllerutils "github.com/kyverno/kyverno/pkg/utils/controller"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

// this file holds the set of ValidatingAdmissionPolicies generated for one ValidatingPolicy: the base
// policy plus one variant per pod-controller autogen group. The set is gated, applied and garbage
// collected as a unit, because status.generated=true removes the policy from Kyverno's own
// enforcement and so must imply that every member exists.

const (
	// maxGeneratedNameLength is the longest name a ValidatingAdmissionPolicy or binding can have.
	maxGeneratedNameLength = 253
	// validatingPolicyKind is the kind recorded in the owner reference of every generated object.
	validatingPolicyKind = "ValidatingPolicy"
)

// generatedVAP is one ValidatingAdmissionPolicy and its binding, with the policy and exceptions
// it is built from.
type generatedVAP struct {
	name        string
	bindingName string
	policy      engineapi.GenericPolicy
	exceptions  []engineapi.GenericException
	// base is true for vpol-<name>, which may adopt an object with no owner; variants may not
	base bool
}

// vapName returns the name of the base ValidatingAdmissionPolicy generated for a policy.
func vapName(policyName string) string {
	return "vpol-" + policyName
}

// variantVAPName returns the name of the ValidatingAdmissionPolicy generated for an autogen group.
func variantVAPName(policyName, group string) string {
	return vapName(policyName) + "-" + group
}

func toGenericExceptions(exceptions []policiesv1beta1.PolicyException) []engineapi.GenericException {
	out := make([]engineapi.GenericException, 0, len(exceptions))
	for i := range exceptions {
		out = append(out, engineapi.NewCELPolicyException(&exceptions[i]))
	}
	return out
}

// nonBuiltinControllers returns the sorted controller names the policy lists that are not built-in
// controllers, when pod-controller autogen is otherwise active.
func nonBuiltinControllers(spec *policiesv1beta1.ValidatingPolicySpec) []string {
	if !autogen.CanAutoGen(spec.MatchConstraints) || spec.AutogenConfiguration == nil || spec.AutogenConfiguration.PodControllers == nil {
		return nil
	}
	pc := spec.AutogenConfiguration.PodControllers
	if pc.Enabled != nil && !*pc.Enabled {
		return nil
	}
	var out []string
	for _, name := range pc.Controllers {
		if _, ok := autogen.ConfigsMap[name]; !ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// desiredVAPs computes the ValidatingAdmissionPolicies to generate for vpol. The base entry comes
// first, followed by one entry per autogen group in sorted order. Variants are built from the same
// rewritten specs and exceptions the engine evaluates (see vpol/engine/provider.go), so the
// generated policies cannot drift from the engine. A non-empty skipReason means the set cannot be
// expressed as native policies, and nothing must be generated.
func desiredVAPs(vpol *policiesv1beta1.ValidatingPolicy, failurePolicy admissionregistrationv1.FailurePolicyType, celexceptions []policiesv1beta1.PolicyException) (set []generatedVAP, skipReason string, err error) {
	if ok, msg := admissionpolicy.CanGenerateNativePolicy(celexceptions); !ok {
		return nil, msg, nil
	}
	if names := nonBuiltinControllers(&vpol.Spec); len(names) > 0 {
		return nil, fmt.Sprintf(
			"pod controller(s) %s are not built-in controller names (%s); only built-in controllers can be generated as ValidatingAdmissionPolicies",
			strings.Join(names, ", "), strings.Join(autogen.ControllerNames(), ", ")), nil
	}
	// Read autogen from the spec: status.autogen is written later by the
	// policystatus controller and can still be empty on a new policy.
	groups, err := vpolautogen.Autogen(vpol)
	if err != nil {
		return nil, "", fmt.Errorf("failed to compute autogen configs for %s: %w", vpol.GetName(), err)
	}
	groupNames := slices.Sorted(maps.Keys(groups))
	for _, group := range groupNames {
		if _, ok := autogen.ReplacementsMap[group]; !ok {
			return nil, "the policy reads object through an alias, so pod-controller autogen uses pod-template extraction, which a ValidatingAdmissionPolicy cannot express", nil
		}
		if groups[group].Spec == nil || groups[group].Spec.MatchConstraints == nil {
			return nil, fmt.Sprintf("autogen group %q has no match constraints", group), nil
		}
	}

	// Build from copies carrying the effective failure policy. The informer-cached policy must
	// not be mutated, and an unset field would be defaulted by the API server to Fail.
	// The spec is deep copied: the builder shares MatchConstraints slices with the policy it is
	// given, and keepServerDefaults writes into them.
	base := *vpol
	base.Spec = *vpol.Spec.DeepCopy()
	base.Spec.FailurePolicy = &failurePolicy
	set = append(set, generatedVAP{
		name:        vapName(vpol.GetName()),
		bindingName: constructBindingName(vapName(vpol.GetName())),
		policy:      engineapi.NewValidatingPolicy(&base),
		exceptions:  toGenericExceptions(celexceptions),
		base:        true,
	})

	pointers := make([]*policiesv1beta1.PolicyException, 0, len(celexceptions))
	for i := range celexceptions {
		pointers = append(pointers, &celexceptions[i])
	}
	for _, group := range groupNames {
		rewritten, err := vpolautogen.RewriteExceptions(pointers, group)
		if err != nil {
			return nil, "", fmt.Errorf("failed to rewrite exceptions for autogen group %s: %w", group, err)
		}
		values := make([]policiesv1beta1.PolicyException, 0, len(rewritten))
		for _, ex := range rewritten {
			values = append(values, *ex)
		}
		if ok, msg := admissionpolicy.CanGenerateNativePolicy(values); !ok {
			return nil, fmt.Sprintf("autogen group %q: %s", group, msg), nil
		}
		// the variant spec is a deep copy made by Autogen, so writing its failure policy is safe
		variant := *vpol
		variant.Spec = *groups[group].Spec
		variantFailurePolicy := failurePolicy
		variant.Spec.FailurePolicy = &variantFailurePolicy
		name := variantVAPName(vpol.GetName(), group)
		set = append(set, generatedVAP{
			name:        name,
			bindingName: constructBindingName(name),
			policy:      engineapi.NewValidatingPolicy(&variant),
			exceptions:  toGenericExceptions(values),
		})
	}
	for _, entry := range set {
		for _, name := range []string{entry.name, entry.bindingName} {
			if len(name) > maxGeneratedNameLength {
				return nil, fmt.Sprintf("generated name %q exceeds %d characters", name, maxGeneratedNameLength), nil
			}
		}
	}
	return set, "", nil
}

// foreignOwner returns the name of the ValidatingPolicy that owns obj when it is not policyName.
// Such an object belongs to a differently named policy whose generated name collides with a name
// this policy wants (policy "x" with autogen group "defaults" and policy "x-defaults" both produce
// "vpol-x-defaults"). It must never be updated or deleted. nameConflict decides whether an object
// that is not foreign may be adopted.
func foreignOwner(obj metav1.Object, policyName string) (string, bool) {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == validatingPolicyKind && ref.Name != policyName {
			return ref.Name, true
		}
	}
	return "", false
}

// ownedByPolicyName reports whether obj has a ValidatingPolicy owner named policyName, under any UID.
func ownedByPolicyName(obj metav1.Object, policyName string) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == validatingPolicyKind && ref.Name == policyName {
			return true
		}
	}
	return false
}

// nameConflict returns why an existing object at a name this policy wants must not be updated or
// deleted by it, or "" when it may be. An object owned by a differently named ValidatingPolicy never
// may. The base object may also be one with no owner, as before autogen variants existed. Variants
// are always generated with an owner reference, so a variant must be owned by a ValidatingPolicy
// with this name, possibly under an older UID: an unrelated object that has a variant's name is
// neither taken over nor deleted.
func nameConflict(kind string, obj metav1.Object, policyName string, base bool) string {
	if owner, foreign := foreignOwner(obj, policyName); foreign {
		return conflictMessage(kind, obj.GetName(), owner)
	}
	if !base && !ownedByPolicyName(obj, policyName) {
		return fmt.Sprintf("name conflict: %s %q is not owned by ValidatingPolicy %q", kind, obj.GetName(), policyName)
	}
	return ""
}

// findConflict returns a description of the first object in the set that this policy must not take
// over, or "" when there is none.
func (c *controller) findConflict(policyName string, set []generatedVAP) string {
	for _, entry := range set {
		if vap, err := c.getValidatingAdmissionPolicy(entry.name); err == nil {
			if msg := nameConflict("ValidatingAdmissionPolicy", vap, policyName, entry.base); msg != "" {
				return msg
			}
		}
		if binding, err := c.getValidatingAdmissionPolicyBinding(entry.bindingName); err == nil {
			if msg := nameConflict("ValidatingAdmissionPolicyBinding", binding, policyName, entry.base); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// buildVAPSet builds every member of the set in memory, so a build error is found before anything is written.
func (c *controller) buildVAPSet(policy engineapi.GenericPolicy, set []generatedVAP) error {
	for _, entry := range set {
		vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: entry.name}}
		if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, vap, entry.policy, entry.exceptions); err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicy %s: %v", entry.name, err)
		}
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: entry.bindingName}}
		if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(binding, policy, entry.name); err != nil {
			return fmt.Errorf("failed to build validatingadmissionpolicybinding %s: %v", entry.bindingName, err)
		}
	}
	return nil
}

// applyVAP creates or updates one ValidatingAdmissionPolicy and its binding.
func (c *controller) applyVAP(ctx context.Context, policy engineapi.GenericPolicy, entry generatedVAP) error {
	observedVAP, err := c.getValidatingAdmissionPolicy(entry.name)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get validatingadmissionpolicy %s: %v", entry.name, err)
		}
		observedVAP, err = c.createVAP(ctx, entry)
		if err != nil {
			return err
		}
	}
	if observedVAP != nil {
		if err := c.writeVAP(ctx, observedVAP, entry); err != nil {
			return err
		}
	}

	observedBinding, err := c.getValidatingAdmissionPolicyBinding(entry.bindingName)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get validatingadmissionpolicybinding %s: %v", entry.bindingName, err)
		}
		observedBinding, err = c.createBinding(ctx, policy, entry)
		if err != nil {
			return err
		}
	}
	if observedBinding != nil {
		if err := c.writeBinding(ctx, observedBinding, policy, entry); err != nil {
			return err
		}
	}
	return nil
}

// nameConflictError reports that a name this policy wants is held by an object it must not take
// over (see nameConflict).
type nameConflictError struct{ msg string }

func (e *nameConflictError) Error() string { return e.msg }

func conflictMessage(kind, name, owner string) string {
	return fmt.Sprintf("name conflict: %s %q is owned by ValidatingPolicy %q", kind, name, owner)
}

// writeVAP updates an existing ValidatingAdmissionPolicy. The foreign-owner check runs on the copy
// about to be written, so an object that reached the informer after findConflict ran is never
// taken over. A resource-version conflict, from a stale cached copy, is retried once against the
// live object instead of being reported as an apply failure.
func (c *controller) writeVAP(ctx context.Context, observed *admissionregistrationv1.ValidatingAdmissionPolicy, entry generatedVAP) error {
	client := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	build := func(o *admissionregistrationv1.ValidatingAdmissionPolicy) error {
		if msg := nameConflict("ValidatingAdmissionPolicy", o, entry.policy.GetName(), entry.base); msg != "" {
			return &nameConflictError{msg}
		}
		observed := o.Spec.MatchConstraints.DeepCopy()
		if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, o, entry.policy, entry.exceptions); err != nil {
			return err
		}
		keepServerDefaults(o.Spec.MatchConstraints, observed)
		return nil
	}
	_, err := controllerutils.Update(ctx, observed, client, build)
	if apierrors.IsConflict(err) {
		if live, getErr := client.Get(ctx, entry.name, metav1.GetOptions{}); getErr == nil {
			_, err = controllerutils.Update(ctx, live, client, build)
		}
	}
	return wrapUpdateError("validatingadmissionpolicy", entry.name, err)
}

// keepServerDefaults copies the values the API server defaults on a MatchResources from the observed
// object into the rebuilt one where the builder left them unset, and only when the observed value is
// the server default. Without it a rebuilt object never equals the stored one, so every reconcile
// would rewrite it; any other observed value is still treated as drift and overwritten.
func keepServerDefaults(desired, observed *admissionregistrationv1.MatchResources) {
	if desired == nil || observed == nil {
		return
	}
	if desired.MatchPolicy == nil && observed.MatchPolicy != nil && *observed.MatchPolicy == admissionregistrationv1.Equivalent {
		desired.MatchPolicy = observed.MatchPolicy
	}
	isEmpty := func(s *metav1.LabelSelector) bool {
		return s != nil && len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0
	}
	if desired.NamespaceSelector == nil && isEmpty(observed.NamespaceSelector) {
		desired.NamespaceSelector = observed.NamespaceSelector.DeepCopy()
	}
	if desired.ObjectSelector == nil && isEmpty(observed.ObjectSelector) {
		desired.ObjectSelector = observed.ObjectSelector.DeepCopy()
	}
	keepScope := func(d, o []admissionregistrationv1.NamedRuleWithOperations) {
		for i := 0; i < len(d) && i < len(o); i++ {
			if d[i].Scope == nil && o[i].Scope != nil && *o[i].Scope == admissionregistrationv1.AllScopes {
				scope := *o[i].Scope
				d[i].Scope = &scope
			}
		}
	}
	keepScope(desired.ResourceRules, observed.ResourceRules)
	keepScope(desired.ExcludeResourceRules, observed.ExcludeResourceRules)
}

// writeBinding is writeVAP for the binding.
func (c *controller) writeBinding(ctx context.Context, observed *admissionregistrationv1.ValidatingAdmissionPolicyBinding, policy engineapi.GenericPolicy, entry generatedVAP) error {
	client := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	build := func(o *admissionregistrationv1.ValidatingAdmissionPolicyBinding) error {
		if msg := nameConflict("ValidatingAdmissionPolicyBinding", o, policy.GetName(), entry.base); msg != "" {
			return &nameConflictError{msg}
		}
		observed := o.Spec.MatchResources.DeepCopy()
		if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(o, policy, entry.name); err != nil {
			return err
		}
		keepServerDefaults(o.Spec.MatchResources, observed)
		return nil
	}
	_, err := controllerutils.Update(ctx, observed, client, build)
	if apierrors.IsConflict(err) {
		if live, getErr := client.Get(ctx, entry.bindingName, metav1.GetOptions{}); getErr == nil {
			_, err = controllerutils.Update(ctx, live, client, build)
		}
	}
	return wrapUpdateError("validatingadmissionpolicybinding", entry.bindingName, err)
}

func wrapUpdateError(kind, name string, err error) error {
	if err == nil {
		return nil
	}
	var conflict *nameConflictError
	if errors.As(err, &conflict) {
		return err
	}
	return fmt.Errorf("failed to update %s %s: %v", kind, name, err)
}

// createVAP creates the ValidatingAdmissionPolicy. When it already exists, which happens when the
// informer has not caught up with an earlier reconcile, it returns the live object so the caller
// updates it instead of reporting a failure. It returns nil when the object was created.
func (c *controller) createVAP(ctx context.Context, entry generatedVAP) (*admissionregistrationv1.ValidatingAdmissionPolicy, error) {
	client := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies()
	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: entry.name}}
	if err := admissionpolicy.BuildValidatingAdmissionPolicy(c.discoveryClient, vap, entry.policy, entry.exceptions); err != nil {
		return nil, fmt.Errorf("failed to build validatingadmissionpolicy %s: %v", entry.name, err)
	}
	_, err := client.Create(ctx, vap, metav1.CreateOptions{})
	if err == nil {
		return nil, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("failed to create validatingadmissionpolicy %s: %v", entry.name, err)
	}
	live, getErr := client.Get(ctx, entry.name, metav1.GetOptions{})
	if getErr != nil {
		return nil, fmt.Errorf("failed to create validatingadmissionpolicy %s: %v", entry.name, err)
	}
	// the caller's update refuses an object owned by a differently named policy
	return live, nil
}

// createBinding is createVAP for the binding.
func (c *controller) createBinding(ctx context.Context, policy engineapi.GenericPolicy, entry generatedVAP) (*admissionregistrationv1.ValidatingAdmissionPolicyBinding, error) {
	client := c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: entry.bindingName}}
	if err := admissionpolicy.BuildValidatingAdmissionPolicyBinding(binding, policy, entry.name); err != nil {
		return nil, fmt.Errorf("failed to build validatingadmissionpolicybinding %s: %v", entry.bindingName, err)
	}
	_, err := client.Create(ctx, binding, metav1.CreateOptions{})
	if err == nil {
		return nil, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("failed to create validatingadmissionpolicybinding %s: %v", entry.bindingName, err)
	}
	live, getErr := client.Get(ctx, entry.bindingName, metav1.GetOptions{})
	if getErr != nil {
		return nil, fmt.Errorf("failed to create validatingadmissionpolicybinding %s: %v", entry.bindingName, err)
	}
	// the caller's update refuses an object owned by a differently named policy
	return live, nil
}

// deletableByName reports whether the by-name cleanup of a policy may delete obj. It applies the
// same rule as generation, so cleanup only deletes objects that generation would take over.
func deletableByName(obj metav1.Object, policyName string, base bool) bool {
	return nameConflict("", obj, policyName, base) == ""
}

// deleteVAPSetByName deletes, by name, the base ValidatingAdmissionPolicy and binding of a policy
// and those of every translatable autogen group, including objects left by an earlier incarnation
// of the policy under an older owner UID. deletableByName decides which objects may be deleted.
// Deletes carry the cached object's UID as a precondition, so an object replaced after the owner
// check is not deleted. VAPs are deleted before bindings.
func (c *controller) deleteVAPSetByName(ctx context.Context, policyName string) error {
	names := make([]string, 0, 1+len(autogen.ReplacementsMap))
	names = append(names, vapName(policyName))
	for _, group := range slices.Sorted(maps.Keys(autogen.ReplacementsMap)) {
		names = append(names, variantVAPName(policyName, group))
	}
	for i, name := range names {
		if vap, err := c.getValidatingAdmissionPolicy(name); err == nil {
			if deletableByName(vap, policyName, i == 0) {
				if err := deleteWithUID(ctx, vap, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
					return c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, name, opts)
				}); err != nil {
					return err
				}
			}
		}
	}
	for i, name := range names {
		bindingName := constructBindingName(name)
		if binding, err := c.getValidatingAdmissionPolicyBinding(bindingName); err == nil {
			if deletableByName(binding, policyName, i == 0) {
				if err := deleteWithUID(ctx, binding, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
					return c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, name, opts)
				}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// deleteGeneratedVAPs deletes every ValidatingAdmissionPolicy and binding owned by the policy with
// the given UID whose name is not in keep. Owner UID, not the managed-by label or a list of known
// group names, decides what is collected. An object that also has a ValidatingPolicy owner with a
// different name is foreign and left alone. VAPs are deleted before bindings.
func (c *controller) deleteGeneratedVAPs(ctx context.Context, policyName string, owner types.UID, keep sets.Set[string]) error {
	if c.vapLister == nil || c.vapbindingLister == nil {
		return nil
	}
	vaps, err := c.vapLister.List(labels.Everything())
	if err != nil {
		return err
	}
	slices.SortFunc(vaps, func(a, b *admissionregistrationv1.ValidatingAdmissionPolicy) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, vap := range vaps {
		if !isOwnedBy(vap, owner) || keep.Has(vap.Name) {
			continue
		}
		if _, foreign := foreignOwner(vap, policyName); foreign {
			continue
		}
		if err := deleteWithUID(ctx, vap, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
			return c.client.AdmissionregistrationV1().ValidatingAdmissionPolicies().Delete(ctx, name, opts)
		}); err != nil {
			return err
		}
	}
	bindings, err := c.vapbindingLister.List(labels.Everything())
	if err != nil {
		return err
	}
	slices.SortFunc(bindings, func(a, b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, binding := range bindings {
		if !isOwnedBy(binding, owner) || keep.Has(binding.Name) {
			continue
		}
		if _, foreign := foreignOwner(binding, policyName); foreign {
			continue
		}
		if err := deleteWithUID(ctx, binding, func(ctx context.Context, name string, opts metav1.DeleteOptions) error {
			return c.client.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, name, opts)
		}); err != nil {
			return err
		}
	}
	return nil
}
