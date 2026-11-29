package autogen

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
)

func TestCreateMatchConstraints(t *testing.T) {
	tests := []struct {
		name              string
		targets           []policiesv1beta1.Target
		operations        []admissionregistrationv1.OperationType
		namespaceSelector *metav1.LabelSelector
		want              *admissionregistrationv1.MatchResources
	}{{
		name:       "nil targets",
		operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		want:       nil,
	}, {
		name:       "empty targets",
		targets:    []policiesv1beta1.Target{},
		operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		want:       nil,
	}, {
		name: "nil operations",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		want: nil,
	}, {
		name: "empty operations",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		operations: []admissionregistrationv1.OperationType{},
		want:       nil,
	}, {
		name: "single target",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		want: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"foo"},
						APIVersions: []string{"v1"},
						Resources:   []string{"bars"},
					},
				},
			}},
		},
	}, {
		name: "multiple targets",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}, {
			Group:    "flop",
			Version:  "v1",
			Resource: "foos",
			Kind:     "Foo",
		}, {
			Group:    "flop",
			Version:  "v2",
			Resource: "foos",
			Kind:     "Foo",
		}, {
			Group:    "flop",
			Version:  "v2",
			Resource: "bars",
			Kind:     "Bar",
		}},
		operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		want: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"flop"},
						APIVersions: []string{"v1"},
						Resources:   []string{"foos"},
					},
				},
			}, {
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"flop"},
						APIVersions: []string{"v2"},
						Resources:   []string{"bars", "foos"},
					},
				},
			}, {
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"foo"},
						APIVersions: []string{"v1"},
						Resources:   []string{"bars"},
					},
				},
			}},
		},
	}, {
		name: "with namespace selector",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		namespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/namespace-type": "product"},
		},
		want: &admissionregistrationv1.MatchResources{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/namespace-type": "product"},
			},
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"foo"},
						APIVersions: []string{"v1"},
						Resources:   []string{"bars"},
					},
				},
			}},
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CreateMatchConstraints(tt.targets, tt.operations, tt.namespaceSelector)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCreateMatchConditions(t *testing.T) {
	tests := []struct {
		name         string
		replacements string
		targets      []policiesv1beta1.Target
		conditions   []admissionregistrationv1.MatchCondition
		want         []admissionregistrationv1.MatchCondition
	}{{
		name: "nil targets",
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: nil,
	}, {
		name:    "empty targets",
		targets: []policiesv1beta1.Target{},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: nil,
	}, {
		name: "nil conditions",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		want: nil,
	}, {
		name: "empty conditions",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		conditions: []admissionregistrationv1.MatchCondition{},
		want:       []admissionregistrationv1.MatchCondition{},
	}, {
		name: "single target",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-foo",
			Expression: "!((object.apiVersion == 'foo/v1' && object.kind =='Bar')) || (something)",
		}},
	}, {
		name: "multiple targets",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}, {
			Group:    "flop",
			Version:  "v2",
			Resource: "foos",
			Kind:     "Foo",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-foo",
			Expression: "!((object.apiVersion == 'flop/v2' && object.kind =='Foo') || (object.apiVersion == 'foo/v1' && object.kind =='Bar')) || (something)",
		}},
	}, {
		// A "*" version means every version in the group. Comparing it
		// literally would produce "apps/*", which no admitted object ever
		// carries, so the condition could never match.
		name: "wildcard version matches every version in the group",
		targets: []policiesv1beta1.Target{{
			Group:    "apps",
			Version:  "*",
			Resource: "deployments",
			Kind:     "Deployment",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-foo",
			Expression: "!((object.apiVersion.startsWith('apps/') && object.kind =='Deployment')) || (something)",
		}},
	}, {
		// A wildcard core-group target has no group prefix in apiVersion, so
		// matching "the group" means matching an apiVersion without a slash.
		name: "wildcard version in the core group matches an unqualified apiVersion",
		targets: []policiesv1beta1.Target{{
			Group:    "",
			Version:  "*",
			Resource: "pods",
			Kind:     "Pod",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-foo",
			Expression: "!((!object.apiVersion.contains('/') && object.kind =='Pod')) || (something)",
		}},
	}, {
		name:         "with name",
		replacements: "test",
		targets: []policiesv1beta1.Target{{
			Group:    "foo",
			Version:  "v1",
			Resource: "bars",
			Kind:     "Bar",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "something",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-test-foo",
			Expression: "!((object.apiVersion == 'foo/v1' && object.kind =='Bar')) || (something)",
		}},
	}, {
		name:         "extraction target omits unrewritten conditions",
		replacements: ExtractionReplacementsRef,
		targets: []policiesv1beta1.Target{{
			Group:    "jobset.x-k8s.io",
			Version:  "v1alpha2",
			Resource: "jobsets",
			Kind:     "JobSet",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "foo",
			Expression: "object.spec.containers.exists(c, c.image.endsWith(':latest'))",
		}},
		want: nil,
	}, {
		name:         "long condition name exceeding 63 characters is truncated and hashed",
		replacements: "defaults",
		targets: []policiesv1beta1.Target{{
			Group:    "",
			Version:  "v1",
			Resource: "pods",
			Kind:     "Pod",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "exclude-kube-system-and-monitoring-workloads-canary",
			Expression: "object.metadata.namespace != 'kube-system'",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       formatMatchConditionName("autogen-defaults", "exclude-kube-system-and-monitoring-workloads-canary", nil),
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.namespace != 'kube-system')",
		}},
	}, {
		name:         "long condition and sibling colliding short condition both receive unique names",
		replacements: "defaults",
		targets: []policiesv1beta1.Target{{
			Group:    "",
			Version:  "v1",
			Resource: "pods",
			Kind:     "Pod",
		}},
		conditions: []admissionregistrationv1.MatchCondition{
			{
				Name:       strings.Repeat("a", 60),
				Expression: "true",
			},
			{
				Name:       formatMatchConditionName("autogen-defaults", strings.Repeat("a", 60), nil)[len("autogen-defaults-"):],
				Expression: "true",
			},
		},
		want: []admissionregistrationv1.MatchCondition{
			{
				Name:       formatMatchConditionName("autogen-defaults", strings.Repeat("a", 60), nil),
				Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (true)",
			},
			{
				Name: formatMatchConditionName(
					"autogen-defaults",
					formatMatchConditionName("autogen-defaults", strings.Repeat("a", 60), nil)[len("autogen-defaults-"):],
					sets.New(formatMatchConditionName("autogen-defaults", strings.Repeat("a", 60), nil)),
				),
				Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (true)",
			},
		},
	}, {
		name:         "condition expression with single-line comment gets newline before closing parenthesis",
		replacements: "defaults",
		targets: []policiesv1beta1.Target{{
			Group:    "",
			Version:  "v1",
			Resource: "pods",
			Kind:     "Pod",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "check-namespace",
			Expression: "object.metadata.namespace != 'kube-system' // ignore system",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-defaults-check-namespace",
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.namespace != 'kube-system' // ignore system\n)",
		}},
	}, {
		name:         "condition expression with single-line comment already ending in newline",
		replacements: "defaults",
		targets: []policiesv1beta1.Target{{
			Group:    "",
			Version:  "v1",
			Resource: "pods",
			Kind:     "Pod",
		}},
		conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "check-namespace",
			Expression: "object.metadata.namespace != 'kube-system' // ignore system\n",
		}},
		want: []admissionregistrationv1.MatchCondition{{
			Name:       "autogen-defaults-check-namespace",
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.namespace != 'kube-system' // ignore system\n)",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CreateMatchConditions(tt.replacements, tt.targets, tt.conditions)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatMatchConditionName(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		condName string
	}{
		{
			name:     "short name",
			prefix:   "autogen",
			condName: "foo",
		},
		{
			name:     "with config prefix",
			prefix:   "autogen-defaults",
			condName: "check-namespace",
		},
		{
			name:     "exactly 63 characters",
			prefix:   "autogen",
			condName: strings.Repeat("a", 63-len("autogen-")),
		},
		{
			name:     "64 characters exceeds limit by 1",
			prefix:   "autogen",
			condName: strings.Repeat("a", 64-len("autogen-")),
		},
		{
			name:     "long condition name 70 characters",
			prefix:   "autogen-defaults",
			condName: "exclude-kube-system-and-monitoring-workloads-canary",
		},
		{
			name:   "boundary hyphen at truncation point",
			prefix: "autogen-defaults",
			// 54th character lands on a hyphen
			condName: strings.Repeat("a", 54-len("autogen-defaults-")-1) + "-suffix-that-will-be-truncated",
		},
		{
			name:   "boundary slash at truncation point",
			prefix: "autogen-defaults",
			// 54th character lands on a slash separator in a qualified name
			condName: strings.Repeat("a", 32) + ".com/" + strings.Repeat("b", 26),
		},
		{
			name:   "qualified name with slash retained before truncation point",
			prefix: "autogen-defaults",
			// Slash is at index 25, followed by long name
			condName: "example.com/" + strings.Repeat("subpart-", 10),
		},
		{
			name:     "very long condition name 120 characters",
			prefix:   "autogen-cronjobs",
			condName: strings.Repeat("very-long-name-", 8),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatMatchConditionName(tt.prefix, tt.condName, nil)

			// Must not exceed 63 characters
			assert.LessOrEqual(t, len(result), 63, fmt.Sprintf("formatted name %q exceeds 63 characters: len=%d", result, len(result)))

			// Must be a valid Kubernetes qualified name
			errs := validation.IsQualifiedName(result)
			assert.Empty(t, errs, fmt.Sprintf("formatted name %q is not a valid qualified name: %v", result, errs))

			// Must be deterministic
			result2 := formatMatchConditionName(tt.prefix, tt.condName, nil)
			assert.Equal(t, result, result2)
		})
	}

	t.Run("collision avoidance for shared prefix", func(t *testing.T) {
		name1 := formatMatchConditionName("autogen-defaults", "shared-prefix-that-is-long-enough-to-be-truncated-variant-1", nil)
		name2 := formatMatchConditionName("autogen-defaults", "shared-prefix-that-is-long-enough-to-be-truncated-variant-2", nil)
		assert.NotEqual(t, name1, name2)
		assert.LessOrEqual(t, len(name1), 63)
		assert.LessOrEqual(t, len(name2), 63)
		assert.Empty(t, validation.IsQualifiedName(name1))
		assert.Empty(t, validation.IsQualifiedName(name2))
	})

	t.Run("long-vs-short collisions resolved deterministically", func(t *testing.T) {
		used := sets.New[string]()
		longName := strings.Repeat("a", 60)
		name1 := formatMatchConditionName("autogen-defaults", longName, used)
		used.Insert(name1)

		// Short name crafted to collide with the truncated+hashed result of longName
		shortCollidingName := strings.TrimPrefix(name1, "autogen-defaults-")
		name2 := formatMatchConditionName("autogen-defaults", shortCollidingName, used)
		used.Insert(name2)

		assert.NotEqual(t, name1, name2)
		assert.LessOrEqual(t, len(name1), 63)
		assert.LessOrEqual(t, len(name2), 63)
		assert.Empty(t, validation.IsQualifiedName(name1))
		assert.Empty(t, validation.IsQualifiedName(name2))

		// Reverse order: short condition arrives first
		usedReverse := sets.New[string]()
		rName2 := formatMatchConditionName("autogen-defaults", shortCollidingName, usedReverse)
		usedReverse.Insert(rName2)

		rName1 := formatMatchConditionName("autogen-defaults", longName, usedReverse)
		usedReverse.Insert(rName1)

		assert.NotEqual(t, rName1, rName2)
		assert.LessOrEqual(t, len(rName1), 63)
		assert.LessOrEqual(t, len(rName2), 63)
		assert.Empty(t, validation.IsQualifiedName(rName1))
		assert.Empty(t, validation.IsQualifiedName(rName2))
	})
}

