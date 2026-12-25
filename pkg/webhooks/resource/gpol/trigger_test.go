package gpol

import (
	"context"
	"strconv"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
)

func TestPlanGeneratingAdmissionSkipsUnrelatedSecrets(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.namespace == "src"`)

	source := secretObject("src", "source-secret")
	other := secretObject("other", "unrelated")

	tests := []struct {
		name            string
		operation       admissionv1.Operation
		object          unstructured.Unstructured
		oldObject       unstructured.Unstructured
		wantQueue       bool
		wantDelete      bool
		wantSynchronize bool
	}{
		{
			name:      "create named source",
			operation: admissionv1.Create,
			object:    source,
			wantQueue: true,
		},
		{
			name:      "create different name in the source namespace",
			operation: admissionv1.Create,
			object:    secretObject("src", "unrelated"),
		},
		{
			name:      "create named source in another namespace",
			operation: admissionv1.Create,
			object:    secretObject("other", "source-secret"),
		},
		{
			name:      "update unrelated secret",
			operation: admissionv1.Update,
			object:    other,
			oldObject: other,
		},
		{
			name:      "delete unrelated secret",
			operation: admissionv1.Delete,
			oldObject: other,
		},
		{
			name:            "update named source",
			operation:       admissionv1.Update,
			object:          source,
			oldObject:       source,
			wantQueue:       true,
			wantSynchronize: true,
		},
		{
			name:       "delete named source",
			operation:  admissionv1.Delete,
			oldObject:  source,
			wantQueue:  true,
			wantDelete: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			name := tt.object.GetName()
			if name == "" {
				name = tt.oldObject.GetName()
			}
			namespace := tt.object.GetNamespace()
			if namespace == "" {
				namespace = tt.oldObject.GetNamespace()
			}
			plan := planGeneratingAdmission(context.Background(), policy, secretAdmission(tt.operation, namespace, name), tt.object, tt.oldObject)
			assert.Equal(t, tt.wantQueue, plan.queue)
			assert.Equal(t, tt.wantDelete, plan.deleteDownstream)
			assert.Equal(t, tt.wantSynchronize, plan.synchronize)
		})
	}
}

func TestPlanGeneratingAdmissionKeepsTriggerThatStopsMatching(t *testing.T) {
	t.Parallel()
	expression := `object.metadata.labels.keep == "yes"`
	oldObject := secretObject("src", "source-secret")
	object := secretObject("src", "source-secret")
	// A missing key is a CEL error, which this pre-filter treats as a match.
	// "no" evaluates false, so only the previous object reaches the cleanup path.
	assert.NoError(t, unstructured.SetNestedField(object.Object, "no", "metadata", "labels", "keep"))
	request := secretAdmission(admissionv1.Update, "src", "source-secret")

	plan := planGeneratingAdmission(context.Background(), cloneSecretPolicy(true, expression), request, object, oldObject)
	assert.True(t, plan.queue)
	assert.True(t, plan.synchronize)
	assert.False(t, plan.deleteDownstream)

	unsynced := planGeneratingAdmission(context.Background(), cloneSecretPolicy(false, expression), request, object, oldObject)
	assert.False(t, unsynced.queue)
}

func TestPlanGeneratingAdmissionDeleteUsesEngineObjectBinding(t *testing.T) {
	t.Parallel()
	source := secretObject("src", "source-secret")
	request := secretAdmission(admissionv1.Delete, "src", "source-secret")

	nullPolicy := cloneSecretPolicy(false, `object == null`)
	nullPolicy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	deletedNull := planGeneratingAdmission(context.Background(), nullPolicy, request, unstructured.Unstructured{}, source)
	assert.False(t, deletedNull.queue, "the generating engine sees DELETE object as {}, not null")

	presentPolicy := cloneSecretPolicy(false, `object != null`)
	presentPolicy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	deletedPresent := planGeneratingAdmission(context.Background(), presentPolicy, request, unstructured.Unstructured{}, source)
	assert.True(t, deletedPresent.queue)
	assert.False(t, deletedPresent.deleteDownstream)
}

func TestPlanGeneratingAdmissionDeleteSkipsUnrelatedWhenObjectConditionErrors(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.namespace == "src"`)
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Create,
		admissionregistrationv1.Update,
		admissionregistrationv1.Delete,
	}
	policy.Spec.MatchConstraints.ResourceRules[0].ResourceNames = nil

	unrelated := secretObject("other", "unrelated")
	skipped := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "other", "unrelated"), unstructured.Unstructured{}, unrelated)
	assert.False(t, skipped.queue)

	source := secretObject("src", "source-secret")
	matched := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, matched.queue)
	assert.True(t, matched.deleteDownstream)
}

