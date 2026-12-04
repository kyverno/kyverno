package ivpol

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/breaker"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	ivpolengine "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/engine"
	fakekyvernoclient "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// blockedTestPolicy is a pod image validating policy with one validation. Its image references
// never match the pod's image, so nothing is fetched from a registry.
func blockedTestPolicy(t *testing.T, name, action, expression string) policiesv1beta1.ImageValidatingPolicyLike {
	t.Helper()
	var policy policiesv1beta1.ImageValidatingPolicy
	require.NoError(t, yaml.Unmarshal([]byte(`
metadata:
  name: `+name+`
spec:
  validationActions: [`+action+`]
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE"]
      resources: ["pods"]
  matchImageReferences:
  - glob: "registry.example.com/*"
  validationConfigurations:
    verifyDigest: false
    required: false
  attestors:
  - name: unused
    cosign:
      key:
        data: unused
  validations:
  - expression: "`+expression+`"
    message: "`+name+` violated"
`), &policy))
	return &policy
}

// TestValidate_BlockedFollowsTheAdmissionDecision checks that the audit side (admission report
// and events) treats a request as blocked exactly when the admission response denies it, so a
// passing Deny policy does not suppress the admission report or stamp the events "Resource Blocked".
func TestValidate_BlockedFollowsTheAdmissionDecision(t *testing.T) {
	tests := []struct {
		name     string
		policies func(t *testing.T) []policiesv1beta1.ImageValidatingPolicyLike
		allowed  bool
	}{{
		name: "deny passes, audit fails",
		policies: func(t *testing.T) []policiesv1beta1.ImageValidatingPolicyLike {
			return []policiesv1beta1.ImageValidatingPolicyLike{
				blockedTestPolicy(t, "deny-passes", "Deny", "true"),
				blockedTestPolicy(t, "audit-fails", "Audit", "false"),
			}
		},
		allowed: true,
	}, {
		name: "audit fails alone",
		policies: func(t *testing.T) []policiesv1beta1.ImageValidatingPolicyLike {
			return []policiesv1beta1.ImageValidatingPolicyLike{
				blockedTestPolicy(t, "audit-fails", "Audit", "false"),
			}
		},
		allowed: true,
	}, {
		name: "deny fails",
		policies: func(t *testing.T) []policiesv1beta1.ImageValidatingPolicyLike {
			return []policiesv1beta1.ImageValidatingPolicyLike{
				blockedTestPolicy(t, "deny-fails", "Deny", "false"),
			}
		},
		allowed: false,
	}, {
		name: "deny errors",
		policies: func(t *testing.T) []policiesv1beta1.ImageValidatingPolicyLike {
			return []policiesv1beta1.ImageValidatingPolicyLike{
				blockedTestPolicy(t, "deny-errors", "Deny", "object.spec.missing == 'x'"),
			}
		},
		allowed: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := reportutils.ReportingCfg
			reportutils.ReportingCfg = nil
			reportutils.ReportingCfg = reportutils.NewReportingConfig([]string{"pass", "fail", "warn", "error", "skip"}, "validate")
			t.Cleanup(func() { reportutils.ReportingCfg = prev })
			breaker.SetReportsBreaker(breaker.NewBreaker("test", nil))
			provider, err := ivpolengine.NewProvider(evaluator.NewCompilerWithTrace(nil, false), tt.policies(t), nil, celengine.ExceptionScopeAll)
			require.NoError(t, err)
			engine := ivpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher(), nil, nil, config.NewDefaultConfiguration(false))
			client := fakekyvernoclient.NewSimpleClientset()
			events := &recordedEvents{}
			h := New(engine, libs.NewFakeContextProvider(), client, true, events)

			response := h.ValidateClustered(context.Background(), logr.Discard(), tracePodRequest("web", `{"team": "payments"}`), "", time.Now())
			require.Equal(t, tt.allowed, response.Allowed)

			var blocked, resourceViolations int
			for _, e := range events.all() {
				if e.Action == event.ResourceBlocked {
					blocked++
				}
				if e.Regarding.Kind == "Pod" && e.Reason == event.PolicyViolation {
					resourceViolations++
				}
			}
			reports, err := client.ReportsV1().EphemeralReports("default").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			if tt.allowed {
				assert.Zero(t, blocked, "an admitted request has no Resource Blocked events")
				assert.Len(t, reports.Items, 1, "an admitted request gets an admission report")
			} else {
				assert.NotZero(t, blocked, "a denied request has Resource Blocked events")
				assert.Zero(t, resourceViolations, "a denied request has no violation events on the resource")
				assert.Empty(t, reports.Items, "a denied request gets no admission report")
			}
		})
	}
}
