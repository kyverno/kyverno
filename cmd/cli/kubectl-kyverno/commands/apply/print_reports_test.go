package apply

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

func reportResponse(name, namespace string) engineapi.EngineResponse {
	metadata := metav1.ObjectMeta{Name: name, Namespace: namespace}
	var policy engineapi.GenericPolicy
	if namespace == "" {
		policy = engineapi.NewValidatingPolicy(&policiesv1beta1.ValidatingPolicy{ObjectMeta: metadata})
	} else {
		policy = engineapi.NewNamespacedValidatingPolicy(&policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metadata})
	}
	resourceNamespace := namespace
	if resourceNamespace == "" {
		resourceNamespace = "team-a"
	}
	response := engineapi.NewEngineResponse(unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "demo",
			"namespace": resourceNamespace,
		},
	}}, policy, nil)
	response.PolicyResponse.Add(engineapi.ExecutionStats{}, *engineapi.RulePass("validation", engineapi.Validation, "success", nil))
	return response
}

func TestPrintReportsOutputFormats(t *testing.T) {
	t.Parallel()
	clusterA := reportResponse("cluster-a", "")
	clusterB := reportResponse("cluster-b", "")
	namespacedA := reportResponse("require-owner", "team-a")
	namespacedB := reportResponse("require-owner", "team-b")

	type expectedReport struct {
		kind      string
		name      string
		namespace string
		policies  []string
	}
	cluster := expectedReport{kind: "ClusterReport", name: "merged", policies: []string{"cluster-a"}}
	namespaceA := expectedReport{kind: "Report", name: "require-owner", namespace: "team-a", policies: []string{"team-a/require-owner"}}
	namespaceB := expectedReport{kind: "Report", name: "require-owner", namespace: "team-b", policies: []string{"team-b/require-owner"}}

	for _, tc := range []struct {
		name      string
		responses []engineapi.EngineResponse
		want      []expectedReport
	}{
		{name: "empty"},
		{name: "cluster", responses: []engineapi.EngineResponse{clusterA}, want: []expectedReport{cluster}},
		{
			name:      "merged cluster reports",
			responses: []engineapi.EngineResponse{clusterA, clusterB},
			want:      []expectedReport{{kind: "ClusterReport", name: "merged", policies: []string{"cluster-a", "cluster-b"}}},
		},
		{name: "namespaced", responses: []engineapi.EngineResponse{namespacedA}, want: []expectedReport{namespaceA}},
		{
			name:      "same policy name in different namespaces",
			responses: []engineapi.EngineResponse{namespacedA, namespacedB},
			want:      []expectedReport{namespaceA, namespaceB},
		},
		{
			name:      "mixed scopes",
			responses: []engineapi.EngineResponse{clusterA, namespacedA, namespacedB},
			want:      []expectedReport{cluster, namespaceA, namespaceB},
		},
	} {
		for _, format := range []string{"json", "yaml"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				t.Parallel()
				var output bytes.Buffer
				printReports(&output, tc.responses, false, format)
				if len(tc.want) == 0 {
					assert.Empty(t, output.String())
					return
				}

				var decode func(interface{}) error
				if format == "json" {
					// Decode through EOF: checking only the first value misses separators
					// between the cluster report and subsequent namespaced reports.
					decode = json.NewDecoder(&output).Decode
				} else {
					decode = yamlutil.NewYAMLToJSONDecoder(&output).Decode
				}
				var reports []openreportsv1alpha1.Report
				for {
					var report openreportsv1alpha1.Report
					err := decode(&report)
					if err == io.EOF {
						break
					}
					require.NoError(t, err)
					reports = append(reports, report)
				}
				require.Len(t, reports, len(tc.want))
				var actual []expectedReport
				for _, report := range reports {
					assert.Equal(t, "openreports.io/v1alpha1", report.APIVersion)
					assert.Equal(t, len(report.Results), report.Summary.Pass)
					assert.Zero(t, report.Summary.Fail)
					assert.Zero(t, report.Summary.Warn)
					assert.Zero(t, report.Summary.Error)
					assert.Zero(t, report.Summary.Skip)
					var policies []string
					for _, result := range report.Results {
						assert.Equal(t, openreportsv1alpha1.Result("pass"), result.Result)
						assert.Equal(t, "validation", result.Rule)
						require.Len(t, result.Subjects, 1)
						assert.Equal(t, "ConfigMap", result.Subjects[0].Kind)
						assert.Equal(t, "demo", result.Subjects[0].Name)
						if report.Namespace != "" {
							assert.Equal(t, report.Namespace, result.Subjects[0].Namespace)
						}
						policies = append(policies, result.Policy)
					}
					// Policy aggregation is map-backed; neither report nor result order
					// is part of the output contract.
					for _, want := range tc.want {
						if report.Kind == want.kind && report.Name == want.name && report.Namespace == want.namespace {
							assert.ElementsMatch(t, want.policies, policies)
							actual = append(actual, want)
							break
						}
					}
				}
				assert.ElementsMatch(t, tc.want, actual)
			})
		}
	}
}