func TestPlanGeneratingAdmissionDeleteQueuesWhenRetryStillErrors(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.labels.missing == "yes"`)
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Create,
		admissionregistrationv1.Update,
		admissionregistrationv1.Delete,
	}

	source := secretObject("src", "source-secret")
	plan := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, plan.queue, "an evaluation error on both the empty object and the deleted resource must not hide a trigger")
	assert.True(t, plan.deleteDownstream)
}

func TestPlanGeneratingAdmissionDeleteMatchesNamedTriggerWithoutRequestName(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `oldObject.metadata.namespace == "src"`)
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	source := secretObject("src", "source-secret")
	plan := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", ""), unstructured.Unstructured{}, source)
	assert.True(t, plan.queue)
	assert.False(t, plan.deleteDownstream, "oldObject is available on DELETE, so this listed condition is a generate match")
}

func TestPlanGeneratingAdmissionWildcardDeleteCleansUpWhenSynchronized(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object != null`)
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.OperationAll,
	}
	source := secretObject("src", "source-secret")
	plan := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, plan.queue)
	assert.True(t, plan.deleteDownstream, "`*` matches DELETE, but synchronize still has to remove downstreams")
}

func TestPlanGeneratingAdmissionDeleteKeepsGenerateWhenEngineObjectMatches(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object != null`)
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	source := secretObject("src", "source-secret")
	plan := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, plan.queue)
	assert.False(t, plan.deleteDownstream, "synchronize must not replace a listed DELETE that the engine object matches")
}

func TestPlanGeneratingAdmissionCleanupTreatsObjectChangeAsInconclusive(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.resourceVersion != oldObject.metadata.resourceVersion`)
	source := secretObject("src", "source-secret")
	source.SetResourceVersion("1")
	deleted := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, deleted.queue)
	assert.True(t, deleted.deleteDownstream)

	rootQualified := cloneSecretPolicy(true, `.object.metadata.resourceVersion != .oldObject.metadata.resourceVersion`)
	deletedRoot := planGeneratingAdmission(context.Background(), rootQualified, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, deletedRoot.queue)
	assert.True(t, deletedRoot.deleteDownstream)

	other := secretObject("src", "unrelated")
	skipped := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "unrelated"), unstructured.Unstructured{}, other)
	assert.False(t, skipped.queue)
}

func TestPlanGeneratingAdmissionDeleteListedKeepsGenerateWhenAdmissionCannotDecide(t *testing.T) {
	t.Parallel()
	source := secretObject("src", "source-secret")
	request := secretAdmission(admissionv1.Delete, "src", "source-secret")

	namespacePolicy := cloneSecretPolicy(true, `namespaceObject.metadata.name == "src"`)
	namespacePolicy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	deleted := planGeneratingAdmission(context.Background(), namespacePolicy, request, unstructured.Unstructured{}, source)
	assert.True(t, deleted.queue)
	assert.False(t, deleted.deleteDownstream, "a namespace condition the worker can evaluate must not become cleanup")

	rootQualified := cloneSecretPolicy(true, `.namespaceObject.metadata.name == "src"`)
	rootQualified.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	deletedRoot := planGeneratingAdmission(context.Background(), rootQualified, request, unstructured.Unstructured{}, source)
	assert.True(t, deletedRoot.queue)
	assert.False(t, deletedRoot.deleteDownstream)

	kyvernoOnly := cloneSecretPolicy(true, `resource.Get("v1", "secrets", "src", "source-secret") != null`)
	kyvernoOnly.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	deletedKyvernoOnly := planGeneratingAdmission(context.Background(), kyvernoOnly, request, unstructured.Unstructured{}, source)
	assert.True(t, deletedKyvernoOnly.queue)
	assert.False(t, deletedKyvernoOnly.deleteDownstream, "a Kyverno-only condition must not let cleanup replace listed DELETE generation")
}

