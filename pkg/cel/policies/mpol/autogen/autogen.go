package autogen

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
)

// ExtractionReplacementsRef re-exports autogen.ExtractionReplacementsRef so
// callers of this package (e.g. the engine provider) don't need to import
// pkg/cel/autogen directly just to check it.
const ExtractionReplacementsRef = autogen.ExtractionReplacementsRef

// RewriteExceptions rewrites PolicyException match conditions and validations using the same
// spec field-path replacements applied to the policy spec for the given autogen
// config, delegating to the unified implementation in pkg/cel/autogen.
func RewriteExceptions(exceptions []*policiesv1beta1.PolicyException, config string) ([]*policiesv1beta1.PolicyException, error) {
	return autogen.RewriteExceptions(exceptions, config)
}

func Autogen(policy policiesv1beta1.MutatingPolicyLike) (map[string]policiesv1beta1.MutatingPolicyAutogen, error) {
	if policy == nil {
		return nil, nil
	}

	matchConstraints := policy.GetMatchConstraints()
	if !autogen.CanAutoGen(&matchConstraints) {
		return nil, nil
	}

	actualControllers := autogen.AllConfigs
	if policy.GetSpec().AutogenConfiguration != nil && policy.GetSpec().AutogenConfiguration.PodControllers != nil {
		pc := policy.GetSpec().AutogenConfiguration.PodControllers
		if pc.Enabled != nil && !*pc.Enabled {
			return nil, nil
		}
		if pc.Controllers != nil {
			actualControllers = sets.New(pc.Controllers...)
		}
	}
	return generateRuleForControllers(policy.GetSpec(), actualControllers)
}

func generateRuleForControllers(spec *policiesv1beta1.MutatingPolicySpec, configs sets.Set[string]) (map[string]policiesv1beta1.MutatingPolicyAutogen, error) {
	// The rewrite cannot follow an aliased object to the pod template, so the
	// generated rule would read Pod paths on the workload and fail.
	aliased := readsAliasedObject(spec)
	mapping := map[string][]policiesv1beta1.Target{}
	specs := map[string]*policiesv1beta1.MutatingPolicySpec{}
	for name := range configs {
		config := autogen.ResolveMutatingConfig(name)
		if config == nil {
			continue
		}
		generated := spec.DeepCopy()
		if config.ReplacementsRef != autogen.ExtractionReplacementsRef {
			reason, ok := "the policy reads object through an alias the pod template rewrite cannot follow", !aliased
			if ok {
				reason, ok = convertPodToTemplate(generated, config.ReplacementsRef)
			}
			if !ok {
				// Not every mutation can be rewritten to the pod template
				// safely, and convertPodToTemplate rewrites variables and match
				// conditions in place before it reaches the mutation it cannot
				// convert. A failed conversion is therefore all-or-nothing:
				// discard the partially rewritten copy and fall back to
				// extraction mode, which prevents unrewritten Pod-shaped
				// mutations and match conditions from being emitted against the
				// workload root. mpol/engine skips extraction-mode mutation
				// execution safely, so the target keeps working only for the
				// other rules. That loss of workload coverage is reported here
				// instead of being silent; a no-op mutation never causes it.
				klog.InfoS("mutating autogen: workload target falls back to extraction mode, where the policy's mutations are not applied",
					"controller", name, "reason", reason)
				generated = spec.DeepCopy()
				config = &autogen.Config{Target: config.Target, ReplacementsRef: autogen.ExtractionReplacementsRef}
			}
		}
		mapping[config.ReplacementsRef] = append(mapping[config.ReplacementsRef], config.Target)
		specs[config.ReplacementsRef] = generated
	}
	rules := map[string]policiesv1beta1.MutatingPolicyAutogen{}
	for _, config := range slices.Sorted(maps.Keys(mapping)) {
		targets := mapping[config]
		spec := specs[config]
		operations := spec.MatchConstraints.ResourceRules[0].Operations
		match := autogen.CreateMatchConstraints(targets, operations, spec.MatchConstraints.NamespaceSelector)
		if match == nil {
			// No operations means no generated rule can match, so skip this config.
			continue
		}
		spec.SetMatchConstraints(*match)

		slices.SortFunc(targets, func(a, b policiesv1beta1.Target) int {
			if x := cmp.Compare(a.Group, b.Group); x != 0 {
				return x
			}
			if x := cmp.Compare(a.Version, b.Version); x != 0 {
				return x
			}
			if x := cmp.Compare(a.Resource, b.Resource); x != 0 {
				return x
			}
			if x := cmp.Compare(a.Kind, b.Kind); x != 0 {
				return x
			}
			return 0
		})

		rules[config] = policiesv1beta1.MutatingPolicyAutogen{
			Targets: targets,
			Spec:    spec,
		}
	}
	return rules, nil
}

