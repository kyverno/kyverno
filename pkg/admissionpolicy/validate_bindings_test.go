package admissionpolicy

import (
	"fmt"
	"testing"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

const threeReplicaDeployment = `{
	"apiVersion": "apps/v1",
	"kind": "Deployment",
	"metadata": {"name": "nginx", "namespace": "default"},
	"spec": {
		"replicas": 3,
		"selector": {"matchLabels": {"app": "nginx"}},
		"template": {
			"metadata": {"labels": {"app": "nginx"}},
			"spec": {"containers": [{"name": "nginx", "image": "nginx"}]}
		}
	}
}`

var (
	vapDeploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	vapConfigMapsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

// maxReplicasPolicy returns a policy that matches Deployments and limits their replicas to the
// value of the binding's param.
func maxReplicasPolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "max-replicas"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			ParamKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"apps"},
							APIVersions: []string{"v1"},
							Resources:   []string{"deployments"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "object.spec.replicas <= int(params.data.max)",
			}},
		},
	}
}

func maxReplicasParam(name, maxReplicas string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name, "namespace": "default"},
		"data":       map[string]any{"max": maxReplicas},
	}}
}

// vapNamespacedDiscovery reports every resource as namespaced: the shared fake discovery client
// returns empty API resources, which makes namespaced kinds such as ConfigMaps look cluster-scoped.
type vapNamespacedDiscovery struct {
	dclient.IDiscovery
}

func (d vapNamespacedDiscovery) FindResources(group, version, kind, subresource string) (map[dclient.TopLevelApiDescription]metav1.APIResource, error) {
	resources, err := d.IDiscovery.FindResources(group, version, kind, subresource)
	for description, resource := range resources {
		resource.Namespaced = true
		resources[description] = resource
	}
	return resources, err
}

func fakeClientWithParams(params ...*unstructured.Unstructured) dclient.Interface {
	objects := make([]runtime.Object, 0, len(params))
	for _, param := range params {
		objects = append(objects, param)
	}
	kube := kubefake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vapConfigMapsGVR: "ConfigMapList"},
		objects...,
	)
	return dclient.NewFakeClientWithDisco(dyn, kube, vapNamespacedDiscovery{dclient.NewFakeDiscoveryClient(nil)})
}

// Test_Validate_KeepsEveryBindingResult checks that each matching binding gets its own rule
// response: a binding that denies the resource must not be hidden by a binding that comes after it
// and allows it.
func Test_Validate_KeepsEveryBindingResult(t *testing.T) {
	t.Parallel()
	strict := maxReplicasParam("strict", "1")
	loose := maxReplicasParam("loose", "5")

	tests := []struct {
		name       string
		params     []*unstructured.Unstructured
		withClient bool
		want       []engineapi.RuleStatus
	}{
		{name: "deny then allow, without client", params: []*unstructured.Unstructured{strict, loose}, want: []engineapi.RuleStatus{engineapi.RuleStatusFail, engineapi.RuleStatusPass}},
		{name: "allow then deny, without client", params: []*unstructured.Unstructured{loose, strict}, want: []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusFail}},
		{name: "deny then allow, with client", params: []*unstructured.Unstructured{strict, loose}, withClient: true, want: []engineapi.RuleStatus{engineapi.RuleStatusFail, engineapi.RuleStatusPass}},
		{name: "allow then deny, with client", params: []*unstructured.Unstructured{loose, strict}, withClient: true, want: []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusFail}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := engineapi.NewValidatingAdmissionPolicyData(maxReplicasPolicy())
			for _, param := range tt.params {
				data.AddBinding(admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "binding-" + param.GetName()},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        "max-replicas",
						ParamRef:          &admissionregistrationv1.ParamRef{Name: param.GetName(), Namespace: "default"},
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				})
				data.AddParam(param)
			}

			resource, err := kubeutils.BytesToUnstructured([]byte(threeReplicaDeployment))
			assert.NilError(t, err)

			var client dclient.Interface
			if tt.withClient {
				client = fakeClientWithParams(tt.params...)
			}
			resp, err := Validate(data, *resource, resource.GroupVersionKind(), vapDeploymentsGVR, map[string]map[string]string{}, client, nil, !tt.withClient)
			assert.NilError(t, err)

			assert.Equal(t, len(resp.PolicyResponse.Rules), len(tt.want))
			for i, rule := range resp.PolicyResponse.Rules {
				assert.Equal(t, rule.Status(), tt.want[i], "rule %d", i)
				binding := rule.ValidatingAdmissionPolicyBinding()
				assert.Assert(t, binding != nil, "rule %d has no binding", i)
				assert.Equal(t, binding.Name, "binding-"+tt.params[i].GetName())
			}
			assert.Equal(t, resp.PolicyResponse.RulesAppliedCount(), len(tt.want))
			assert.Assert(t, !resp.IsSuccessful(), "a denying binding must fail the policy")
		})
	}
}

