package compiler

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/autogen"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	mpolautogen "github.com/kyverno/kyverno/pkg/cel/policies/mpol/autogen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// jsonPatchWorkload is a workload whose own labels differ from its pod
// template's, so a patch that lands on the wrong object is visible.
type jsonPatchWorkload struct {
	controller string
	config     string
	template   []string
	attributes func() *typedAttributes
}

var jsonPatchWorkloads = []jsonPatchWorkload{{
	controller: "deployments",
	config:     autogen.AutogenDefaults,
	template:   []string{"spec", "template"},
	attributes: jsonPatchDeployment,
}, {
	controller: "deployments.v1.apps",
	config:     autogen.AutogenDefaults,
	template:   []string{"spec", "template"},
	attributes: jsonPatchDeployment,
}, {
	controller: "cronjobs",
	config:     autogen.AutogenCronjobs,
	template:   []string{"spec", "jobTemplate", "spec", "template"},
	attributes: func() *typedAttributes {
		return &typedAttributes{
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "batch/v1",
				"kind":       "CronJob",
				"metadata": map[string]any{
					"name":      "web",
					"namespace": "default",
					"labels":    map[string]any{"app": "workload"},
				},
				"spec": map[string]any{
					"schedule":    "* * * * *",
					"jobTemplate": map[string]any{"spec": map[string]any{"template": jsonPatchPodTemplate()}},
				},
			}},
			gvr:  schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"},
			kind: schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "CronJob"},
		}
	},
}}

func jsonPatchDeployment() *typedAttributes {
	return &typedAttributes{
		obj: &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":      "web",
				"namespace": "default",
				"labels":    map[string]any{"app": "workload"},
			},
			"spec": map[string]any{"template": jsonPatchPodTemplate()},
		}},
		gvr:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		kind: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
	}
}

func jsonPatchPodTemplate() map[string]any {
	return map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"app": "pod"}},
		"spec": map[string]any{
			"containers": []any{map[string]any{"name": "nginx", "image": "nginx"}},
		},
	}
}

