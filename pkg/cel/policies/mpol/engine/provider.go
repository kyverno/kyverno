package engine

import (
	"context"
	"fmt"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celautogen "github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	"github.com/kyverno/kyverno/ext/wildcard"
	"github.com/kyverno/kyverno/pkg/logging"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/mutating/patch"
	"k8s.io/client-go/openapi"
	workqueue "k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	client "sigs.k8s.io/controller-runtime/pkg/client"
	event "sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	reconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type Provider interface {
	Fetch(context.Context, bool) []Policy
	// MatchesMutateExisting checks every mutate-existing policy's match
	// constraints/conditions against a single admission request.
	// requestMapFn lazily builds the `request` CEL activation value once
	// per call (see compiler.BuildNormalizedRequestMap and sync.OnceValues
	// at the caller, engineImpl.MatchedMutateExistingPolicies) and is
	// threaded into each policy's MatchesConditions check, instead of each
	// candidate policy rebuilding it independently.
	MatchesMutateExisting(context.Context, admission.Attributes, *admissionv1.AdmissionRequest, *corev1.Namespace, func() (map[string]any, error)) []string
}

// KubeProvider is a Provider whose policies are compiled asynchronously by a controller watching the
// cluster, as returned by NewKubeProvider.
type KubeProvider interface {
	Provider
	// WarmUp synchronously compiles all policies that already exist in the cluster. It must be called
	// after the manager cache has started and before admission traffic is served, otherwise Fetch
	// can return no policies until the controller workqueue has caught up.
	WarmUp(ctx context.Context) error
}

func NewKubeProvider(
	ctx context.Context,
	compiler compiler.Compiler,
	contextProvider libs.Context,
	mgr ctrl.Manager,
	c openapi.Client,
	polexLister engine.PolicyExceptionLister,
	polexEnabled bool,
) (KubeProvider, patch.TypeConverterManager, error) {
	// Lets an unrecognized bare controller name (e.g. "jobsets") resolve via
	// live discovery instead of requiring the explicit
	// "<resource>.<version>.<group>" format - see autogen.BareNameResolver.
	// Also corrects the explicit format's best-effort Kind guess (see
	// autogen.KindResolver) for irregular plurals like "jobsets" -> "JobSet".
	celautogen.BareNameResolver = celautogen.RESTMapperBareNameResolver(mgr.GetRESTMapper())
	celautogen.KindResolver = celautogen.RESTMapperKindResolver(mgr.GetRESTMapper())
	if polexEnabled {
		if err := engine.RegisterNamespacedPolicyNameIndex(ctx, mgr.GetFieldIndexer(), &policiesv1beta1.NamespacedMutatingPolicy{}); err != nil {
			return nil, nil, err
		}
	}

	typeConverter := patch.NewTypeConverterManager(nil, c)
	go typeConverter.Run(ctx)

	reconciler := newReconciler(mgr.GetClient(), compiler, polexLister, polexEnabled)
	mpolBuilder := ctrl.NewControllerManagedBy(mgr).For(&policiesv1beta1.MutatingPolicy{})
	nmpolBuilder := ctrl.NewControllerManagedBy(mgr).For(&policiesv1beta1.NamespacedMutatingPolicy{})

	if polexEnabled {
		polexHandler := newPolicyExceptionHandler(mgr.GetClient())
		mpolBuilder.Watches(&policiesv1beta1.PolicyException{}, polexHandler)
	}
	if err := mpolBuilder.Complete(reconciler); err != nil {
		return nil, typeConverter, fmt.Errorf("failed to construct mutatingpolicy manager: %w", err)
	}
	if err := nmpolBuilder.Complete(reconciler); err != nil {
		return nil, typeConverter, fmt.Errorf("failed to construct mutatingpolicies manager: %w", err)
	}

	return reconciler, typeConverter, nil
}

type policyExceptionQueue = workqueue.TypedRateLimitingInterface[reconcile.Request]

