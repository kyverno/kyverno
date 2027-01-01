package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celcompiler "github.com/kyverno/kyverno/pkg/cel/compiler"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

// buildJSONPolicy creates a ValidatingPolicy in JSON evaluation mode with the
// given validation expressions for use in unit tests.
func buildJSONPolicy(name string, validations []admissionregistrationv1.Validation) *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
				Mode: policieskyvernoio.EvaluationModeJSON,
			},
			Validations: validations,
		},
	}
}

func TestHandle_ValidationIndexInProperties(t *testing.T) {
	// Four expressions; only the third (index 2) fails.
	// cel.validationIndex in the response properties must be "2".
	policy := buildJSONPolicy("test-index", []admissionregistrationv1.Validation{
		{Expression: "object.name == 'allowed'", Message: "index 0: passes"},
		{Expression: "size(object.name) > 0", Message: "index 1: passes"},
		{Expression: "object.name == 'forbidden'", Message: "index 2: fails"},
		{Expression: "object.name != ''", Message: "index 3: would pass"},
	})

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)

	eng := NewEngine(provider, nil, nil)
	payload := &unstructured.Unstructured{Object: map[string]any{"name": "allowed"}}

	resp, err := eng.Handle(context.Background(), celengine.RequestFromJSON(nil, payload), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)

	rule := resp.Policies[0].Rules[0]
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Contains(t, rule.Message(), "index 2: fails")
	assert.Equal(t, "2", rule.Properties()["cel.validationIndex"],
		"cel.validationIndex must reflect the actual failing expression index, not the loop counter")
}

func TestHandle_ValidationIndexFirstExpression(t *testing.T) {
	// When the first expression fails, cel.validationIndex must be "0".
	policy := buildJSONPolicy("test-index-first", []admissionregistrationv1.Validation{
		{Expression: "object.name == 'wrong'", Message: "index 0: fails"},
		{Expression: "object.name != ''", Message: "index 1: would pass"},
	})

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)

	eng := NewEngine(provider, nil, nil)
	payload := &unstructured.Unstructured{Object: map[string]any{"name": "allowed"}}

	resp, err := eng.Handle(context.Background(), celengine.RequestFromJSON(nil, payload), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)

	rule := resp.Policies[0].Rules[0]
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Equal(t, "0", rule.Properties()["cel.validationIndex"])
}

// jobSetWithImage builds a minimal JobSet-shaped object (same shape as the
// repro used against issue #16477) with the given container image.
func jobSetWithImage(image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]any{"name": "latest-tag-jobset", "namespace": "default"},
		"spec": map[string]any{
			"replicatedJobs": []any{
				map[string]any{
					"name": "workers",
					"template": map[string]any{
						"spec": map[string]any{
							"template": map[string]any{
								"spec": map[string]any{
									"containers": []any{
										map[string]any{"name": "worker", "image": image},
									},
								},
							},
						},
					},
				},
			},
		},
	}}
}

// buildDisallowLatestTagPolicy builds a Pod-targeted ValidatingPolicy, left
// completely unmodified, with autogen configured for a custom CRD via
// ExtractionReplacementsRef (see pkg/cel/policies/vpol/autogen).
func buildDisallowLatestTagPolicy() *policiesv1beta1.ValidatingPolicy {
	return &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "disallow-latest-tag"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{
								admissionregistrationv1.Create,
								admissionregistrationv1.Update,
							},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"pods"},
							},
						},
					},
				},
			},
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
					Controllers: []string{"jobsets.v1alpha2.jobset.x-k8s.io"},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.spec.containers.all(c, !c.image.endsWith(':latest'))"},
			},
		},
	}
}

// buildDisallowLatestTagPolicyUsingRequest is identical to
// buildDisallowLatestTagPolicy except its validation reads request.object
// instead of the top-level object variable, to verify extraction mode
// synthesizes a matching AdmissionRequest, not just matching admission
// attributes.
func buildDisallowLatestTagPolicyUsingRequest() *policiesv1beta1.ValidatingPolicy {
	policy := buildDisallowLatestTagPolicy()
	policy.Spec.Validations = []admissionregistrationv1.Validation{
		{Expression: "request.kind.kind == 'Pod' && request.object.spec.containers.all(c, !c.image.endsWith(':latest'))"},
	}
	return policy
}

func TestHandle_ExtractionMode_RequestObjectMatchesSynthesizedPod(t *testing.T) {
	policy := buildDisallowLatestTagPolicyUsingRequest()
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	noopNsResolver := func(string) *corev1.Namespace { return nil }
	eng := NewEngine(provider, noopNsResolver, matching.NewMatcher())

	assertSingleRuleResult := func(t *testing.T, image string) *engineapi.RuleResponse {
		t.Helper()
		req := celengine.Request(
			nil,
			schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
			schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
			"",
			"latest-tag-jobset",
			"default",
			admissionv1.Create,
			authenticationv1.UserInfo{},
			jobSetWithImage(image),
			nil,
			false,
			nil,
		)
		resp, err := eng.Handle(context.Background(), req, nil)
		require.NoError(t, err)

		var fired []celengine.ValidatingPolicyResponse
		for _, p := range resp.Policies {
			if len(p.Rules) > 0 {
				fired = append(fired, p)
			}
		}
		require.Len(t, fired, 1)
		require.Len(t, fired[0].Rules, 1)
		return &fired[0].Rules[0]
	}

	t.Run("request.object sees the synthesized Pod, not the JobSet - bad image is denied", func(t *testing.T) {
		rule := assertSingleRuleResult(t, "bash:latest")
		require.NotEqual(t, engineapi.RuleStatusError, rule.Status(), "message: %s", rule.Message())
		assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	})

	t.Run("request.object sees the synthesized Pod, not the JobSet - compliant image is allowed", func(t *testing.T) {
		rule := assertSingleRuleResult(t, "bash:1.0")
		require.NotEqual(t, engineapi.RuleStatusError, rule.Status(), "message: %s", rule.Message())
		assert.Equal(t, engineapi.RuleStatusPass, rule.Status())
	})
}

func TestHandle_ExtractionMode_JobSet(t *testing.T) {
	policy := buildDisallowLatestTagPolicy()
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	noopNsResolver := func(string) *corev1.Namespace { return nil }
	eng := NewEngine(provider, noopNsResolver, matching.NewMatcher())

	assertSingleRuleResult := func(t *testing.T, image string) *engineapi.RuleResponse {
		t.Helper()
		req := celengine.Request(
			nil,
			schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
			schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
			"",
			"latest-tag-jobset",
			"default",
			admissionv1.Create,
			authenticationv1.UserInfo{},
			jobSetWithImage(image),
			nil,
			false,
			nil,
		)
		resp, err := eng.Handle(context.Background(), req, nil)
		require.NoError(t, err)

		var fired []celengine.ValidatingPolicyResponse
		for _, p := range resp.Policies {
			if len(p.Rules) > 0 {
				fired = append(fired, p)
			}
		}
		require.Len(t, fired, 1, "exactly one policy entry (the extraction-mode JobSet target) should have fired, not the base Pod-targeted one")
		require.Len(t, fired[0].Rules, 1)
		return &fired[0].Rules[0]
	}

	t.Run("bad image is denied, with the failing template's path in the message", func(t *testing.T) {
		rule := assertSingleRuleResult(t, "bash:latest")
		assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
		assert.Contains(t, rule.Message(), "spec.replicatedJobs[0].template.spec.template")
	})

	t.Run("compliant image is allowed", func(t *testing.T) {
		rule := assertSingleRuleResult(t, "bash:1.0")
		assert.Equal(t, engineapi.RuleStatusPass, rule.Status())
	})
}

