package mpol

import (
	"context"
	"encoding/json"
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
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/sets"
)

type deducedTypeConverter struct{}

func (deducedTypeConverter) GetTypeConverter(schema.GroupVersionKind) managedfields.TypeConverter {
	return managedfields.NewDeducedTypeConverter()
}

// The background budget bounds the evaluation of one target, not the total over all targets
// of the UpdateRequest: a target that is affordable on its own is mutated whatever the other
// targets cost, and a target that is over the budget on its own is still refused.
func TestProcess_EachTargetGetsItsOwnBudget(t *testing.T) {
	// object.data.payload.matches(...) costs about a tenth of a unit per byte of payload,
	// so about 200,000 units on 2 MB and 800,000 on 8 MB: below the 1,000,000 per-expression
	// limit either way.
	const (
		small = 2_000_000
		large = 8_000_000
	)
	manyTargets := map[string]int{}
	for i := 0; i < 20; i++ {
		manyTargets[fmt.Sprintf("cm-%02d", i)] = small
	}
	tests := []struct {
		name string
		// targets maps each ConfigMap name to the size of its payload.
		targets map[string]int
		// conditions is how many times the policy evaluates the payload match per target.
		conditions int
		// changedAfterList are targets another writer updates after they are listed, so the
		// processor evaluates them a second time against the live object.
		changedAfterList []string
		unchanged        []string
	}{{
		// About 200,000 units per target, 4,000,000 over the twenty: more than one
		// background budget in total, but each target is well within it.
		name:       "affordable targets beyond one budget in total",
		targets:    manyTargets,
		conditions: 1,
	}, {
		// Three times 800,000 units fits in one budget, so the large payload alone is not
		// what refuses cm-a-large in the next case.
		name:       "large target within the budget",
		targets:    map[string]int{"cm-a-large": large},
		conditions: 3,
	}, {
		// cm-a-large costs five times 800,000 units, over the 3,000,000 budget although no
		// single expression reaches the per-expression limit, so it is refused. cm-b-small is
		// evaluated after it and costs five times 200,000, which a fresh budget allows.
		name:       "target over the budget does not starve the next one",
		targets:    map[string]int{"cm-a-large": large, "cm-b-small": small},
		conditions: 5,
		unchanged:  []string{"cm-a-large"},
	}, {
		// cm-a-large is evaluated twice. Each evaluation costs two times 800,000 units and
		// fits in a budget on its own, but the two share the target's budget and together
		// exceed it, so the second one is refused. cm-b-small still gets a budget of its own.
		name:             "both evaluations of a changed target share its budget",
		targets:          map[string]int{"cm-a-large": large, "cm-b-small": small},
		conditions:       2,
		changedAfterList: []string{"cm-a-large"},
		unchanged:        []string{"cm-a-large"},
	}, {
		// Two evaluations of 800,000 units each fit in one budget.
		name:             "both evaluations of a changed target fit its budget",
		targets:          map[string]int{"cm-a-large": large, "cm-b-small": small},
		conditions:       1,
		changedAfterList: []string{"cm-a-large"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, restMapper := newBudgetClient(t, tt.targets)
			client = &changeOnFetchClient{Interface: client, pending: sets.New(tt.changedAfterList...)}
			mpol := newLabelPolicy(tt.conditions)
			provider, err := mpolengine.NewProvider(mpolcompiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libs.NewFakeContextProvider(), celengine.ExceptionScopeAll)
			require.NoError(t, err)
			eng := mpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher(), deducedTypeConverter{}, &libs.FakeContextProvider{})

			p := NewProcessor(client, fake.NewSimpleClientset(mpol), eng, restMapper, &libs.FakeContextProvider{}, &fakeStatusControl{}, event.NewFake(), config.NewDefaultConfiguration(false))
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-label-configmaps", Namespace: "kyverno"},
				Spec:       kyvernov2.UpdateRequestSpec{Type: kyvernov2.CELMutate, Policy: "label-configmaps"},
			}
			// Whether a refused target fails the UpdateRequest is outside this test (#17062),
			// so only the targets themselves are checked.
			require.NoError(t, p.Process(ur))

			var unchanged []string
			for name := range tt.targets {
				cm, err := client.GetResource(context.Background(), "v1", "ConfigMap", "budget", name)
				require.NoError(t, err)
				if cm.GetLabels()["checked"] != "true" {
					unchanged = append(unchanged, name)
				}
			}
			assert.ElementsMatch(t, tt.unchanged, unchanged, "targets that were not mutated")
		})
	}
}