// readsAliasedObject reports whether an expression of spec reaches object in a way the pod
// template rewrite cannot follow, such as a variable bound to object or cel.bind(p, object, ...).
// A JSON payload has no admission request to extract from, so JSON mode policies keep the rewrite.
func readsAliasedObject(spec *policiesv1beta1.MutatingPolicySpec) bool {
	if spec.EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
		return false
	}
	expressions := make([]string, 0, len(spec.MatchConditions)+len(spec.Variables)+len(spec.Mutations)+len(spec.AuditAnnotations))
	for _, c := range spec.MatchConditions {
		expressions = append(expressions, c.Expression)
	}
	for _, v := range spec.Variables {
		expressions = append(expressions, v.Expression)
	}
	for _, m := range spec.Mutations {
		if m.ApplyConfiguration != nil {
			expressions = append(expressions, m.ApplyConfiguration.Expression)
		}
		if m.JSONPatch != nil {
			expressions = append(expressions, m.JSONPatch.Expression)
		}
	}
	for _, a := range spec.AuditAnnotations {
		expressions = append(expressions, a.ValueExpression)
	}
	return slices.ContainsFunc(expressions, autogen.ReadsAliasedObjectMutating)
}

// convertPodToTemplate rewrites a spec's expressions from their pod-shaped form
// to config's pod template path, reporting false when a mutation cannot be
// converted safely. Match conditions are only rewritten as selectors: they are
// evaluated against the workload itself, not against a mutation object, so there
// is no constructor to wrap. Variables are rewritten per consumer, see
// convertVariables.
//
// A false result is all-or-nothing: the caller discards the spec this function
// rewrote, so a target is either fully converted or falls back to extraction
// mode with its original spec intact. The returned reason explains the
// fallback and is empty on success.
func convertPodToTemplate(spec *policiesv1beta1.MutatingPolicySpec, config string) (string, bool) {
	for i := range spec.MatchConditions {
		if spec.MatchConditions[i].Expression != "" {
			spec.MatchConditions[i].Expression = string(autogen.ApplyMutatingCEL([]byte(spec.MatchConditions[i].Expression), config))
		}
	}
	// Audit annotations are evaluated against the workload too, and only read it.
	for i := range spec.AuditAnnotations {
		if spec.AuditAnnotations[i].ValueExpression != "" {
			spec.AuditAnnotations[i].ValueExpression = string(autogen.ApplyMutatingCEL([]byte(spec.AuditAnnotations[i].ValueExpression), config))
		}
	}

	// A JSONPatch reaches the pod template through its pointers, which
	// ApplyMutatingJSONPatchCEL moves at evaluation time, so its value keeps the
	// constructor types its author wrote. Only a converted ApplyConfiguration
	// mutation is nested under the template.
	var jsonPatchExpressions, templateExpressions []string
	noOps := sets.New[int]()
	for i := range spec.Mutations {
		mutation := &spec.Mutations[i]
		if mutation.JSONPatch != nil {
			if autogen.BindsObjectLocally([]byte(mutation.JSONPatch.Expression)) {
				return fmt.Sprintf("mutation %d binds object or oldObject locally, so its selectors cannot be moved to the pod template", i), false
			}
			jsonPatchExpressions = append(jsonPatchExpressions, mutation.JSONPatch.Expression)
			mutation.JSONPatch.Expression = string(autogen.ApplyMutatingJSONPatchCEL([]byte(mutation.JSONPatch.Expression), config))
			continue
		}
		if mutation.ApplyConfiguration != nil && mutation.ApplyConfiguration.Expression != "" {
			// An empty object applies nothing, so the target's shape cannot
			// change what it means: it needs no rewriting and must not cost the
			// target its built-in rule. Treating it as unconvertible used to
			// demote the whole target to extraction mode, where the engine skips
			// mutations, and a JSONPatch sibling silently stopped applying to
			// the workload.
			if isNoOpApplyConfiguration(mutation.ApplyConfiguration.Expression, spec.Variables) {
				noOps.Insert(i)
				continue
			}
			convertedExpr, ok := convertPodToTemplateExpression(mutation.ApplyConfiguration.Expression, config)
			if !ok {
				return fmt.Sprintf("mutation %d cannot be rewritten to the pod template", i), false
			}
			mutation.ApplyConfiguration.Expression = convertedExpr
			templateExpressions = append(templateExpressions, convertedExpr)
		}
	}

	// A policy has one variable list but two kinds of consumer, and they expect
	// different constructor type names from it: a JSONPatch value is applied as
	// written, while an ApplyConfiguration value is nested under the template and
	// has to name the field paths it reaches there. convertVariables keeps the
	// pod-shaped expression for the JSONPatch and gives the converted mutations a
	// template-qualified copy when a variable has both consumers.
	// A variable a JSONPatch reads is rewritten as a selector like the patch
	// itself, so one that declares object or oldObject as a local has the same
	// problem and keeps the whole target in extraction mode.
	jsonPatchVariables := resolveVariableConsumers(jsonPatchExpressions, spec.Variables, autogen.AnalyzeVariableSelectors)
	for _, variable := range spec.Variables {
		if jsonPatchVariables.Has(variable.Name) && autogen.BindsObjectLocally([]byte(variable.Expression)) {
			return fmt.Sprintf("variable %q read by a JSONPatch binds object or oldObject locally, so its selectors cannot be moved to the pod template", variable.Name), false
		}
	}

	typedSelectors := typedVariableSelectors(spec.Variables)
	renamed, ok := convertVariables(
		spec,
		config,
		jsonPatchVariables,
		// only a read that carries constructor types needs a template-qualified copy
		// shortcut: a variable both sides read as a typed object is still copied and
		// evaluated twice; revisit if that has to hold for side-effecting variables.
		resolveVariableConsumers(templateExpressions, spec.Variables, typedSelectors),
	)
	if !ok {
		return "template-side variables access variables opaquely and cannot be rewritten to template-qualified copies", false
	}
	if len(renamed) > 0 {
		for i := range spec.Mutations {
			mutation := &spec.Mutations[i]
			if mutation.ApplyConfiguration != nil && mutation.ApplyConfiguration.Expression != "" {
				if noOps.Has(i) {
					continue
				}
				if _, opaque := autogen.AnalyzeVariableSelectors([]byte(mutation.ApplyConfiguration.Expression)); opaque {
					return fmt.Sprintf("mutation %d accesses variables opaquely and cannot be rewritten to template-qualified copies", i), false
				}
				mutation.ApplyConfiguration.Expression = string(autogen.RewriteVariableSelectors([]byte(mutation.ApplyConfiguration.Expression), renamed))
			}
		}
	}
	return "", true
}