func TestHandle_ExtractionMode_RefusedExceptionCarriesTemplatePath(t *testing.T) {
	const templatePath = "spec.replicatedJobs[0].template.spec.template"
	handleJobSet := func(t *testing.T, control admissionregistrationv1.Validation) engineapi.RuleResponse {
		t.Helper()
		policy := buildDisallowLatestTagPolicy()
		polex := buildException("default", "polex", policy.GetName(), control)
		provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{polex}, celengine.ExceptionScopeAll)
		require.NoError(t, err)
		eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())
		req := celengine.Request(
			nil,
			schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
			schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
			"",
			"latest-tag-jobset",
			"default",
			admissionv1.Create,
			authenticationv1.UserInfo{},
			jobSetWithImage("bash:latest"),
			nil,
			false,
			nil,
		)
		resp, err := eng.Handle(context.Background(), req, nil)
		require.NoError(t, err)
		var fired []celengine.ValidatingPolicyResponse
		for _, p := range resp.Policies {
			if len(p.Rules) > 0 {
				fired = append(fired, p)
			}
		}
		require.Len(t, fired, 1)
		require.Len(t, fired[0].Rules, 1)
		return fired[0].Rules[0]
	}

	t.Run("failed control", func(t *testing.T) {
		rule := handleJobSet(t, admissionregistrationv1.Validation{Expression: "false", Message: "ticket required"})
		assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
		assert.Equal(t, "ticket required (pod template at "+templatePath+")", rule.Message())
	})

	t.Run("control evaluation error", func(t *testing.T) {
		rule := handleJobSet(t, admissionregistrationv1.Validation{Expression: "object.missing == 'x'"})
		assert.Equal(t, engineapi.RuleStatusError, rule.Status())
		assert.Contains(t, rule.Message(), "pod template at "+templatePath)
	})
}

// workloadWithReplicas builds a custom workload that keeps its pod templates
// under map keys, the way PyTorchJob does with pytorchReplicaSpecs.Master/Worker.
func workloadWithReplicas(masterImage, workerImage string) *unstructured.Unstructured {
	replica := func(image string) map[string]any {
		return map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{"name": "trainer", "image": image},
					},
				},
			},
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "Workload",
		"metadata":   map[string]any{"name": "training", "namespace": "default"},
		"spec": map[string]any{
			"replicaSpecs": map[string]any{
				"Master": replica(masterImage),
				"Worker": replica(workerImage),
			},
		},
	}}
}

func TestHandle_ExtractionMode_MapKeyedTemplatesReportFirstSortedPath(t *testing.T) {
	policy := buildDisallowLatestTagPolicy()
	policy.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"workloads.v1.example.com"}
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	// both templates fail, so the one reported is the first evaluated; it must
	// be the first in sorted key order every time, not whichever map order won
	for i := 0; i < 50; i++ {
		req := celengine.Request(
			nil,
			schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Workload"},
			schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "workloads"},
			"",
			"training",
			"default",
			admissionv1.Create,
			authenticationv1.UserInfo{},
			workloadWithReplicas("trainer:latest", "trainer:latest"),
			nil,
			false,
			nil,
		)
		resp, err := eng.Handle(context.Background(), req, nil)
		require.NoError(t, err)
		var fired []celengine.ValidatingPolicyResponse
		for _, p := range resp.Policies {
			if len(p.Rules) > 0 {
				fired = append(fired, p)
			}
		}
		require.Len(t, fired, 1)
		require.Len(t, fired[0].Rules, 1)
		rule := fired[0].Rules[0]
		require.Equal(t, engineapi.RuleStatusFail, rule.Status(), "message: %s", rule.Message())
		require.Contains(t, rule.Message(), "pod template at spec.replicaSpecs.Master.template", "run %d", i)
	}
}

func TestHandle_ExtractionMode_TemplateNamespaceDoesNotEscapeMatchConditions(t *testing.T) {
	for _, expression := range []string{
		"object.metadata.namespace != 'kube-system'",
		"request.namespace != 'kube-system'",
	} {
		t.Run(expression, func(t *testing.T) {
			policy := buildDisallowLatestTagPolicy()
			policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
				{Name: "skip-system-namespaces", Expression: expression},
			}
			provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
			require.NoError(t, err)
			eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

			// the JobSet lives in default, so its pods are created in default no
			// matter which namespace its pod template claims
			jobSet := jobSetWithImage("nginx:latest")
			replicatedJob := jobSet.Object["spec"].(map[string]any)["replicatedJobs"].([]any)[0].(map[string]any)
			podTemplate := replicatedJob["template"].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)
			podTemplate["metadata"] = map[string]any{"namespace": "kube-system"}

			req := celengine.Request(
				nil,
				schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
				schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
				"",
				"latest-tag-jobset",
				"default",
				admissionv1.Create,
				authenticationv1.UserInfo{},
				jobSet,
				nil,
				false,
				nil,
			)
			resp, err := eng.Handle(context.Background(), req, nil)
			require.NoError(t, err)
			var fired []celengine.ValidatingPolicyResponse
			for _, p := range resp.Policies {
				if len(p.Rules) > 0 {
					fired = append(fired, p)
				}
			}
			require.Len(t, fired, 1)
			require.Len(t, fired[0].Rules, 1)
			rule := fired[0].Rules[0]
			require.Equal(t, engineapi.RuleStatusFail, rule.Status(), "message: %s", rule.Message())
		})
	}
}

// workloadWithLatestImage builds a Deployment or JobSet running bash:latest, so the policy from
// buildDisallowLatestTagPolicy fails it unless an exception applies.
func workloadWithLatestImage(kind, name string, labels, templateMetadata map[string]any) *unstructured.Unstructured {
	podTemplate := map[string]any{
		"spec": map[string]any{
			"containers": []any{map[string]any{"name": "worker", "image": "bash:latest"}},
		},
	}
	if templateMetadata != nil {
		podTemplate["metadata"] = templateMetadata
	}
	metadata := map[string]any{"name": name, "namespace": "default"}
	if labels != nil {
		metadata["labels"] = labels
	}
	if kind == "Deployment" {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   metadata,
			"spec":       map[string]any{"template": podTemplate},
		}}
	}
	jobSet := jobSetWithImage("bash:latest")
	jobSet.Object["metadata"] = metadata
	replicatedJob := jobSet.Object["spec"].(map[string]any)["replicatedJobs"].([]any)[0].(map[string]any)
	replicatedJob["template"].(map[string]any)["spec"].(map[string]any)["template"] = podTemplate
	return jobSet
}

// An exception must match a custom workload the way it matches a built-in pod controller: autogen
// keeps an exception's object.metadata on the controller, so in extraction mode it must be the
// workload's metadata too, not the pod template's (which the workload's author can set to
// anything), while object.spec still reads the pod spec.
func TestHandle_ExtractionMode_ExceptionsMatchTheWorkload(t *testing.T) {
	const (
		byName  = "object.metadata.name == 'legacy-app'"
		byLabel = "object.metadata.?labels.?exempt.orValue('') == 'true'"
	)
	exempt := map[string]any{"exempt": "true"}
	tests := []struct {
		name             string
		exception        string
		validation       string
		workloadName     string
		labels           map[string]any
		templateMetadata map[string]any
		want             engineapi.RuleStatus
	}{{
		name:             "a template cannot claim the name of an exempt workload",
		exception:        byName,
		workloadName:     "attacker",
		templateMetadata: map[string]any{"name": "legacy-app"},
		want:             engineapi.RuleStatusFail,
	}, {
		name:             "the workload's own name is matched, whatever its template claims",
		exception:        byName,
		workloadName:     "legacy-app",
		templateMetadata: map[string]any{"name": "something-else"},
		want:             engineapi.RuleStatusSkip,
	}, {
		name:         "the workload's labels are matched",
		exception:    byLabel,
		workloadName: "app",
		labels:       exempt,
		want:         engineapi.RuleStatusSkip,
	}, {
		name:             "the template's labels alone are not matched",
		exception:        byLabel,
		workloadName:     "app",
		templateMetadata: map[string]any{"labels": exempt},
		want:             engineapi.RuleStatusFail,
	}, {
		name:         "object.spec is still the pod spec",
		exception:    "object.spec.containers.exists(c, c.name == 'worker')",
		workloadName: "app",
		want:         engineapi.RuleStatusSkip,
	}, {
		name:             "a template cannot satisfy a compensating control",
		exception:        "true",
		validation:       byName,
		workloadName:     "attacker",
		templateMetadata: map[string]any{"name": "legacy-app"},
		want:             engineapi.RuleStatusFail,
	}, {
		name:             "a compensating control checks the workload's own name",
		exception:        "true",
		validation:       byName,
		workloadName:     "legacy-app",
		templateMetadata: map[string]any{"name": "something-else"},
		want:             engineapi.RuleStatusSkip,
	}}
	for _, tt := range tests {
		for _, kind := range []string{"Deployment", "JobSet"} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				policy := buildDisallowLatestTagPolicy()
				policy.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments", "jobsets.v1alpha2.jobset.x-k8s.io"}
				polex := buildException("default", "polex", policy.GetName())
				polex.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "exempt", Expression: tt.exception}}
				if tt.validation != "" {
					polex.Spec.Validations = []admissionregistrationv1.Validation{{Expression: tt.validation}}
				}
				provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{polex}, celengine.ExceptionScopeAll)
				require.NoError(t, err)
				eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

				gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
				gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
				if kind == "JobSet" {
					gvk = schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"}
					gvr = schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"}
				}
				req := celengine.Request(
					nil,
					gvk,
					gvr,
					"",
					tt.workloadName,
					"default",
					admissionv1.Create,
					authenticationv1.UserInfo{},
					workloadWithLatestImage(kind, tt.workloadName, tt.labels, tt.templateMetadata),
					nil,
					false,
					nil,
				)
				resp, err := eng.Handle(context.Background(), req, nil)
				require.NoError(t, err)
				var fired []celengine.ValidatingPolicyResponse
				for _, p := range resp.Policies {
					if len(p.Rules) > 0 {
						fired = append(fired, p)
					}
				}
				require.Len(t, fired, 1)
				require.Len(t, fired[0].Rules, 1)
				rule := fired[0].Rules[0]
				assert.Equal(t, tt.want, rule.Status(), "message: %s", rule.Message())
			})
		}
	}
}

