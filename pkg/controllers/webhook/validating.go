package webhook

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	ivpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/autogen"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	vpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/vpol/autogen"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/toggle"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

// buildWebhookRules returns the webhooks for the given policies. When a policy's
// match conditions cannot be published within the API server limit it returns an
// error naming the policy and reason, and that policy's webhook is omitted from
// the returned set. Callers treat the error as fatal for the whole configuration,
// so no webhook configuration is written in that case.
func buildWebhookRules(cfg config.Configuration, server, name, queryPath string, servicePort, defaultTimeout int32, caBundle []byte, policies []engineapi.GenericPolicy, expressionCache *expressionCache, excludeBootstrapResources bool) ([]admissionregistrationv1.ValidatingWebhook, error) {
	var errs []error
	var fineGrained, basic []engineapi.GenericPolicy
	for _, policy := range policies {
		p := extractGenericPolicy(policy)
		if validConditions(expressionCache, p.GetMatchConditions()) != nil {
			fineGrained = append(fineGrained, policy)
		} else if p.GetMatchConstraints().MatchPolicy != nil && *p.GetMatchConstraints().MatchPolicy == admissionregistrationv1.Exact {
			fineGrained = append(fineGrained, policy)
		} else if p.GetTimeoutSeconds() != nil {
			fineGrained = append(fineGrained, policy)
		} else {
			basic = append(basic, policy)
		}
	}
	slices.SortFunc(fineGrained, func(a, b engineapi.GenericPolicy) int {
		if x := cmp.Compare(a.GetNamespace(), b.GetNamespace()); x != 0 {
			return x
		}
		return cmp.Compare(a.GetName(), b.GetName())
	})
	var webhooks []admissionregistrationv1.ValidatingWebhook
	// process fine grained policies
	if len(fineGrained) != 0 {
		var fineGrainedIgnoreList, fineGrainedFailList []admissionregistrationv1.ValidatingWebhook
		usedWebhookNames := sets.New[string]()
		for _, policy := range fineGrained {
			p := extractGenericPolicy(policy)
			// FailurePolicy decides both the ignore/fail webhook list and whether the
			// bootstrap exclusion will claim one of the webhook's match condition slots.
			failurePolicy := p.GetFailurePolicy(toggle.FromContext(context.TODO()).ForceFailurePolicyIgnore())
			webhook := admissionregistrationv1.ValidatingWebhook{
				SideEffects:             &noneOnDryRun,
				AdmissionReviewVersions: []string{"v1"},
			}
			usedConditionNames := sets.New[string]()
			matchConditions := webhookMatchConditions(validConditions(expressionCache, p.GetMatchConditions()))
			if spec := generatingPolicySpec(policy); spec != nil && spec.SynchronizationEnabled() {
				// For synchronize-enabled generating policies, match conditions must only
				// filter CREATE requests at the API server. UPDATE and DELETE requests
				// must always reach Kyverno so that a trigger that stops matching the
				// policy can have its downstream resources cleaned up.
				matchConditions = restrictMatchConditionsToCreate(matchConditions)
			}
			// When the policy targets Pods, its conditions are used as the guarded Pod
			// group; otherwise they are the policy's own unguarded group, which applies
			// to every request the webhook receives.
			var groups []autogen.MatchConditionGroup
			if ok := autogen.CanAutoGen(ptr.To(p.GetMatchConstraints())); ok {
				groups = append(groups, autogen.MatchConditionGroup{
					Targets: []policiesv1beta1.Target{{
						Group:    "",
						Version:  "v1",
						Resource: "pods",
						Kind:     "Pod",
					}},
					Conditions: matchConditions,
				})
			} else {
				groups = append(groups, autogen.MatchConditionGroup{Unguarded: true, Conditions: matchConditions})
			}

			if policy.AsGeneratingPolicy() != nil || policy.AsNamespacedGeneratingPolicy() != nil {
				// all four operations including CONNECT are needed for generate.
				for _, match := range p.GetMatchConstraints().ResourceRules {
					rule := match.RuleWithOperations
					rule.Operations = []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
						admissionregistrationv1.Delete,
						admissionregistrationv1.Connect,
					}
					webhook.Rules = append(webhook.Rules, rule)
				}
			} else {
				for _, match := range p.GetMatchConstraints().ResourceRules {
					webhook.Rules = append(webhook.Rules, match.RuleWithOperations)
				}
			}
			if vpol := policy.AsValidatingPolicyLike(); vpol != nil {
				policies, err := vpolautogen.Autogen(vpol)
				if err != nil {
					continue
				}
				for _, config := range slices.Sorted(maps.Keys(policies)) {
					policy := policies[config]
					groups = append(groups, autogen.MatchConditionGroup{
						Config:     config,
						Targets:    policy.Targets,
						Conditions: webhookMatchConditions(validConditions(expressionCache, policy.Spec.MatchConditions)),
					})
					for _, match := range policy.Spec.MatchConstraints.ResourceRules {
						webhook.Rules = append(webhook.Rules, match.RuleWithOperations)
					}
				}
			}
			if ivpol := policy.AsImageValidatingPolicyLike(); ivpol != nil {
				policies, err := ivpolautogen.Autogen(ivpol)
				if err != nil {
					continue
				}
				for _, config := range slices.Sorted(maps.Keys(policies)) {
					policy := policies[config]
					groups = append(groups, autogen.MatchConditionGroup{
						Config:     config,
						Targets:    policy.Targets,
						Conditions: webhookMatchConditions(validConditions(expressionCache, policy.Spec.MatchConditions)),
					})
					for _, match := range policy.Spec.MatchConstraints.ResourceRules {
						webhook.Rules = append(webhook.Rules, match.RuleWithOperations)
					}
				}
			}

			if mpol := policy.AsMutatingPolicyLike(); mpol != nil {
				policies, err := mpolautogen.Autogen(mpol)
				if err != nil {
					logger.Error(err, "failed to auto-generate mutating policy", "policy", mpol.GetName())
					continue
				}
				for _, config := range slices.Sorted(maps.Keys(policies)) {
					autogenPolicy := policies[config]
					groups = append(groups, autogen.MatchConditionGroup{
						Config:     config,
						Targets:    autogenPolicy.Targets,
						Conditions: webhookMatchConditions(validConditions(expressionCache, autogenPolicy.Spec.MatchConditions)),
					})
					for _, match := range autogenPolicy.Spec.MatchConstraints.ResourceRules {
						webhook.Rules = append(webhook.Rules, match.RuleWithOperations)
					}
				}
			}

			// Matching is conjunctive, so folding each group into one condition keeps
			// every filter while staying inside the API server's match condition limit.
			webhookConditions, err := policyMatchConditions(p, groups, matchConditionBudget(excludeBootstrapResources, failurePolicy), usedConditionNames)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			webhook.MatchConditions = webhookConditions

			if p.GetMatchConstraints().MatchPolicy != nil && *p.GetMatchConstraints().MatchPolicy == admissionregistrationv1.Exact {
				webhook.MatchPolicy = p.GetMatchConstraints().MatchPolicy
			}
			webhook.TimeoutSeconds = ptr.To(policyWebhookTimeout(defaultTimeout, p))
			if failurePolicy == admissionregistrationv1.Ignore {
				webhook.FailurePolicy = ptr.To(admissionregistrationv1.Ignore)
				webhook.Name = uniqueName(generateName(name+"-ignore-finegrained", p), usedWebhookNames)
				webhook.ClientConfig = newClientConfig(server, servicePort, caBundle, path.Join(queryPath, p.GetName()))
				webhook.NamespaceSelector = resolveNamespaceSelector(p, cfg)
				webhook.ObjectSelector = mergeLabelSelectors(
					p.GetMatchConstraints().ObjectSelector,
					cfg.GetWebhook().ObjectSelector,
				)
				fineGrainedIgnoreList = append(fineGrainedIgnoreList, webhook)
			} else {
				webhook.FailurePolicy = ptr.To(admissionregistrationv1.Fail)
				webhook.Name = uniqueName(generateName(name+"-fail-finegrained", p), usedWebhookNames)
				webhook.ClientConfig = newClientConfig(server, servicePort, caBundle, path.Join(queryPath, p.GetName()))
				webhook.NamespaceSelector = resolveNamespaceSelector(p, cfg)
				webhook.ObjectSelector = mergeLabelSelectors(
					p.GetMatchConstraints().ObjectSelector,
					cfg.GetWebhook().ObjectSelector,
				)
				fineGrainedFailList = append(fineGrainedFailList, webhook)
			}
		}
		if fineGrainedFailList != nil {
			webhooks = append(webhooks, fineGrainedFailList...)
		}
		if fineGrainedIgnoreList != nil {
			webhooks = append(webhooks, fineGrainedIgnoreList...)
		}
	}
	// process basic policies, grouped by the selectors they resolve to. A webhook carries a single
	// namespaceSelector/objectSelector pair, so policies resolving to different selectors cannot
	// share one: the last one processed would overwrite the selector and the others would silently
	// stop being called for their own namespaces. Policies that share selectors (the common case,
	// including everything that sets no selector at all) still share a webhook.
	for _, group := range groupBySelectors(basic, cfg) {
		basic := group.policies
		names := make([]string, 0, len(basic))
		for _, policy := range basic {
			names = append(names, policy.GetName())
		}
		slices.Sort(names)
		dynamicPath := path.Join(names...)
		// basic webhooks aggregate policies that do not set a per-policy timeout, so the
		// admission controller's default timeout (the --webhookTimeout flag) applies
		webhookTimeout := capTimeout(defaultTimeout)
		webhookIgnore := admissionregistrationv1.ValidatingWebhook{
			Name:                    name + "-ignore" + group.suffix,
			ClientConfig:            newClientConfig(server, servicePort, caBundle, path.Join(queryPath, dynamicPath)),
			FailurePolicy:           ptr.To(admissionregistrationv1.Ignore),
			SideEffects:             &noneOnDryRun,
			AdmissionReviewVersions: []string{"v1"},
			NamespaceSelector:       group.namespaceSelector,
			ObjectSelector:          group.objectSelector,
			TimeoutSeconds:          &webhookTimeout,
		}
		webhookFail := admissionregistrationv1.ValidatingWebhook{
			Name:                    name + "-fail" + group.suffix,
			ClientConfig:            newClientConfig(server, servicePort, caBundle, path.Join(queryPath, dynamicPath)),
			FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			SideEffects:             &noneOnDryRun,
			AdmissionReviewVersions: []string{"v1"},
			NamespaceSelector:       group.namespaceSelector,
			ObjectSelector:          group.objectSelector,
			TimeoutSeconds:          &webhookTimeout,
		}

		for _, policy := range basic {
			p := extractGenericPolicy(policy)
			var webhookRules []admissionregistrationv1.RuleWithOperations
			if vpol, ok := p.(*policiesv1beta1.ValidatingPolicy); ok {
				rules, err := vpolautogen.Autogen(vpol)
				if err != nil {
					continue
				}
				for _, rule := range rules {
					for _, match := range rule.Spec.MatchConstraints.ResourceRules {
						webhookRules = append(webhookRules, match.RuleWithOperations)
					}
				}
			}
			if nvpol, ok := p.(*policiesv1beta1.NamespacedValidatingPolicy); ok {
				rules, err := vpolautogen.Autogen(nvpol)
				if err != nil {
					continue
				}
				for _, rule := range rules {
					for _, match := range rule.Spec.MatchConstraints.ResourceRules {
						webhookRules = append(webhookRules, match.RuleWithOperations)
					}
				}
			}
			if ivpol, ok := p.(*policiesv1beta1.ImageValidatingPolicy); ok {
				autogeneratedIvPols, err := ivpolautogen.Autogen(ivpol)
				if err != nil {
					continue
				}
				for _, p := range autogeneratedIvPols {
					for _, match := range p.Spec.MatchConstraints.ResourceRules {
						webhookRules = append(webhookRules, match.RuleWithOperations)
					}
				}
			}
			if nivpol, ok := p.(*policiesv1beta1.NamespacedImageValidatingPolicy); ok {
				autogeneratedNivPols, err := ivpolautogen.Autogen(nivpol)
				if err != nil {
					continue
				}
				for _, p := range autogeneratedNivPols {
					for _, match := range p.Spec.MatchConstraints.ResourceRules {
						webhookRules = append(webhookRules, match.RuleWithOperations)
					}
				}
			}
			if mpol := policy.AsMutatingPolicy(); mpol != nil {
				rules, err := mpolautogen.Autogen(mpol)
				if err != nil {
					continue
				}
				for _, rule := range rules {
					for _, match := range rule.Spec.MatchConstraints.ResourceRules {
						webhookRules = append(webhookRules, match.RuleWithOperations)
					}
				}
			}
			if nmpol := policy.AsNamespacedMutatingPolicy(); nmpol != nil {
				rules, err := mpolautogen.Autogen(nmpol)
				if err != nil {
					continue
				}
				for _, rule := range rules {
					for _, match := range rule.Spec.MatchConstraints.ResourceRules {
						webhookRules = append(webhookRules, match.RuleWithOperations)
					}
				}
			}
			if policy.AsGeneratingPolicy() != nil || policy.AsNamespacedGeneratingPolicy() != nil {
				// all four operations including CONNECT are needed for generate.
				for _, match := range p.GetMatchConstraints().ResourceRules {
					rule := match.RuleWithOperations
					rule.Operations = []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
						admissionregistrationv1.Delete,
						admissionregistrationv1.Connect,
					}
					webhookRules = append(webhookRules, rule)
				}
			} else {
				for _, match := range p.GetMatchConstraints().ResourceRules {
					webhookRules = append(webhookRules, match.RuleWithOperations)
				}
			}
			if p.GetFailurePolicy(toggle.FromContext(context.TODO()).ForceFailurePolicyIgnore()) == admissionregistrationv1.Ignore {
				webhookIgnore.Rules = append(webhookIgnore.Rules, webhookRules...)
			} else {
				webhookFail.Rules = append(webhookFail.Rules, webhookRules...)
			}
		}
		if webhookFail.Rules != nil {
			webhooks = append(webhooks, webhookFail)
		}
		if webhookIgnore.Rules != nil {
			webhooks = append(webhooks, webhookIgnore)
		}
	}
	return webhooks, errors.Join(errs...)
}

