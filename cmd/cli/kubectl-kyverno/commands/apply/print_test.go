package apply

import (
	"bytes"
	"context"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kyvernoreports "github.com/kyverno/kyverno/pkg/utils/report"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

func Test_policyKindForSource(t *testing.T) {
	tests := []struct {
		source string
		want   string
	}{
		{kyvernoreports.SourceValidatingPolicy, "ValidatingPolicy"},
		{kyvernoreports.SourceImageValidatingPolicy, "ImageValidatingPolicy"},
		{kyvernoreports.SourceMutatingPolicy, "MutatingPolicy"},
		{kyvernoreports.SourceGeneratingPolicy, "GeneratingPolicy"},
		{kyvernoreports.SourceValidatingAdmissionPolicy, ""},
		{kyvernoreports.SourceMutatingAdmissionPolicy, ""},
		{"", ""},
		{"unknown-source", ""},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			assert.Equal(t, tt.want, policyKindForSource(tt.source))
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
		err := printException(&buf, result, 0, "yaml")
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
		err := printException(&buf, result, 0, "yaml")
		require.NoError(t, err)

		var exception policiesv1beta1.PolicyException
		require.NoError(t, yaml.Unmarshal(bytes.TrimPrefix(buf.Bytes(), []byte("---\n")), &exception))

		require.Len(t, exception.Spec.PolicyRefs, 1)
		assert.Equal(t, "require-labels", exception.Spec.PolicyRefs[0].Name)
		assert.Equal(t, "ValidatingPolicy", exception.Spec.PolicyRefs[0].Kind)

		require.Len(t, exception.Spec.MatchConditions, 1)
		expression := exception.Spec.MatchConditions[0].Expression
		assert.Contains(t, expression, `object.kind in ["CronJob", "Job", "Pod"]`)
		assert.Contains(t, expression, `object.metadata.name == "my-cronjob"`)
		assert.Contains(t, expression, `object.metadata.name.startsWith("my-cronjob-")`)
		compileMatchExpression(t, expression)
	})
}