// On a DELETE the workload only exists as oldObject, so that is what its exceptions see.
func TestHandle_ExtractionMode_ExceptionsMatchTheDeletedWorkload(t *testing.T) {
	policy := buildDisallowLatestTagPolicy()
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.Delete}
	policy.Spec.Validations = []admissionregistrationv1.Validation{
		{Expression: "oldObject.spec.containers.all(c, !c.image.endsWith(':latest'))"},
	}
	polex := buildException("default", "polex", policy.GetName())
	polex.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
		{Name: "exempt", Expression: "object == null && oldObject.metadata.name == 'legacy-app'"},
	}
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{polex}, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	for name, want := range map[string]engineapi.RuleStatus{
		"legacy-app": engineapi.RuleStatusSkip,
		"attacker":   engineapi.RuleStatusFail,
	} {
		t.Run(name, func(t *testing.T) {
			req := celengine.Request(
				nil,
				schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
				schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
				"",
				name,
				"default",
				admissionv1.Delete,
				authenticationv1.UserInfo{},
				nil,
				workloadWithLatestImage("JobSet", name, nil, map[string]any{"name": "legacy-app"}),
				false,
				nil,
			)
			resp, err := eng.Handle(context.Background(), req, nil)
			require.NoError(t, err)
			var fired []celengine.ValidatingPolicyResponse
			for _, p := range resp.Policies {
				if len(p.Rules) > 0 {
					fired = append(fired, p)
				}
			}
			require.Len(t, fired, 1)
			require.Len(t, fired[0].Rules, 1)
			rule := fired[0].Rules[0]
			assert.Equal(t, want, rule.Status(), "message: %s", rule.Message())
		})
	}
}

// An exception reads the pod spec through request.object and request.oldObject just as through
// object and oldObject: for a built-in pod controller autogen rewrites request.object.spec to the
// pod template's spec too, so in extraction mode request.object must not be the raw workload.
// Metadata read through request.object stays the workload's, as it does for object.
func TestHandle_ExtractionMode_ExceptionsReadThePodSpecThroughRequest(t *testing.T) {
	const (
		hasWorker = ".spec.containers.exists(c, c.name == 'worker')"
		isLegacy  = ".metadata.name == 'legacy-app'"
	)
	tests := []struct {
		name             string
		operation        admissionv1.Operation
		exception        string
		workloadName     string
		templateMetadata map[string]any
		want             engineapi.RuleStatus
	}{{
		name:         "update: object, oldObject and their request equivalents read the pod spec",
		operation:    admissionv1.Update,
		exception:    "object" + hasWorker + " && request.object" + hasWorker + " && oldObject" + hasWorker + " && request.oldObject" + hasWorker,
		workloadName: "app",
		want:         engineapi.RuleStatusSkip,
	}, {
		name:         "update: request.object and request.oldObject keep the workload's name",
		operation:    admissionv1.Update,
		exception:    "request.object" + isLegacy + " && request.oldObject" + isLegacy,
		workloadName: "legacy-app",
		want:         engineapi.RuleStatusSkip,
	}, {
		name:             "update: a template cannot claim a name through request.object",
		operation:        admissionv1.Update,
		exception:        "request.object" + isLegacy,
		workloadName:     "attacker",
		templateMetadata: map[string]any{"name": "legacy-app"},
		want:             engineapi.RuleStatusFail,
	}, {
		name:         "delete: request.object is null, oldObject and request.oldObject read the pod spec",
		operation:    admissionv1.Delete,
		exception:    "request.operation == 'DELETE' && has(request.object) && request.object == null && oldObject" + hasWorker + " && request.oldObject" + hasWorker + " && request.oldObject" + isLegacy,
		workloadName: "legacy-app",
		want:         engineapi.RuleStatusSkip,
	}, {
		name:             "delete: a template cannot claim a name through request.oldObject",
		operation:        admissionv1.Delete,
		exception:        "request.oldObject" + isLegacy,
		workloadName:     "attacker",
		templateMetadata: map[string]any{"name": "legacy-app"},
		want:             engineapi.RuleStatusFail,
	}}
	for _, tt := range tests {
		for _, kind := range []string{"Deployment", "JobSet"} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				policy := buildDisallowLatestTagPolicy()
				policy.Spec.AutogenConfiguration.PodControllers.Controllers = []string{"deployments", "jobsets.v1alpha2.jobset.x-k8s.io"}
				policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.Update, admissionregistrationv1.Delete}
				policy.Spec.Validations = []admissionregistrationv1.Validation{
					{Expression: "(request.operation == 'DELETE' ? oldObject.spec.containers : object.spec.containers).all(c, !c.image.endsWith(':latest'))"},
				}
				polex := buildException("default", "polex", policy.GetName())
				polex.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "exempt", Expression: tt.exception}}
				provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{polex}, celengine.ExceptionScopeAll)
				require.NoError(t, err)
				eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

				gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
				gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
				if kind == "JobSet" {
					gvk = schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"}
					gvr = schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"}
				}
				oldObject := workloadWithLatestImage(kind, tt.workloadName, nil, tt.templateMetadata)
				var object runtime.Object
				if tt.operation == admissionv1.Update {
					object = workloadWithLatestImage(kind, tt.workloadName, nil, tt.templateMetadata)
				}
				req := celengine.Request(
					nil,
					gvk,
					gvr,
					"",
					tt.workloadName,
					"default",
					tt.operation,
					authenticationv1.UserInfo{},
					object,
					oldObject,
					false,
					nil,
				)
				resp, err := eng.Handle(context.Background(), req, nil)
				require.NoError(t, err)
				var fired []celengine.ValidatingPolicyResponse
				for _, p := range resp.Policies {
					if len(p.Rules) > 0 {
						fired = append(fired, p)
					}
				}
				require.Len(t, fired, 1)
				require.Len(t, fired[0].Rules, 1)
				rule := fired[0].Rules[0]
				assert.Equal(t, tt.want, rule.Status(), "message: %s", rule.Message())
			})
		}
	}
}