func TestPlanGeneratingAdmissionDeleteListedFallsBackWhenEngineObjectMisses(t *testing.T) {
	t.Parallel()
	source := secretObject("src", "source-secret")
	request := secretAdmission(admissionv1.Delete, "src", "source-secret")

	policy := cloneSecretPolicy(true, `has(object.metadata)`)
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	deleted := planGeneratingAdmission(context.Background(), policy, request, unstructured.Unstructured{}, source)
	assert.True(t, deleted.queue)
	assert.True(t, deleted.deleteDownstream)
	assert.False(t, deleted.synchronize)

	unsynced := cloneSecretPolicy(false, `has(object.metadata)`)
	unsynced.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	skipped := planGeneratingAdmission(context.Background(), unsynced, request, unstructured.Unstructured{}, source)
	assert.False(t, skipped.queue)

	unrelatedPolicy := cloneSecretPolicy(true, `has(object.metadata) && object.metadata.namespace == "src"`)
	unrelatedPolicy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{
		admissionregistrationv1.Delete,
	}
	unrelatedPolicy.Spec.MatchConstraints.ResourceRules[0].ResourceNames = nil
	other := secretObject("other", "unrelated")
	unrelated := planGeneratingAdmission(context.Background(), unrelatedPolicy, secretAdmission(admissionv1.Delete, "other", "unrelated"), unstructured.Unstructured{}, other)
	assert.False(t, unrelated.queue)
}

func TestPlanGeneratingAdmissionCleanupHonorsExcludeRules(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.namespace == "src"`)
	policy.Spec.MatchConstraints.ResourceRules[0].ResourceNames = nil
	policy.Spec.MatchConstraints.ExcludeResourceRules = []admissionregistrationv1.NamedRuleWithOperations{{
		ResourceNames: []string{"skip-me"},
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
			Rule: admissionregistrationv1.Rule{
				APIGroups:   []string{""},
				APIVersions: []string{"v1"},
				Resources:   []string{"secrets"},
			},
		},
	}}

	excluded := secretObject("src", "skip-me")
	skipped := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "skip-me"), unstructured.Unstructured{}, excluded)
	assert.False(t, skipped.queue)

	source := secretObject("src", "source-secret")
	deleted := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, deleted.queue)
	assert.True(t, deleted.deleteDownstream)
}

func TestPlanGeneratingAdmissionCleanupKeepsUpdateOnlyExcludeFromBlockingDelete(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.namespace == "src"`)
	policy.Spec.MatchConstraints.ResourceRules[0].ResourceNames = nil
	policy.Spec.MatchConstraints.ExcludeResourceRules = []admissionregistrationv1.NamedRuleWithOperations{{
		ResourceNames: []string{"skip-me"},
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
			Rule: admissionregistrationv1.Rule{
				APIGroups:   []string{""},
				APIVersions: []string{"v1"},
				Resources:   []string{"secrets"},
			},
		},
	}}

	excludedOnUpdate := secretObject("src", "skip-me")
	deleted := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "skip-me"), unstructured.Unstructured{}, excludedOnUpdate)
	assert.True(t, deleted.queue)
	assert.True(t, deleted.deleteDownstream)
}

func TestPlanGeneratingAdmissionDeleteUsesRuleThatMatchedTheResource(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `object.metadata.namespace == "src" || oldObject.metadata.namespace == "src"`)
	policy.Spec.MatchConstraints.ResourceRules = append(policy.Spec.MatchConstraints.ResourceRules, admissionregistrationv1.NamedRuleWithOperations{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Delete},
			Rule: admissionregistrationv1.Rule{
				APIGroups:   []string{""},
				APIVersions: []string{"v1"},
				Resources:   []string{"configmaps"},
			},
		},
	})
	source := secretObject("src", "source-secret")

	deleted := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, deleted.queue)
	assert.True(t, deleted.deleteDownstream)
}

func TestCompileMatchConditionCacheStaysBounded(t *testing.T) {
	t.Parallel()
	for i := 0; i < maxConditionPrograms+8; i++ {
		compileMatchCondition(`object.metadata.name == "cache-` + strconv.Itoa(i) + `"`)
	}
	conditionPrograms.Lock()
	defer conditionPrograms.Unlock()
	assert.LessOrEqual(t, len(conditionCache), maxConditionPrograms)
}

