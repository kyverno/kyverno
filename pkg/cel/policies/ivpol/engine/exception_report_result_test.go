package engine

import (
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// TestHandleValidating_ExceptionReportResult checks that an exempted resource is reported the way
// the exception's reportResult asks, as it is for the other CEL policy types: pass when it says
// pass, skip otherwise, with the highest polex.kyverno.io/priority exception deciding.
func TestHandleValidating_ExceptionReportResult(t *testing.T) {
	exception := func(name, priority, reportResult string) *policiesv1beta1.PolicyException {
		ex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				PolicyRefs:      []policiesv1beta1.PolicyRef{{Name: "trace-ivpol", Kind: "ImageValidatingPolicy"}},
				MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "is-web", Expression: "object.metadata.name == 'web'"}},
				ReportResult:    reportResult,
			},
		}
		if priority != "" {
			ex.Labels = map[string]string{reportutils.LabelPolicyExceptionPriority: priority}
		}
		return ex
	}
	tests := []struct {
		name        string
		exceptions  []*policiesv1beta1.PolicyException
		required    bool
		want        engineapi.RuleStatus
		wantMessage string
	}{{
		name:        "reportResult pass",
		exceptions:  []*policiesv1beta1.PolicyException{exception("allow-web", "", "pass")},
		want:        engineapi.RuleStatusPass,
		wantMessage: "rule is passed due to policy exception: default/allow-web",
	}, {
		name:        "reportResult skip",
		exceptions:  []*policiesv1beta1.PolicyException{exception("allow-web", "", "skip")},
		want:        engineapi.RuleStatusSkip,
		wantMessage: "rule is skipped due to policy exception: default/allow-web",
	}, {
		name:        "reportResult unset defaults to skip",
		exceptions:  []*policiesv1beta1.PolicyException{exception("allow-web", "", "")},
		want:        engineapi.RuleStatusSkip,
		wantMessage: "rule is skipped due to policy exception: default/allow-web",
	}, {
		name:        "the highest priority exception asks for pass",
		exceptions:  []*policiesv1beta1.PolicyException{exception("low", "1", "skip"), exception("high", "10", "pass")},
		want:        engineapi.RuleStatusPass,
		wantMessage: "rule is passed due to policy exception: ",
	}, {
		name:        "the highest priority exception asks for skip",
		exceptions:  []*policiesv1beta1.PolicyException{exception("low", "1", "pass"), exception("high", "10", "skip")},
		want:        engineapi.RuleStatusSkip,
		wantMessage: "rule is skipped due to policy exception: ",
	}, {
		// nothing verified the image, but the resource is exempted: required must not fail it
		name:        "required does not fail a resource exempted as pass",
		exceptions:  []*policiesv1beta1.PolicyException{exception("allow-web", "", "pass")},
		required:    true,
		want:        engineapi.RuleStatusPass,
		wantMessage: "rule is passed due to policy exception: default/allow-web",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := tracePolicy("false")
			policy.Kind = "ImageValidatingPolicy"
			policy.Spec.ValidationConfigurations.Required = ptr.To(tt.required)

			responses := handleTraced(t, false, policy, podRequest("Pod", "pods", "default"), tt.exceptions...)

			require.Len(t, responses, 1)
			result := responses[0].Result
			assert.Equal(t, tt.want, result.Status())
			assert.Equal(t, engineapi.ImageVerify, result.RuleType())
			assert.Equal(t, "exception", result.Name())
			assert.Contains(t, result.Message(), tt.wantMessage)
			assert.Len(t, result.Exceptions(), len(tt.exceptions), "every matching exception is listed")
		})
	}
}