// convertVariables rewrites spec.Variables for the workload target and returns
// the duplicated variables, mapping the name a JSONPatch keeps to the
// template-qualified copy the converted ApplyConfiguration mutations read.
//
// Selector rewrites apply to every variable: a variable is evaluated against the
// workload, so a pod field path in it has to move to the pod template.
// Constructor type names differ per consumer. An ApplyConfiguration value is
// placed under spec.template by the conversion, so every constructor in it -
// including one a variable supplies - must name its path below the wrapper,
// which is why the template-qualified form stays the default. A JSONPatch value
// is applied to the workload as written and keeps the types the author wrote, so
// a variable a JSONPatch reads keeps its pod-shaped type names. A variable read
// by both cannot satisfy both with one expression: the original stays available
// to the JSONPatch and the copy is read by the converted mutations.
func convertVariables(spec *policiesv1beta1.MutatingPolicySpec, config string, podTyped, templateTyped sets.Set[string]) (map[string]string, bool) {
	if len(spec.Variables) == 0 {
		return nil, true
	}

	taken := sets.New[string]()
	declared := sets.New[string]()
	for _, variable := range spec.Variables {
		taken.Insert(variable.Name)
		declared.Insert(variable.Name)
	}

	podShaped := make([]string, len(spec.Variables))
	templateShaped := make([]string, len(spec.Variables))
	deps := make([]sets.Set[string], len(spec.Variables))
	split := sets.New[string]()

	typedSelectors := typedVariableSelectors(spec.Variables)
	for i, variable := range spec.Variables {
		podShaped[i] = string(autogen.ApplyMutatingSelectorCEL([]byte(variable.Expression), config))
		templateShaped[i] = string(autogen.QualifyMutatingMetadataType(autogen.ApplyMutatingCEL([]byte(variable.Expression), config), config))

		varDeps := sets.New[string]()
		typedReads, _ := typedSelectors([]byte(variable.Expression))
		for _, name := range typedReads {
			if declared.Has(name) {
				varDeps.Insert(name)
			}
		}
		deps[i] = varDeps

		if podTyped.Has(variable.Name) && templateTyped.Has(variable.Name) && podShaped[i] != templateShaped[i] {
			split.Insert(variable.Name)
		}
	}

	// Propagate splitting through shared dependants: if a shared variable reads
	// another variable that has been split, its pod-shaped consumers must keep
	// reading the original chain while its template-qualified consumers must
	// read the qualified chain.
	for changed := true; changed; {
		changed = false
		for i, variable := range spec.Variables {
			if split.Has(variable.Name) || !podTyped.Has(variable.Name) || !templateTyped.Has(variable.Name) {
				continue
			}
			for dep := range deps[i] {
				if split.Has(dep) {
					split.Insert(variable.Name)
					changed = true
					break
				}
			}
		}
	}

	if split.Len() == 0 {
		for i := range spec.Variables {
			if !podTyped.Has(spec.Variables[i].Name) {
				spec.Variables[i].Expression = templateShaped[i]
			} else {
				spec.Variables[i].Expression = podShaped[i]
			}
		}
		return nil, true
	}

	renamed := map[string]string{}
	for _, variable := range spec.Variables {
		if split.Has(variable.Name) {
			name := qualifiedVariableName(variable.Name, taken)
			taken.Insert(name)
			renamed[variable.Name] = name
		}
	}

	// Emit variables in declaration order, inserting each qualified copy
	// immediately after its original declaration so every rewritten dependant
	// references an already-declared variable during sequential compilation.
	result := make([]admissionregistrationv1.Variable, 0, len(spec.Variables)+len(renamed))
	for i, variable := range spec.Variables {
		if copyName, duplicated := renamed[variable.Name]; duplicated {
			if _, opaque := autogen.AnalyzeVariableSelectors([]byte(templateShaped[i])); opaque {
				return nil, false
			}
			result = append(result,
				admissionregistrationv1.Variable{
					Name:       variable.Name,
					Expression: podShaped[i],
				},
				admissionregistrationv1.Variable{
					Name:       copyName,
					Expression: string(autogen.RewriteVariableSelectors([]byte(templateShaped[i]), renamed)),
				},
			)
			continue
		}

		expr := podShaped[i]
		if !podTyped.Has(variable.Name) {
			expr = templateShaped[i]
		}
		if templateTyped.Has(variable.Name) {
			if _, opaque := autogen.AnalyzeVariableSelectors([]byte(expr)); opaque {
				return nil, false
			}
			expr = string(autogen.RewriteVariableSelectors([]byte(expr), renamed))
		}
		result = append(result, admissionregistrationv1.Variable{
			Name:       variable.Name,
			Expression: expr,
		})
	}
	spec.Variables = result
	return renamed, true
}