// policyWebhookTimeout returns the effective timeout for a policy's webhook: the policy's
// explicit timeout when set, or the admission controller's default timeout (--webhookTimeout)
// as a fallback, capped at the maximum the API server accepts.
func policyWebhookTimeout(defaultTimeout int32, p policiesv1beta1.GenericPolicy) int32 {
	if p != nil {
		if ts := p.GetTimeoutSeconds(); ts != nil {
			return capTimeout(*ts)
		}
	}
	return capTimeout(defaultTimeout)
}

// selectorGroup is a set of policies that resolve to the same namespace and object selectors and
// can therefore share a webhook.
type selectorGroup struct {
	namespaceSelector *metav1.LabelSelector
	objectSelector    *metav1.LabelSelector
	policies          []engineapi.GenericPolicy
	// suffix disambiguates webhook names when the policies do not all resolve to the same
	// selectors. It is empty when there is a single group, so the common case (policies that set
	// no selector at all) keeps its webhook name.
	suffix string
}

// groupBySelectors buckets policies by the selectors their webhook would carry, so policies with
// different selectors get their own webhook instead of overwriting each other's.
func groupBySelectors(policies []engineapi.GenericPolicy, cfg config.Configuration) []*selectorGroup {
	groups := map[string]*selectorGroup{}
	var keys []string
	for _, policy := range policies {
		p := extractGenericPolicy(policy)
		namespaceSelector := resolveNamespaceSelector(p, cfg)
		objectSelector := mergeLabelSelectors(p.GetMatchConstraints().ObjectSelector, cfg.GetWebhook().ObjectSelector)
		// the full digest is the group key: a truncated one could collide and merge two different
		// selectors into a single webhook, applying the wrong filter to some policies
		key := selectorKey(namespaceSelector, objectSelector)
		group, ok := groups[key]
		if !ok {
			group = &selectorGroup{namespaceSelector: namespaceSelector, objectSelector: objectSelector}
			groups[key] = group
			keys = append(keys, key)
		}
		group.policies = append(group.policies, policy)
	}
	slices.Sort(keys)
	result := make([]*selectorGroup, 0, len(keys))
	for _, key := range keys {
		group := groups[key]
		if len(keys) > 1 {
			group.suffix = "-" + key[:8]
		}
		result = append(result, group)
	}
	return result
}