// TestEvaluateAutogenJSONPatchMovesToPodTemplate applies the rule autogen
// generates from a Pod JSONPatch to each built-in workload shape. Pointers under
// /spec and /metadata, and the selectors that compute them, have to reach the
// pod template. /metadata/name and /metadata/namespace identify the workload
// and stay on it, and a pointer a rule already wrote for the template is not
// moved twice.
func TestEvaluateAutogenJSONPatchMovesToPodTemplate(t *testing.T) {
	for _, tt := range []struct {
		name       string
		expression string
		variables  []admissionregistrationv1.Variable
		check      func(t *testing.T, workload, template map[string]any)
	}{{
		name:       "label added to the pod",
		expression: `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, map[string]any{"app": "pod", "checked": "true"}, nested(t, template, "metadata", "labels"))
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
		},
	}, {
		name: "annotations computed from the pod containers",
		expression: `(!has(object.metadata.annotations) ? [JSONPatch{op: "add", path: "/metadata/annotations", value: {}}] : []) +
  object.spec.containers.map(c, JSONPatch{
    op: "add",
    path: "/metadata/annotations/" + jsonpatch.escapeKey("container.apparmor.security.beta.kubernetes.io/" + c.name),
    value: "runtime/default"
  })`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, map[string]any{"container.apparmor.security.beta.kubernetes.io/nginx": "runtime/default"}, nested(t, template, "metadata", "annotations"))
			assert.NotContains(t, nested(t, workload, "metadata"), "annotations")
		},
	}, {
		name:       "pod spec field read and written through a variable",
		expression: `[JSONPatch{op: "add", path: "/spec/containers/" + string(variables.last) + "/imagePullPolicy", value: "Always"}]`,
		variables:  []admissionregistrationv1.Variable{{Name: "last", Expression: `object.spec.containers.size() - 1`}},
		check: func(t *testing.T, _, template map[string]any) {
			assert.Equal(t, "Always", nested(t, template, "spec", "containers", "0", "imagePullPolicy"))
		},
	}, {
		name:       "nested object constructors in a variable keep their pod type names",
		expression: `[JSONPatch{op: "replace", path: "", value: variables.pod}]`,
		variables: []admissionregistrationv1.Variable{{Name: "pod", Expression: `Object{
  metadata: Object.metadata{labels: {"app": "replaced"}},
  spec: Object.spec{containers: object.spec.containers}
}`}},
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, map[string]any{"app": "replaced"}, nested(t, template, "metadata", "labels"))
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
		},
	}, {
		name:       "whole pod spec compared with test",
		expression: `[JSONPatch{op: "test", path: "/spec", value: object.spec}, JSONPatch{op: "add", path: "/spec/restartPolicy", value: "Never"}]`,
		check: func(t *testing.T, _, template map[string]any) {
			assert.Equal(t, "Never", nested(t, template, "spec", "restartPolicy"))
		},
	}, {
		name:       "copy and move read from the pod",
		expression: `[JSONPatch{op: "copy", from: "/metadata/labels/app", path: "/metadata/labels/copied"}, JSONPatch{op: "move", from: "/metadata/labels/copied", path: "/metadata/labels/moved"}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, map[string]any{"app": "pod", "moved": "pod"}, nested(t, template, "metadata", "labels"))
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
		},
	}, {
		name:       "remove carries no value",
		expression: `[JSONPatch{op: "add", path: "/metadata/labels/tmp", value: "x"}, JSONPatch{op: "remove", path: "/metadata/labels/tmp"}]`,
		check: func(t *testing.T, _, template map[string]any) {
			assert.Equal(t, map[string]any{"app": "pod"}, nested(t, template, "metadata", "labels"))
		},
	}, {
		name:       "null value is kept",
		expression: `[JSONPatch{op: "add", path: "/spec/nodeName", value: null}]`,
		check: func(t *testing.T, _, template map[string]any) {
			spec := nested(t, template, "spec").(map[string]any)
			value, found := spec["nodeName"]
			assert.True(t, found, "a null value must still be added: %v", spec)
			assert.Nil(t, value)
		},
	}, {
		name:       "escaped string literal",
		expression: `[JSONPatch{op: "add", path: "/metadata/labels/escaped", value: "true"}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, "true", nested(t, template, "metadata", "labels", "escaped"))
			assert.NotContains(t, nested(t, workload, "metadata", "labels"), "escaped")
		},
	}, {
		name:       "patches built in a variable",
		expression: `variables.patches`,
		variables:  []admissionregistrationv1.Variable{{Name: "patches", Expression: `[JSONPatch{op: "add", path: "/metadata/labels/fromvar", value: "true"}]`}},
		check: func(t *testing.T, _, template map[string]any) {
			assert.Equal(t, "true", nested(t, template, "metadata", "labels", "fromvar"))
		},
	}, {
		name:       "trailing line comment",
		expression: "[JSONPatch{op: \"add\", path: \"/metadata/labels/checked\", value: \"true\"}] // label the pod",
		check: func(t *testing.T, _, template map[string]any) {
			assert.Equal(t, "true", nested(t, template, "metadata", "labels", "checked"))
		},
	}, {
		name:       "pod finalizers go to the template while the name stays on the workload",
		expression: `[JSONPatch{op: "test", path: "/metadata/name", value: object.metadata.name}, JSONPatch{op: "test", path: "/metadata/namespace", value: "default"}, JSONPatch{op: "add", path: "/metadata/finalizers", value: ["example.com/keep"]}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, []any{"example.com/keep"}, nested(t, template, "metadata", "finalizers"))
			assert.NotContains(t, nested(t, workload, "metadata"), "finalizers")
		},
	}, {
		name:       "pointer already written for the template is not moved twice",
		expression: `has(object.spec.template) ? [JSONPatch{op: "add", path: "/spec/template/metadata/labels/shape", value: "workload"}] : [JSONPatch{op: "add", path: "/metadata/labels/shape", value: "pod"}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Contains(t, nested(t, template, "metadata", "labels"), "shape")
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
		},
	}, {
		name:       "pointers that only share a prefix stay on the workload",
		expression: `[JSONPatch{op: "add", path: "/metadatax", value: "y"}, JSONPatch{op: "add", path: "/specx", value: "y"}, JSONPatch{op: "add", path: "/spec~1x", value: "y"}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, "y", nested(t, workload, "metadatax"))
			assert.Equal(t, "y", nested(t, workload, "specx"))
			assert.Equal(t, "y", nested(t, workload, "spec/x"))
			assert.NotContains(t, template, "metadatax")
		},
	}, {
		name:       "root pointer addresses the pod template",
		expression: `[JSONPatch{op: "test", path: "", value: {"metadata": dyn({"labels": {"app": "pod"}}), "spec": dyn(object.spec)}}, JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, map[string]any{"app": "pod", "checked": "true"}, nested(t, template, "metadata", "labels"))
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
		},
	}, {
		name:       "root pointer replaces the pod template",
		expression: `[JSONPatch{op: "replace", path: "", value: {"metadata": dyn({"labels": {"app": "replaced"}}), "spec": dyn(object.spec)}}]`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, map[string]any{"app": "replaced"}, nested(t, template, "metadata", "labels"))
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
			assert.Contains(t, workload, "apiVersion")
		},
	}, {
		name:       "no patches returned",
		expression: `object.spec.containers.filter(c, c.name == "missing").map(c, JSONPatch{op: "add", path: "/metadata/labels/" + c.name, value: "true"})`,
		check: func(t *testing.T, workload, template map[string]any) {
			assert.Equal(t, jsonPatchPodTemplate(), template)
			assert.Equal(t, map[string]any{"app": "workload"}, nested(t, workload, "metadata", "labels"))
		},
	}} {
		for _, workload := range jsonPatchWorkloads {
			t.Run(workload.controller+"/"+tt.name, func(t *testing.T) {
				policy := autogenDeploymentPolicy([]admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: tt.expression},
				}}, tt.variables)
				policy.Spec.AutogenConfiguration.PodControllers.Controllers = []string{workload.controller}
				inputCopy := policy.DeepCopy()

				generated, err := mpolautogen.Autogen(policy)
				require.NoError(t, err)
				assert.Equal(t, inputCopy, policy, "the input policy must not be mutated")
				rule, ok := generated[workload.config]
				require.True(t, ok, "expected %q, got %v", workload.config, generated)

				compiled, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{Spec: v1beta1.MutatingPolicySpec{
					Variables: rule.Spec.Variables,
					Mutations: rule.Spec.Mutations,
				}}, nil)
				require.Empty(t, errs)
				res := compiled.Evaluate(context.TODO(), workload.attributes(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
				require.NotNil(t, res)
				require.NoError(t, res.Error)
				require.NotNil(t, res.PatchedResource)

				patched := res.PatchedResource.Object
				template, found, err := unstructured.NestedMap(patched, workload.template...)
				require.NoError(t, err)
				require.True(t, found, "the pod template must survive: %v", patched)
				tt.check(t, patched, template)
			})
		}
	}
}

// nested reads a value by keys, indexing lists by their decimal position.
func nested(t *testing.T, value any, keys ...string) any {
	t.Helper()
	for _, key := range keys {
		switch v := value.(type) {
		case map[string]any:
			next, ok := v[key]
			require.True(t, ok, "missing %q in %v", key, v)
			value = next
		case []any:
			index, err := strconv.Atoi(key)
			require.NoError(t, err)
			require.Less(t, index, len(v), "index %q out of range in %v", key, v)
			value = v[index]
		default:
			require.Failf(t, "cannot index", "%q in %v", key, value)
		}
	}
	return value
}

// TestEvaluateAutogenJSONPatchFailuresReadThePodTemplate checks the failure
// paths against the pod template. A failing test op leaves the object
// unchanged; it compares the pod label, so it would pass and let the add
// through if it still read the workload, whose label holds the expected value.
// A replace of a pointer the pod template lacks reports an error.
func TestEvaluateAutogenJSONPatchFailuresReadThePodTemplate(t *testing.T) {
	for _, tt := range []struct {
		name       string
		expression string
		check      func(t *testing.T, workload jsonPatchWorkload, res *EvaluationResult)
	}{{
		name:       "failing test op leaves the object unchanged",
		expression: `[JSONPatch{op: "add", path: "/metadata/labels/checked", value: "true"}, JSONPatch{op: "test", path: "/metadata/labels/app", value: "workload"}]`,
		check: func(t *testing.T, workload jsonPatchWorkload, res *EvaluationResult) {
			require.NoError(t, res.Error)
			require.NotNil(t, res.PatchedResource)
			assert.Equal(t, workload.attributes().obj.(*unstructured.Unstructured).Object, res.PatchedResource.Object)
		},
	}, {
		name:       "replace of a pointer the pod template lacks fails",
		expression: `[JSONPatch{op: "replace", path: "/metadata/annotations/missing", value: "x"}]`,
		check: func(t *testing.T, workload jsonPatchWorkload, res *EvaluationResult) {
			require.Error(t, res.Error)
			assert.Contains(t, res.Error.Error(), "/"+strings.Join(workload.template, "/")+"/metadata/annotations/missing")
		},
	}, {
		name:       "copy without from is invalid and does not read the pod template",
		expression: `[JSONPatch{op: "copy", path: "/metadata/labels/copied"}]`,
		check:      requireRejectedWithoutTemplateCopy,
	}, {
		name:       "copy with an empty from is invalid and does not read the pod template",
		expression: `[JSONPatch{op: "copy", from: "", path: "/metadata/labels/copied"}]`,
		check:      requireRejectedWithoutTemplateCopy,
	}, {
		name:       "move without from is invalid and does not read the pod template",
		expression: `[JSONPatch{op: "move", path: "/metadata/labels/moved"}]`,
		check:      requireRejectedWithoutTemplateCopy,
	}, {
		name:       "move with an empty from is invalid and does not read the pod template",
		expression: `[JSONPatch{op: "move", from: "", path: "/metadata/labels/moved"}]`,
		check:      requireRejectedWithoutTemplateCopy,
	}} {
		for _, workload := range jsonPatchWorkloads {
			t.Run(workload.controller+"/"+tt.name, func(t *testing.T) {
				policy := autogenDeploymentPolicy([]admissionregistrationv1alpha1.Mutation{{
					PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
					JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: tt.expression},
				}}, nil)
				policy.Spec.AutogenConfiguration.PodControllers.Controllers = []string{workload.controller}

				generated, err := mpolautogen.Autogen(policy)
				require.NoError(t, err)
				rule, ok := generated[workload.config]
				require.True(t, ok, "expected %q, got %v", workload.config, generated)

				compiled, errs := NewCompiler().Compile(&v1beta1.MutatingPolicy{Spec: v1beta1.MutatingPolicySpec{
					Mutations: rule.Spec.Mutations,
				}}, nil)
				require.Empty(t, errs)
				res := compiled.Evaluate(context.TODO(), workload.attributes(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, admissionv1.AdmissionRequest{}, &fakeTCM{}, nil, &libs.FakeContextProvider{})
				require.NotNil(t, res)
				tt.check(t, workload, res)
			})
		}
	}
}

// requireRejectedWithoutTemplateCopy asserts that an operation which needs a
// from pointer is rejected when the author gave none. The empty from that
// JSONPatch reports for an unset field must not be mapped to the pod template
// root, or the operation would succeed by copying the whole template.
func requireRejectedWithoutTemplateCopy(t *testing.T, workload jsonPatchWorkload, res *EvaluationResult) {
	t.Helper()
	require.Error(t, res.Error)
	if res.PatchedResource != nil {
		labels := nested(t, res.PatchedResource.Object, append(append([]string{}, workload.template...), "metadata", "labels")...)
		assert.NotContains(t, labels, "copied")
		assert.NotContains(t, labels, "moved")
	}
}
