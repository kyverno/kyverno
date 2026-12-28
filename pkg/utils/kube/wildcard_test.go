package kube

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestLabelSelectorContainsWildcardPositive(t *testing.T) {
	// Test that the LabelSelectorContainsWildcard function returns true when a wildcard is present in the MatchLabels map
	selector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			"key": "val*",
		},
	}
	result := LabelSelectorContainsWildcard(selector)
	if !result {
		t.Errorf("Expected LabelSelectorContainsWildcard to return true, got %v", result)
	}
}

func TestLabelSelectorContainsWildcardNegative(t *testing.T) {
	// Test that the LabelSelectorContainsWildcard function returns false when no wildcards are present in the MatchLabels map
	selector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			"key": "val",
		},
	}
	result := LabelSelectorContainsWildcard(selector)
	if result {
		t.Errorf("Expected LabelSelectorContainsWildcard to return false, got %v", result)
	}
}

func TestLabelSelectorContainsWildcardEmptySelector(t *testing.T) {
	// Test that the LabelSelectorContainsWildcard function returns false when given an empty LabelSelector
	var selector metav1.LabelSelector
	result := LabelSelectorContainsWildcard(&selector)
	if result {
		t.Errorf("Expected LabelSelectorContainsWildcard to return false, got %v", result)
	}
}

func TestLabelSelectorContainsWildcardNilSelector(t *testing.T) {
	// Test that the LabelSelectorContainsWildcard function returns false when given a nil LabelSelector
	result := LabelSelectorContainsWildcard(nil)
	if result {
		t.Errorf("Expected LabelSelectorContainsWildcard to return false, got %v", result)
	}
}

func TestLabelSelectorContainsWildcardMatchExpressions(t *testing.T) {
	tests := []struct {
		name     string
		selector *metav1.LabelSelector
		want     bool
	}{
		{
			name: "wildcard in MatchExpressions value",
			selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod-*"}},
				},
			},
			want: true,
		},
		{
			name: "question-mark wildcard in MatchExpressions value",
			selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod-?"}},
				},
			},
			want: true,
		},
		{
			name: "wildcard in MatchExpressions key",
			selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "app.*", Operator: metav1.LabelSelectorOpExists},
				},
			},
			want: true,
		},
		{
			name: "no wildcard in MatchExpressions",
			selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod", "staging"}},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LabelSelectorContainsWildcard(tt.selector); got != tt.want {
				t.Errorf("LabelSelectorContainsWildcard() = %v, want %v", got, tt.want)
			}
		})
	}
}
