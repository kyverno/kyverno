package filter

import (
	"errors"
	"reflect"
	"testing"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
)

func Test_policy_Apply(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		result v1alpha1.TestResult
		want   bool
	}{{
		name:   "empty result",
		value:  "test",
		result: v1alpha1.TestResult{},
		want:   true,
	}, {
		name:  "empty value",
		value: "",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
		},
		want: false,
	}, {
		name:   "empty value and result",
		value:  "",
		result: v1alpha1.TestResult{},
		want:   true,
	}, {
		name:  "match",
		value: "test",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
		},
		want: true,
	}, {
		name:  "no match",
		value: "test",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "not-test"},
		},
		want: false,
	}, {
		name:  "wildcard match",
		value: "disallow-*",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "disallow-latest-tag"},
		},
		want: true,
	}, {
		name:  "wildcard does not match",
		value: "allow-*",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "disallow-latest-tag"},
		},
		want: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := policy{
				value: tt.value,
			}
			if got := f.Apply(tt.result); got != tt.want {
				t.Errorf("policy.Apply() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_rule_Apply(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		result v1alpha1.TestResult
		want   bool
	}{{
		name:   "empty result",
		value:  "test",
		result: v1alpha1.TestResult{},
		want:   true,
	}, {
		name:  "empty value",
		value: "",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Rule: "test"},
		},
		want: false,
	}, {
		name:   "empty value and result",
		value:  "",
		result: v1alpha1.TestResult{},
		want:   true,
	}, {
		name:  "match",
		value: "test",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Rule: "test"},
		},
		want: true,
	}, {
		name:  "no match",
		value: "test",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Rule: "not-test"},
		},
		want: false,
	}, {
		name:  "wildcard match",
		value: "*-image-tag",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Rule: "validate-image-tag"},
		},
		want: true,
	}, {
		name:  "wildcard does not match",
		value: "require-*",
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Rule: "validate-image-tag"},
		},
		want: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := rule{
				value: tt.value,
			}
			if got := f.Apply(tt.result); got != tt.want {
				t.Errorf("rule.Apply() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_resource_Apply(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		result v1alpha1.TestResult
		want   bool
	}{{
		name:   "empty result",
		value:  "test",
		result: v1alpha1.TestResult{},
		want:   true,
	}, {
		name:  "empty value",
		value: "",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "test")},
		},
		want: false,
	}, {
		name:   "empty value and result",
		value:  "",
		result: v1alpha1.TestResult{},
		want:   true,
	}, {
		name:  "match",
		value: "test",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "test")},
		},
		want: true,
	}, {
		name:  "no match",
		value: "test",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "not-test")},
		},
		want: false,
	}, {
		name:  "wildcard match",
		value: "good*01",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "good-deployment-01")},
		},
		want: true,
	}, {
		name:  "wildcard does not match",
		value: "good*01",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "bad-deployment-01")},
		},
		want: false,
	}, {
		name:  "resourceSpecs match by name",
		value: "demo-*",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{
				ResourceSpecs: []v1alpha1.TestResourceSpec{{Name: "demo-blue", Namespace: "default"}},
			},
		},
		want: true,
	}, {
		name:  "resourceSpecs match by namespace/name",
		value: "default/demo-*",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{
				ResourceSpecs: []v1alpha1.TestResourceSpec{{Name: "demo-blue", Namespace: "default"}},
			},
		},
		want: true,
	}, {
		name:  "resourceSpecs no match",
		value: "demo-*",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{
				ResourceSpecs: []v1alpha1.TestResourceSpec{{Name: "draft-gray", Namespace: "default"}},
			},
		},
		want: false,
	}, {
		name:  "namespace-qualified legacy resource matches basename pattern",
		value: "demo-*",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: []string{"default/demo-blue"}},
		},
		want: true,
	}, {
		name:  "namespace-qualified legacy resource respects namespace pattern",
		value: "other/demo-*",
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: []string{"default/demo-blue"}},
		},
		want: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := resource{
				value: tt.value,
			}
			if got := f.Apply(tt.result); got != tt.want {
				t.Errorf("resource.Apply() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_composite_Apply(t *testing.T) {
	tests := []struct {
		name    string
		filters []Filter
		result  v1alpha1.TestResult
		want    bool
	}{{
		name:    "nil",
		filters: nil,
		result:  v1alpha1.TestResult{},
		want:    true,
	}, {
		name:    "empty",
		filters: []Filter{},
		result:  v1alpha1.TestResult{},
		want:    true,
	}, {
		name:    "policy match",
		filters: []Filter{policy{"test"}},
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
		},
		want: true,
	}, {
		name:    "policy no match",
		filters: []Filter{policy{"test"}},
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "not-test"},
		},
		want: false,
	}, {
		name:    "policy and resource match",
		filters: []Filter{policy{"test"}, resource{"resource"}},
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "resource")},
		},
		want: true,
	}, {
		name:    "policy match and resource no match",
		filters: []Filter{policy{"test"}, resource{"resource"}},
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
			TestResultData: v1alpha1.TestResultData{Resources: append([]string{}, "not-resource")},
		},
		want: false,
	}, {
		name:    "repeated resource filters use OR semantics",
		filters: []Filter{policy{"test"}, resource{"demo-*"}, resource{"draft-*"}},
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
			TestResultData: v1alpha1.TestResultData{Resources: []string{"draft-gray"}},
		},
		want: true,
	}, {
		name:    "repeated resource filters reject non-matching resource",
		filters: []Filter{policy{"test"}, resource{"demo-*"}, resource{"draft-*"}},
		result: v1alpha1.TestResult{
			TestResultBase: v1alpha1.TestResultBase{Policy: "test"},
			TestResultData: v1alpha1.TestResultData{Resources: []string{"other-red"}},
		},
		want: false,
	}, {
		name:    "wildcard plus specific resource filter enforces specific filter",
		filters: []Filter{resource{"*"}, resource{"demo-*"}},
		result: v1alpha1.TestResult{
			TestResultData: v1alpha1.TestResultData{Resources: []string{"other-red"}},
		},
		want: false,
	},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := composite{
				filters: tt.filters,
			}
			if got := f.Apply(tt.result); got != tt.want {
				t.Errorf("composite.Apply() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseFilter(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		filter Filter
		errors []error
	}{{
		name:   "empty",
		in:     "",
		filter: composite{},
		errors: nil,
	}, {
		name:   "invalid key",
		in:     "foo=bar",
		filter: composite{},
		errors: []error{
			errors.New("Invalid test-case-selector (foo=bar). Parameter can only be policy, rule or resource."),
		},
	}, {
		name:   "invalid arg",
		in:     "policy",
		filter: composite{},
		errors: []error{
			errors.New("Invalid test-case-selector argument (policy). Parameter must be in the form `<key>=<value>`."),
		},
	}, {
		name:   "policy",
		in:     "policy=test",
		filter: composite{[]Filter{policy{"test"}}},
		errors: nil,
	}, {
		name:   "rule",
		in:     "rule=test",
		filter: composite{[]Filter{rule{"test"}}},
		errors: nil,
	}, {
		name:   "resource",
		in:     "resource=test",
		filter: composite{[]Filter{resource{"test"}}},
		errors: nil,
	}, {
		name:   "policy, rule and resource",
		in:     "policy=test,rule=test,resource=test",
		filter: composite{[]Filter{policy{"test"}, rule{"test"}, resource{"test"}}},
		errors: nil,
	}, {
		name:   "policy, rule, resource and errors",
		in:     "policy=test,rule=test,foo=bar,resource=test,policy",
		filter: composite{[]Filter{policy{"test"}, rule{"test"}, resource{"test"}}},
		errors: []error{
			errors.New("Invalid test-case-selector (foo=bar). Parameter can only be policy, rule or resource."),
			errors.New("Invalid test-case-selector argument (policy). Parameter must be in the form `<key>=<value>`."),
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := ParseFilter(tt.in)
			if !reflect.DeepEqual(got, tt.filter) {
				t.Errorf("ParseFilter() got = %v, want %v", got, tt.filter)
			}
			if !reflect.DeepEqual(got1, tt.errors) {
				t.Errorf("ParseFilter() got1 = %v, want %v", got1, tt.errors)
			}
		})
	}
}

