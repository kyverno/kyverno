package admissionpolicy

import (
	"encoding/json"
	"testing"

	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	utils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/admission"
)

func TestAdmissionPolicyCompiler_OrValueCompat(t *testing.T) {
	restMapper, err := utils.GetRESTMapper(nil)
	require.NoError(t, err)

	basePod := func(metadata map[string]any, spec map[string]any) map[string]any {
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   metadata,
			"spec":       spec,
		}
	}

	tests := []struct {
		name        string
		expressions []string
		podObject   map[string]any
		wantStatus  engineapi.RuleStatus
		wantMsgSub  string
	}{
		{
			name: "top-level bool and lazy fallback pass through NewCompositedCompiler when LHS present",
			expressions: []string{
				`object.spec.?securityContext.?runAsNonRoot.orValue(false) == true`,
				`object.metadata.?name.orValue(object.metadata.generateName) == "web-1"`,
				`!request.?dryRun.orValue(false)`,
			},
			podObject: basePod(
				map[string]any{"name": "web-1", "namespace": "default"},
				map[string]any{
					"securityContext": map[string]any{"runAsNonRoot": true},
					"containers":      []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusPass,
		},
		{
			name: "missing optional LHS evaluates RHS fallback cleanly",
			expressions: []string{
				`object.metadata.?missing.orValue(object.metadata.generateName) == "web-"`,
			},
			podObject: basePod(
				map[string]any{"name": "web-2", "generateName": "web-", "namespace": "default"},
				map[string]any{
					"containers": []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusPass,
		},
		{
			name: "top-level bool fallback evaluates false and fails rule when field absent",
			expressions: []string{
				`object.spec.?securityContext.?runAsNonRoot.orValue(false) == true`,
			},
			podObject: basePod(
				map[string]any{"name": "web-3", "namespace": "default"},
				map[string]any{
					"containers": []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusFail,
		},
		{
			name: "mismatched orValue surfaces compile error through NewCompositedCompiler",
			expressions: []string{
				`"hello".orValue(false)`,
			},
			podObject: basePod(
				map[string]any{"name": "web-4", "namespace": "default"},
				map[string]any{
					"containers": []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusError,
			wantMsgSub: "found no matching overload for 'orValue'",
		},
		{
			name: "enclosing negation rejects refined string through NewCompositedCompiler",
			expressions: []string{
				`!optional.of("x").orValue(object.metadata.annotations)`,
			},
			podObject: basePod(
				map[string]any{"name": "web-5", "namespace": "default"},
				map[string]any{
					"containers": []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusError,
			wantMsgSub: "found no matching overload for '!_'",
		},
		{
			name: "field selection after orValue(null) resolves through NewCompositedCompiler",
			expressions: []string{
				`optional.of(object.metadata).orValue(null).name == "web-6"`,
			},
			podObject: basePod(
				map[string]any{"name": "web-6", "namespace": "default"},
				map[string]any{
					"containers": []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusPass,
		},
		{
			name: "optional dyn receiver with string fallback preserves dyn for enclosing arithmetic",
			expressions: []string{
				`object.metadata.?count.orValue('missing') + 1 == 8`,
			},
			podObject: basePod(
				map[string]any{"name": "web-7", "namespace": "default", "count": 7},
				map[string]any{
					"containers": []any{map[string]any{"name": "nginx", "image": "nginx:1.27"}},
				},
			),
			wantStatus: engineapi.RuleStatusPass,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validations := make([]admissionregistrationv1.Validation, len(tt.expressions))
			for i, expr := range tt.expressions {
				validations[i] = admissionregistrationv1.Validation{Expression: expr}
			}
			policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "vap-orvalue-compat"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					Validations: validations,
				},
			}

			rawPod, err := json.Marshal(tt.podObject)
			require.NoError(t, err)
			resource, err := kubeutils.BytesToUnstructured(rawPod)
			require.NoError(t, err)

			gvk := resource.GroupVersionKind()
			mapping, err := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			require.NoError(t, err)

			a := admission.NewAttributesRecord(resource.DeepCopyObject(), nil, gvk, resource.GetNamespace(), resource.GetName(), mapping.Resource, "", admission.Create, nil, false, nil)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: resource.GetNamespace()}}

			resp, err := validateResource(policy, nil, *resource, nil, ns, a)
			require.NoError(t, err)
			require.Len(t, resp.PolicyResponse.Rules, 1)

			rule := resp.PolicyResponse.Rules[0]
			assert.Equal(t, tt.wantStatus, rule.Status(), "unexpected rule status (message: %s)", rule.Message())
			if tt.wantMsgSub != "" {
				assert.Contains(t, rule.Message(), tt.wantMsgSub)
			}
		})
	}
}
