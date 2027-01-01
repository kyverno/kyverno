package webhook

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/client-go/kubernetes/scheme"
)

// The autogen wrapping of a pod policy's match conditions must not turn a DELETE, where the API
// server binds object to null, into a match condition error. The generated conditions are run
// through the API server's own matcher.
func TestBuildWebhookRules_PodPolicyMatchConditionsOnDelete(t *testing.T) {
	const (
		notAdmin     = "request.userInfo.username != 'admin'"
		labelledOnly = "has(object.metadata.labels) && 'team' in object.metadata.labels"
		// autogen rewrites the label path per controller, so only the pod variant is true for a pod
		oldLabelledOnly = "has(oldObject.metadata.labels) && 'team' in oldObject.metadata.labels"
	)
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", Labels: map[string]string{"team": "a"}},
	}
	tests := []struct {
		name          string
		failurePolicy admissionregistrationv1.FailurePolicyType
		condition     string
		operation     admission.Operation
		user          string
		wantMatch     bool
		wantErr       string
	}{
		{name: "create by a selected user", failurePolicy: admissionregistrationv1.Fail, condition: notAdmin, operation: admission.Create, user: "alice", wantMatch: true},
		{name: "create by an excluded user", failurePolicy: admissionregistrationv1.Fail, condition: notAdmin, operation: admission.Create, user: "admin"},
		{name: "delete by a selected user", failurePolicy: admissionregistrationv1.Fail, condition: notAdmin, operation: admission.Delete, user: "alice", wantMatch: true},
		{name: "delete by an excluded user", failurePolicy: admissionregistrationv1.Fail, condition: notAdmin, operation: admission.Delete, user: "admin"},
		// with the object-based precondition these errored, so Ignore skipped Kyverno for a selected pod
		{name: "delete of a selected pod", failurePolicy: admissionregistrationv1.Fail, condition: oldLabelledOnly, operation: admission.Delete, user: "alice", wantMatch: true},
		{name: "delete of a selected pod with failurePolicy Ignore", failurePolicy: admissionregistrationv1.Ignore, condition: oldLabelledOnly, operation: admission.Delete, user: "alice", wantMatch: true},
		// The policy's own condition can't read object on DELETE, with or without autogen. Only
		// that condition errors: the precondition must not add an error of its own.
		{name: "delete with a condition that reads object", failurePolicy: admissionregistrationv1.Fail, condition: labelledOnly, operation: admission.Delete, user: "alice", wantErr: "no such key: metadata"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "protect-pods"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					FailurePolicy: &tt.failurePolicy,
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Delete},
								Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
							},
						}},
					},
					MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "condition", Expression: tt.condition}},
				},
			}
			webhooks := buildWebhookRules(config.NewDefaultConfiguration(false), "", config.ValidatingPolicyWebhookName, "/vpol", 0, 0, nil,
				[]engineapi.GenericPolicy{engineapi.NewValidatingPolicy(vpol)}, NewExpressionCache())
			require.Len(t, webhooks, 1)
			require.Len(t, webhooks[0].MatchConditions, 3, "pod, defaults and cronjobs variants")

			expressions := make([]cel.ExpressionAccessor, 0, len(webhooks[0].MatchConditions))
			for _, mc := range webhooks[0].MatchConditions {
				condition := matchconditions.MatchCondition(mc)
				expressions = append(expressions, &condition)
			}
			evaluator := cel.NewConditionCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion())).
				CompileCondition(expressions, cel.OptionalVariableDeclarations{HasAuthorizer: true}, environment.StoredExpressions)
			matcher := matchconditions.NewMatcher(evaluator, webhooks[0].FailurePolicy, "webhook", "validating", webhooks[0].Name)

			var object, oldObject runtime.Object = pod, nil
			if tt.operation == admission.Delete {
				object, oldObject = nil, pod
			}
			attr := admission.NewAttributesRecord(object, oldObject, corev1.SchemeGroupVersion.WithKind("Pod"), "default", "web",
				corev1.SchemeGroupVersion.WithResource("pods"), "", tt.operation, nil, false, &user.DefaultInfo{Name: tt.user})
			versioned, err := admission.NewVersionedAttributes(attr, attr.GetKind(), admission.NewObjectInterfacesFromScheme(scheme.Scheme))
			require.NoError(t, err)

			result := matcher.Match(context.Background(), versioned, nil, nil)

			if tt.wantErr != "" {
				require.Error(t, result.Error)
				assert.Contains(t, result.Error.Error(), tt.wantErr)
				assert.NotContains(t, result.Error.Error(), "apiVersion", "the autogen precondition must not error")
				return
			}
			require.NoError(t, result.Error)
			assert.Equal(t, tt.wantMatch, result.Matches)
		})
	}
}