func TestWithValidationIndex(t *testing.T) {
	t.Run("nil props", func(t *testing.T) {
		out := withValidationIndex(nil, 3)
		assert.Equal(t, "3", out["cel.validationIndex"])
	})

	t.Run("existing props are preserved", func(t *testing.T) {
		props := map[string]string{"existing-key": "existing-value"}
		out := withValidationIndex(props, 1)
		assert.Equal(t, "1", out["cel.validationIndex"])
		assert.Equal(t, "existing-value", out["existing-key"])
	})

	t.Run("does not mutate original map", func(t *testing.T) {
		props := map[string]string{"key": "val"}
		_ = withValidationIndex(props, 5)
		_, exists := props["cel.validationIndex"]
		assert.False(t, exists, "original props map must not be mutated")
	})

	t.Run("existing cel.validationIndex is not overwritten", func(t *testing.T) {
		props := map[string]string{"cel.validationIndex": "user-defined"}
		out := withValidationIndex(props, 2)
		assert.Equal(t, "user-defined", out["cel.validationIndex"],
			"user-defined cel.validationIndex must not be clobbered by the engine")
	})
}

// buildException creates a PolicyException targeting the named ValidatingPolicy, matching every
// resource, with the given compensating controls.
func buildException(namespace, name, policyName string, validations ...admissionregistrationv1.Validation) *policiesv1beta1.PolicyException {
	return &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs:      []policiesv1beta1.PolicyRef{{Name: policyName, Kind: "ValidatingPolicy"}},
			MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "always", Expression: "true"}},
			Validations:     validations,
		},
	}
}

func handle(t *testing.T, policy *policiesv1beta1.ValidatingPolicy, payload map[string]any, exceptions ...*policiesv1beta1.PolicyException) engineapi.RuleResponse {
	t.Helper()
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, exceptions, celengine.ExceptionScopeAll)
	require.NoError(t, err)

	resp, err := NewEngine(provider, nil, nil).Handle(
		context.Background(),
		celengine.RequestFromJSON(nil, &unstructured.Unstructured{Object: payload}),
		nil,
	)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)
	return resp.Policies[0].Rules[0]
}

// denyingPolicy fails for every resource, so the only thing that can produce a pass or skip is an
// exception being granted.
func denyingPolicy() *policiesv1beta1.ValidatingPolicy {
	return buildJSONPolicy("compensating-controls", []admissionregistrationv1.Validation{
		{Expression: "false", Message: "base policy denied"},
	})
}

// admittingPolicy passes for every resource: nothing here needs an exception at all.
func admittingPolicy() *policiesv1beta1.ValidatingPolicy {
	return buildJSONPolicy("compensating-controls", []admissionregistrationv1.Validation{
		{Expression: "true", Message: "base policy would pass"},
	})
}

func ticketRequired() admissionregistrationv1.Validation {
	return admissionregistrationv1.Validation{Expression: "has(object.ticket)", Message: "ticket required"}
}

func TestHandle_CompensatingControlsSatisfied(t *testing.T) {
	// The control holds, so the exception is granted and the policy is bypassed.
	rule := handle(t, denyingPolicy(), map[string]any{"ticket": "SEC-1"},
		buildException("default", "polex", "compensating-controls", ticketRequired()),
	)
	assert.Equal(t, engineapi.RuleStatusSkip, rule.Status())
	assert.Contains(t, rule.Message(), "due to policy exception")
	assert.True(t, rule.IsException())
}

func TestHandle_CompensatingControlsRefusedAndPolicyFails(t *testing.T) {
	// The control fails so the exception grants nothing, and the policy denies the resource on
	// its own. The message must be the control's: it is the only place the submitter learns an
	// exception existed and what it would have taken to qualify.
	rule := handle(t, denyingPolicy(), map[string]any{},
		buildException("default", "polex", "compensating-controls", ticketRequired()),
	)
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Equal(t, "ticket required", rule.Message())
	assert.NotContains(t, rule.Message(), "base policy denied")
	// the refused exception is still recorded, so reports name it
	require.Len(t, rule.Exceptions(), 1)
	assert.Equal(t, "polex", rule.Exceptions()[0].GetName())
}

func TestHandle_CompensatingControlsRefusedButPolicyPasses(t *testing.T) {
	// A resource that satisfies the policy needs no exception, so a failing control must not be
	// able to deny it. Compensating controls gate the bypass, never the resource.
	rule := handle(t, admittingPolicy(), map[string]any{},
		buildException("default", "polex", "compensating-controls", ticketRequired()),
	)
	assert.Equal(t, engineapi.RuleStatusPass, rule.Status())
	assert.Empty(t, rule.Exceptions())
}

func TestHandle_CompensatingControlsRefusedButAnotherExceptionGrants(t *testing.T) {
	// Exceptions compose as alternatives. One that demands a ticket and does not get it grants
	// nothing, but it must not veto an unconditional exception that already covers the resource.
	rule := handle(t, denyingPolicy(), map[string]any{},
		buildException("default", "b-open", "compensating-controls"),
		buildException("default", "a-strict", "compensating-controls", ticketRequired()),
	)
	assert.Equal(t, engineapi.RuleStatusSkip, rule.Status())
	assert.True(t, rule.IsException())
	require.Len(t, rule.Exceptions(), 1)
	assert.Equal(t, "b-open", rule.Exceptions()[0].GetName())
}

func TestHandle_CompensatingControlsMessageExpression(t *testing.T) {
	rule := handle(t, denyingPolicy(), map[string]any{"app": "legacy-app-1"},
		buildException("default", "polex", "compensating-controls",
			admissionregistrationv1.Validation{
				Expression:        "has(object.ticket)",
				Message:           "static message",
				MessageExpression: "'no ticket on ' + object.app",
			}),
	)
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Equal(t, "no ticket on legacy-app-1", rule.Message())
}

func TestHandle_CompensatingControlsMessageExpressionError(t *testing.T) {
	rule := handle(t, denyingPolicy(), map[string]any{},
		buildException("default", "polex", "compensating-controls",
			admissionregistrationv1.Validation{
				Expression:        "has(object.ticket)",
				Message:           "static message",
				MessageExpression: "'string ' + object.absent",
			}),
	)
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Contains(t, rule.Message(), "failed to evaluate message expression")
	assert.NotEmpty(t, rule.MessageExpressionError())
}

func TestHandle_MessageExpressionError(t *testing.T) {
	policy := buildJSONPolicy("msg-expr-error", []admissionregistrationv1.Validation{
		{
			Expression:        "false",
			Message:           "fallback",
			MessageExpression: "'string ' + object.absent",
		},
	})
	rule := handle(t, policy, map[string]any{})
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Contains(t, rule.Message(), "failed to evaluate message expression")
	assert.NotEmpty(t, rule.MessageExpressionError())
}

func TestHandle_CompensatingControlsFirstRefusalWins(t *testing.T) {
	// Two matching exceptions both refuse. Exceptions are compiled in sorted order, so the
	// reported message is the same on every request rather than following informer order.
	rule := handle(t, denyingPolicy(), map[string]any{},
		buildException("default", "b-second", "compensating-controls",
			admissionregistrationv1.Validation{Expression: "has(object.b)", Message: "second refusal"}),
		buildException("default", "a-first", "compensating-controls",
			admissionregistrationv1.Validation{Expression: "has(object.a)", Message: "first refusal"}),
	)
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Equal(t, "first refusal", rule.Message())
	require.Len(t, rule.Exceptions(), 1)
	assert.Equal(t, "a-first", rule.Exceptions()[0].GetName())
}

func TestHandle_CompensatingControlsNotEvaluatedWhenExceptionDoesNotMatch(t *testing.T) {
	// The controls gate the exception, not the resource: if the exception's matchConditions do not
	// match, its controls are irrelevant and the base policy applies as usual.
	polex := buildException("default", "polex", "compensating-controls", ticketRequired())
	polex.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
		{Name: "never", Expression: "false"},
	}
	rule := handle(t, denyingPolicy(), map[string]any{}, polex)
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Equal(t, "base policy denied", rule.Message())
	assert.False(t, rule.IsException())
}