func TestExtractResourceFilters(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		resources []string
	}{{
		name:      "empty input",
		input:     "",
		resources: nil,
	}, {
		name:      "match",
		input:     "resource=test",
		resources: []string{"test"},
	}, {
		name:      "policy, rule and resource",
		input:     "policy=test,resource=test,rule=test",
		resources: []string{"test"},
	}, {
		name:      "skip *",
		input:     "resource=*",
		resources: nil,
	}, {
		name:      "skip * and keep subsequent resource filters",
		input:     "resource=*,resource=demo-*",
		resources: []string{"demo-*"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractResourceFilters(tt.input)
			if !reflect.DeepEqual(got, tt.resources) {
				t.Errorf("ExtractResourceFilters() got = %v, want %v", got, tt.resources)
			}
		})
	}
}

func TestMatchesAnyAndMatchesAnySpec(t *testing.T) {
	patterns := []string{"demo-*", "draft-*"}
	if !MatchesAny(patterns, "demo-blue") {
		t.Error("expected MatchesAny to match demo-blue")
	}
	if !MatchesAny(patterns, "draft-gray") {
		t.Error("expected MatchesAny to match draft-gray")
	}
	if MatchesAny(patterns, "other-red") {
		t.Error("expected MatchesAny not to match other-red")
	}

	if !MatchesAnySpec(patterns, v1alpha1.TestResourceSpec{Name: "draft-gray", Namespace: "default"}) {
		t.Error("expected MatchesAnySpec to match draft-gray")
	}
	if !MatchesAnySpec([]string{"prod/app-*", "staging-*"}, v1alpha1.TestResourceSpec{Name: "app-1", Namespace: "prod"}) {
		t.Error("expected MatchesAnySpec to match namespace/name pattern")
	}
	if MatchesAnySpec(patterns, v1alpha1.TestResourceSpec{Name: "other-red", Namespace: "default"}) {
		t.Error("expected MatchesAnySpec not to match other-red")
	}
	if MatchesAnyWildcard([]string{"v1*"}, "apps/v1,Deployment,default,demo-blue") {
		t.Error("expected MatchesAnyWildcard not to match grouped API version via stripped basename")
	}
	if !MatchesAnyWildcard([]string{"apps/v1,*"}, "apps/v1,Deployment,default,demo-blue") {
		t.Error("expected MatchesAnyWildcard to match full serialized key pattern")
	}
}
