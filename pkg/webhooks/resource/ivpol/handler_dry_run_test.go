package ivpol

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/breaker"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	ivpolengine "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/engine"
	fakekyvernoclient "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/event"
	eval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

type recordingEventGen struct {
	mu     sync.Mutex
	events []event.Info
}

func (r *recordingEventGen) Add(infos ...event.Info) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, infos...)
}

func (r *recordingEventGen) get() []event.Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]event.Info, len(r.events))
	copy(out, r.events)
	return out
}

type stubIVPolEngine struct {
	validateResp eval.ImageVerifyEngineResponse
	mutateResp   eval.ImageVerifyEngineResponse
}

func (s *stubIVPolEngine) HandleValidating(context.Context, celengine.EngineRequest, ivpolengine.Predicate) (eval.ImageVerifyEngineResponse, error) {
	return s.validateResp, nil
}

func (s *stubIVPolEngine) HandleMutating(context.Context, celengine.EngineRequest, ivpolengine.Predicate) (eval.ImageVerifyEngineResponse, []jsonpatch.JsonPatchOperation, error) {
	return s.mutateResp, nil, nil
}

func useReportingConfig(t *testing.T) {
	t.Helper()
	prev := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.ReportingCfg = reportutils.NewReportingConfig(nil)
	t.Cleanup(func() { reportutils.ReportingCfg = prev })
}

func testPodResource() *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "app",
				"namespace": "default",
				"uid":       "pod-uid-1",
			},
		},
	}
}

func TestValidate_DryRunEmitsNoEvents(t *testing.T) {
	useReportingConfig(t)

	policy := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "verify-images"},
	}

	tests := []struct {
		name        string
		action      admissionregistrationv1.ValidationAction
		dryRun      bool
		wantAllowed bool
		wantEvents  bool
	}{{
		name:        "audit dry-run records nothing",
		action:      admissionregistrationv1.Audit,
		dryRun:      true,
		wantAllowed: true,
	}, {
		name:        "audit records a violation",
		action:      admissionregistrationv1.Audit,
		wantAllowed: true,
		wantEvents:  true,
	}, {
		name:   "deny dry-run still denies and records nothing",
		action: admissionregistrationv1.Deny,
		dryRun: true,
	}, {
		name:       "deny records a violation",
		action:     admissionregistrationv1.Deny,
		wantEvents: true,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			events := &recordingEventGen{}
			eng := &stubIVPolEngine{
				validateResp: eval.ImageVerifyEngineResponse{
					Resource: testPodResource(),
					Policies: []eval.ImageVerifyPolicyResponse{{
						Policy:  policy,
						Actions: sets.New(tc.action),
						Result:  *engineapi.RuleFail("verify-images", engineapi.ImageVerify, "unsigned image", nil),
					}},
				},
			}
			h := New(eng, libs.NewFakeContextProvider(), fakekyvernoclient.NewSimpleClientset(), false, events)
			req := handlers.AdmissionRequest{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID:       types.UID("ivpol-validate-dry-run"),
					Namespace: "default",
					Operation: admissionv1.Create,
					DryRun:    ptr.To(tc.dryRun),
				},
			}

			resp := h.ValidateClustered(context.Background(), logr.Discard(), req, "", time.Now())
			assert.Equal(t, tc.wantAllowed, resp.Allowed)
			if tc.wantEvents {
				assert.NotEmpty(t, events.get(), "real request should emit a violation event")
			} else {
				assert.Empty(t, events.get(), "dry-run request must not emit events")
			}
		})
	}
}