func TestHandle_CompensatingControlsNotReportedWhenPolicyExcludesResource(t *testing.T) {
	// The policy's own matchConditions put this resource out of scope, so the policy never
	// applies. A refused exception must not resurrect it as a denial.
	policy := denyingPolicy()
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
		{Name: "in-scope", Expression: "has(object.inScope)"},
	}
	rule := handle(t, policy, map[string]any{},
		buildException("default", "polex", "compensating-controls", ticketRequired()),
	)
	assert.Equal(t, engineapi.RuleStatusSkip, rule.Status())
	assert.Empty(t, rule.Exceptions())
}

func TestHandle_CompensatingControlsEvaluationErrorAndPolicyFails(t *testing.T) {
	// A control that cannot be evaluated leaves us unable to tell whether the bypass was earned,
	// so it surfaces as an error rather than silently granting or denying the exception.
	rule := handle(t, denyingPolicy(), map[string]any{},
		buildException("default", "polex", "compensating-controls",
			// compiles to bool, but the key is absent at evaluation time
			admissionregistrationv1.Validation{Expression: "object.missing == 'x'", Message: "unreachable"}),
	)
	assert.Equal(t, engineapi.RuleStatusError, rule.Status())
	assert.Contains(t, rule.Message(), "failed to evaluate compensating controls")
	require.Len(t, rule.Exceptions(), 1)
}

func TestHandle_CompensatingControlsEvaluationErrorButPolicyPasses(t *testing.T) {
	// Even an unevaluatable control is moot once the resource satisfies the policy on its own.
	rule := handle(t, admittingPolicy(), map[string]any{},
		buildException("default", "polex", "compensating-controls",
			admissionregistrationv1.Validation{Expression: "object.missing == 'x'", Message: "unreachable"}),
	)
	assert.Equal(t, engineapi.RuleStatusPass, rule.Status())
}

func TestHandle_CompensatingControlsWithAllowedValues(t *testing.T) {
	// A refused exception contributes nothing at all, not even its allowedValues, and the
	// refusal is carried through a real policy evaluation rather than short-circuiting it.
	policy := buildJSONPolicy("compensating-controls", []admissionregistrationv1.Validation{
		{Expression: "object.name in exceptions.allowedValues", Message: "name not allowed"},
	})
	rule := handle(t, policy, map[string]any{"name": "other"},
		func() *policiesv1beta1.PolicyException {
			polex := buildException("default", "polex", "compensating-controls", ticketRequired())
			polex.Spec.AllowedValues = []string{"blessed"}
			return polex
		}(),
	)
	assert.Equal(t, engineapi.RuleStatusFail, rule.Status())
	assert.Equal(t, "ticket required", rule.Message())
}

func TestNewProvider_CompensatingControlCompileErrorNamesTheException(t *testing.T) {
	// A bad expression in an exception must be reported against the exception, not the policy's
	// own spec, otherwise the operator has no way to tell which resource is at fault.
	policy := buildJSONPolicy("compensating-controls", []admissionregistrationv1.Validation{
		{Expression: "true"},
	})
	polex := buildException("prod", "needs-ticket", "compensating-controls",
		admissionregistrationv1.Validation{Expression: "'not a bool'"})

	_, err := NewProvider(compiler.NewCompiler(),
		[]policiesv1beta1.ValidatingPolicyLike{policy},
		[]*policiesv1beta1.PolicyException{polex}, celengine.ExceptionScopeAll)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exception[prod/needs-ticket].spec.validations[0].expression")
}

func TestNewProvider_CompensatingControlCannotReferencePolicyScopedIdentifiers(t *testing.T) {
	// `variables` and `exceptions` belong to the policy and hold nothing at the point an
	// exception is evaluated. Leaving them undeclared turns what would be an unresolvable
	// attribute at admission time into a compile error the author sees immediately.
	for _, expression := range []string{"variables.env == 'prod'", "object.image in exceptions.allowedImages"} {
		t.Run(expression, func(t *testing.T) {
			policy := buildJSONPolicy("compensating-controls", []admissionregistrationv1.Validation{
				{Expression: "true"},
			})
			policy.Spec.Variables = []admissionregistrationv1.Variable{{Name: "env", Expression: "'prod'"}}
			polex := buildException("prod", "needs-ticket", "compensating-controls",
				admissionregistrationv1.Validation{Expression: expression})

			_, err := NewProvider(compiler.NewCompiler(),
				[]policiesv1beta1.ValidatingPolicyLike{policy},
				[]*policiesv1beta1.PolicyException{polex}, celengine.ExceptionScopeAll)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "exception[prod/needs-ticket].spec.validations[0].expression")
		})
	}
}

// TestHandle_ExtractionMode_AllTemplatesSkippedStillCarriesTrace verifies the evaluateExtracted
// fix: when every synthesized pod template is excluded by a match condition (so evaluateExtracted
// would previously fall through to nil, nil), the trace of the last skipped template is still
// surfaced instead of being silently discarded. The JobSet fixture has exactly one pod template,
// so "all" and "the last" are the same template here.
func TestHandle_ExtractionMode_AllTemplatesSkippedStillCarriesTrace(t *testing.T) {
	policy := buildDisallowLatestTagPolicy()
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
		Name:       "never",
		Expression: "object.metadata.name != object.metadata.name", // always false
	}}
	provider, err := NewProvider(compiler.NewCompilerWithTrace(true), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	noopNsResolver := func(string) *corev1.Namespace { return nil }
	eng := NewEngine(provider, noopNsResolver, matching.NewMatcher())

	req := celengine.Request(
		nil,
		schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
		schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
		"",
		"latest-tag-jobset",
		"default",
		admissionv1.Create,
		authenticationv1.UserInfo{},
		jobSetWithImage("bash:1.0"),
		nil,
		false,
		nil,
	)
	resp, err := eng.Handle(context.Background(), req, nil)
	require.NoError(t, err)

	var fired []celengine.ValidatingPolicyResponse
	for _, p := range resp.Policies {
		if len(p.Rules) > 0 {
			fired = append(fired, p)
		}
	}
	require.Len(t, fired, 1, "the extraction-mode JobSet target should still produce a (skipped) rule")
	assert.Equal(t, engineapi.RuleStatusSkip, fired[0].Rules[0].Status())

	require.NotNil(t, fired[0].Trace, "the match-condition trace of the only (skipped) template must not be silently lost")
	assert.Equal(t, trace.VerdictSkip, fired[0].Trace.Verdict.Status)
	require.Len(t, fired[0].Trace.Match, 1)
	assert.Equal(t, "never", fired[0].Trace.Match[0].Name)
	assert.Equal(t, "false", fired[0].Trace.Match[0].Result)
}

// TestHandle_ExtractionMode_MatchConditionErrorKeepsTrace covers the extraction-mode error path: a
// match condition that errors on a synthesized pod must still hand its match trace up to --explain,
// labelled with the pod template path, while the rule outcome stays exactly what it is untraced.
func TestHandle_ExtractionMode_MatchConditionErrorKeepsTrace(t *testing.T) {
	policy := buildDisallowLatestTagPolicy()
	// the synthesized pod has no labels, so this lookup is a runtime error; with the default
	// failurePolicy (Fail) the error is returned rather than treated as a non-match
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
		Name:       "owner-is-platform",
		Expression: "object.metadata.labels.owner == 'platform'",
	}}
	handle := func(traced bool) celengine.ValidatingPolicyResponse {
		provider, err := NewProvider(compiler.NewCompilerWithTrace(traced), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
		require.NoError(t, err)
		eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())
		req := celengine.Request(
			nil,
			schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
			schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
			"",
			"latest-tag-jobset",
			"default",
			admissionv1.Create,
			authenticationv1.UserInfo{},
			jobSetWithImage("bash:1.0"),
			nil,
			false,
			nil,
		)
		resp, err := eng.Handle(context.Background(), req, nil)
		require.NoError(t, err)
		var fired []celengine.ValidatingPolicyResponse
		for _, p := range resp.Policies {
			if len(p.Rules) > 0 {
				fired = append(fired, p)
			}
		}
		require.Len(t, fired, 1)
		return fired[0]
	}

	untraced := handle(false)
	traced := handle(true)

	// the rule outcome is the same either way
	assert.Equal(t, engineapi.RuleStatusError, untraced.Rules[0].Status())
	assert.Equal(t, untraced.Rules[0].Status(), traced.Rules[0].Status())
	assert.Equal(t, untraced.Rules[0].Message(), traced.Rules[0].Message())
	assert.Contains(t, untraced.Rules[0].Message(), "failed to evaluate policy")
	assert.NotContains(t, untraced.Rules[0].Message(), "failed to load context")
	assert.Contains(t, untraced.Rules[0].Message(), "no such key: labels")
	assert.Nil(t, untraced.Trace)

	// with tracing, the failing condition is kept instead of a bare ERROR
	require.NotNil(t, traced.Trace)
	assert.Equal(t, trace.VerdictError, traced.Trace.Verdict.Status)
	assert.Contains(t, traced.Trace.Verdict.Message, "pod template at spec.replicatedJobs[0].template.spec.template")
	require.Len(t, traced.Trace.Match, 1)
	assert.Equal(t, "owner-is-platform", traced.Trace.Match[0].Name)
	var sawError bool
	for _, n := range traced.Trace.Match[0].Nodes {
		if n.Error != "" {
			sawError = true
		}
	}
	assert.True(t, sawError, "the failing condition should show which sub-expression errored")
}