// selectorKey returns a stable identifier for a pair of selectors. It is the full digest so two
// different selectors can never be grouped together, and it is derived from the selectors alone so
// a webhook name does not change when policies are added to or removed from its group. The name
// only carries a prefix of it, which keeps the webhook name well inside the 253 character limit
// the API server enforces no matter how long the policy or namespace names are.
func selectorKey(namespaceSelector, objectSelector *metav1.LabelSelector) string {
	serialized, err := json.Marshal([]*metav1.LabelSelector{namespaceSelector, objectSelector})
	if err != nil {
		serialized = []byte(fmt.Sprintf("%v%v", namespaceSelector, objectSelector))
	}
	sum := sha256.Sum256(serialized)
	return hex.EncodeToString(sum[:])
}

// resolveNamespaceSelector returns the namespace selector for a policy's webhook. A namespaced policy
// only applies to resources in its own namespace, so its selector is pinned to that namespace via the
// kubernetes.io/metadata.name label regardless of any namespaceSelector in its matchConstraints. A
// cluster-scoped policy keeps its configured namespaceSelector.
func resolveNamespaceSelector(p policiesv1beta1.GenericPolicy, cfg config.Configuration) *metav1.LabelSelector {
	if ns := p.GetNamespace(); ns != "" {
		nameSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      "kubernetes.io/metadata.name",
				Operator: metav1.LabelSelectorOpIn,
				Values:   []string{ns},
			}},
		}
		return mergeLabelSelectors(nameSelector, cfg.GetWebhook().NamespaceSelector)
	}
	return mergeLabelSelectors(p.GetMatchConstraints().NamespaceSelector, cfg.GetWebhook().NamespaceSelector)
}

