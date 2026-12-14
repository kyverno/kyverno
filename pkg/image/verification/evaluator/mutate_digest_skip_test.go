package evaluator

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A resource the policy skips must not fail on an image reference only the patch loop parses.
func TestMutateDigestSkippedResourceIgnoresInvalidImage(t *testing.T) {
	exemption := &policiesv1beta1.PolicyException{Spec: policiesv1beta1.PolicyExceptionSpec{
		PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "ivpol-skip", Kind: "ImageValidatingPolicy"}},
	}}
	for _, tt := range []struct {
		name       string
		match      string
		exceptions []*policiesv1beta1.PolicyException
		wantErr    bool
	}{
		{"not matched", "false", nil, false},
		{"fully exempted", "true", []*policiesv1beta1.PolicyException{exemption}, false},
		{"matched", "true", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := &policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ivpol-skip"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchConditions:      []admissionregistrationv1.MatchCondition{{Name: "match", Expression: tt.match}},
					MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "example.com/*"}},
				},
			}
			compiled, errs := NewCompiler(nil).Compile(policy, tt.exceptions)
			require.Empty(t, errs)
			request, attr, pod := buildRequestMapHoistRequestAndAttr(t, admissionv1.Create)
			require.NoError(t, unstructured.SetNestedSlice(pod.Object, []any{map[string]any{"name": "main", "image": "!!invalid!!"}}, "spec", "containers"))
			_, err := compiled.MutateDigest(context.Background(), mutationImages{}, nil, nil, attr, request, nil, pod, nil, config.NewDefaultConfiguration(false), nil)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
