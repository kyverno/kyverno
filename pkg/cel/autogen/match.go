package autogen

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
)

func CreateMatchConstraints(targets []policiesv1beta1.Target, operations []admissionregistrationv1.OperationType, namespaceSelector *metav1.LabelSelector) *admissionregistrationv1.MatchResources {
	if len(targets) == 0 {
		return nil
	}
	if len(operations) == 0 {
		return nil
	}
	rulesMap := map[schema.GroupVersion]sets.Set[string]{}
	for _, target := range targets {
		gv := schema.GroupVersion{Group: target.Group, Version: target.Version}
		resources := rulesMap[gv]
		if resources == nil {
			resources = sets.New[string]()
		}
		resources.Insert(target.Resource)
		rulesMap[gv] = resources
	}
	rules := make([]admissionregistrationv1.NamedRuleWithOperations, 0, len(rulesMap))
	compareGroupVersion := func(gv1 schema.GroupVersion, gv2 schema.GroupVersion) int {
		if x := cmp.Compare(gv1.Group, gv2.Group); x != 0 {
			return x
		}
		if x := cmp.Compare(gv1.Version, gv2.Version); x != 0 {
			return x
		}
		return 0
	}
	for _, gv := range slices.SortedFunc(maps.Keys(rulesMap), compareGroupVersion) {
		resources := rulesMap[gv]
		rules = append(rules, admissionregistrationv1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{gv.Group},
					APIVersions: []string{gv.Version},
					Resources:   sets.List(resources),
				},
				Operations: operations,
			},
		})
	}
	var selector *metav1.LabelSelector
	if namespaceSelector != nil {
		selector = namespaceSelector.DeepCopy()
	}
	return &admissionregistrationv1.MatchResources{
		ResourceRules:     rules,
		NamespaceSelector: selector,
	}
}

func CreateMatchConditions(config string, targets []policiesv1beta1.Target, conditions []admissionregistrationv1.MatchCondition, used ...sets.Set[string]) []admissionregistrationv1.MatchCondition {
	if len(targets) == 0 {
		return nil
	}
	if len(conditions) == 0 {
		return conditions
	}
	// Extraction targets' Spec (and therefore its MatchConditions) is never
	// rewritten - it's still written against a Pod (see
	// ExtractionReplacementsRef). Wrapping it here would make it an
	// API-server-level matchCondition evaluated against the raw parent
	// object (e.g. a JobSet), before Kyverno's webhook - and before
	// extraction ever runs - so it would almost always spuriously fail and
	// silently prevent the webhook from being invoked at all. The
	// corresponding ResourceRules (added independently by the caller) already
	// scope the webhook to the right GVR/operations; the policy's own
	// MatchConditions are correctly re-evaluated inside the engine, once per
	// synthesized Pod, after extraction.
	if config == ExtractionReplacementsRef {
		return nil
	}
	guard := targetGuard(targets)
	prefix := matchConditionPrefix(config)
	usedNames := usedConditionNames(used)
	matchConditions := make([]admissionregistrationv1.MatchCondition, 0, len(conditions))
	for _, m := range conditions {
		name := formatMatchConditionName(prefix, m.Name, usedNames)
		usedNames.Insert(name)
		matchConditions = append(matchConditions, admissionregistrationv1.MatchCondition{
			Name:       name,
			Expression: guardedExpression(guard, m.Expression),
		})
	}
	return matchConditions
}

// MatchConditionGroup is the set of match conditions generated for one target
// set. Unguarded marks the policy's own conditions: they are not tied to a target
// and apply to every request the webhook receives. A group with neither Targets
// nor Unguarded generates nothing, which is the same skip CreateMatchConditions
// applies to a group without targets. Config identifies an auto-generated target
// set (for example "defaults"); the empty config is the policy's own target set.
type MatchConditionGroup struct {
	Unguarded  bool
	Config     string
	Targets    []policiesv1beta1.Target
	Conditions []admissionregistrationv1.MatchCondition
}