func TestCELCompilationWithTrailingComment(t *testing.T) {
	targets := []policiesv1beta1.Target{{
		Group:    "",
		Version:  "v1",
		Resource: "pods",
		Kind:     "Pod",
	}}
	conditions := []admissionregistrationv1.MatchCondition{{
		Name:       "exclude-system",
		Expression: "object.metadata.namespace != 'kube-system' // do not run on kube-system",
	}}

	result := CreateMatchConditions("defaults", targets, conditions)
	require.Len(t, result, 1)

	// Verify CEL compiles without syntax errors (e.g., missing ')' at '<EOF>')
	env, err := cel.NewEnv(
		cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)),
	)
	require.NoError(t, err)

	ast, issues := env.Compile(result[0].Expression)
	require.NoError(t, issues.Err(), fmt.Sprintf("CEL expression failed to compile: %s", result[0].Expression))
	require.NotNil(t, ast)
}

func mustBuildMatchConditions(t *testing.T, groups []MatchConditionGroup, budget int) []admissionregistrationv1.MatchCondition {
	t.Helper()
	conditions, err := BuildMatchConditions(groups, budget)
	require.NoError(t, err)
	return conditions
}

func TestBuildMatchConditions_FitsBudgetKeepsSeparateConditions(t *testing.T) {
	t.Parallel()
	podTargets := []policiesv1beta1.Target{{Group: "", Version: "v1", Resource: "pods", Kind: "Pod"}}
	groups := []MatchConditionGroup{
		{Unguarded: true, Conditions: []admissionregistrationv1.MatchCondition{{
			Name:       "policy-own",
			Expression: "request.operation == 'CREATE'",
		}}},
		{
			Config:     AutogenDefaults,
			Targets:    podTargets,
			Conditions: []admissionregistrationv1.MatchCondition{{Name: "exclude-system", Expression: "object.metadata.namespace != 'kube-system'"}},
		},
	}
	got, err := BuildMatchConditions(groups, 2)
	require.NoError(t, err)
	// Under budget nothing is folded: the policy's own condition keeps its name and
	// expression, auto-generated conditions keep the guarded per-condition form.
	assert.Equal(t, []admissionregistrationv1.MatchCondition{
		{Name: "policy-own", Expression: "request.operation == 'CREATE'"},
		{
			Name:       "autogen-defaults-exclude-system",
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || (object.metadata.namespace != 'kube-system')",
		},
	}, got)
	// One free slot is not an overflow either.
	assert.Equal(t, got, mustBuildMatchConditions(t, groups, 3))
}