func mergeLabelSelectors(a, b *metav1.LabelSelector) *metav1.LabelSelector {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}

	merged := &metav1.LabelSelector{}

	// copy a
	for k, v := range a.MatchLabels {
		if merged.MatchLabels == nil {
			merged.MatchLabels = map[string]string{}
		}
		merged.MatchLabels[k] = v
	}
	merged.MatchExpressions = append(merged.MatchExpressions, a.MatchExpressions...)

	// copy b
	for k, v := range b.MatchLabels {
		if merged.MatchLabels == nil {
			merged.MatchLabels = map[string]string{}
		}
		merged.MatchLabels[k] = v
	}
	merged.MatchExpressions = append(merged.MatchExpressions, b.MatchExpressions...)

	// nil out empty slices/maps so DeepEqual matches what the API server stores
	if len(merged.MatchLabels) == 0 {
		merged.MatchLabels = nil
	}
	if len(merged.MatchExpressions) == 0 {
		merged.MatchExpressions = nil
	}

	return merged
}

func validConditions(celExpressionCache *expressionCache, conditions []admissionregistrationv1.MatchCondition) []admissionregistrationv1.MatchCondition {
	if celExpressionCache == nil {
		return nil
	}
	valid, err := celExpressionCache.ValidateMatchConditions(conditions)
	if err != nil {
		logger.V(6).Info("skip building the webhook with Kubernetes unknown match conditions", "error", err.ToAggregate().Error())
	}
	if len(valid) == len(conditions) {
		return conditions
	}
	return nil
}

