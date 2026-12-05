package mpol

import (
	"context"
	"fmt"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
)

type deducedTypeConverter struct{}

func (deducedTypeConverter) GetTypeConverter(schema.GroupVersionKind) managedfields.TypeConverter {
	return managedfields.NewDeducedTypeConverter()
}

// Each target costs a fifth of the per-expression limit, so twenty of them add up to more
// than the 3,000,000 background budget. Every target must still be mutated: the budget bounds
// the evaluation of one target, not the total over all targets of the UpdateRequest.
func TestProcess_EachTargetGetsItsOwnBudget(t *testing.T) {
	const targets = 20
	// object.data.payload.matches(...) costs about 200,000 units on a 2 MB string
	payload := strings.Repeat("a", 2_000_000)

	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	objects := make([]runtime.Object, 0, targets)
	for i := 0; i < targets; i++ {
		cm := &unstructured.Unstructured{}
		cm.SetAPIVersion("v1")
		cm.SetKind("ConfigMap")
		cm.SetNamespace("budget")
		cm.SetName(fmt.Sprintf("cm-%02d", i))
		cm.SetResourceVersion("1")
		require.NoError(t, unstructured.SetNestedStringMap(cm.Object, map[string]string{"payload": payload}, "data"))
		objects = append(objects, cm)
	}
	client, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}, objects...)
	require.NoError(t, err)
	client.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)

	mutateExisting := true
	mpol := &policiesv1beta1.MutatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "label-configmaps"},
		Spec: policiesv1beta1.MutatingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
				MutateExistingConfiguration: &policiesv1beta1.MutateExistingConfiguration{Enabled: &mutateExisting},
			},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1alpha1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule: admissionregistrationv1alpha1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "payload-is-plain",
				Expression: "object.data.payload.matches('^a+$')",
			}},
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
					Expression: `Object{metadata: Object.metadata{labels: {"checked": "true"}}}`,
				},
			}},
		},
	}

	provider, err := mpolengine.NewProvider(mpolcompiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := mpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher(), deducedTypeConverter{}, &libs.FakeContextProvider{})

	sc := &fakeStatusControl{}
	p := NewProcessor(client, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, sc, event.NewFake(), config.NewDefaultConfiguration(false))
	ur := &kyvernov2.UpdateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "ur-label-configmaps", Namespace: "kyverno"},
		Spec:       kyvernov2.UpdateRequestSpec{Type: kyvernov2.CELMutate, Policy: "label-configmaps"},
	}
	require.NoError(t, p.Process(ur))

	var unlabelled []string
	for i := 0; i < targets; i++ {
		name := fmt.Sprintf("cm-%02d", i)
		cm, err := client.GetResource(context.Background(), "v1", "ConfigMap", "budget", name)
		require.NoError(t, err)
		if cm.GetLabels()["checked"] != "true" {
			unlabelled = append(unlabelled, name)
		}
	}
	assert.Empty(t, unlabelled, "targets that were not mutated")
	assert.False(t, sc.failedCalled, sc.failedMsg)
}