func TestBuildMatchConditions_OverBudgetCombinesPerGroup(t *testing.T) {
	t.Parallel()
	podTargets := []policiesv1beta1.Target{{Group: "", Version: "v1", Resource: "pods", Kind: "Pod"}}
	groups := []MatchConditionGroup{
		{Unguarded: true, Conditions: []admissionregistrationv1.MatchCondition{
			{Name: "first", Expression: "request.operation != 'DELETE'"},
			{Name: "second", Expression: "object.metadata.name != 'skip'"},
		}},
		{
			Config:  AutogenDefaults,
			Targets: podTargets,
			Conditions: []admissionregistrationv1.MatchCondition{
				{Name: "first", Expression: "object.spec.template.metadata.name != 'skip'"},
				{Name: "second", Expression: "object.spec.template.metadata.namespace != 'kube-system'"},
				{Name: "third", Expression: "object.spec.template.metadata.labels != {}"},
			},
		},
	}
	got, err := BuildMatchConditions(groups, 4)
	require.NoError(t, err)
	assert.Equal(t, []admissionregistrationv1.MatchCondition{
		{
			Name:       "combined",
			Expression: "(request.operation != 'DELETE') && (object.metadata.name != 'skip')",
		},
		{
			Name:       "autogen-defaults-combined",
			Expression: "!((object.apiVersion == 'v1' && object.kind =='Pod')) || ((object.spec.template.metadata.name != 'skip') && (object.spec.template.metadata.namespace != 'kube-system') && (object.spec.template.metadata.labels != {}))",
		},
	}, got)
}