// generatingPolicySpec returns the spec if the policy is a GeneratingPolicy or a
// NamespacedGeneratingPolicy, and nil otherwise.
func generatingPolicySpec(policy engineapi.GenericPolicy) *policiesv1beta1.GeneratingPolicySpec {
	if gpol := policy.AsGeneratingPolicy(); gpol != nil {
		return &gpol.Spec
	}
	if ngpol := policy.AsNamespacedGeneratingPolicy(); ngpol != nil {
		return &ngpol.Spec
	}
	return nil
}

// restrictMatchConditionsToCreate rewrites match conditions so that they only
// filter CREATE admission requests, letting all other operations through to
// Kyverno. This is required for synchronize-enabled generating policies: a
// trigger UPDATE that no longer satisfies the match conditions (or a DELETE of
// such a trigger) must still be observed so the previously generated downstream
// resources can be deleted.
func restrictMatchConditionsToCreate(conditions []admissionregistrationv1.MatchCondition) []admissionregistrationv1.MatchCondition {
	if len(conditions) == 0 {
		return conditions
	}
	wrapped := make([]admissionregistrationv1.MatchCondition, 0, len(conditions))
	for _, condition := range conditions {
		expr := condition.Expression
		if strings.Contains(expr, "//") && !strings.HasSuffix(expr, "\n") {
			expr += "\n"
		}
		wrapped = append(wrapped, admissionregistrationv1.MatchCondition{
			Name:       condition.Name,
			Expression: "request.operation != 'CREATE' || (" + expr + ")",
		})
	}
	return wrapped
}

