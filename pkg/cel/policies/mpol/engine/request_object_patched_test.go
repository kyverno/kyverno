package engine

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func labelPolicy(name, expression string) *policiesv1beta1.MutatingPolicy {
	return &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.MutatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{"CREATE"},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"}},
				},
			}}},
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType:          admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{Expression: expression},
			}},
		},
	}
}

// request.object must describe the same resource as object once an earlier policy has patched it.
func TestHandleRequestObjectFollowsPatchedObject(t *testing.T) {
	seen := func(root string) string {
		return `has(` + root + `.metadata.labels) && 'env' in ` + root + `.metadata.labels ? 'yes' : 'no'`
	}
	add := func(labels string) string {
		return `Object{metadata: Object.metadata{labels: {` + labels + `}}}`
	}
	first := labelPolicy("a-first", add(`"env": "prod"`))
	second := labelPolicy("b-second", add(`"via-object": `+seen("object")+`, "via-request": `+seen("request.object")))
	// reads what the second policy wrote, so it fails if request.object stops refreshing after the second patch
	third := labelPolicy("c-third", add(`"third-request": request.object.metadata.labels['via-request']`))
	failing := labelPolicy("b-failing", add(`"boom": string(1 / int(object.metadata.labels['env'].size() - 4))`))
	afterFailure := labelPolicy("c-after-failure", add(`"via-object": `+seen("object")+`, "via-request": `+seen("request.object")))

	tests := []struct {
		name         string
		policies     []policiesv1beta1.MutatingPolicyLike
		expectLabels map[string]string
		expectErrors []string
	}{{
		name:     "request.object follows each patch in the chain",
		policies: []policiesv1beta1.MutatingPolicyLike{first, second, third},
		expectLabels: map[string]string{
			"x": "y", "env": "prod", "via-object": "yes", "via-request": "yes", "third-request": "yes",
		},
	}, {
		name:     "a policy that errors leaves the last patched object in request.object",
		policies: []policiesv1beta1.MutatingPolicyLike{first, failing, afterFailure},
		expectLabels: map[string]string{
			"x": "y", "env": "prod", "via-object": "yes", "via-request": "yes",
		},
		expectErrors: []string{"b-failing"},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := NewProvider(compiler.NewCompiler(), tc.policies, nil, libs.NewFakeContextProvider(), engine.ExceptionScopeAll)
			require.NoError(t, err)
			eng := NewEngine(provider, func(ns string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			}, matching.NewMatcher(), &fakeTypeConverter{}, &libs.FakeContextProvider{})

			resp, err := eng.Handle(context.Background(), engine.EngineRequest{Request: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
				Resource:  metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
				Namespace: "default",
				Name:      "nginx",
				Operation: admissionv1.Create,
				Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"nginx","namespace":"default","labels":{"x":"y"}},"spec":{}}`)},
			}}, nil)
			require.NoError(t, err)
			require.NotNil(t, resp.PatchedResource)

			var errored []string
			for _, policy := range resp.Policies {
				for _, rule := range policy.Rules {
					if rule.Status() == engineapi.RuleStatusError {
						errored = append(errored, policy.Policy.GetName())
					}
				}
			}
			assert.Equal(t, tc.expectErrors, errored)

			labels, _, _ := unstructured.NestedStringMap(resp.PatchedResource.Object, "metadata", "labels")
			assert.Equal(t, tc.expectLabels, labels)
		})
	}
}