func TestBuildMatchConditions_CombinedExpressionHandlesTrailingComments(t *testing.T) {
	t.Parallel()
	got, err := BuildMatchConditions([]MatchConditionGroup{{
		Unguarded: true,
		Conditions: []admissionregistrationv1.MatchCondition{
			{Name: "first", Expression: "object.metadata.name != 'a' // skip a"},
			{Name: "second", Expression: "object.metadata.name != 'b' // skip b"},
		},
	}}, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "(object.metadata.name != 'a' // skip a\n) && (object.metadata.name != 'b' // skip b\n)", got[0].Expression)

	env, err := cel.NewEnv(cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)))
	require.NoError(t, err)
	_, issues := env.Compile(got[0].Expression)
	require.NoError(t, issues.Err(), got[0].Expression)
}

func TestBuildMatchConditions_UncombinableGroupIsRetainedWhenItFits(t *testing.T) {
	t.Parallel()
	longCondition := func(name string) admissionregistrationv1.MatchCondition {
		return admissionregistrationv1.MatchCondition{
			Name:       name,
			Expression: "object.metadata.name != '" + strings.Repeat("a", 60000) + "'",
		}
	}
	groups := []MatchConditionGroup{{
		Config:  AutogenDefaults,
		Targets: []policiesv1beta1.Target{{Group: "", Version: "v1", Resource: "pods", Kind: "Pod"}},
		Conditions: []admissionregistrationv1.MatchCondition{
			longCondition("first"),
			longCondition("second"),
		},
	}}
	// The conjunction would exceed the CEL code point limit, so the group keeps its
	// separate conditions as long as they fit.
	got, err := BuildMatchConditions(groups, 2)
	require.NoError(t, err)
	assert.Equal(t, CreateMatchConditions(AutogenDefaults, groups[0].Targets, groups[0].Conditions), got)
}