// Test_Validate_KeepsEveryUnparameterizedBindingResult checks the same for bindings without a
// paramRef, which take a separate branch in both the with-client and offline paths.
func Test_Validate_KeepsEveryUnparameterizedBindingResult(t *testing.T) {
	t.Parallel()
	bindingNames := []string{"binding-a", "binding-b"}
	for _, withClient := range []bool{false, true} {
		t.Run(fmt.Sprintf("with client %t", withClient), func(t *testing.T) {
			t.Parallel()
			policy := maxReplicasPolicy()
			policy.Spec.ParamKind = nil
			policy.Spec.Validations[0].Expression = "false"
			data := engineapi.NewValidatingAdmissionPolicyData(policy)
			for _, name := range bindingNames {
				data.AddBinding(admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        "max-replicas",
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				})
			}

			resource, err := kubeutils.BytesToUnstructured([]byte(threeReplicaDeployment))
			assert.NilError(t, err)

			var client dclient.Interface
			if withClient {
				client = fakeClientWithParams()
			}
			resp, err := Validate(data, *resource, resource.GroupVersionKind(), vapDeploymentsGVR, map[string]map[string]string{}, client, nil, !withClient)
			assert.NilError(t, err)

			assert.Equal(t, len(resp.PolicyResponse.Rules), len(bindingNames))
			for i, rule := range resp.PolicyResponse.Rules {
				assert.Equal(t, rule.Status(), engineapi.RuleStatusFail, "rule %d", i)
				binding := rule.ValidatingAdmissionPolicyBinding()
				assert.Assert(t, binding != nil, "rule %d has no binding", i)
				assert.Equal(t, binding.Name, bindingNames[i])
			}
			assert.Equal(t, resp.PolicyResponse.RulesAppliedCount(), len(bindingNames))
			assert.Assert(t, !resp.IsSuccessful(), "a denying binding must fail the policy")
		})
	}
}

// Test_Validate_OfflineHonorsMatchConstraints checks that the offline path skips resources outside
// the policy's matchConstraints, even when a binding has no matchResources of its own, as the
// no-bindings and with-client paths already do.
func Test_Validate_OfflineHonorsMatchConstraints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		resource  string
		gvr       schema.GroupVersionResource
		wantRules int
	}{
		{
			name:      "resource outside matchConstraints is skipped",
			resource:  `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "cm", "namespace": "default"}, "data": {"max": "1"}}`,
			gvr:       vapConfigMapsGVR,
			wantRules: 0,
		},
		{
			name:      "resource inside matchConstraints is evaluated",
			resource:  threeReplicaDeployment,
			gvr:       vapDeploymentsGVR,
			wantRules: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			policy := maxReplicasPolicy()
			policy.Spec.ParamKind = nil
			policy.Spec.Validations[0].Expression = "object.spec.replicas <= 5"
			data := engineapi.NewValidatingAdmissionPolicyData(policy)
			data.AddBinding(admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName:        "max-replicas",
					ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
				},
			})

			resource, err := kubeutils.BytesToUnstructured([]byte(tt.resource))
			assert.NilError(t, err)

			resp, err := Validate(data, *resource, resource.GroupVersionKind(), tt.gvr, map[string]map[string]string{}, nil, nil, true)
			assert.NilError(t, err)
			assert.Equal(t, len(resp.PolicyResponse.Rules), tt.wantRules)
			for _, rule := range resp.PolicyResponse.Rules {
				assert.Equal(t, rule.Status(), engineapi.RuleStatusPass)
			}
		})
	}
}