// newPolicyExceptionHandler requeues the policies a PolicyException refers to.
// Policy refs carry no namespace, so a ref to a namespaced policy requeues every
// NamespacedMutatingPolicy with that name.
// When the ref name contains a wildcard pattern (e.g. "disallow-*"), all matching
// policies are resolved and enqueued.
func newPolicyExceptionHandler(c client.Client) *handler.Funcs {
	enqueue := func(ctx context.Context, obj client.Object, q policyExceptionQueue) {
		polex, ok := obj.(*policiesv1beta1.PolicyException)
		if !ok {
			return
		}
		for _, ref := range polex.Spec.PolicyRefs {
			switch ref.Kind {
			case "MutatingPolicy":
				if wildcard.ContainsWildcard(ref.Name) {
					var policies policiesv1beta1.MutatingPolicyList
					if err := c.List(ctx, &policies); err != nil {
						logging.Error(err, "failed to list mutating policies for wildcard expansion", "pattern", ref.Name)
						continue
					}
					for _, policy := range policies.Items {
						if wildcard.Match(ref.Name, policy.Name) {
							q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: policy.Name}})
						}
					}
				} else {
					q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: ref.Name}})
				}
			case "NamespacedMutatingPolicy":
				if wildcard.ContainsWildcard(ref.Name) {
					var policies policiesv1beta1.NamespacedMutatingPolicyList
					if err := c.List(ctx, &policies); err != nil {
						logging.Error(err, "failed to list namespaced mutating policies for wildcard expansion", "pattern", ref.Name)
						continue
					}
					for _, policy := range policies.Items {
						if wildcard.Match(ref.Name, policy.Name) {
							q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Namespace: policy.Namespace, Name: policy.Name}})
						}
					}
				} else {
					var policies policiesv1beta1.NamespacedMutatingPolicyList
					if err := c.List(ctx, &policies, client.MatchingFields{engine.NamespacedPolicyNameIndex: ref.Name}); err != nil {
						logging.Error(err, "failed to list namespaced mutating policies", "policy", ref.Name)
						continue
					}
					for _, policy := range policies.Items {
						if policy.Name == ref.Name {
							q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Namespace: policy.Namespace, Name: policy.Name}})
						}
					}
				}
			}
		}
	}
	return &handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q policyExceptionQueue) {
			enqueue(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[client.Object], q policyExceptionQueue) {
			enqueue(ctx, e.ObjectNew, q)
			enqueue(ctx, e.ObjectOld, q)
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q policyExceptionQueue) {
			enqueue(ctx, e.Object, q)
		},
	}
}

type staticProvider struct {
	policies []Policy
	libCxt   libs.Context
}

// Fetch mirrors the cluster reconciler's Fetch: mutateExisting=false returns
// every policy (a mutate-existing policy still runs on admission by default),
// while mutateExisting=true returns only the mutate-existing policies. Filtering
// the false case down to non-mutate-existing policies would drop them from the
// CLI admission path and from the background reports scanner, both of which build
// this provider and call Fetch(ctx, false).
func (p *staticProvider) Fetch(ctx context.Context, mutateExisting bool) []Policy {
	var filtered []Policy
	for _, pol := range p.policies {
		if !mutateExisting || pol.Policy.GetSpec().MutateExistingEnabled() {
			filtered = append(filtered, pol)
		}
	}
	return filtered
}

func (r *staticProvider) MatchesMutateExisting(ctx context.Context, attr admission.Attributes, request *admissionv1.AdmissionRequest, namespace *corev1.Namespace, requestMapFn func() (map[string]any, error)) []string {
	policies := r.Fetch(ctx, true)
	matchedPolicies := []string{}
	for _, mpol := range policies {
		// admission-disabled policies are never triggered by admission requests.
		if !mpol.Policy.GetSpec().AdmissionEnabled() {
			continue
		}
		matcher := matching.NewMatcher()
		matchConstraints := mpol.Policy.GetSpec().MatchConstraints
		if ok, err := matcher.Match(&matching.MatchCriteria{Constraints: matchConstraints}, attr, namespace); err != nil || !ok {
			continue
		}

		if mpol.Policy.GetSpec().MatchConditions != nil {
			if !mpol.CompiledPolicy.MatchesConditions(ctx, attr, request, namespace, requestMapFn, r.libCxt) {
				continue
			}
		}
		matchedPolicies = append(matchedPolicies, PolicyKey(mpol.Policy))
	}
	return matchedPolicies
}

func NewProvider(
	compiler compiler.Compiler,
	policies []policiesv1beta1.MutatingPolicyLike,
	exceptions []*policiesv1beta1.PolicyException,
	libCxt libs.Context,
	scope engine.ExceptionScope,
) (Provider, error) {
	out := make([]Policy, 0, len(policies))
	for _, policy := range policies {
		matchedExceptions := scope.Select(exceptions, policy.GetKind(), policy.GetName(), policy.GetNamespace())
		compiled, errs := compiler.Compile(policy, matchedExceptions)
		if len(errs) > 0 {
			return nil, fmt.Errorf("failed to compile policy %s (%w)", policy.GetName(), errs.ToAggregate())
		}
		out = append(out, Policy{
			Policy:         policy,
			CompiledPolicy: compiled,
		})
		if policy.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
			continue
		}
		generated, err := autogen.Autogen(policy)
		if err != nil {
			return nil, err
		}
		for config, gen := range generated {
			// Create a copy of the policy with autogenerated spec
			autogenPolicy := policy.DeepCopyObject().(policiesv1beta1.MutatingPolicyLike)
			*autogenPolicy.GetSpec() = *gen.Spec

			rewrittenExceptions, err := autogen.RewriteExceptions(matchedExceptions, config)
			if err != nil {
				return nil, err
			}
			compiled, errs := compiler.Compile(autogenPolicy, rewrittenExceptions)
			if len(errs) > 0 {
				return nil, fmt.Errorf("failed to compile policy %s (%w)", policy.GetName(), errs.ToAggregate())
			}
			out = append(out, Policy{
				Policy:         autogenPolicy,
				CompiledPolicy: compiled,
				ExtractionMode: config == autogen.ExtractionReplacementsRef,
			})
		}
	}
	return &staticProvider{policies: out, libCxt: libCxt}, nil
}