// typedVariableSelectors returns autogen.TypedVariableSelectors bound to the
// definitions of variables as written.
func typedVariableSelectors(variables []admissionregistrationv1.Variable) func([]byte) ([]string, bool) {
	definitions := map[string]string{}
	for _, variable := range variables {
		definitions[variable.Name] = variable.Expression
	}
	return func(data []byte) ([]string, bool) {
		return autogen.TypedVariableSelectors(data, definitions)
	}
}

// qualifiedVariableName returns a name for the template-qualified copy of
// variable that no other variable already uses.
func qualifiedVariableName(variable string, taken sets.Set[string]) string {
	name := variable + "__template"
	for taken.Has(name) {
		name += "_"
	}
	return name
}

// resolveVariableConsumers returns the variables that expressions read, directly
// or through the variables they reference: a consumer sees the values of the
// whole chain, so every variable in it is exposed to the same type checks.
// When any expression accesses the policy-level `variables` namespace in an
// indirect or opaque way whose field names cannot be resolved statically, all
// declared variables are conservatively marked as consumed.
func resolveVariableConsumers(expressions []string, variables []admissionregistrationv1.Variable, selectors func([]byte) ([]string, bool)) sets.Set[string] {
	declared := sets.New[string]()
	expressionsByName := map[string]string{}
	for _, variable := range variables {
		declared.Insert(variable.Name)
		expressionsByName[variable.Name] = variable.Expression
	}
	consumed := sets.New[string]()
	var pending []string
	opaque := false
	collect := func(expression string) {
		names, exprOpaque := selectors([]byte(expression))
		if exprOpaque {
			opaque = true
		}
		for _, name := range names {
			if declared.Has(name) && !consumed.Has(name) {
				consumed.Insert(name)
				pending = append(pending, name)
			}
		}
	}
	for _, expression := range expressions {
		collect(expression)
	}
	for len(pending) > 0 && !opaque {
		name := pending[0]
		pending = pending[1:]
		collect(expressionsByName[name])
	}
	if opaque {
		return declared.Clone()
	}
	return consumed
}

