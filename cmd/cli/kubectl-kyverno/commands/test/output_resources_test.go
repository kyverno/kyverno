package test

import (
	"strings"
	"testing"

	fatihcolor "github.com/fatih/color"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/table"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func selectionResponse(key string, pass bool) engineapi.EngineResponse {
	parts := strings.SplitN(key, ",", 4)
	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": parts[0],
		"kind":       parts[1],
		"metadata":   map[string]interface{}{"namespace": parts[2], "name": parts[3]},
	}}
	policy := engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "require-owner"},
	})
	response := engineapi.NewEngineResponse(resource, policy, nil)
	rule := engineapi.RulePass("validation", engineapi.Validation, "success", nil)
	if !pass {
		rule = engineapi.RuleFail("validation", engineapi.Validation, "owner missing", nil)
	}
	response.PolicyResponse.Add(engineapi.ExecutionStats{}, *rule)
	return response
}

func TestPrintTestResultResourceSelection(t *testing.T) {
	originalNoColor := fatihcolor.NoColor
	color.Init(true)
	t.Cleanup(func() { color.Init(originalNoColor) })

	selected := v1alpha1.TestResourceSpec{Version: "v1", Kind: "ConfigMap", Namespace: "default", Name: "selected"}
	absent := selected
	absent.Name = "absent"
	otherNamespace := selected
	otherNamespace.Namespace = "other"
	unrelated := selected
	unrelated.Name = "unrelated"
	absentOtherNamespace := absent
	absentOtherNamespace.Namespace = "other"
	absentOtherKind := absent
	absentOtherKind.Kind = "Secret"
	absentUnspecifiedKind := absent
	absentUnspecifiedKind.Kind = ""
	otherKind := selected
	otherKind.Kind = "Secret"
	otherVersion := selected
	otherVersion.Version = "v2"
	otherGroup := selected
	otherGroup.Group = "example.com"
	grouped := v1alpha1.TestResourceSpec{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "default", Name: "selected"}
	unspecifiedKind := selected
	unspecifiedKind.Kind = ""
	const selectedKey = "v1,ConfigMap,default,selected"
	const unrelatedKey = "v1,ConfigMap,default,unrelated"
	selectedPath := "v1/ConfigMap/default/selected"
	unrelatedPath := "v1/ConfigMap/default/unrelated"

	for _, tc := range []struct {
		name          string
		kind          string
		resources     []string
		specs         []v1alpha1.TestResourceSpec
		trigger       map[string][]engineapi.EngineResponse
		target        map[string][]engineapi.EngineResponse
		operation     string
		skipped       map[string]string
		wantPass      int
		wantFail      int
		wantSkip      int
		wantResources []string
	}{
		{name: "standalone spec", specs: []v1alpha1.TestResourceSpec{selected}, wantPass: 1, wantResources: []string{selectedPath}},
		{name: "spec with empty names", resources: []string{}, specs: []v1alpha1.TestResourceSpec{selected}, wantPass: 1, wantResources: []string{selectedPath}},
		{name: "absent name", specs: []v1alpha1.TestResourceSpec{absent}, wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
		{name: "absent name with empty names", resources: []string{}, specs: []v1alpha1.TestResourceSpec{absent}, wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
		{name: "different namespace", specs: []v1alpha1.TestResourceSpec{otherNamespace}, wantFail: 1, wantResources: []string{"v1/ConfigMap/other/selected"}},
		{name: "different kind", specs: []v1alpha1.TestResourceSpec{otherKind}, wantFail: 1, wantResources: []string{"v1/Secret/default/selected"}},
		{name: "different version", specs: []v1alpha1.TestResourceSpec{otherVersion}, wantFail: 1, wantResources: []string{"v2/ConfigMap/default/selected"}},
		{name: "different group", specs: []v1alpha1.TestResourceSpec{otherGroup}, wantFail: 1, wantResources: []string{"example.com/v1/ConfigMap/default/selected"}},
		{name: "partial spec matches", specs: []v1alpha1.TestResourceSpec{selected, absent}, wantPass: 1, wantFail: 1, wantResources: []string{selectedPath, "v1/ConfigMap/default/absent"}},
		{name: "name selector", resources: []string{"selected"}, wantPass: 1, wantResources: []string{selectedPath}},
		{name: "namespace and name selector", resources: []string{"default/selected"}, wantPass: 1, wantResources: []string{selectedPath}},
		{name: "full key selector", resources: []string{selectedKey}, wantPass: 1, wantResources: []string{selectedPath}},
		{name: "absent name selector", resources: []string{"absent"}, wantFail: 1, wantResources: []string{"/absent"}},
		{name: "partial name matches", resources: []string{"selected", "absent"}, wantPass: 1, wantFail: 1, wantResources: []string{selectedPath, "/absent"}},
		{name: "overlapping selectors", resources: []string{"selected", "default/selected"}, specs: []v1alpha1.TestResourceSpec{selected, selected}, wantPass: 1, wantResources: []string{selectedPath}},
		{name: "mixed distinct matching selectors", resources: []string{"selected"}, specs: []v1alpha1.TestResourceSpec{unrelated}, wantPass: 1, wantFail: 1, wantResources: []string{selectedPath, unrelatedPath}},
		{name: "matching name and missing spec", resources: []string{"selected"}, specs: []v1alpha1.TestResourceSpec{absent}, wantPass: 1, wantFail: 1, wantResources: []string{selectedPath, "v1/ConfigMap/default/absent"}},
		{name: "missing name and matching spec", resources: []string{"absent"}, specs: []v1alpha1.TestResourceSpec{selected}, wantPass: 1, wantFail: 1, wantResources: []string{"/absent", selectedPath}},
		{name: "repeated missing name", resources: []string{"absent", "absent"}, wantFail: 1, wantResources: []string{"/absent"}},
		{name: "missing names without known identity", resources: []string{"absent", "default/absent"}, wantFail: 2, wantResources: []string{"/absent", "default/absent"}},
		{name: "missing aliases with one explicit identity", resources: []string{"absent", "default/absent", "v1,ConfigMap,default,absent"}, specs: []v1alpha1.TestResourceSpec{absent}, wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
		{name: "missing name and explicit spec", resources: []string{"absent"}, specs: []v1alpha1.TestResourceSpec{absent}, wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
		{name: "missing qualified name and explicit spec", resources: []string{"default/absent"}, specs: []v1alpha1.TestResourceSpec{absent}, wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
		{name: "missing name with different namespace", resources: []string{"other/absent"}, specs: []v1alpha1.TestResourceSpec{absent}, wantFail: 2, wantResources: []string{"other/absent", "v1/ConfigMap/default/absent"}},
		{name: "ambiguous missing name across namespaces", resources: []string{"absent"}, specs: []v1alpha1.TestResourceSpec{absent, absentOtherNamespace}, wantFail: 3, wantResources: []string{"/absent", "v1/ConfigMap/default/absent", "v1/ConfigMap/other/absent"}},
		{name: "ambiguous missing qualified name across kinds", resources: []string{"default/absent"}, specs: []v1alpha1.TestResourceSpec{absent, absentOtherKind}, wantFail: 3, wantResources: []string{"default/absent", "v1/ConfigMap/default/absent", "v1/Secret/default/absent"}},
		{name: "missing spec with optional kind", specs: []v1alpha1.TestResourceSpec{absentUnspecifiedKind}, wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
		{name: "no selector", wantPass: 1, wantFail: 1, wantResources: []string{selectedPath, unrelatedPath}},
		{name: "empty selectors", resources: []string{}, specs: []v1alpha1.TestResourceSpec{}, wantPass: 1, wantFail: 1, wantResources: []string{selectedPath, unrelatedPath}},
		{name: "optional kind", specs: []v1alpha1.TestResourceSpec{unspecifiedKind}, wantPass: 1, wantResources: []string{selectedPath}},
		{
			name: "grouped resource", kind: "Deployment", specs: []v1alpha1.TestResourceSpec{grouped},
			trigger:  map[string][]engineapi.EngineResponse{"apps/v1,Deployment,default,selected": {selectionResponse("apps/v1,Deployment,default,selected", true)}},
			wantPass: 1, wantResources: []string{"apps/v1/Deployment/default/selected"},
		},
		{
			name: "target response", specs: []v1alpha1.TestResourceSpec{selected},
			trigger:  map[string][]engineapi.EngineResponse{},
			target:   map[string][]engineapi.EngineResponse{selectedKey: {selectionResponse(selectedKey, true)}},
			wantPass: 1, wantResources: []string{selectedPath},
		},
		{
			name: "shared trigger and target key", specs: []v1alpha1.TestResourceSpec{selected},
			target:   map[string][]engineapi.EngineResponse{selectedKey: {selectionResponse(selectedKey, true)}},
			wantPass: 2, wantResources: []string{selectedPath, selectedPath},
		},
		{
			name: "missing resource with invalid policy", specs: []v1alpha1.TestResourceSpec{absent},
			skipped:  map[string]string{"require-owner": "invalid policy"},
			wantSkip: 1, wantResources: []string{"v1/ConfigMap/default/absent"},
		},
		{
			name: "cluster-scoped resource", kind: "Namespace",
			specs:    []v1alpha1.TestResourceSpec{{Version: "v1", Kind: "Namespace", Name: "team-a"}},
			trigger:  map[string][]engineapi.EngineResponse{"v1,Namespace,,team-a": {selectionResponse("v1,Namespace,,team-a", true)}},
			wantPass: 1, wantResources: []string{"v1/Namespace/team-a"},
		},
		{name: "operation-specific response", specs: []v1alpha1.TestResourceSpec{selected}, operation: "UPDATE", wantPass: 1, wantResources: []string{selectedPath}},
		{name: "operation-specific missing resource", specs: []v1alpha1.TestResourceSpec{absent}, operation: "UPDATE", wantFail: 1, wantResources: []string{"v1/ConfigMap/default/absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trigger := tc.trigger
			if trigger == nil {
				trigger = map[string][]engineapi.EngineResponse{
					selectedKey:  {selectionResponse(selectedKey, true)},
					unrelatedKey: {selectionResponse(unrelatedKey, false)},
				}
			}
			responses := &TestResponse{Trigger: trigger, Target: tc.target, SkippedPolicies: tc.skipped}
			if tc.operation != "" {
				responses.TriggerByOperation = map[string]map[string][]engineapi.EngineResponse{
					tc.operation: {selectedKey: {selectionResponse(selectedKey, true)}},
				}
			}
			kind := tc.kind
			if kind == "" {
				kind = "ConfigMap"
			}
			result := v1alpha1.TestResult{
				TestResultBase: v1alpha1.TestResultBase{
					Policy: "require-owner", Kind: kind, IsValidatingPolicy: true,
					Result: openreportsv1alpha1.Result("pass"), Operation: tc.operation,
				},
				TestResultData: v1alpha1.TestResultData{Resources: tc.resources, ResourceSpecs: tc.specs},
			}
			var counts resultCounts
			var results table.Table
			require.NoError(t, printTestResult([]v1alpha1.TestResult{result}, responses, &counts, &results, nil, "", true))
			assert.Equal(t, tc.wantPass, counts.Pass)
			assert.Equal(t, tc.wantFail, counts.Fail)
			assert.Equal(t, tc.wantSkip, counts.Skip)
			var resources []string
			for _, row := range results.RawRows {
				resources = append(resources, row.Resource)
				if row.IsFailure && row.Resource != unrelatedPath {
					assert.Equal(t, "Not found", row.Reason)
				}
				if row.Result == "Skip" {
					assert.Equal(t, "Invalid Policy", row.Reason)
				}
			}
			assert.ElementsMatch(t, tc.wantResources, resources)
		})
	}
}