// BuildMatchConditions assembles the match conditions of all groups, keeping one
// guarded condition per policy condition while they fit in budget. When they do
// not, each group with more than one condition is folded into a single condition:
//
//	guarded:   !(<target>) || ((e1) && (e2) && ...)
//	unguarded: (e1) && (e2) && ...
//
// The fold is the same conjunction: match conditions are conjunctive, so folding
// them keeps the same predicate while sparing the webhook some of its limited
// match condition slots. A folded expression may short circuit inside CEL, which a
// conjunction allows; it cannot make the webhook match where the separate
// conditions would not. A group that cannot be folded (its combined expression is
// not valid CEL or exceeds the Kubernetes code point limit) keeps its separate
// conditions. Exceeding the budget after that is an error: callers must not publish
// a webhook that silently lost part of its filtering.
func BuildMatchConditions(groups []MatchConditionGroup, budget int, used ...sets.Set[string]) ([]admissionregistrationv1.MatchCondition, error) {
	prepared := make([]preparedMatchConditionGroup, 0, len(groups))
	count := 0
	for _, group := range groups {
		// Extraction targets' conditions are never rewritten, see CreateMatchConditions.
		if len(group.Conditions) == 0 || group.Config == ExtractionReplacementsRef {
			continue
		}
		if !group.Unguarded && len(group.Targets) == 0 {
			continue
		}
		prefix := ""
		if !group.Unguarded {
			prefix = matchConditionPrefix(group.Config)
		}
		prepared = append(prepared, preparedMatchConditionGroup{
			config:     group.Config,
			prefix:     prefix,
			guard:      targetGuard(group.Targets),
			conditions: group.Conditions,
		})
		count += len(group.Conditions)
	}
	usedNames := usedConditionNames(used)
	if count == 0 {
		return nil, nil
	}
	if count <= budget {
		return separateMatchConditions(prepared, usedNames), nil
	}
	var (
		matchConditions []admissionregistrationv1.MatchCondition
		uncombinable    []string
	)
	for _, group := range prepared {
		if len(group.conditions) > 1 {
			expression, err := combinedMatchConditionExpression(group.guard, group.conditions)
			if err == nil {
				name := formatMatchConditionName(group.prefix, "combined", usedNames)
				usedNames.Insert(name)
				matchConditions = append(matchConditions, admissionregistrationv1.MatchCondition{Name: name, Expression: expression})
				continue
			}
			uncombinable = append(uncombinable, fmt.Sprintf("%s: %v", matchConditionGroupLabel(group.config), err))
		}
		matchConditions = append(matchConditions, separateMatchConditions([]preparedMatchConditionGroup{group}, usedNames)...)
	}
	if len(matchConditions) > budget {
		msg := fmt.Sprintf("generated %d match conditions but the webhook budget is %d", len(matchConditions), budget)
		if len(uncombinable) > 0 {
			msg += "; not combinable: " + strings.Join(uncombinable, "; ")
		}
		return nil, errors.New(msg)
	}
	return matchConditions, nil
}

// preparedMatchConditionGroup is a group with its target guard resolved, so the
// separate and the combined forms agree on what the guard is.
type preparedMatchConditionGroup struct {
	config     string
	prefix     string
	guard      string
	conditions []admissionregistrationv1.MatchCondition
}

// separateMatchConditions emits one condition per policy condition. Guarded
// groups keep their auto-generated names; the policy's own conditions are
// emitted exactly as the policy defines them, as they always were.
func separateMatchConditions(groups []preparedMatchConditionGroup, used sets.Set[string]) []admissionregistrationv1.MatchCondition {
	var matchConditions []admissionregistrationv1.MatchCondition
	for _, group := range groups {
		for _, condition := range group.conditions {
			name, expression := condition.Name, condition.Expression
			if group.guard != "" {
				name = formatMatchConditionName(group.prefix, name, used)
				expression = guardedExpression(group.guard, expression)
			}
			used.Insert(name)
			matchConditions = append(matchConditions, admissionregistrationv1.MatchCondition{Name: name, Expression: expression})
		}
	}
	return matchConditions
}