// TestHandle_TracedExceptionFollowsReportResult: an exempted resource is reported as a pass or a
// skip depending on the selected exception's reportResult, and the trace must say the same thing
// the summary counts, naming the exceptions.
func TestHandle_TracedExceptionFollowsReportResult(t *testing.T) {
	withReportResult := func(ex *policiesv1beta1.PolicyException, reportResult string) *policiesv1beta1.PolicyException {
		ex.Spec.ReportResult = reportResult
		return ex
	}
	withPriority := func(ex *policiesv1beta1.PolicyException, priority string) *policiesv1beta1.PolicyException {
		ex.Labels = map[string]string{reportutils.LabelPolicyExceptionPriority: priority}
		return ex
	}
	tests := []struct {
		name       string
		exceptions []*policiesv1beta1.PolicyException
		ruleStatus engineapi.RuleStatus
		verdict    string
		names      []string
	}{{
		name:       "reportResult pass",
		exceptions: []*policiesv1beta1.PolicyException{withReportResult(buildException("default", "polex", "compensating-controls"), "pass")},
		ruleStatus: engineapi.RuleStatusPass,
		verdict:    trace.VerdictPass,
		names:      []string{"default/polex"},
	}, {
		name:       "reportResult unset",
		exceptions: []*policiesv1beta1.PolicyException{buildException("default", "polex", "compensating-controls")},
		ruleStatus: engineapi.RuleStatusSkip,
		verdict:    trace.VerdictSkip,
		names:      []string{"default/polex"},
	}, {
		name: "the highest-priority exception decides",
		exceptions: []*policiesv1beta1.PolicyException{
			buildException("default", "low", "compensating-controls"),
			withPriority(withReportResult(buildException("default", "high", "compensating-controls"), "pass"), "10"),
		},
		ruleStatus: engineapi.RuleStatusPass,
		verdict:    trace.VerdictPass,
		names:      []string{"default/low", "default/high"},
	}, {
		name: "the highest negative priority decides",
		exceptions: []*policiesv1beta1.PolicyException{
			withPriority(buildException("default", "first", "compensating-controls"), "-10"),
			withPriority(withReportResult(buildException("default", "second", "compensating-controls"), "pass"), "-5"),
		},
		ruleStatus: engineapi.RuleStatusPass,
		verdict:    trace.VerdictPass,
		names:      []string{"default/first", "default/second"},
	}, {
		name: "an unlabelled exception outranks a negative priority",
		exceptions: []*policiesv1beta1.PolicyException{
			withPriority(withReportResult(buildException("default", "negative", "compensating-controls"), "pass"), "-5"),
			buildException("default", "unlabelled", "compensating-controls"),
		},
		ruleStatus: engineapi.RuleStatusSkip,
		verdict:    trace.VerdictSkip,
		names:      []string{"default/negative", "default/unlabelled"},
	}, {
		name: "an invalid priority label counts as priority 0",
		exceptions: []*policiesv1beta1.PolicyException{
			withPriority(withReportResult(buildException("default", "negative", "compensating-controls"), "pass"), "-5"),
			withPriority(buildException("default", "invalid", "compensating-controls"), "invalid"),
		},
		ruleStatus: engineapi.RuleStatusSkip,
		verdict:    trace.VerdictSkip,
		names:      []string{"default/negative", "default/invalid"},
	}, {
		name: "the first exception wins a tie",
		exceptions: []*policiesv1beta1.PolicyException{
			withPriority(withReportResult(buildException("default", "first", "compensating-controls"), "pass"), "-5"),
			withPriority(buildException("default", "second", "compensating-controls"), "-5"),
		},
		ruleStatus: engineapi.RuleStatusPass,
		verdict:    trace.VerdictPass,
		names:      []string{"default/first", "default/second"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := NewProvider(compiler.NewCompilerWithTrace(true), []policiesv1beta1.ValidatingPolicyLike{denyingPolicy()}, tt.exceptions, celengine.ExceptionScopeAll)
			require.NoError(t, err)
			resp, err := NewEngine(provider, nil, nil).Handle(
				context.Background(),
				celengine.RequestFromJSON(nil, &unstructured.Unstructured{Object: map[string]any{}}),
				nil,
			)
			require.NoError(t, err)
			require.Len(t, resp.Policies, 1)
			require.Len(t, resp.Policies[0].Rules, 1)
			assert.Equal(t, tt.ruleStatus, resp.Policies[0].Rules[0].Status())

			d := resp.Policies[0].Trace
			require.NotNil(t, d)
			assert.Equal(t, tt.verdict, d.Verdict.Status, "the trace must agree with the reported result")
			assert.Equal(t, resp.Policies[0].Rules[0].Message(), d.Verdict.Message)
			for _, name := range tt.names {
				assert.Contains(t, d.Verdict.Message, name, "the trace names every matched exception")
			}
		})
	}
}

// jobSetWithImages builds a JobSet with one replicatedJob (so one pod template) per image, in order.
func jobSetWithImages(images ...string) *unstructured.Unstructured {
	jobs := make([]any, 0, len(images))
	for i, image := range images {
		jobs = append(jobs, map[string]any{
			"name": fmt.Sprintf("job-%d", i),
			"template": map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "worker", "image": image}},
			}}}},
		})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]any{"name": "multi-template-jobset", "namespace": "default"},
		"spec":       map[string]any{"replicatedJobs": jobs},
	}}
}

