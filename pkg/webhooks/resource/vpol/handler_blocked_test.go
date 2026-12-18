package vpol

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
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	fakekyvernoclient "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/event"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// blockedTestPolicy is a pod policy with one validation. A skip match condition makes the
// policy skip every pod, and failurePolicy is left unset when nil.
func blockedTestPolicy(name string, action admissionregistrationv1.ValidationAction, expression string, skip bool, failurePolicy *admissionregistrationv1.FailurePolicyType) *policiesv1beta1.ValidatingPolicy {
	policy := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			ValidationAction: []admissionregistrationv1.ValidationAction{action},
			FailurePolicy:    failurePolicy,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: expression, Message: name + " violated"}},
		},
	}
	if skip {
		policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "never", Expression: "false"}}
	}
	return policy
}

// reportedPodRequest is podRequest with a UID on the pod, which an admission report needs.
func reportedPodRequest() handlers.AdmissionRequest {
	request := podRequest("payments")
	request.Object.Raw = []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"default","uid":"0b3c7b0a-5c0d-4a37-8f6e-3f3b1f1d0a11"},"spec":{"containers":[{"name":"web","image":"nginx:1.27"}]}}`)
	return request
}

// TestValidate_BlockedFollowsTheAdmissionDecision checks that the audit side (admission report
// and events) treats a request as blocked exactly when the admission response denies it. A Deny
// policy that passes, is skipped, or errors under failurePolicy Ignore does not deny the request,
// so it must not suppress the admission report or stamp the events "Resource Blocked".
func TestValidate_BlockedFollowsTheAdmissionDecision(t *testing.T) {
	ignore := ptr.To(admissionregistrationv1.Ignore)
	fail := ptr.To(admissionregistrationv1.Fail)
	deny, audit := admissionregistrationv1.Deny, admissionregistrationv1.Audit
	tests := []struct {
		name     string
		policies []policiesv1beta1.ValidatingPolicyLike
		allowed  bool
	}{{
		name: "deny passes, audit fails",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-passes", deny, "true", false, nil),
			blockedTestPolicy("audit-fails", audit, "false", false, nil),
		},
		allowed: true,
	}, {
		name: "deny passes alone",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-passes", deny, "true", false, nil),
		},
		allowed: true,
	}, {
		name: "deny skipped by a match condition, audit fails",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-skipped", deny, "false", true, nil),
			blockedTestPolicy("audit-fails", audit, "false", false, nil),
		},
		allowed: true,
	}, {
		name: "deny errors under failurePolicy Ignore, audit fails",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-errors", deny, "object.spec.missing == 'x'", false, ignore),
			blockedTestPolicy("audit-fails", audit, "false", false, nil),
		},
		allowed: true,
	}, {
		name: "audit fails alone",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("audit-fails", audit, "false", false, nil),
		},
		allowed: true,
	}, {
		name: "deny fails",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-fails", deny, "false", false, nil),
		},
		allowed: false,
	}, {
		name: "deny errors under failurePolicy Fail",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-errors", deny, "object.spec.missing == 'x'", false, fail),
		},
		allowed: false,
	}, {
		name: "deny fails, audit fails",
		policies: []policiesv1beta1.ValidatingPolicyLike{
			blockedTestPolicy("deny-fails", deny, "false", false, nil),
			blockedTestPolicy("audit-fails", audit, "false", false, nil),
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
			provider, err := vpolengine.NewProvider(vpolcompiler.NewCompiler(), tt.policies, nil, celengine.ExceptionScopeAll)
			require.NoError(t, err)
			engine := vpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())
			client := fakekyvernoclient.NewSimpleClientset()
			events := &recordingEventGen{}
			h := New(engine, libs.NewFakeContextProvider(), client, true, events)

			response := h.ValidateClustered(context.Background(), logr.Discard(), reportedPodRequest(), "", time.Now())
			require.Equal(t, tt.allowed, response.Allowed)

			var blocked, resourceViolations int
			for _, e := range events.get() {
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