func TestPlanGeneratingAdmissionDeleteKeepsTriggerWhenConditionReadsRequest(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `request.operation == "CREATE" && object.metadata.namespace == "src"`)
	source := secretObject("src", "source-secret")

	deleted := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, deleted.queue)
	assert.True(t, deleted.deleteDownstream)
	assert.False(t, deleted.synchronize)

	updated := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Update, "src", "source-secret"), source, source)
	assert.True(t, updated.queue)
	assert.True(t, updated.synchronize)
	assert.False(t, updated.deleteDownstream)

	other := secretObject("other", "unrelated")
	unrelated := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Delete, "other", "unrelated"), unstructured.Unstructured{}, other)
	assert.False(t, unrelated.queue)

	rootQualified := cloneSecretPolicy(true, `.request.operation == "CREATE" && .object.metadata.namespace == "src"`)
	deletedRoot := planGeneratingAdmission(context.Background(), rootQualified, secretAdmission(admissionv1.Delete, "src", "source-secret"), unstructured.Unstructured{}, source)
	assert.True(t, deletedRoot.queue)
	assert.True(t, deletedRoot.deleteDownstream)
}

func TestConditionsMatchTreatsRequestAsInconclusiveOnCleanup(t *testing.T) {
	t.Parallel()
	conditions := []admissionregistrationv1.MatchCondition{{
		Name:       "on-create",
		Expression: `request.operation == "CREATE" && object.metadata.namespace == "src"`,
	}}
	source := secretObject("src", "source-secret")
	request := secretAdmission(admissionv1.Delete, "src", "source-secret")

	assert.False(t, conditionsMatch(context.Background(), conditions, request, &source, &source, matchLive))
	assert.True(t, conditionsMatch(context.Background(), conditions, request, &source, &source, matchCleanup))

	objectOnly := []admissionregistrationv1.MatchCondition{{
		Name:       "source-namespace",
		Expression: `object.metadata.namespace == "src"`,
	}}
	elsewhere := secretObject("other", "source-secret")
	assert.False(t, conditionsMatch(context.Background(), objectOnly, secretAdmission(admissionv1.Delete, "other", "source-secret"), &elsewhere, &elsewhere, matchCleanup))

	mixed := []admissionregistrationv1.MatchCondition{
		{Name: "on-create", Expression: `request.operation == "CREATE"`},
		{Name: "source-namespace", Expression: `object.metadata.namespace == "src"`},
	}
	assert.False(t, conditionsMatch(context.Background(), mixed, secretAdmission(admissionv1.Delete, "other", "source-secret"), &elsewhere, &elsewhere, matchCleanup))
	reversed := []admissionregistrationv1.MatchCondition{mixed[1], mixed[0]}
	assert.False(t, conditionsMatch(context.Background(), reversed, secretAdmission(admissionv1.Delete, "other", "source-secret"), &elsewhere, &elsewhere, matchCleanup))
}

func TestPlanGeneratingAdmissionIgnoresKyvernoOnlyMatchCondition(t *testing.T) {
	t.Parallel()
	policy := cloneSecretPolicy(true, `resource.Get("v1", "secrets", "src", "source-secret") != null && object.metadata.namespace == "src"`)

	matched := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Create, "src", "source-secret"), secretObject("src", "source-secret"), unstructured.Unstructured{})
	assert.True(t, matched.queue, "a Kyverno-only function must not hide a trigger the rest of the condition accepts")

	unrelated := planGeneratingAdmission(context.Background(), policy, secretAdmission(admissionv1.Update, "other", "unrelated"), secretObject("other", "unrelated"), secretObject("other", "unrelated"))
	assert.False(t, unrelated.queue)
}

func cloneSecretPolicy(sync bool, expression string) *policiesv1beta1.GeneratingPolicy {
	spec := policiesv1beta1.GeneratingPolicySpec{
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				ResourceNames: []string{"source-secret"},
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"secrets"},
					},
				},
			}},
		},
		MatchConditions: []admissionregistrationv1.MatchCondition{{
			Name:       "source-namespace",
			Expression: expression,
		}},
	}
	if sync {
		spec.EvaluationConfiguration = &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
			SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
				Enabled: ptr.To(true),
			},
		}
	}
	return &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "clone-example"},
		Spec:       spec,
	}
}

func secretObject(namespace, name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels": map[string]any{
				"keep": "yes",
			},
		},
	}}
}

func secretAdmission(operation admissionv1.Operation, namespace, name string) admissionv1.AdmissionRequest {
	return admissionv1.AdmissionRequest{
		Operation: operation,
		Name:      name,
		Namespace: namespace,
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"},
		Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"},
	}
}