func TestBuildMatchConditions_UncombinableGroupOverBudgetFails(t *testing.T) {
	t.Parallel()
	longCondition := func(name string) admissionregistrationv1.MatchCondition {
		return admissionregistrationv1.MatchCondition{
			Name:       name,
			Expression: "object.metadata.name != '" + strings.Repeat("a", 60000) + "'",
		}
	}
	groups := []MatchConditionGroup{{
		Config:  AutogenDefaults,
		Targets: []policiesv1beta1.Target{{Group: "", Version: "v1", Resource: "pods", Kind: "Pod"}},
		Conditions: []admissionregistrationv1.MatchCondition{
			longCondition("first"),
			longCondition("second"),
		},
	}}
	got, err := BuildMatchConditions(groups, 1)
	require.Error(t, err)
	assert.Nil(t, got, "no conditions must be returned when they cannot all be published")
	assert.Contains(t, err.Error(), "generated 2 match conditions but the webhook budget is 1")
	assert.Contains(t, err.Error(), `auto-generated config "defaults"`)
	assert.Contains(t, err.Error(), "code points")
}

func TestBuildMatchConditions_SkipsExtractionTargets(t *testing.T) {
	t.Parallel()
	got, err := BuildMatchConditions([]MatchConditionGroup{{
		Config:     ExtractionReplacementsRef,
		Targets:    []policiesv1beta1.Target{{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets", Kind: "JobSet"}},
		Conditions: []admissionregistrationv1.MatchCondition{{Name: "foo", Expression: "true"}},
	}}, 1)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestBuildMatchConditions_SkipsGroupWithoutTargets(t *testing.T) {
	t.Parallel()
	// A group that is neither the policy's own nor target-bound generates nothing,
	// which is the semantics CreateMatchConditions has for a targetless group.
	got, err := BuildMatchConditions([]MatchConditionGroup{{
		Conditions: []admissionregistrationv1.MatchCondition{{Name: "foo", Expression: "true"}},
	}}, 1)
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestBuildMatchConditions_CombinedMatchesSplitEvaluation checks that folding a
// group into one condition admits, skips and rejects exactly what evaluating its
// separate conditions does. Outcome is classified from every condition's result: a
// false condition skips the webhook, otherwise an error applies the failure policy
// (a false result dominates an error in the API server's matcher). A folded
// expression may short circuit inside CEL, which cannot change that classification
// because a false operand dominates an error under CEL's commutative &&, whichever
// order the two appear in.
func TestBuildMatchConditions_CombinedMatchesSplitEvaluation(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(
		cel.Variable("object", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("request", cel.MapType(cel.StringType, cel.DynType)),
	)
	require.NoError(t, err)
	program := func(t *testing.T, expression string) cel.Program {
		t.Helper()
		ast, issues := env.Compile(expression)
		require.NoError(t, issues.Err(), expression)
		prg, err := env.Program(ast)
		require.NoError(t, err)
		return prg
	}
	// outcome returns "invoke", "skip" or "error", matching the API server: a
	// false condition skips the webhook, otherwise an evaluation error is rejected
	// under FailurePolicy Fail and skipped under FailurePolicy Ignore.
	outcome := func(t *testing.T, expressions []string, activation map[string]any, failurePolicy admissionregistrationv1.FailurePolicyType) string {
		t.Helper()
		falseSeen, errorSeen := false, false
		for _, expression := range expressions {
			value, _, err := program(t, expression).Eval(activation)
			if err != nil {
				errorSeen = true
				continue
			}
			if !value.Value().(bool) {
				falseSeen = true
			}
		}
		if falseSeen {
			return "skip"
		}
		if errorSeen {
			if failurePolicy == admissionregistrationv1.Fail {
				return "error"
			}
			return "skip"
		}
		return "invoke"
	}

	const (
		alwaysTrue  = "true"
		alwaysFalse = "false"
		alwaysError = "object.missing == 'x'"
	)
	podObject := map[string]any{"object": map[string]any{"apiVersion": "v1", "kind": "Pod"}, "request": map[string]any{}}
	deploymentObject := map[string]any{"object": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}, "request": map[string]any{}}
	// The guard reads object.apiVersion and object.kind, so both error on this object.
	guardErrorObject := map[string]any{"object": map[string]any{}, "request": map[string]any{}}
	tests := []struct {
		name        string
		expressions []string
		activation  map[string]any
	}{
		{name: "both true", expressions: []string{alwaysTrue, alwaysTrue}, activation: podObject},
		{name: "first false", expressions: []string{alwaysFalse, alwaysTrue}, activation: podObject},
		{name: "second false", expressions: []string{alwaysTrue, alwaysFalse}, activation: podObject},
		{name: "both false", expressions: []string{alwaysFalse, alwaysFalse}, activation: podObject},
		{name: "error then true", expressions: []string{alwaysError, alwaysTrue}, activation: podObject},
		{name: "error then false", expressions: []string{alwaysError, alwaysFalse}, activation: podObject},
		{name: "true then error", expressions: []string{alwaysTrue, alwaysError}, activation: podObject},
		{name: "false then error", expressions: []string{alwaysFalse, alwaysError}, activation: podObject},
		{name: "both error", expressions: []string{alwaysError, alwaysError}, activation: podObject},
		{name: "guard false never evaluates conditions", expressions: []string{alwaysError, alwaysFalse}, activation: deploymentObject},
		{name: "guard error", expressions: []string{alwaysTrue, alwaysTrue}, activation: guardErrorObject},
		// Guard error combined with false and error operands, in both orders.
		{name: "guard error with first false", expressions: []string{alwaysFalse, alwaysTrue}, activation: guardErrorObject},
		{name: "guard error with second false", expressions: []string{alwaysTrue, alwaysFalse}, activation: guardErrorObject},
		{name: "guard error with first error", expressions: []string{alwaysError, alwaysTrue}, activation: guardErrorObject},
		{name: "guard error with second error", expressions: []string{alwaysTrue, alwaysError}, activation: guardErrorObject},
		{name: "guard error with false then error", expressions: []string{alwaysFalse, alwaysError}, activation: guardErrorObject},
		{name: "guard error with error then false", expressions: []string{alwaysError, alwaysFalse}, activation: guardErrorObject},
	}
	podTarget := []policiesv1beta1.Target{{Group: "", Version: "v1", Resource: "pods", Kind: "Pod"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			conditions := make([]admissionregistrationv1.MatchCondition, len(tt.expressions))
			for i, expression := range tt.expressions {
				conditions[i] = admissionregistrationv1.MatchCondition{Name: fmt.Sprintf("condition-%d", i), Expression: expression}
			}
			groups := []MatchConditionGroup{{Config: AutogenDefaults, Targets: podTarget, Conditions: conditions}}
			// budget 1 forces the fold, a larger budget keeps the split form.
			combined, err := BuildMatchConditions(groups, 1)
			require.NoError(t, err)
			require.Len(t, combined, 1)
			split, err := BuildMatchConditions(groups, len(conditions))
			require.NoError(t, err)
			require.Len(t, split, len(conditions))

			splitExpressions := make([]string, len(split))
			for i, condition := range split {
				splitExpressions[i] = condition.Expression
			}
			for _, failurePolicy := range []admissionregistrationv1.FailurePolicyType{admissionregistrationv1.Fail, admissionregistrationv1.Ignore} {
				want := outcome(t, splitExpressions, tt.activation, failurePolicy)
				assert.Equal(t, want, outcome(t, []string{combined[0].Expression}, tt.activation, failurePolicy), "%s: %s", failurePolicy, combined[0].Expression)
			}
		})
	}
}

func TestCreateMatchConditions_SharedCollisionTracking(t *testing.T) {
	podTarget := []policiesv1beta1.Target{{
		Group:    "",
		Version:  "v1",
		Resource: "pods",
		Kind:     "Pod",
	}}
	deployTarget := []policiesv1beta1.Target{{
		Group:    "apps",
		Version:  "v1",
		Resource: "deployments",
		Kind:     "Deployment",
	}}

	sharedUsed := sets.New[string]()

	// Call 1: pod condition with name "defaults-" + 50 'a's (prefix "autogen")
	cond1 := []admissionregistrationv1.MatchCondition{{
		Name:       "defaults-" + strings.Repeat("a", 50),
		Expression: "true",
	}}
	res1 := CreateMatchConditions("", podTarget, cond1, sharedUsed)
	require.Len(t, res1, 1)

	// Call 2: controller autogen condition with name 50 'a's (prefix "autogen-defaults")
	// Without shared tracking, both would produce the identical hashed name "autogen-defaults-aaaa...-xxxxxxxx".
	cond2 := []admissionregistrationv1.MatchCondition{{
		Name:       strings.Repeat("a", 50),
		Expression: "true",
	}}
	res2 := CreateMatchConditions("defaults", deployTarget, cond2, sharedUsed)
	require.Len(t, res2, 1)

	assert.NotEqual(t, res1[0].Name, res2[0].Name)
	assert.LessOrEqual(t, len(res1[0].Name), 63)
	assert.LessOrEqual(t, len(res2[0].Name), 63)
	assert.Empty(t, validation.IsQualifiedName(res1[0].Name))
	assert.Empty(t, validation.IsQualifiedName(res2[0].Name))
}
