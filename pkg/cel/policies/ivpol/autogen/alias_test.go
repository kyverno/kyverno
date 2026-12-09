package autogen

import (
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func podMatchConstraints() *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
		},
	}}}
}

func TestAutogenAliasedObjectUsesExtractionForEveryExpressionField(t *testing.T) {
	t.Parallel()
	const alias = "cel.bind(p, object, p.spec.hostNetwork)"
	const list = "cel.bind(p, object, p.spec.containers.map(c, c.image))"
	specs := map[string]policiesv1beta1.ImageValidatingPolicySpec{
		"matchConditions":      {MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "a", Expression: alias}}},
		"variables":            {Variables: []admissionregistrationv1.Variable{{Name: "pod", Expression: "object"}}},
		"validations":          {Validations: []admissionregistrationv1.Validation{{Expression: alias}}},
		"messageExpression":    {Validations: []admissionregistrationv1.Validation{{Expression: "true", MessageExpression: alias}}},
		"auditAnnotations":     {AuditAnnotations: []admissionregistrationv1.AuditAnnotation{{Key: "a", ValueExpression: alias}}},
		"matchImageReferences": {MatchImageReferences: []policiesv1beta1.MatchImageReference{{Expression: alias}}},
		"imageExtractors":      {ImageExtractors: []policiesv1beta1.ImageExtractor{{Name: "a", Expression: list}}},
		"cosignKey":            {Attestors: []policiesv1beta1.Attestor{{Name: "a", Cosign: &policiesv1beta1.Cosign{Key: &policiesv1beta1.Key{Expression: alias}}}}},
		"notaryCerts":          {Attestors: []policiesv1beta1.Attestor{{Name: "a", Notary: &policiesv1beta1.Notary{Certs: &policiesv1beta1.StringOrExpression{Expression: alias}}}}},
		"notaryTSACerts":       {Attestors: []policiesv1beta1.Attestor{{Name: "a", Notary: &policiesv1beta1.Notary{TSACerts: &policiesv1beta1.StringOrExpression{Expression: alias}}}}},
		"keylessSubject":       {Attestors: []policiesv1beta1.Attestor{{Name: "a", Cosign: &policiesv1beta1.Cosign{Keyless: &policiesv1beta1.Keyless{Identities: []policiesv1beta1.Identity{{SubjectExpression: alias}}}}}}},
		"certificate":          {Attestors: []policiesv1beta1.Attestor{{Name: "a", Cosign: &policiesv1beta1.Cosign{Certificate: &policiesv1beta1.Certificate{Certificate: &policiesv1beta1.StringOrExpression{Expression: alias}}}}}},
		"certificateChain":     {Attestors: []policiesv1beta1.Attestor{{Name: "a", Cosign: &policiesv1beta1.Cosign{Certificate: &policiesv1beta1.Certificate{CertificateChain: &policiesv1beta1.StringOrExpression{Expression: alias}}}}}},
		"trustedRoot":          {Attestors: []policiesv1beta1.Attestor{{Name: "a", Cosign: &policiesv1beta1.Cosign{TrustedRoot: &policiesv1beta1.StringOrExpression{Expression: alias}}}}},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spec.MatchConstraints = podMatchConstraints()
			rules, err := autogenIvPols(spec, sets.New("deployments", "cronjobs"))
			require.NoError(t, err)
			require.Len(t, rules, 1)
			rule := rules[ExtractionReplacementsRef]
			require.Len(t, rule.Targets, 2)
			// the expressions are evaluated against the extracted pod, so they stay as written
			assert.Equal(t, spec.MatchConditions, rule.Spec.MatchConditions)
			assert.Equal(t, spec.Variables, rule.Spec.Variables)
			assert.Equal(t, spec.Validations, rule.Spec.Validations)
			assert.Equal(t, spec.AuditAnnotations, rule.Spec.AuditAnnotations)
			assert.Equal(t, spec.MatchImageReferences, rule.Spec.MatchImageReferences)
			assert.Equal(t, spec.ImageExtractors, rule.Spec.ImageExtractors)
			assert.Equal(t, spec.Attestors, rule.Spec.Attestors)
		})
	}
}

// A JSON payload is evaluated by the generated rule as is, so a JSON mode policy keeps the rewrite
// for the reads it can follow.
func TestAutogenAliasedObjectKeepsRewriteInJSONMode(t *testing.T) {
	t.Parallel()
	spec := policiesv1beta1.ImageValidatingPolicySpec{
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: policieskyvernoio.EvaluationModeJSON},
		MatchConstraints:        podMatchConstraints(),
		Validations: []admissionregistrationv1.Validation{{
			Expression:        "!object.spec.hostNetwork",
			MessageExpression: "cel.bind(p, object, string(p.spec.hostNetwork))",
		}},
	}
	rules, err := autogenIvPols(spec, sets.New("deployments"))
	require.NoError(t, err)
	require.Contains(t, rules, "defaults")
	assert.Equal(t, "!object.spec.template.spec.hostNetwork", rules["defaults"].Spec.Validations[0].Expression)
}