// TestHandle_ExtractionMode_MultiTemplateTraceSelection covers which template's result and trace
// evaluateExtracted reports when a JobSet carries several pod templates: a failing template wins
// outright, otherwise the last evaluated template wins, and only when every template was skipped
// does the last skipped template's match trace come through. A match condition excludes any
// template whose image starts with "skip/", so each case controls which templates are evaluated.
func TestHandle_ExtractionMode_MultiTemplateTraceSelection(t *testing.T) {
	tests := []struct {
		name       string
		images     []string
		wantStatus engineapi.RuleStatus
		wantTrace  string
		// wantMatch is the match condition result in the reported trace; wantImage is an image
		// that must appear in it, which identifies the template whose trace was kept
		wantMatch string
		wantImage string
	}{{
		name:       "every template skipped keeps the last skipped trace",
		images:     []string{"skip/first:1.0", "skip/second:1.0"},
		wantStatus: engineapi.RuleStatusSkip,
		wantTrace:  trace.VerdictSkip,
		wantMatch:  "false",
		wantImage:  "skip/second:1.0",
	}, {
		name:       "a later evaluated template takes precedence over an earlier skipped one",
		images:     []string{"skip/first:1.0", "bash:1.0"},
		wantStatus: engineapi.RuleStatusPass,
		wantTrace:  trace.VerdictPass,
		wantMatch:  "true",
		wantImage:  "bash:1.0",
	}, {
		name:       "an evaluated template is not overridden by a later skipped one",
		images:     []string{"bash:1.0", "skip/second:1.0"},
		wantStatus: engineapi.RuleStatusPass,
		wantTrace:  trace.VerdictPass,
		wantMatch:  "true",
		wantImage:  "bash:1.0",
	}, {
		name:       "a failing template wins over skipped ones",
		images:     []string{"skip/first:1.0", "bash:latest", "skip/third:1.0"},
		wantStatus: engineapi.RuleStatusFail,
		wantTrace:  trace.VerdictFail,
		wantMatch:  "true",
		wantImage:  "bash:latest",
	}, {
		name:       "a failing template wins over an earlier passing one",
		images:     []string{"bash:1.0", "bash:latest"},
		wantStatus: engineapi.RuleStatusFail,
		wantTrace:  trace.VerdictFail,
		wantMatch:  "true",
		wantImage:  "bash:latest",
	}, {
		name:       "a failing template is not overridden by a later passing one",
		images:     []string{"bash:latest", "bash:1.0"},
		wantStatus: engineapi.RuleStatusFail,
		wantTrace:  trace.VerdictFail,
		wantMatch:  "true",
		wantImage:  "bash:latest",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := buildDisallowLatestTagPolicy()
			policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
				Name:       "not-skipped-image",
				Expression: "!object.spec.containers.exists(c, c.image.startsWith('skip/'))",
			}}
			provider, err := NewProvider(compiler.NewCompilerWithTrace(true), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
			require.NoError(t, err)
			eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

			req := celengine.Request(
				nil,
				schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
				schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
				"",
				"multi-template-jobset",
				"default",
				admissionv1.Create,
				authenticationv1.UserInfo{},
				jobSetWithImages(tt.images...),
				nil,
				false,
				nil,
			)
			resp, err := eng.Handle(context.Background(), req, nil)
			require.NoError(t, err)

			var fired []celengine.ValidatingPolicyResponse
			for _, p := range resp.Policies {
				if len(p.Rules) > 0 {
					fired = append(fired, p)
				}
			}
			require.Len(t, fired, 1)
			assert.Equal(t, tt.wantStatus, fired[0].Rules[0].Status())

			got := fired[0].Trace
			require.NotNil(t, got)
			assert.Equal(t, tt.wantTrace, got.Verdict.Status)
			require.Len(t, got.Match, 1)
			assert.Equal(t, "not-skipped-image", got.Match[0].Name)
			assert.Equal(t, tt.wantMatch, got.Match[0].Result)
			var sawImage bool
			for _, n := range got.Match[0].Nodes {
				if strings.Contains(n.Value, tt.wantImage) {
					sawImage = true
				}
			}
			assert.True(t, sawImage, "the reported trace should come from the template running %s", tt.wantImage)
		})
	}
}

func TestHandle_JsonPayload_PredicateFilter(t *testing.T) {
	policy1 := buildJSONPolicy("policy-1", nil)
	policy2 := buildJSONPolicy("policy-2", nil)

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy1, policy2}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	jsonPayload := &unstructured.Unstructured{
		Object: map[string]any{
			"message": "hello",
		},
	}
	req := celengine.RequestFromJSON(nil, jsonPayload)

	t.Run("predicate filters policy", func(t *testing.T) {
		resp, err := eng.Handle(context.Background(), req, func(p policiesv1beta1.ValidatingPolicyLike) bool {
			return p.GetName() == "policy-1"
		})
		require.NoError(t, err)
		require.Len(t, resp.Policies, 1)
		assert.Equal(t, "policy-1", resp.Policies[0].Policy.GetName())
	})

	t.Run("nil predicate evaluates all policies", func(t *testing.T) {
		resp, err := eng.Handle(context.Background(), req, nil)
		require.NoError(t, err)
		require.Len(t, resp.Policies, 2)
	})
}

// TestHandle_SharedActivationBuilder_MultiplePolicies verifies that multiple matching
// policies share a single ActivationBuilder instance during evaluation and activation
// assembly is performed at most once, while policies skipped by matching criteria do not
// assemble activation data.
func TestHandle_SharedActivationBuilder_MultiplePolicies(t *testing.T) {
	podMatchConstraints := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
					},
				},
			},
		},
	}

	matchingPolicy1 := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "matching-1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: podMatchConstraints,
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name == 'test-pod'"},
			},
		},
	}
	matchingPolicy2 := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "matching-2"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: podMatchConstraints,
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name == 'test-pod'"},
			},
		},
	}
	skippedPolicy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "skipped"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name == 'never-reached'"},
			},
		},
	}

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{matchingPolicy1, matchingPolicy2, skippedPolicy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)

	eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "test-pod",
				"namespace": "default",
			},
		},
	}
	req := celengine.Request(
		nil,
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
		"",
		"test-pod",
		"default",
		admissionv1.Create,
		authenticationv1.UserInfo{},
		pod,
		nil,
		false,
		nil,
	)

	var builderInstantiations int
	var builderInvocations int
	var assemblyInvocations int

	orig := newActivationBuilder
	newActivationBuilder = func(
		attr admission.Attributes,
		request *admissionv1.AdmissionRequest,
		namespace runtime.Object,
		requestMapFn func() (map[string]any, error),
		fallback celcompiler.RequestMapBuilder,
	) celcompiler.ActivationBuilder {
		builderInstantiations++
		countedRequestMapFn := func() (map[string]any, error) {
			assemblyInvocations++
			if requestMapFn != nil {
				return requestMapFn()
			}
			return nil, nil
		}
		realBuilder := orig(attr, request, namespace, countedRequestMapFn, fallback)
		return func() (celcompiler.ActivationData, error) {
			builderInvocations++
			return realBuilder()
		}
	}
	defer func() { newActivationBuilder = orig }()

	resp, err := eng.Handle(context.Background(), req, nil)
	require.NoError(t, err)

	var evaluated []string
	for _, p := range resp.Policies {
		if len(p.Rules) > 0 {
			evaluated = append(evaluated, p.Policy.GetName())
			assert.Equal(t, engineapi.RuleStatusPass, p.Rules[0].Status())
		}
	}
	assert.ElementsMatch(t, []string{"matching-1", "matching-2"}, evaluated)

	assert.Equal(t, 1, builderInstantiations, "Handle must instantiate activation builder exactly once across the admission review")
	assert.Equal(t, 2, builderInvocations, "activation builder should be called once per matching policy (2 matching, 1 skipped)")
	assert.Equal(t, 1, assemblyInvocations, "activation assembly must execute exactly once through Handle across matching policies")
}

// TestHandle_SharedActivationBuilder_Failure verifies that when activation assembly
// fails (via an injected failing request-map function), the failure is memoized across
// matching policies by the original activation builder without any extra sync.OnceValues wrapper.
// The injected function executes exactly once, and all matching policies report RuleStatusError
// with the injected error.
func TestHandle_SharedActivationBuilder_Failure(t *testing.T) {
	podMatchConstraints := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
					},
				},
			},
		},
	}

	matchingPolicy1 := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "matching-1"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: podMatchConstraints,
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name == 'test-pod'"},
			},
		},
	}
	matchingPolicy2 := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "matching-2"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: podMatchConstraints,
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name == 'test-pod'"},
			},
		},
	}
	skippedPolicy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "skipped"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{""},
								APIVersions: []string{"v1"},
								Resources:   []string{"configmaps"},
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{
				{Expression: "object.metadata.name == 'never-reached'"},
			},
		},
	}

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{matchingPolicy1, matchingPolicy2, skippedPolicy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)

	eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "test-pod",
				"namespace": "default",
			},
		},
	}
	req := celengine.Request(
		nil,
		schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
		schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
		"",
		"test-pod",
		"default",
		admissionv1.Create,
		authenticationv1.UserInfo{},
		pod,
		nil,
		false,
		nil,
	)

	var requestMapInvocations int
	injectedErr := errors.New("simulated activation failure")

	orig := newActivationBuilder
	newActivationBuilder = func(
		attr admission.Attributes,
		request *admissionv1.AdmissionRequest,
		namespace runtime.Object,
		requestMapFn func() (map[string]any, error),
		fallback celcompiler.RequestMapBuilder,
	) celcompiler.ActivationBuilder {
		failingRequestMapFn := func() (map[string]any, error) {
			requestMapInvocations++
			return nil, injectedErr
		}
		return orig(attr, request, namespace, failingRequestMapFn, fallback)
	}
	defer func() { newActivationBuilder = orig }()

	resp, err := eng.Handle(context.Background(), req, nil)
	require.NoError(t, err)

	var evaluated []string
	for _, p := range resp.Policies {
		if len(p.Rules) > 0 {
			evaluated = append(evaluated, p.Policy.GetName())
			assert.Equal(t, engineapi.RuleStatusError, p.Rules[0].Status())
			assert.Contains(t, p.Rules[0].Message(), injectedErr.Error())
		}
	}
	assert.ElementsMatch(t, []string{"matching-1", "matching-2"}, evaluated)
	assert.Equal(t, 1, requestMapInvocations, "injected failing request-map function must run exactly once across matching policies")
}