func Test_buildExceptionMatchExpressionWithEndpoint(t *testing.T) {
	tests := []struct {
		name      string
		kinds     []string
		names     []string
		namespace string
		endpoint  engineapi.RequestEndpoint
		want      string
	}{
		{
			name:      "CRD subresource constrains group, version, resource, and subResource",
			kinds:     []string{"Widget"},
			names:     []string{"demo"},
			namespace: "default",
			endpoint: engineapi.RequestEndpoint{
				Resource:    schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"},
				Subresource: "status",
			},
			want: `object.kind in ["Widget"] && request.resource.group == "alpha.example.com" && request.resource.version == "v1" && request.resource.resource == "widgets" && has(request.subResource) && request.subResource == "status" && (object.metadata.name == "demo") && object.metadata.namespace == "default"`,
		},
		{
			name:      "CRD parent resource excludes subresources",
			kinds:     []string{"Widget"},
			names:     []string{"demo"},
			namespace: "default",
			endpoint: engineapi.RequestEndpoint{
				Resource: schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"},
			},
			want: `object.kind in ["Widget"] && request.resource.group == "alpha.example.com" && request.resource.version == "v1" && request.resource.resource == "widgets" && (!has(request.subResource) || request.subResource == "") && (object.metadata.name == "demo") && object.metadata.namespace == "default"`,
		},
		{
			name:      "core group parent resource constrains empty group and no subresource",
			kinds:     []string{"Pod"},
			names:     []string{"my-pod"},
			namespace: "default",
			endpoint: engineapi.RequestEndpoint{
				Resource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
			},
			want: `object.kind in ["Pod"] && (!has(request.resource.group) || request.resource.group == "") && request.resource.version == "v1" && request.resource.resource == "pods" && (!has(request.subResource) || request.subResource == "") && (object.metadata.name == "my-pod") && object.metadata.namespace == "default"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildExceptionMatchExpressionWithEndpoint(tt.kinds, tt.names, tt.namespace, tt.endpoint)
			assert.Equal(t, tt.want, got)
			compileMatchExpression(t, got)
		})
	}
}

func Test_printExceptions_EndpointIsolation(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: policiesv1beta1.SchemeGroupVersion.String(),
			Kind:       "ValidatingPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "require-allowed",
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"alpha.example.com", "beta.example.com"},
								APIVersions: []string{"v1"},
								Resources:   []string{"widgets", "widgets/status", "widgets/resize"},
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{
					Expression: "object.spec.allowed == true",
					Message:    "widget must be allowed",
				},
			},
		},
	}

	alphaGVR := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"}
	alphaWidget := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "alpha.example.com/v1",
			"kind":       "Widget",
			"metadata": map[string]any{
				"name":      "demo",
				"namespace": "default",
			},
			"spec": map[string]any{
				"allowed": false,
			},
		},
	}
	betaWidget := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "beta.example.com/v1",
			"kind":       "Widget",
			"metadata": map[string]any{
				"name":      "demo",
				"namespace": "default",
			},
			"spec": map[string]any{
				"allowed": false,
			},
		},
	}

	resp := engineapi.EngineResponse{
		Resource: alphaWidget,
		PolicyResponse: engineapi.PolicyResponse{
			Rules: []engineapi.RuleResponse{
				*engineapi.RuleFail("require-allowed", engineapi.Validation, "widget must be allowed", nil),
			},
		},
	}.
		WithPolicy(engineapi.NewValidatingPolicyFromLike(policy)).
		WithRequestEndpoint(alphaGVR, "status")

	var buf bytes.Buffer
	printExceptions(&buf, []engineapi.EngineResponse{resp}, false, "yaml", 0)

	var exception policiesv1beta1.PolicyException
	require.NoError(t, yaml.Unmarshal(bytes.TrimPrefix(buf.Bytes(), []byte("---\n")), &exception))
	assert.Empty(t, validation.IsDNS1123Subdomain(exception.Name))
	assert.LessOrEqual(t, len(exception.Name), validation.DNS1123SubdomainMaxLength)
	assert.Contains(t, exception.Name, "alpha-example-com-v1-widgets-status-")
	require.Len(t, exception.Spec.MatchConditions, 1)
	compileMatchExpression(t, exception.Spec.MatchConditions[0].Expression)

	provider, err := vpolengine.NewProvider(
		vpolcompiler.NewCompiler(),
		[]policiesv1beta1.ValidatingPolicyLike{policy},
		[]*policiesv1beta1.PolicyException{&exception},
		celengine.ExceptionScopeAll,
	)
	require.NoError(t, err)
	eng := vpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	cases := []struct {
		name        string
		resource    unstructured.Unstructured
		gvr         schema.GroupVersionResource
		subresource string
		wantStatus  engineapi.RuleStatus
	}{
		{
			name:        "matching alpha widgets/status is exempted",
			resource:    alphaWidget,
			gvr:         alphaGVR,
			subresource: "status",
			wantStatus:  engineapi.RuleStatusSkip,
		},
		{
			name:        "alpha parent widgets still fails",
			resource:    alphaWidget,
			gvr:         alphaGVR,
			subresource: "",
			wantStatus:  engineapi.RuleStatusFail,
		},
		{
			name:        "alpha sibling subresource widgets/resize still fails",
			resource:    alphaWidget,
			gvr:         alphaGVR,
			subresource: "resize",
			wantStatus:  engineapi.RuleStatusFail,
		},
		{
			name:        "cross-group beta widgets/status still fails",
			resource:    betaWidget,
			gvr:         schema.GroupVersionResource{Group: "beta.example.com", Version: "v1", Resource: "widgets"},
			subresource: "status",
			wantStatus:  engineapi.RuleStatusFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := tc.resource.DeepCopy()
			req := celengine.Request(
				nil,
				obj.GroupVersionKind(),
				tc.gvr,
				tc.subresource,
				obj.GetName(),
				obj.GetNamespace(),
				admissionv1.Create,
				authenticationv1.UserInfo{},
				obj,
				nil,
				false,
				nil,
			)
			evalResp, err := eng.Handle(context.Background(), req, nil)
			require.NoError(t, err)
			require.Len(t, evalResp.Policies, 1)
			require.Len(t, evalResp.Policies[0].Rules, 1)
			assert.Equal(t, tc.wantStatus, evalResp.Policies[0].Rules[0].Status())
		})
	}
}

func Test_printExceptions_CrossGroupDistinctNames(t *testing.T) {
	policy := &policiesv1beta1.ValidatingPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: policiesv1beta1.SchemeGroupVersion.String(),
			Kind:       "ValidatingPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "require-allowed",
		},
	}

	makeWidget := func(group string) unstructured.Unstructured {
		return unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": group + "/v1",
				"kind":       "Widget",
				"metadata": map[string]any{
					"name":      "shared",
					"namespace": "default",
				},
			},
		}
	}

	alphaGVR := schema.GroupVersionResource{Group: "alpha.example.com", Version: "v1", Resource: "widgets"}
	betaGVR := schema.GroupVersionResource{Group: "beta.example.com", Version: "v1", Resource: "widgets"}
	wrapped := engineapi.NewValidatingPolicyFromLike(policy)

	responses := []engineapi.EngineResponse{
		engineapi.EngineResponse{
			Resource: makeWidget("alpha.example.com"),
			PolicyResponse: engineapi.PolicyResponse{
				Rules: []engineapi.RuleResponse{
					*engineapi.RuleFail("require-allowed", engineapi.Validation, "widget must be allowed", nil),
				},
			},
		}.WithPolicy(wrapped).WithRequestEndpoint(alphaGVR, ""),
		engineapi.EngineResponse{
			Resource: makeWidget("beta.example.com"),
			PolicyResponse: engineapi.PolicyResponse{
				Rules: []engineapi.RuleResponse{
					*engineapi.RuleFail("require-allowed", engineapi.Validation, "widget must be allowed", nil),
				},
			},
		}.WithPolicy(wrapped).WithRequestEndpoint(betaGVR, ""),
	}

	var buf bytes.Buffer
	printExceptions(&buf, responses, false, "yaml", 0)

	docs := strings.Split(strings.TrimSpace(buf.String()), "\n---")
	require.Len(t, docs, 2)

	exceptions := make([]policiesv1beta1.PolicyException, 0, 2)
	for _, doc := range docs {
		trimmed := strings.TrimPrefix(strings.TrimSpace(doc), "---\n")
		if trimmed == "" {
			continue
		}
		var exc policiesv1beta1.PolicyException
		require.NoError(t, yaml.Unmarshal([]byte(trimmed), &exc))
		assert.Empty(t, validation.IsDNS1123Subdomain(exc.Name), "invalid DNS name %q", exc.Name)
		assert.LessOrEqual(t, len(exc.Name), validation.DNS1123SubdomainMaxLength)
		compileMatchExpression(t, exc.Spec.MatchConditions[0].Expression)
		exceptions = append(exceptions, exc)
	}
	require.Len(t, exceptions, 2)
	assert.NotEqual(t, exceptions[0].Name, exceptions[1].Name)
	assert.Contains(t, exceptions[0].Spec.MatchConditions[0].Expression, `request.resource.group == "alpha.example.com"`)
	assert.Contains(t, exceptions[1].Spec.MatchConditions[0].Expression, `request.resource.group == "beta.example.com"`)

	t.Run("long names remain DNS-safe, bounded, and distinct across groups", func(t *testing.T) {
		longPolicy := strings.Repeat("p", 180)
		longGroupA := strings.Repeat("a", 80) + ".example.com"
		longGroupB := strings.Repeat("b", 80) + ".example.com"
		nameA := exceptionName(longPolicy, "rule", "default", "shared", engineapi.RequestEndpoint{
			Resource: schema.GroupVersionResource{Group: longGroupA, Version: "v1", Resource: "widgets"},
		})
		nameB := exceptionName(longPolicy, "rule", "default", "shared", engineapi.RequestEndpoint{
			Resource: schema.GroupVersionResource{Group: longGroupB, Version: "v1", Resource: "widgets"},
		})
		assert.Empty(t, validation.IsDNS1123Subdomain(nameA))
		assert.Empty(t, validation.IsDNS1123Subdomain(nameB))
		assert.LessOrEqual(t, len(nameA), validation.DNS1123SubdomainMaxLength)
		assert.LessOrEqual(t, len(nameB), validation.DNS1123SubdomainMaxLength)
		assert.NotEqual(t, nameA, nameB)
	})

	t.Run("truncated names with the same 32-bit digest stay distinct", func(t *testing.T) {
		endpoint := engineapi.RequestEndpoint{
			Resource: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"},
		}
		policy := strings.Repeat("p", 245)
		first := exceptionName(policy, "validation", "default", "obj-15814", endpoint)
		second := exceptionName(policy, "validation", "default", "obj-25760", endpoint)
		assert.NotEqual(t, first, second)
		assert.Empty(t, validation.IsDNS1123Subdomain(first))
		assert.Empty(t, validation.IsDNS1123Subdomain(second))
	})

	t.Run("sanitization and prefix truncation preserve uniqueness", func(t *testing.T) {
		cmEndpoint := engineapi.RequestEndpoint{
			Resource: schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
		}
		nameDot := exceptionName("check-cm", "check-cm", "default", "a.b", cmEndpoint)
		nameDash := exceptionName("check-cm", "check-cm", "default", "a-b", cmEndpoint)
		assert.Empty(t, validation.IsDNS1123Subdomain(nameDot))
		assert.Empty(t, validation.IsDNS1123Subdomain(nameDash))
		assert.NotEqual(t, nameDot, nameDash)

		longPrefix := strings.Repeat("x", 240)
		longOne := exceptionName("check-cm", "check-cm", "default", longPrefix+"-one", cmEndpoint)
		longTwo := exceptionName("check-cm", "check-cm", "default", longPrefix+"-two", cmEndpoint)
		assert.Empty(t, validation.IsDNS1123Subdomain(longOne))
		assert.Empty(t, validation.IsDNS1123Subdomain(longTwo))
		assert.LessOrEqual(t, len(longOne), validation.DNS1123SubdomainMaxLength)
		assert.LessOrEqual(t, len(longTwo), validation.DNS1123SubdomainMaxLength)
		assert.NotEqual(t, longOne, longTwo)
	})
}