// Direct field reads keep the rewritten rules.
func TestAutogenDirectObjectReadsKeepRewrite(t *testing.T) {
	t.Parallel()
	spec := policiesv1beta1.ImageValidatingPolicySpec{
		MatchConstraints: podMatchConstraints(),
		Validations:      []admissionregistrationv1.Validation{{Expression: "!object.spec.hostNetwork"}},
	}
	assert.False(t, Aliased(spec))
	rules, err := autogenIvPols(spec, sets.New("deployments", "cronjobs"))
	require.NoError(t, err)
	assert.NotContains(t, rules, ExtractionReplacementsRef)
	assert.Equal(t, "!object.spec.template.spec.hostNetwork", rules["defaults"].Spec.Validations[0].Expression)
}

// An aliased policy keeps the rewritten rules of its built-in controllers for digest pinning, and
// no others: a policy that is not aliased already has them from Autogen.
func TestAutogenDigest(t *testing.T) {
	t.Parallel()
	aliased := &policiesv1beta1.ImageValidatingPolicy{Spec: policiesv1beta1.ImageValidatingPolicySpec{
		MatchConstraints: podMatchConstraints(),
		MatchConditions: []admissionregistrationv1.MatchCondition{
			{Name: "alias", Expression: "cel.bind(p, object, p.spec.containers.size() > 0)"},
			{Name: "variable", Expression: "variables.pod.spec.containers.size() > 0"},
			{Name: "chained", Expression: "variables.copy.spec.containers.size() > 0"},
			{Name: "direct", Expression: "object.metadata.name != 'skip'"},
			{Name: "literal", Expression: "object.metadata.name != 'variables'"},
			{Name: "plain", Expression: "variables.plain"},
			{Name: "opaque", Expression: "size(variables) > 0"},
			{Name: "bound", Expression: "cel.bind(variables, 'x', variables == 'x')"},
		},
		Variables: []admissionregistrationv1.Variable{
			{Name: "pod", Expression: "object"},
			{Name: "copy", Expression: "variables.pod"},
			{Name: "plain", Expression: "object.metadata.name == 'x'"},
		},
		Validations: []admissionregistrationv1.Validation{{Expression: "variables.pod.spec.hostNetwork"}},
	}}
	rules, err := AutogenDigest(aliased)
	require.NoError(t, err)
	assert.NotContains(t, rules, ExtractionReplacementsRef)
	require.Contains(t, rules, "defaults")
	assert.Equal(t, "object", rules["defaults"].Spec.Variables[0].Expression)
	// conditions that cannot be evaluated on the workload are dropped, direct reads are kept
	var kept []string
	for _, c := range rules["defaults"].Spec.MatchConditions {
		kept = append(kept, c.Name)
	}
	// pinning sets up no policy variables, and a locally bound name is not the namespace
	assert.Equal(t, []string{"direct", "literal", "bound"}, kept)

	direct := &policiesv1beta1.ImageValidatingPolicy{Spec: policiesv1beta1.ImageValidatingPolicySpec{
		MatchConstraints: podMatchConstraints(),
		Validations:      []admissionregistrationv1.Validation{{Expression: "!object.spec.hostNetwork"}},
	}}
	rules, err = AutogenDigest(direct)
	require.NoError(t, err)
	assert.Empty(t, rules)
}

// An explicit "<resource>.<version>.<group>" name of a built-in controller still pins digests.
func TestAutogenDigestQualifiedBuiltInController(t *testing.T) {
	t.Parallel()
	policy := &policiesv1beta1.ImageValidatingPolicy{Spec: policiesv1beta1.ImageValidatingPolicySpec{
		AutogenConfiguration: &policiesv1beta1.ImageValidatingPolicyAutogenConfiguration{
			PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{"deployments.v1.apps"}},
		},
		MatchConstraints: podMatchConstraints(),
		Variables:        []admissionregistrationv1.Variable{{Name: "pod", Expression: "object"}},
	}}
	rules, err := Autogen(policy)
	require.NoError(t, err)
	require.Contains(t, rules, ExtractionReplacementsRef, "validation of the controller is in extraction mode")
	rules, err = AutogenDigest(policy)
	require.NoError(t, err)
	require.Contains(t, rules, "defaults")
	require.Len(t, rules["defaults"].Targets, 1)
	assert.Equal(t, "deployments", rules["defaults"].Targets[0].Resource)
}