// buildJSONPolicyWithMatchConstraints creates a ValidatingPolicy in JSON mode
// that also has matchConstraints set (required for non-test callers).
func buildJSONPolicyWithMatchConstraints(name string, validations []admissionregistrationv1.Validation) *policiesv1beta1.ValidatingPolicy {
	pol := buildJSONPolicy(name, validations)
	pol.Spec.MatchConstraints = &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"ci.example.com"},
					APIVersions: []string{"v1"},
					Resources:   []string{"pipelinegates"},
				},
				Operations: []admissionregistrationv1.OperationType{
					admissionregistrationv1.OperationAll,
				},
			},
		}},
	}
	return pol
}

// TestVPOL_AttestationFunctionsAvailable verifies that the attestation CEL
// functions (verifyAttestationSignatures, verifyImageSignatures, getImageData,
// extractPayload) are registered in the VPOL compiler environment and therefore
// available in ValidatingPolicy CEL expressions.
//
// This is an end-to-end test of the full VPOL compiler → engine → handle path.
// It does not make real registry calls; instead it verifies that:
//   - The expression compiles without "undeclared reference" errors.
//   - Evaluation produces a runtime error (registry not reachable) rather than
//     a compile-time "function not found" error, proving the function is wired up.
func TestVPOL_AttestationFunctionsAvailable(t *testing.T) {
	tests := []struct {
		name       string
		expression string
	}{
		{
			name:       "verifyAttestationSignatures",
			expression: `verifyAttestationSignatures(object.ociRef, "https://slsa.dev/provenance/v1", []) >= 0`,
		},
		{
			name:       "verifyImageSignatures",
			expression: `verifyImageSignatures(object.ociRef, []) >= 0`,
		},
		{
			// getImageData returns dyn; the expression just needs to compile.
			name:       "getImageData_registered",
			expression: `getImageData(object.ociRef) != null || true`,
		},
		{
			// extractPayload returns dyn; compile-time check only.
			name:       "extractPayload_registered",
			expression: `extractPayload(object.ociRef, "https://slsa.dev/provenance/v1") != null || true`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := buildJSONPolicyWithMatchConstraints("test-attestation-"+tt.name,
				[]admissionregistrationv1.Validation{{Expression: tt.expression}},
			)
			// Compilation must succeed — if the functions are not registered this
			// returns a field error with "undeclared reference".
			provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
			require.NoError(t, err, "policy with %s expression must compile", tt.name)
			require.NotNil(t, provider)
		})
	}
}

// TestVPOL_AttestationPipelineGatePattern shows the intended CI/CD gate use
// case: a ValidatingPolicy that validates a PipelineGate resource by verifying
// an attestation on the OCI artifact referenced in the resource's ociRef field.
//
// The test verifies the policy compiles and that evaluation against a sample
// PipelineGate object reaches the attestation function (evidenced by a registry
// fetch error rather than a compilation error or "function not defined").
func TestVPOL_AttestationPipelineGatePattern(t *testing.T) {
	const policyExpr = `
		verifyAttestationSignatures(
			object.spec.ociRef,
			"https://slsa.dev/provenance/v1",
			[{"cosign": {"keyless": {"identities": [{"issuer": "https://token.actions.githubusercontent.com", "subjectRegExp": ".*"}]}}}]
		) > 0
	`
	policy := buildJSONPolicyWithMatchConstraints("pipeline-gate-slsa", []admissionregistrationv1.Validation{
		{
			Expression: policyExpr,
			Message:    "SLSA provenance attestation is required",
		},
	})

	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err, "pipeline gate policy must compile without errors")

	eng := NewEngine(provider, nil, nil)
	gate := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"ociRef": "ghcr.io/example/app:v1.2.3",
		},
	}}

	resp, err := eng.Handle(context.Background(), celengine.RequestFromJSON(nil, gate), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)

	rule := resp.Policies[0].Rules[0]
	// The rule must fail due to a runtime error (registry unreachable / image not
	// found), not a compilation error. A "function not found" error would indicate
	// the attestation lib was not registered in the VPOL compiler.
	assert.Equal(t, engineapi.RuleStatusError, rule.Status(),
		"expected runtime registry error, not a compile-time function-not-found failure")
	assert.NotContains(t, rule.Message(), "undeclared reference",
		"error must not be a compilation failure")
	assert.Contains(t, rule.Message(), "failed to get imagedata",
		"the attestor must convert and the call must reach the registry fetch")
}

// TestVPOL_ImageVerificationUsesSharedCache shows that ValidatingPolicy image
// verification reads the verification cache it shares with
// ImageValidatingPolicy: the artifact's registry doesn't exist, so the rule can
// only pass from the cached verdict.
func TestVPOL_ImageVerificationUsesSharedCache(t *testing.T) {
	const ref = "registry.invalid/example/model@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	attestors := []policiesv1beta1.Attestor{{Name: "notary", Notary: &policiesv1beta1.Notary{Certs: &policiesv1beta1.StringOrExpression{Value: "cert"}}}}
	ivCache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0))
	require.NoError(t, err)

	policy := buildJSONPolicyWithMatchConstraints("cached-signature", []admissionregistrationv1.Validation{{
		Expression: `verifyImageSignatures(object.spec.ociRef, [{"name": dyn("notary"), "notary": dyn({"certs": {"value": "cert"}})}]) == 1`,
	}})
	provider, err := NewProvider(compiler.NewCompiler(compiler.WithImageVerification(nil, ivCache)), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, nil, nil)
	gate := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"ociRef": ref}}}
	handle := func() *engineapi.RuleResponse {
		resp, err := eng.Handle(context.Background(), celengine.RequestFromJSON(nil, gate), nil)
		require.NoError(t, err)
		require.Len(t, resp.Policies, 1)
		require.Len(t, resp.Policies[0].Rules, 1)
		return &resp.Policies[0].Rules[0]
	}

	assert.Equal(t, engineapi.RuleStatusError, handle().Status(), "without a cached verdict the registry is unreachable")

	stored, err := ivCache.Set(ref, attestors, nil, nil)
	require.NoError(t, err)
	require.True(t, stored)
	rule := handle()
	assert.Equal(t, engineapi.RuleStatusPass, rule.Status(), "message: %s", rule.Message())
}

// TestVPOL_ImageVerificationUsesRequestContext shows that registry calls made by
// ValidatingPolicy image verification stop when the request context is done.
func TestVPOL_ImageVerificationUsesRequestContext(t *testing.T) {
	policy := buildJSONPolicyWithMatchConstraints("cancelled-request", []admissionregistrationv1.Validation{{
		Expression: `getImageData(object.spec.ociRef) != null`,
	}})
	provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	eng := NewEngine(provider, nil, nil)
	gate := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"ociRef": "ghcr.io/kyverno/test-verify-image:signed"}}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp, err := eng.Handle(ctx, celengine.RequestFromJSON(nil, gate), nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 1)
	require.Len(t, resp.Policies[0].Rules, 1)
	rule := resp.Policies[0].Rules[0]
	assert.Equal(t, engineapi.RuleStatusError, rule.Status())
	assert.Contains(t, rule.Message(), "context canceled")
}