// convertPodToTemplateExpression converts pod mutation expressions to template
// expressions, reporting false when the expression's shape cannot be rewritten
// to the template without guessing. Semantically empty constructors such as
// Object{} and (Object{}), or a variable holding one, never reach it:
// convertPodToTemplate recognises them as no-ops first, since they apply nothing
// and need no rewriting.
//
// Supported shapes are the ones whose result is a pod object constructor: a
// bare Object{...} (optionally followed by comments), and a top-level
// conditional (a ? b : c) whose branches are themselves supported, which is
// rewritten branch by branch. Any other expression - a call, a selector, a
// variable reference - reports false, and the caller keeps that target in
// extraction mode rather than splicing a wrapper into an expression it does not
// understand.
func convertPodToTemplateExpression(expression string, config string) (string, bool) {
	converted := string(autogen.ApplyMutatingCEL([]byte(expression), config))
	return wrapPodTemplateExpression(converted, config)
}

// isNoOpApplyConfiguration reports whether expression applies nothing: it is an
// empty object constructor, or a read of a variable that is itself a no-op. A
// variable only sees the ones declared before it, which also bounds the lookup.
func isNoOpApplyConfiguration(expression string, variables []admissionregistrationv1.Variable) bool {
	if isNoOpPodObject(expression) {
		return true
	}
	name, ok := autogen.ReferencedVariable([]byte(expression))
	if !ok {
		return false
	}
	i := slices.IndexFunc(variables, func(v admissionregistrationv1.Variable) bool { return v.Name == name })
	return i >= 0 && isNoOpApplyConfiguration(variables[i].Expression, variables[:i])
}

// isNoOpPodObject reports whether expression builds an empty object, which
// applies nothing to any target. Redundant parentheses and CEL trivia - leading,
// trailing and inside the body - are allowed, so Object{}, Object { },
// (Object{}), // nothing to patch followed by Object{} and (Object{}) with a
// trailing comment are all no-ops, while an Object with any field is not.
func isNoOpPodObject(expression string) bool {
	trimmed, ok := trimLeftCELTrivia(expression)
	if !ok {
		return false
	}
	for strings.HasPrefix(trimmed, "(") {
		end, ok := matchClosingDelimiter(trimmed, 0)
		// The redundant parentheses have to enclose the whole expression;
		// trivia after them, such as a trailing comment, does not change that.
		if !ok || !isCommentOrWhitespace(trimmed[end+1:]) {
			return false
		}
		if trimmed, ok = trimLeftCELTrivia(trimmed[1:end]); !ok {
			return false
		}
	}
	rest, ok := cutObjectType(trimmed)
	if !ok {
		return false
	}
	if rest, ok = trimLeftCELTrivia(rest); !ok {
		return false
	}
	content, ok := strings.CutPrefix(rest, "{")
	if !ok {
		return false
	}
	end, ok := autogen.ScanBalancedBraces(content)
	if !ok {
		return false
	}
	return isCommentOrWhitespace(content[:end]) && isCommentOrWhitespace(content[end+1:])
}