func TestMutate_DryRunEmitsNoEvents(t *testing.T) {
	policy := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "verify-images"},
	}

	tests := []struct {
		name        string
		action      admissionregistrationv1.ValidationAction
		dryRun      bool
		wantAllowed bool
		wantEvents  bool
	}{{
		name:        "audit dry-run records nothing",
		action:      admissionregistrationv1.Audit,
		dryRun:      true,
		wantAllowed: true,
	}, {
		name:        "audit records an error event",
		action:      admissionregistrationv1.Audit,
		wantAllowed: true,
		wantEvents:  true,
	}, {
		name:   "deny dry-run still denies and records nothing",
		action: admissionregistrationv1.Deny,
		dryRun: true,
	}, {
		name:       "deny records an error event",
		action:     admissionregistrationv1.Deny,
		wantEvents: true,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			events := &recordingEventGen{}
			eng := &stubIVPolEngine{
				mutateResp: eval.ImageVerifyEngineResponse{
					Resource: testPodResource(),
					Policies: []eval.ImageVerifyPolicyResponse{{
						Policy:  policy,
						Actions: sets.New(tc.action),
						Result:  *engineapi.RuleError("verify-images", engineapi.ImageVerify, "digest lookup failed", errors.New("registry unavailable"), nil),
					}},
				},
			}
			h := New(eng, libs.NewFakeContextProvider(), fakekyvernoclient.NewSimpleClientset(), false, events)
			req := handlers.AdmissionRequest{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID:       types.UID("ivpol-mutate-dry-run"),
					Namespace: "default",
					Operation: admissionv1.Create,
					DryRun:    ptr.To(tc.dryRun),
				},
			}

			resp := h.MutateClustered(context.Background(), logr.Discard(), req, "", time.Now())
			assert.Equal(t, tc.wantAllowed, resp.Allowed)
			if tc.wantEvents {
				assert.NotEmpty(t, events.get(), "real request should emit a mutation error event")
			} else {
				assert.Empty(t, events.get(), "dry-run request must not emit events")
			}
		})
	}
}

func TestValidate_DryRunSkipsAdmissionReports(t *testing.T) {
	prevCfg := reportutils.ReportingCfg
	reportutils.ReportingCfg = nil
	reportutils.ReportingCfg = reportutils.NewReportingConfig([]string{"fail"}, "validate")
	t.Cleanup(func() { reportutils.ReportingCfg = prevCfg })

	prevBreaker := breaker.GetReportsBreaker()
	breaker.SetReportsBreaker(breaker.NewBreaker("reports", nil))
	t.Cleanup(func() {
		if prevBreaker != nil {
			breaker.SetReportsBreaker(prevBreaker)
		}
	})

	policy := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "verify-images"},
	}

	tests := []struct {
		name        string
		dryRun      bool
		wantReports int
	}{{
		name:        "audit dry-run creates no ephemeral report",
		dryRun:      true,
		wantReports: 0,
	}, {
		name:        "audit real request creates one ephemeral report",
		dryRun:      false,
		wantReports: 1,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			events := &recordingEventGen{}
			client := fakekyvernoclient.NewSimpleClientset()
			eng := &stubIVPolEngine{
				validateResp: eval.ImageVerifyEngineResponse{
					Resource: testPodResource(),
					Policies: []eval.ImageVerifyPolicyResponse{{
						Policy:  policy,
						Actions: sets.New(admissionregistrationv1.Audit),
						Result:  *engineapi.RuleFail("verify-images", engineapi.ImageVerify, "unsigned image", nil),
					}},
				},
			}
			h := New(eng, libs.NewFakeContextProvider(), client, true, events)
			req := handlers.AdmissionRequest{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID:         types.UID("ivpol-validate-report-dry-run"),
					Namespace:   "default",
					Operation:   admissionv1.Create,
					DryRun:      ptr.To(tc.dryRun),
					RequestKind: &metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
				},
			}

			resp := h.ValidateClustered(context.Background(), logr.Discard(), req, "", time.Now())
			assert.True(t, resp.Allowed)
			createCount := 0
			for _, action := range client.Actions() {
				if action.GetVerb() == "create" && action.GetResource().Resource == "ephemeralreports" {
					createCount++
				}
			}
			assert.Equal(t, tc.wantReports, createCount)
		})
	}
}
