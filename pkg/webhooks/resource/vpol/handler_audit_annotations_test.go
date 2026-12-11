package vpol

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type auditAnnotationEngine struct {
	vpolengine.Engine
	response vpolengine.EngineResponse
}

func (e *auditAnnotationEngine) Handle(ctx context.Context, request vpolengine.EngineRequest, predicate vpolengine.Predicate) (vpolengine.EngineResponse, error) {
	response, err := e.Engine.Handle(ctx, request, predicate)
	e.response = response
	return response, err
}

func auditAnnotationAdmission(t *testing.T, namespace string, action admissionregistrationv1.ValidationAction, validation, annotation, labels string) (admissionv1.AdmissionResponse, []engineapi.RuleResponse) {
	t.Helper()
	spec := policiesv1beta1.ValidatingPolicySpec{
		ValidationAction: []admissionregistrationv1.ValidationAction{action},
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
				},
			}},
		},
		Validations: []admissionregistrationv1.Validation{{Expression: validation, Message: "contract validation"}},
		AuditAnnotations: []admissionregistrationv1.AuditAnnotation{
			{Key: "optional", ValueExpression: annotation},
			{Key: "retained", ValueExpression: "'present'"},
			{Key: "empty", ValueExpression: "''"},
		},
	}
	var policy policiesv1beta1.ValidatingPolicyLike
	if namespace == "" {
		policy = &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "audit-annotations"}, Spec: spec}
	} else {
		policy = &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "audit-annotations", Namespace: namespace}, Spec: spec}
	}
	provider, err := vpolengine.NewProvider(vpolcompiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, nil, celengine.ExceptionScopeAll)
	require.NoError(t, err)
	engine := &auditAnnotationEngine{Engine: vpolengine.NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())}
	h := New(engine, libs.NewFakeContextProvider(), nil, false, nil)
	callback := handlers.AdmissionHandler(func(ctx context.Context, logger logr.Logger, request handlers.AdmissionRequest, started time.Time) handlers.AdmissionResponse {
		if namespace == "" {
			return h.ValidateClustered(ctx, logger, request, "", started)
		}
		return h.ValidateNamespaced(ctx, logger, request, "", started)
	})
	body := fmt.Sprintf(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"audit-uid","kind":{"group":"","version":"v1","kind":"Pod"},"resource":{"group":"","version":"v1","resource":"pods"},"name":"example","namespace":"team-a","operation":"CREATE","dryRun":true,"object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"example","namespace":"team-a","labels":%s},"spec":{"containers":[{"name":"example","image":"registry.example/app:v1"}]}}}}`, labels)
	request := httptest.NewRequest(http.MethodPost, "/vpol/audit-annotations", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	callback.WithAdmission(logr.Discard())(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var review admissionv1.AdmissionReview
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &review))
	require.NotNil(t, review.Response)
	assert.EqualValues(t, "audit-uid", review.Response.UID)
	var rules []engineapi.RuleResponse
	for _, policyResponse := range engine.response.Policies {
		rules = append(rules, policyResponse.Rules...)
	}
	t.Logf("AdmissionReview response: %s", recorder.Body.String())
	return *review.Response, rules
}

func TestAdmissionAuditAnnotations_Null(t *testing.T) {
	for _, namespace := range []string{"", "team-a"} {
		for _, action := range []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny, admissionregistrationv1.Audit, admissionregistrationv1.Warn} {
			for _, validation := range []string{"true", "false"} {
				for _, labels := range []string{`{}`, `{"optional":"value"}`} {
					name := fmt.Sprintf("namespace=%s/action=%s/validation=%s/labels=%s", namespace, action, validation, labels)
					t.Run(name, func(t *testing.T) {
						annotation := "object.metadata.labels.?optional.orValue(null)"
						response, rules := auditAnnotationAdmission(t, namespace, action, validation, annotation, labels)
						assert.Equal(t, action != admissionregistrationv1.Deny || validation == "true", response.Allowed)
						if action == admissionregistrationv1.Warn && validation == "false" {
							require.Len(t, response.Warnings, 1)
							assert.Contains(t, response.Warnings[0], "contract validation")
						} else {
							assert.Empty(t, response.Warnings)
						}
						require.Len(t, rules, 1)
						wantStatus := engineapi.RuleStatusPass
						if validation == "false" {
							wantStatus = engineapi.RuleStatusFail
						}
						assert.Equal(t, wantStatus, rules[0].Status())
						assert.Equal(t, "present", rules[0].Properties()["retained"])
						assert.NotContains(t, rules[0].Properties(), "empty")
						if labels == `{}` {
							assert.NotContains(t, rules[0].Properties(), "optional")
						} else {
							assert.Equal(t, "value", rules[0].Properties()["optional"])
						}
					})
				}
			}
		}
	}
}

func TestAdmissionAuditAnnotations_RuntimeError(t *testing.T) {
	for _, action := range []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny, admissionregistrationv1.Audit, admissionregistrationv1.Warn} {
		t.Run(string(action), func(t *testing.T) {
			response, rules := auditAnnotationAdmission(t, "", action, "true", "string(object.metadata.labels.missing)", `{}`)
			assert.Equal(t, action != admissionregistrationv1.Deny, response.Allowed)
			require.Len(t, rules, 1)
			assert.Equal(t, engineapi.RuleStatusError, rules[0].Status())
			assert.Contains(t, rules[0].Message(), "no such key: missing")
			if action == admissionregistrationv1.Warn {
				require.Len(t, response.Warnings, 1)
				assert.Contains(t, response.Warnings[0], "no such key: missing")
			} else {
				assert.Empty(t, response.Warnings)
			}
		})
	}
}

func TestAdmissionAuditAnnotations_NamespaceScope(t *testing.T) {
	response, rules := auditAnnotationAdmission(t, "team-b", admissionregistrationv1.Deny, "false", "null", `{}`)
	assert.True(t, response.Allowed)
	assert.Empty(t, response.Warnings)
	assert.Empty(t, rules)
}
