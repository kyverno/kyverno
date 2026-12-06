package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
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
)

// Moving an aliased policy to extraction mode must not change which workloads an exception covers.
func TestHandle_AliasedObject_ExceptionsMatchAsRewritten(t *testing.T) {
	t.Parallel()
	workload := func(cron, hostNetwork bool) *unstructured.Unstructured {
		template := map[string]any{"template": map[string]any{
			// the template carries the opposite of the workload, so reading the wrong one shows
			"metadata": map[string]any{"name": "template", "labels": map[string]any{"exempt": fmt.Sprint(!hostNetwork)}},
			"spec": map[string]any{
				"hostNetwork": hostNetwork,
				"containers":  []any{map[string]any{"name": "web", "image": "nginx:1.27"}},
			}}}
		apiVersion, kind, spec := "apps/v1", "Deployment", template
		if cron {
			apiVersion, kind, spec = "batch/v1", "CronJob", map[string]any{"jobTemplate": map[string]any{"spec": template}}
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata":   map[string]any{"name": "web", "namespace": "default", "labels": map[string]any{"exempt": fmt.Sprint(hostNetwork)}},
			"spec":       spec,
		}}
	}
	reads := map[admissionv1.Operation][]string{
		admissionv1.Create: {"object", "request.object"},
		admissionv1.Update: {"object", "request.object", "oldObject", "request.oldObject"},
		admissionv1.Delete: {"oldObject", "request.oldObject"},
	}
	// the first is rewritten for the controllers, the second is moved to extraction mode
	validations := map[string]string{"rewritten": "false", "aliased": "cel.bind(p, object, false)"}

	// every condition is true exactly for the exempt workload
	conditions := []string{".spec.hostNetwork == true", ".metadata.labels.exempt == 'true'", ".metadata.name == 'web' && %s.metadata.labels.exempt == 'true'"}
	for operation, roots := range reads {
		for _, root := range roots {
			for _, condition := range conditions {
				for name, validation := range validations {
					policy := &policiesv1beta1.ValidatingPolicy{
						TypeMeta:   metav1.TypeMeta{Kind: "ValidatingPolicy"},
						ObjectMeta: metav1.ObjectMeta{Name: "deny-all"},
						Spec: policiesv1beta1.ValidatingPolicySpec{
							MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
								RuleWithOperations: admissionregistrationv1.RuleWithOperations{
									Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationType(operation)},
									Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
								},
							}}},
							Validations: []admissionregistrationv1.Validation{{Expression: validation}},
						},
					}
					exception := &policiesv1beta1.PolicyException{
						ObjectMeta: metav1.ObjectMeta{Name: "host-network"},
						Spec: policiesv1beta1.PolicyExceptionSpec{
							PolicyRefs:      []policiesv1beta1.PolicyRef{{Name: "deny-all", Kind: "ValidatingPolicy"}},
							MatchConditions: []admissionregistrationv1.MatchCondition{{Name: "spec", Expression: root + strings.ReplaceAll(condition, "%s", root)}},
						},
					}
					provider, err := NewProvider(compiler.NewCompiler(), []policiesv1beta1.ValidatingPolicyLike{policy}, []*policiesv1beta1.PolicyException{exception}, celengine.ExceptionScopeAll)
					require.NoError(t, err)
					eng := NewEngine(provider, func(string) *corev1.Namespace { return nil }, matching.NewMatcher())

					for _, cron := range []bool{false, true} {
						for _, exempt := range []bool{false, true} {
							// only the side the exception reads decides, so give the other side the opposite value
							readsOld := strings.Contains(root, "oldObject")
							oldObject := workload(cron, exempt == readsOld)
							newObject := workload(cron, exempt != readsOld)
							var object, old runtime.Object = newObject, oldObject
							switch operation {
							case admissionv1.Create:
								old = nil
							case admissionv1.Delete:
								object = nil
							}
							gvk := newObject.GroupVersionKind()
							resource := "deployments"
							if cron {
								resource = "cronjobs"
							}
							req := celengine.Request(nil, gvk, schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: resource},
								"", "web", "default", operation, authenticationv1.UserInfo{}, object, old, false, nil)
							resp, err := eng.Handle(context.Background(), req, nil)
							require.NoError(t, err)
							var rules []engineapi.RuleResponse
							for _, fired := range resp.Policies {
								rules = append(rules, fired.Rules...)
							}
							want := engineapi.RuleStatusFail
							if exempt {
								want = engineapi.RuleStatusSkip
							}
							label := strings.Join([]string{name, string(operation), root, condition, resource}, " ")
							require.Len(t, rules, 1, label)
							assert.Equal(t, want, rules[0].Status(), "%s exempt=%v: %s", label, exempt, rules[0].Message())
						}
					}
				}
			}
		}
	}
}