// The target selection expression is resolved under a budget of its own, separate from the
// budgets of the targets it returns: resolution is bounded, and what it spends does not reduce
// what a target can spend.
func TestProcess_TargetExpressionGetsItsOwnBudget(t *testing.T) {
	const (
		small = 2_000_000
		large = 8_000_000
	)
	tests := []struct {
		name string
		// trigger and target are the payload sizes of the two ConfigMaps. Resolution evaluates
		// the match conditions on the trigger, and each target is evaluated against the same
		// conditions as target match conditions.
		trigger, target int
		conditions      int
		wantMutated     bool
	}{{
		// Resolution and the target each cost three times 800,000 units: 4,800,000 together,
		// but each within a budget of its own.
		name:        "resolution spend does not reduce the target budget",
		trigger:     large,
		target:      large,
		conditions:  3,
		wantMutated: true,
	}, {
		// Resolution costs four times 800,000 units, over its budget, so no target is
		// resolved, although the target itself would be affordable.
		name:       "resolution over its budget resolves no target",
		trigger:    large,
		target:     small,
		conditions: 4,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, restMapper := newBudgetClient(t, map[string]int{"trigger": tt.trigger, "target": tt.target})
			target, err := client.GetResource(context.Background(), "v1", "ConfigMap", "budget", "target")
			require.NoError(t, err)
			libCtx := libs.NewFakeContextProvider()
			require.NoError(t, libCtx.AddResource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, target))

			mpol := newLabelPolicy(tt.conditions)
			mpol.Spec.TargetMatchConditions = mpol.Spec.MatchConditions
			mpol.Spec.TargetMatchConstraints = &policiesv1beta1.TargetMatchConstraints{
				Expression: "resource.Get('v1', 'configmaps', 'budget', 'target')",
			}
			provider, err := mpolengine.NewProvider(mpolcompiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{mpol}, nil, libCtx, celengine.ExceptionScopeAll)
			require.NoError(t, err)
			eng := mpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher(), deducedTypeConverter{}, libCtx)

			raw, err := json.Marshal(map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "trigger", "namespace": "budget"},
			})
			require.NoError(t, err)
			p := NewProcessor(client, fake.NewSimpleClientset(mpol), eng, restMapper, libCtx, &fakeStatusControl{}, event.NewFake(), config.NewDefaultConfiguration(false))
			ur := &kyvernov2.UpdateRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "ur-label-configmaps", Namespace: "kyverno"},
				Spec: kyvernov2.UpdateRequestSpec{
					Type:   kyvernov2.CELMutate,
					Policy: "label-configmaps",
					Context: kyvernov2.UpdateRequestSpecContext{
						AdmissionRequestInfo: kyvernov2.AdmissionRequestInfoObject{
							AdmissionRequest: &admissionv1.AdmissionRequest{
								Operation: admissionv1.Create,
								Object:    runtime.RawExtension{Raw: raw},
							},
							Operation: admissionv1.Create,
						},
					},
				},
			}
			require.NoError(t, p.Process(ur))

			got, err := client.GetResource(context.Background(), "v1", "ConfigMap", "budget", "target")
			require.NoError(t, err)
			assert.Equal(t, tt.wantMutated, got.GetLabels()["checked"] == "true", "target mutated")
		})
	}
}

// changeOnFetchClient models another writer: the first time the processor fetches one of the
// pending targets after listing it, the target is updated first, with a new resourceVersion.
type changeOnFetchClient struct {
	dclient.Interface
	pending sets.Set[string]
}

func (c *changeOnFetchClient) GetResource(ctx context.Context, apiVersion, kind, namespace, name string, subresources ...string) (*unstructured.Unstructured, error) {
	if kind == "ConfigMap" && c.pending.Has(name) {
		c.pending.Delete(name)
		live, err := c.Interface.GetResource(ctx, apiVersion, kind, namespace, name, subresources...)
		if err != nil {
			return nil, err
		}
		if err := unstructured.SetNestedField(live.Object, "x", "data", "other"); err != nil {
			return nil, err
		}
		// the API server gives every write a new resourceVersion; the fake client does not
		live.SetResourceVersion("2")
		if _, err := c.Interface.UpdateResource(ctx, apiVersion, kind, namespace, live.Object, false); err != nil {
			return nil, err
		}
	}
	return c.Interface.GetResource(ctx, apiVersion, kind, namespace, name, subresources...)
}

func newBudgetClient(t *testing.T, targets map[string]int) (dclient.Interface, meta.RESTMapper) {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	objects := make([]runtime.Object, 0, len(targets))
	for name, size := range targets {
		cm := &unstructured.Unstructured{}
		cm.SetAPIVersion("v1")
		cm.SetKind("ConfigMap")
		cm.SetNamespace("budget")
		cm.SetName(name)
		cm.SetResourceVersion("1")
		require.NoError(t, unstructured.SetNestedStringMap(cm.Object, map[string]string{"payload": strings.Repeat("a", size)}, "data"))
		objects = append(objects, cm)
	}
	client, err := dclient.NewFakeClient(scheme, map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	}, objects...)
	require.NoError(t, err)
	client.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	restMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	restMapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	return client, restMapper
}

// newLabelPolicy returns a mutateExisting policy that labels ConfigMaps whose payload matches,
// checking the match conditions times.
func newLabelPolicy(conditions int) *policiesv1beta1.MutatingPolicy {
	matchConditions := make([]admissionregistrationv1.MatchCondition, 0, conditions)
	for i := 0; i < conditions; i++ {
		matchConditions = append(matchConditions, admissionregistrationv1.MatchCondition{
			Name:       fmt.Sprintf("payload-is-plain-%d", i),
			Expression: "object.data.payload.matches('^a+$')",
		})
	}
	mutateExisting := true
	return &policiesv1beta1.MutatingPolicy{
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
			MatchConditions: matchConditions,
			Mutations: []admissionregistrationv1alpha1.Mutation{{
				PatchType: admissionregistrationv1alpha1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1alpha1.ApplyConfiguration{
					Expression: `Object{metadata: Object.metadata{labels: {"checked": "true"}}}`,
				},
			}},
		},
	}
}
