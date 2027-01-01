package apply

import (
	"bytes"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kyvernoreports "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func Test_policyKindForSource(t *testing.T) {
	tests := []struct {
		source     string
		namespaced bool
		want       string
	}{
		{kyvernoreports.SourceValidatingPolicy, false, "ValidatingPolicy"},
		{kyvernoreports.SourceImageValidatingPolicy, false, "ImageValidatingPolicy"},
		{kyvernoreports.SourceMutatingPolicy, false, "MutatingPolicy"},
		{kyvernoreports.SourceGeneratingPolicy, false, "GeneratingPolicy"},
		{kyvernoreports.SourceValidatingPolicy, true, "NamespacedValidatingPolicy"},
		{kyvernoreports.SourceImageValidatingPolicy, true, "NamespacedImageValidatingPolicy"},
		{kyvernoreports.SourceMutatingPolicy, true, "NamespacedMutatingPolicy"},
		{kyvernoreports.SourceGeneratingPolicy, true, "NamespacedGeneratingPolicy"},
		{kyvernoreports.SourceValidatingAdmissionPolicy, false, ""},
		{kyvernoreports.SourceMutatingAdmissionPolicy, false, ""},
		{kyvernoreports.SourceValidatingAdmissionPolicy, true, ""},
		{kyvernoreports.SourceMutatingAdmissionPolicy, true, ""},
		{"", false, ""},
		{"", true, ""},
		{"unknown-source", false, ""},
		{"unknown-source", true, ""},
	}
	for _, tt := range tests {
		name := tt.source + "/cluster"
		if tt.namespaced {
			name = tt.source + "/namespaced"
		}
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, policyKindForSource(tt.source, tt.namespaced))
		})
	}
}

func compileMatchExpression(t *testing.T, expression string) {
	t.Helper()
	errs := compiler.CompilePolicyExceptionMatchConditions([]admissionregistrationv1.MatchCondition{
		{Name: "match-resource", Expression: expression},
	}, nil)
	assert.Empty(t, errs, "expression %q failed to compile: %v", expression, errs)
}