// matchClosingDelimiter returns the index of the bracket closing the one at
// open, skipping CEL string literals and comments and counting every bracket
// kind, so a bracket inside a constructor body cannot close the outer one early.
func matchClosingDelimiter(expression string, open int) (int, bool) {
	depth := 0
	for i := open; i < len(expression); {
		if next, ok := skipCELLiteral(expression, i); ok {
			i = next
			continue
		}
		if strings.HasPrefix(expression[i:], "//") {
			newline := strings.IndexByte(expression[i:], '\n')
			if newline < 0 {
				return 0, false
			}
			i += newline + 1
			continue
		}
		if strings.HasPrefix(expression[i:], "/*") {
			end := strings.Index(expression[i:], "*/")
			if end < 0 {
				return 0, false
			}
			i += end + 2
			continue
		}
		switch expression[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
		i++
	}
	return 0, false
}

// wrapPodTemplateExpression wraps every supported branch of expression in the
// pod template constructors for config.
func wrapPodTemplateExpression(expression string, config string) (string, bool) {
	if wrapped, ok := wrapPodObjectConstructor(expression, config); ok {
		return wrapped, true
	}
	if condition, whenTrue, whenFalse, ok := splitTopLevelConditional(expression); ok {
		wrappedTrue, okTrue := wrapPodTemplateExpression(whenTrue, config)
		wrappedFalse, okFalse := wrapPodTemplateExpression(whenFalse, config)
		if okTrue && okFalse {
			return condition + "?" + wrappedTrue + ":" + wrappedFalse, true
		}
	}
	return expression, false
}

// wrapPodObjectConstructor wraps a whole Object{...} constructor, tolerating
// trivia (whitespace and comments) between the type name and its brace
// (e.g. "Object {") and around the constructor, including a leading comment
// that documents the mutation and a trailing one. The constructor's metadata
// type names are qualified for the template at the same time.
func wrapPodObjectConstructor(expression string, config string) (string, bool) {
	// Leading trivia stays in front of the wrapper so a comment above the
	// constructor is kept where the author wrote it.
	code, ok := trimLeftCELTrivia(expression)
	if !ok {
		return "", false
	}
	leading := expression[:len(expression)-len(code)]

	rest, ok := cutObjectType(code)
	if !ok {
		return "", false
	}
	if rest, ok = trimLeftCELTrivia(rest); !ok {
		return "", false
	}
	content, ok := strings.CutPrefix(rest, "{")
	if !ok {
		return "", false
	}
	endIndex, ok := autogen.ScanBalancedBraces(content)
	if !ok {
		return "", false
	}
	// Anything after the constructor must be trivia: a larger expression
	// (a concatenation, a method call, a further selector) is not a shape this
	// conversion knows how to rewrite.
	remaining := content[endIndex+1:]
	if !isCommentOrWhitespace(remaining) {
		return "", false
	}

	innerContent := string(autogen.QualifyMutatingMetadataType([]byte(content[:endIndex]), config))
	wrapper, closingBraces := podTemplateWrapper(config)
	return leading + wrapper + innerContent + closingBraces + remaining, true
}

// cutObjectType strips the leading Object type name, which may be root-qualified
// as in ".Object{...}".
func cutObjectType(code string) (string, bool) {
	if rest, ok := strings.CutPrefix(code, "."); ok {
		if code, ok = trimLeftCELTrivia(rest); !ok {
			return "", false
		}
	}
	return strings.CutPrefix(code, "Object")
}

// podTemplateWrapper returns the constructor prefix and closing braces that nest
// a pod object under config's pod template.
func podTemplateWrapper(config string) (string, string) {
	if config == autogen.AutogenCronjobs {
		return "Object{spec: Object.spec{jobTemplate: Object.spec.jobTemplate{spec: Object.spec.jobTemplate.spec{template: Object.spec.jobTemplate.spec.template{", "}}}}}"
	}
	return "Object{spec: Object.spec{template: Object.spec.template{", "}}}"
}

// isCommentOrWhitespace reports whether s contains only CEL comments and
// whitespace.
func isCommentOrWhitespace(s string) bool {
	rest, ok := trimLeftCELTrivia(s)
	return ok && rest == ""
}

// trimLeftCELTrivia removes the leading CEL trivia - whitespace and comments -
// from s and reports false when a block comment is not terminated. Comments are
// trivia to the CEL parser, so an expression's meaning does not depend on them,
// and a no-op constructor stays a no-op when it is commented.
func trimLeftCELTrivia(s string) (string, bool) {
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		switch {
		case s == "":
			return "", true
		case strings.HasPrefix(s, "//"):
			newline := strings.IndexByte(s, '\n')
			if newline < 0 {
				return "", true
			}
			s = s[newline+1:]
		case strings.HasPrefix(s, "/*"):
			end := strings.Index(s, "*/")
			if end < 0 {
				return "", false
			}
			s = s[end+2:]
		default:
			return s, true
		}
	}
}