// maxWebhookNameLength is the longest webhook name the API server accepts: it validates every
// webhook name with IsFullyQualifiedName, a DNS-1123 subdomain.
const maxWebhookNameLength = 253

func generateName(name string, policy policiesv1beta1.GenericPolicy) string {
	full := name + "-" + policy.GetName()
	if ns := policy.GetNamespace(); ns != "" {
		// A namespace is a DNS label and cannot contain ".", so "." separates it from the policy
		// name unambiguously. Joining with "-" made namespace "a" + policy "b-c" and namespace
		// "a-b" + policy "c" produce the same webhook name, which the API server rejects.
		full = name + "-" + ns + "." + policy.GetName()
	}
	if len(full) <= maxWebhookNameLength {
		return full
	}
	// Too long for the API server: truncate and append a hash of the full name, so the result
	// stays unique and deterministic.
	sum := sha256.Sum256([]byte(full))
	suffix := hex.EncodeToString(sum[:])[:16]
	base := strings.TrimRight(full[:maxWebhookNameLength-len(suffix)-1], "-.")
	return base + "-" + suffix
}

// uniqueName returns name, or a deterministic variant of it, that is not in used, and records the
// result. A shortened name is a valid policy name too, so a policy can be named to equal another
// policy's shortened webhook name; the policies are processed in sorted order, so the policy that
// comes second always gets the variant.
func uniqueName(name string, used sets.Set[string]) string {
	candidate := name
	for i := 1; used.Has(candidate); i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", name, i)))
		suffix := hex.EncodeToString(sum[:])[:16]
		stem := name
		if len(stem) > maxWebhookNameLength-len(suffix)-1 {
			stem = stem[:maxWebhookNameLength-len(suffix)-1]
		}
		candidate = strings.TrimRight(stem, "-.") + "-" + suffix
	}
	used.Insert(candidate)
	return candidate
}

// policyMatchConditions assembles a policy's match condition groups within the
// webhook budget. It returns no conditions when they cannot all be published, and
// names the policy so the reconcile error identifies it.
func policyMatchConditions(p policiesv1beta1.GenericPolicy, groups []autogen.MatchConditionGroup, budget int, used sets.Set[string]) ([]admissionregistrationv1.MatchCondition, error) {
	conditions, err := autogen.BuildMatchConditions(groups, budget, used)
	if err != nil {
		return nil, fmt.Errorf("cannot build match conditions for policy %s: %w", policyLabel(p), err)
	}
	return conditions, nil
}

// policyLabel identifies a policy in error messages.
func policyLabel(p policiesv1beta1.GenericPolicy) string {
	if ns := p.GetNamespace(); ns != "" {
		return ns + "/" + p.GetName()
	}
	return p.GetName()
}