// combinedMatchConditionExpression folds a group's conditions into the same
// conjunction as a single CEL expression, or reports why it cannot be done.
func combinedMatchConditionExpression(guard string, conditions []admissionregistrationv1.MatchCondition) (string, error) {
	expressions := make([]string, len(conditions))
	for i, condition := range conditions {
		expressions[i] = "(" + safeMatchConditionExpression(condition.Expression) + ")"
	}
	expression := strings.Join(expressions, " && ")
	if guard != "" {
		expression = fmt.Sprintf(`!(%s) || (%s)`, guard, expression)
	}
	if n := utf8.RuneCountInString(expression); n > maxMatchConditionExpressionCodePoints {
		return "", fmt.Errorf("combined expression is %d code points, over the Kubernetes CEL limit of %d", n, maxMatchConditionExpressionCodePoints)
	}
	// The API server compiles the published expression with its own CEL
	// environment; a combination it rejects must not be published.
	if errs := compiler.CompileMatchConditionsWithKubernetesEnv([]admissionregistrationv1.MatchCondition{{Name: "combined", Expression: expression}}, nil); len(errs) > 0 {
		return "", fmt.Errorf("combined expression is not valid CEL: %v", errs.ToAggregate())
	}
	return expression, nil
}

// safeMatchConditionExpression terminates a trailing single-line comment so the
// expression can be wrapped in parentheses without swallowing the closing one.
func safeMatchConditionExpression(expression string) string {
	if strings.Contains(expression, "//") && !strings.HasSuffix(expression, "\n") {
		return expression + "\n"
	}
	return expression
}

func guardedExpression(guard, expression string) string {
	return fmt.Sprintf(`!(%s) || (%s)`, guard, safeMatchConditionExpression(expression))
}

// targetGuard returns the CEL expression that is true when the request targets
// one of the given targets.
func targetGuard(targets []policiesv1beta1.Target) string {
	preconditions := sets.New[string]()
	for _, target := range targets {
		preconditions = preconditions.Insert(apiVersionPrecondition(target))
	}
	return strings.Join(sets.List(preconditions), " || ")
}

// apiVersionPrecondition builds the CEL expression that scopes a match
// condition to target's GroupVersion and Kind. A "*" version means every
// version in the group, so it must not be compared literally: no admitted
// object carries an apiVersion such as "apps/*", and the resulting condition
// could never match.
func apiVersionPrecondition(target policiesv1beta1.Target) string {
	var versionMatch string
	switch {
	case target.Version != "*":
		apiVersion := target.Group
		if apiVersion != "" {
			apiVersion += "/"
		}
		apiVersion += target.Version
		versionMatch = fmt.Sprintf(`object.apiVersion == '%s'`, apiVersion)
	case target.Group == "":
		// The core group has no prefix, so its apiVersion has no slash.
		versionMatch = `!object.apiVersion.contains('/')`
	default:
		versionMatch = fmt.Sprintf(`object.apiVersion.startsWith('%s/')`, target.Group)
	}
	return fmt.Sprintf(`(%s && object.kind =='%s')`, versionMatch, target.Kind)
}

func matchConditionPrefix(config string) string {
	if config == "" {
		return "autogen"
	}
	return "autogen-" + config
}

// matchConditionGroupLabel names a group in errors.
func matchConditionGroupLabel(config string) string {
	if config == "" {
		return "policy match conditions"
	}
	return fmt.Sprintf("auto-generated config %q", config)
}

func usedConditionNames(used []sets.Set[string]) sets.Set[string] {
	if len(used) > 0 && used[0] != nil {
		return used[0]
	}
	return sets.New[string]()
}

const (
	maxMatchConditionNameLength = 63
	// maxMatchConditionExpressionCodePoints is the Kubernetes limit on the size
	// of a single CEL expression, in code points.
	maxMatchConditionExpressionCodePoints = 100000
)

func formatMatchConditionName(prefix, name string, used sets.Set[string]) string {
	fullName := name
	if prefix != "" {
		fullName = fmt.Sprintf(`%s-%s`, prefix, name)
	}
	if len(fullName) <= maxMatchConditionNameLength && (used == nil || !used.Has(fullName)) {
		return fullName
	}

	maxBaseLen := maxMatchConditionNameLength - 8 - 1 // 54

	for counter := 0; ; counter++ {
		var hash string
		if counter == 0 {
			hash = fmt.Sprintf("%x", sha256.Sum256([]byte(fullName)))[:8]
		} else {
			hash = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s#%d", fullName, counter))))[:8]
		}

		base := fullName
		if len(base) > maxBaseLen {
			base = base[:maxBaseLen]
		}
		trimmed := strings.TrimRight(base, "-_./")
		cand := fmt.Sprintf(`%s-%s`, trimmed, hash)
		if used == nil || !used.Has(cand) {
			return cand
		}
	}
}