// splitTopLevelConditional splits a top-level CEL conditional (a ? b : c) into
// its condition and two branches. It reports false when expression is not such a
// conditional. Optional selectors (.?field) and the colon of a map literal are
// not mistaken for a ternary: '?' only counts at brace, bracket and parenthesis
// depth zero and when it does not follow a dot, and a ':' only splits when it
// closes the outermost '?'.
func splitTopLevelConditional(expression string) (string, string, string, bool) {
	depth := 0
	var questions []int
	for i := 0; i < len(expression); {
		if next, ok := skipCELLiteral(expression, i); ok {
			i = next
			continue
		}
		if strings.HasPrefix(expression[i:], "//") {
			newline := strings.IndexByte(expression[i:], '\n')
			if newline < 0 {
				return "", "", "", false
			}
			i += newline + 1
			continue
		}
		if strings.HasPrefix(expression[i:], "/*") {
			end := strings.Index(expression[i:], "*/")
			if end < 0 {
				return "", "", "", false
			}
			i += end + 2
			continue
		}
		switch expression[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '?':
			if depth == 0 && !followsDot(expression, i) {
				questions = append(questions, i)
			}
		case ':':
			if depth == 0 && len(questions) > 0 {
				open := questions[len(questions)-1]
				questions = questions[:len(questions)-1]
				if len(questions) == 0 {
					return expression[:open], expression[open+1 : i], expression[i+1:], true
				}
			}
		}
		i++
	}
	return "", "", "", false
}

// skipCELLiteral returns the index just past the CEL string literal starting at
// i, and false when no literal starts there. It follows the same literal rules
// as autogen.ScanBalancedBraces: raw (r/R) prefixes, triple-quoted and backtick
// strings, and backslash escapes in the interpreted forms. Without this, a quote
// inside a literal such as ”'it's”' would be read as the end of the string and
// the conditional's real delimiters would be missed.
func skipCELLiteral(s string, i int) (int, bool) {
	type literal struct {
		open  string
		close string
		raw   bool
	}
	candidates := []literal{
		{open: `r'''`, close: `'''`, raw: true},
		{open: `R'''`, close: `'''`, raw: true},
		{open: `r"""`, close: `"""`, raw: true},
		{open: `R"""`, close: `"""`, raw: true},
		{open: `'''`, close: `'''`},
		{open: `"""`, close: `"""`},
		{open: `r'`, close: `'`, raw: true},
		{open: `R'`, close: `'`, raw: true},
		{open: `r"`, close: `"`, raw: true},
		{open: `R"`, close: `"`, raw: true},
		{open: `'`, close: `'`},
		{open: `"`, close: `"`},
		{open: "`", close: "`", raw: true},
	}
	for _, candidate := range candidates {
		if !strings.HasPrefix(s[i:], candidate.open) {
			continue
		}
		// A raw prefix only starts a literal at a token boundary, so an
		// identifier ending in 'r' is not one.
		if candidate.open[0] == 'r' || candidate.open[0] == 'R' {
			if i > 0 && isIdentifierByte(s[i-1]) {
				continue
			}
		}
		escaped := false
		for j := i + len(candidate.open); j < len(s); j++ {
			if !candidate.raw && escaped {
				escaped = false
				continue
			}
			if strings.HasPrefix(s[j:], candidate.close) {
				return j + len(candidate.close), true
			}
			if !candidate.raw && s[j] == '\\' {
				escaped = true
			}
		}
		return 0, false
	}
	return 0, false
}

// isIdentifierByte reports whether b can be part of a CEL identifier segment.
func isIdentifierByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// followsDot reports whether the character before i, ignoring whitespace, is a
// dot, which makes a '?' an optional-traversal marker rather than a ternary.
func followsDot(s string, i int) bool {
	for j := i - 1; j >= 0; j-- {
		switch s[j] {
		case ' ', '\t', '\r', '\n':
			continue
		case '.':
			return true
		default:
			return false
		}
	}
	return false
}
