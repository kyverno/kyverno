package engine

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A controller rule must reach the pod template however the policy reads object.
func TestHandle_AliasedObject_PodControllers(t *testing.T) {
	t.Parallel()
	podSpec := func(hostNetwork bool) map[string]any {
		return map[string]any{
			"hostNetwork": hostNetwork,
			"containers":  []any{map[string]any{"name": "web", "image": "nginx:1.27"}},
		}
	}
	podTemplate := func(hostNetwork bool) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": "from-template", "labels": map[string]any{"tier": "frontend"}},
			"spec":     podSpec(hostNetwork),
		}
	}
	workload := func(apiVersion, kind string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata":   map[string]any{"name": "web", "namespace": "default"},
			"spec":       spec,
		}}
	}
	deployment := func(hostNetwork bool) *unstructured.Unstructured {
		return workload("apps/v1", "Deployment", map[string]any{"template": podTemplate(hostNetwork)})
	}
	cronJob := func(hostNetwork bool) *unstructured.Unstructured {
		return workload("batch/v1", "CronJob", map[string]any{"jobTemplate": map[string]any{"spec": map[string]any{"template": podTemplate(hostNetwork)}}})
	}

	policies := map[string]struct {
		matchConditions   []admissionregistrationv1.MatchCondition
		variables         []admissionregistrationv1.Variable
		expression        string
		messageExpression string
	}{
		// only the message needs extraction, so match conditions must still see the workload's request
		"alias in message only": {
			matchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "workload-request",
				Expression: "request.kind.kind != 'Pod' && request.requestKind.kind == request.kind.kind && request.resource.resource != 'pods' && request.requestResource.resource == request.resource.resource && request.name == 'web'",
			}, {
				Name:       "workload-object",
				Expression: "object.kind == request.kind.kind && request.object.kind == request.kind.kind && request.object.apiVersion != 'v1' && request.object.metadata.name == 'web' && object.metadata.labels.tier == 'frontend'",
			}},
			expression:        "!object.spec.?hostNetwork.orValue(false)",
			messageExpression: "cel.bind(p, object, 'hostNetwork is ' + string(p.spec.hostNetwork))",
		},
		"variable": {
			variables:  []admissionregistrationv1.Variable{{Name: "pod", Expression: "object"}},
			expression: "!variables.pod.spec.?hostNetwork.orValue(false)",
		},
		"bound request":   {expression: "cel.bind(r, request, !r.object.spec.?hostNetwork.orValue(false))"},
		"parenthesized":   {expression: "!(object)['spec'].?hostNetwork.orValue(false)"},
		"shadowed object": {expression: "[{'spec': {'hostNetwork': true}}].all(object, object.spec.hostNetwork) && !object.spec.?hostNetwork.orValue(false)"},
	}
	resources := []struct {
		name     string
		object   *unstructured.Unstructured
		resource string
		want     engineapi.RuleStatus
	}{
		{name: "violating deployment", object: deployment(true), resource: "deployments", want: engineapi.RuleStatusFail},
		{name: "violating cronjob", object: cronJob(true), resource: "cronjobs", want: engineapi.RuleStatusFail},
		{name: "compliant deployment", object: deployment(false), resource: "deployments", want: engineapi.RuleStatusPass},
	}

	for policyName, p := range policies {
		policy := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "disallow-host-network"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}}},
				MatchConditions: p.matchConditions,
				Variables:       p.variables,
				Validations:     []admissionregistrationv1.Validation{{Expression: p.expression, MessageExpression: p.messageExpression}},
			},
		}
		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
		require.NoError(t, err)
		eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

		for _, r := range resources {
			t.Run(policyName+"/"+r.name, func(t *testing.T) {
				t.Parallel()
				gvk := r.object.GroupVersionKind()
				req := celengine.Request(nil, gvk, schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: r.resource},
					"", "web", "default", admissionv1.Create, authenticationv1.UserInfo{}, r.object, nil, false, nil)
				resp, err := eng.Handle(context.Background(), req, nil)
				require.NoError(t, err)
				var rules []engineapi.RuleResponse
				for _, fired := range resp.Policies {
					rules = append(rules, fired.Rules...)
				}
				require.Len(t, rules, 1)
				assert.Equal(t, r.want, rules[0].Status(), rules[0].Message())
			})
		}
	}
}

// An exception naming the workload must not be decided by the name its pod template carries.
func TestHandle_AliasedObject_ExceptionByWorkloadName(t *testing.T) {
	t.Parallel()
	policy := &policiesv1beta1.ValidatingPolicy{
		TypeMeta:   metav1.TypeMeta{Kind: "ValidatingPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: "deny-all"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}}},
			Validations: []admissionregistrationv1.Validation{{Expression: "cel.bind(p, object, false)"}},
		},
	}
	exception := &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "exempt"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:      []policiesv1beta1.PolicyRef{{Name: "deny-all", Kind: "ValidatingPolicy"}},
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "name", Expression: "object.metadata.name == 'exempt-workload'"}},
		},
	}
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{exception}, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	for name, tt := range map[string]struct {
		workload, template string
		want               engineapi.RuleStatus
	}{
		"workload is exempt":     {workload: "exempt-workload", template: "ordinary", want: engineapi.RuleStatusSkip},
		"only template is named": {workload: "ordinary", template: "exempt-workload", want: engineapi.RuleStatusFail},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": tt.workload, "namespace": "default"},
				"spec": map[string]any{"template": map[string]any{
					"metadata": map[string]any{"name": tt.template},
					"spec":     map[string]any{"containers": []any{map[string]any{"name": "web", "image": "nginx:1.27"}}},
				}},
			}}
			req := celengine.Request(nil, object.GroupVersionKind(), schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
				"", tt.workload, "default", admissionv1.Create, authenticationv1.UserInfo{}, object, nil, false, nil)
			resp, err := eng.Handle(context.Background(), req, nil)
			require.NoError(t, err)
			var rules []engineapi.RuleResponse
			for _, fired := range resp.Policies {
				rules = append(rules, fired.Rules...)
			}
			require.Len(t, rules, 1)
			assert.Equal(t, tt.want, rules[0].Status(), rules[0].Message())
		})
	}
}
