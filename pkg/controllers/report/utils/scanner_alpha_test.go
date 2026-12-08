package utils

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/logging"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// Exercise the alpha Chainsaw fixtures through the same conversion, scanner,
// and report-result construction used by the background controller.
func TestScanResource_AlphaMutatingAdmissionPolicyMatchResources(t *testing.T) {
	t.Parallel()

	namespaces := map[string]*corev1.Namespace{}
	var namespaceObjects []runtime.Object
	for _, object := range readAlphaMatchResourcesFixture(t, "namespaces.yaml") {
		var namespace corev1.Namespace
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &namespace))
		namespaces[namespace.Name] = &namespace
		namespaceObjects = append(namespaceObjects, &namespace)
	}
	client := dclient.NewFakeClientWithDisco(
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		kubefake.NewSimpleClientset(namespaceObjects...),
		dclient.NewFakeDiscoveryClient(nil),
	)
	var alphaPolicies []admissionregistrationv1alpha1.MutatingAdmissionPolicy
	var alphaBindings []admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding
	for _, object := range readAlphaMatchResourcesFixture(t, "policy.yaml") {
		switch object.GetKind() {
		case "MutatingAdmissionPolicy":
			var policy admissionregistrationv1alpha1.MutatingAdmissionPolicy
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &policy))
			alphaPolicies = append(alphaPolicies, policy)
		case "MutatingAdmissionPolicyBinding":
			var binding admissionregistrationv1alpha1.MutatingAdmissionPolicyBinding
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &binding))
			alphaBindings = append(alphaBindings, binding)
		default:
			t.Fatalf("unexpected fixture kind %q", object.GetKind())
		}
	}
	wantReports := map[string]unstructured.Unstructured{}
	for _, report := range readAlphaMatchResourcesFixture(t, "reports-assert.yaml") {
		name, found, err := unstructured.NestedString(report.Object, "scope", "name")
		require.NoError(t, err)
		require.True(t, found)
		wantReports[report.GetNamespace()+"/"+name] = report
	}
	resources := readAlphaMatchResourcesFixture(t, "resources.yaml")
	require.Len(t, resources, 5, "cover a match and each of the four selectors independently")
	require.Len(t, wantReports, len(resources))
	for _, resource := range resources {
		t.Run(resource.GetNamespace()+"/"+resource.GetName(), func(t *testing.T) {
			t.Parallel()
			var policies []engineapi.GenericPolicy
			for _, policy := range alphaPolicies {
				policies = append(policies, engineapi.NewMutatingAdmissionPolicyAlpha(&policy))
			}
			bindings := engineapi.ConvertMutatingAdmissionPolicyBindingsAlpha(alphaBindings)
			scanner := NewScanner(logging.GlobalLogger(), config.NewDefaultConfiguration(false), client, nil, nil, nil, nil, celengine.ExceptionScopeAll)
			results := scanner.ScanResource(t.Context(), resource, schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, "", namespaces[resource.GetNamespace()], nil, bindings, nil, policies...)
			require.Len(t, results, len(policies))
			// Compare actual report results, rather than the converted selector fields.
			gotResults := map[string]map[string]any{}
			for _, result := range results {
				require.NoError(t, result.Error)
				require.NotNil(t, result.EngineResponse)
				for _, rule := range result.EngineResponse.PolicyResponse.Rules {
					reported := reportutils.ToPolicyReportResult(result.EngineResponse.Policy(), rule, nil)
					gotResults[reported.Policy] = map[string]any{
						"result": string(reported.Result), "message": reported.Description,
						"source": reported.Source, "rule": reported.Rule,
						"properties": reported.Properties,
					}
				}
			}
			want := wantReports[resource.GetNamespace()+"/"+resource.GetName()]
			wantResults, found, err := unstructured.NestedSlice(want.Object, "results")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, gotResults, len(wantResults), "only matching policies may produce report results")
			for _, value := range wantResults {
				wantResult := value.(map[string]any)
				name := wantResult["policy"].(string)
				got, found := gotResults[name]
				require.True(t, found, "missing report result for %s", name)
				for field, expected := range wantResult {
					if field == "policy" {
						continue
					}
					if field == "properties" {
						for key, value := range expected.(map[string]any) {
							assert.Equal(t, value, got[field].(map[string]string)[key])
						}
					} else {
						assert.Equal(t, expected, got[field], "%s.%s", name, field)
					}
				}
			}
		})
	}
}

func readAlphaMatchResourcesFixture(t *testing.T, name string) []unstructured.Unstructured {
	t.Helper()
	path := filepath.Join("../../../../test/conformance/chainsaw/mutating-admission-policy-reports-alpha/background/match-resources", name)
	file, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, file.Close()) })
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	var objects []unstructured.Unstructured
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object)
		if err == io.EOF {
			return objects
		}
		require.NoError(t, err)
		if len(object.Object) != 0 {
			objects = append(objects, object)
		}
	}
}