func Test_buildExceptionMatchExpression(t *testing.T) {
	tests := []struct {
		name      string
		kinds     []string
		names     []string
		namespace string
		want      string
	}{
		{
			name:  "exact name, no namespace",
			kinds: []string{"Pod"},
			names: []string{"my-pod"},
			want:  `object.kind in ["Pod"] && (object.metadata.name == "my-pod")`,
		},
		{
			name:      "exact name with namespace",
			kinds:     []string{"Pod"},
			names:     []string{"my-pod"},
			namespace: "default",
			want:      `object.kind in ["Pod"] && (object.metadata.name == "my-pod") && object.metadata.namespace == "default"`,
		},
		{
			name:  "trailing wildcard name uses startsWith",
			kinds: []string{"CronJob", "Job", "Pod"},
			names: []string{"my-cronjob", "my-cronjob-*"},
			want:  `object.kind in ["CronJob", "Job", "Pod"] && (object.metadata.name == "my-cronjob" || object.metadata.name.startsWith("my-cronjob-"))`,
		},
		{
			name:  "no names",
			kinds: []string{"Pod"},
			names: nil,
			want:  `object.kind in ["Pod"]`,
		},
		{
			name:      "quotes and backslashes in name and namespace",
			kinds:     []string{"Pod"},
			names:     []string{`weird"name\here`},
			namespace: `weird"ns\here`,
			want:      `object.kind in ["Pod"] && (object.metadata.name == "weird\"name\\here") && object.metadata.namespace == "weird\"ns\\here"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildExceptionMatchExpression(tt.kinds, tt.names, tt.namespace)
			assert.Equal(t, tt.want, got)
			compileMatchExpression(t, got)
		})
	}
}

func Test_printException(t *testing.T) {
	t.Run("unsupported source produces no output", func(t *testing.T) {
		var buf bytes.Buffer
		result := openreportsv1alpha1.ReportResult{
			Source: kyvernoreports.SourceValidatingAdmissionPolicy,
			Policy: "some-policy",
			Result: "fail",
			Subjects: []corev1.ObjectReference{
				{Kind: "Pod", Name: "my-pod", Namespace: "default"},
			},
		}
		err := printException(&buf, result, result.Policy, "", 0, "yaml")
		require.NoError(t, err)
		assert.Zero(t, buf.Len())
	})

	t.Run("autogen CronJob rule includes Job and Pod kinds and wildcard name", func(t *testing.T) {
		var buf bytes.Buffer
		result := openreportsv1alpha1.ReportResult{
			Source: kyvernoreports.SourceValidatingPolicy,
			Policy: "require-labels",
			Rule:   "autogen-check-labels",
			Result: "fail",
			Subjects: []corev1.ObjectReference{
				{Kind: "CronJob", Name: "my-cronjob", Namespace: "default"},
			},
		}
		err := printException(&buf, result, result.Policy, "", 0, "yaml")
		require.NoError(t, err)

		var exception policiesv1beta1.PolicyException
		require.NoError(t, yaml.Unmarshal(bytes.TrimPrefix(buf.Bytes(), []byte("---\n")), &exception))

		require.Len(t, exception.Spec.PolicyRefs, 1)
		assert.Equal(t, "require-labels", exception.Spec.PolicyRefs[0].Name)
		assert.Equal(t, "ValidatingPolicy", exception.Spec.PolicyRefs[0].Kind)

		assert.Empty(t, exception.Spec.Namespaces)
		assert.Empty(t, exception.Namespace)

		require.Len(t, exception.Spec.MatchConditions, 1)
		expression := exception.Spec.MatchConditions[0].Expression
		assert.Contains(t, expression, `object.kind in ["CronJob", "Job", "Pod"]`)
		assert.Contains(t, expression, `object.metadata.name == "my-cronjob"`)
		assert.Contains(t, expression, `object.metadata.name.startsWith("my-cronjob-")`)
		compileMatchExpression(t, expression)
	})

	t.Run("namespaced policy uses namespaced kind, namespace, and spec.namespaces", func(t *testing.T) {
		var buf bytes.Buffer
		result := openreportsv1alpha1.ReportResult{
			Source: kyvernoreports.SourceValidatingPolicy,
			Policy: "team-a/require-owner-label",
			Rule:   "validation",
			Result: "fail",
			Subjects: []corev1.ObjectReference{
				{Kind: "ConfigMap", Name: "demo", Namespace: "team-a"},
			},
		}
		err := printException(&buf, result, "require-owner-label", "team-a", 0, "yaml")
		require.NoError(t, err)

		var exception policiesv1beta1.PolicyException
		require.NoError(t, yaml.Unmarshal(bytes.TrimPrefix(buf.Bytes(), []byte("---\n")), &exception))

		assert.Equal(t, "require-owner-label-validation-team-a-demo", exception.GetName())
		assert.Equal(t, "team-a", exception.GetNamespace())
		assert.Equal(t, []string{"team-a"}, exception.Spec.Namespaces)
		require.Len(t, exception.Spec.PolicyRefs, 1)
		assert.Equal(t, "require-owner-label", exception.Spec.PolicyRefs[0].Name)
		assert.Equal(t, "NamespacedValidatingPolicy", exception.Spec.PolicyRefs[0].Kind)
		assert.Empty(t, exception.Validate())
	})
}

func Test_printExceptions(t *testing.T) {
	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "demo",
			"namespace": "team-a",
		},
	}}
	clusterPolicy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "require-owner-cluster"},
	}
	namespacedPolicy := &policiesv1beta1.NamespacedValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "require-owner-label", Namespace: "team-a"},
	}

	clusterResponse := engineapi.NewEngineResponse(resource, engineapi.NewValidatingPolicy(clusterPolicy), nil)
	clusterResponse.PolicyResponse.Add(
		engineapi.ExecutionStats{},
		*engineapi.RuleFail("validation", engineapi.Validation, "failed", nil),
	)
	namespacedResponse := engineapi.NewEngineResponse(resource, engineapi.NewNamespacedValidatingPolicy(namespacedPolicy), nil)
	namespacedResponse.PolicyResponse.Add(
		engineapi.ExecutionStats{},
		*engineapi.RuleFail("validation", engineapi.Validation, "failed", nil),
	)

	var buf bytes.Buffer
	printExceptions(&buf, []engineapi.EngineResponse{clusterResponse, namespacedResponse}, false, "yaml", 0)

	exceptions := map[string]policiesv1beta1.PolicyException{}
	for _, doc := range bytes.Split(buf.Bytes(), []byte("---\n")) {
		doc = bytes.TrimSpace(doc)
		if len(doc) == 0 {
			continue
		}
		var exception policiesv1beta1.PolicyException
		require.NoError(t, yaml.Unmarshal(doc, &exception))
		exceptions[exception.GetName()] = exception
	}

	require.Len(t, exceptions, 2)
	clusterException, ok := exceptions["require-owner-cluster-validation-team-a-demo"]
	require.True(t, ok)
	assert.Empty(t, clusterException.GetNamespace())
	assert.Empty(t, clusterException.Spec.Namespaces)
	require.Len(t, clusterException.Spec.PolicyRefs, 1)
	assert.Equal(t, "require-owner-cluster", clusterException.Spec.PolicyRefs[0].Name)
	assert.Equal(t, "ValidatingPolicy", clusterException.Spec.PolicyRefs[0].Kind)

	namespacedException, ok := exceptions["require-owner-label-validation-team-a-demo"]
	require.True(t, ok)
	assert.Equal(t, "team-a", namespacedException.GetNamespace())
	assert.Equal(t, []string{"team-a"}, namespacedException.Spec.Namespaces)
	require.Len(t, namespacedException.Spec.PolicyRefs, 1)
	assert.Equal(t, "require-owner-label", namespacedException.Spec.PolicyRefs[0].Name)
	assert.Equal(t, "NamespacedValidatingPolicy", namespacedException.Spec.PolicyRefs[0].Kind)
	assert.Empty(t, namespacedException.Validate())
}
