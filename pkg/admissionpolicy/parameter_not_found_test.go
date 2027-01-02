package admissionpolicy

import (
	"testing"

	"github.com/kyverno/kyverno/pkg/clients/dclient"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestOfflineParameterNotFound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                   string
		action                 *admissionregistrationv1.ParameterNotFoundActionType
		failurePolicy          *admissionregistrationv1.FailurePolicyType
		selector               bool
		bindExisting           bool
		bindExistingAfter      bool
		validationStatuses     []engineapi.RuleStatus
		validationBindingNames []string
		mutationStatuses       []engineapi.RuleStatus
		mutationBindingNames   []string
		wantReplicas           int64
		wantAppliedMutation    bool
	}{
		{"allow missing name", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusPass}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, []string{"missing"}, 10, false},
		{"allow empty selector match", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), true, false, false, []engineapi.RuleStatus{engineapi.RuleStatusPass}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusPass}, []string{"missing"}, 10, false},
		{"deny missing name", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Fail), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, 10, false},
		{"omitted action defaults to deny", nil, ptr.To(admissionregistrationv1.Fail), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, 10, false},
		{"omitted action with ignore failure policy", nil, ptr.To(admissionregistrationv1.Ignore), false, false, false, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, []string{"missing"}, 10, false},
		{"deny with default failure policy", ptr.To(admissionregistrationv1.DenyAction), nil, true, false, false, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, 10, false},
		{"deny with ignore failure policy", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Ignore), true, false, false, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, []string{"missing"}, []engineapi.RuleStatus{engineapi.RuleStatusSkip}, []string{"missing"}, 10, false},
		{"allow preserves previous result", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), false, true, false, []engineapi.RuleStatus{engineapi.RuleStatusFail, engineapi.RuleStatusPass}, []string{"existing", "missing"}, []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusPass}, []string{"existing", "missing"}, 99, true},
		{"allow continues to later matching binding", ptr.To(admissionregistrationv1.AllowAction), ptr.To(admissionregistrationv1.Fail), false, false, true, []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusFail}, []string{"missing", "existing"}, []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusPass}, []string{"missing", "existing"}, 99, true},
		{"deny with ignore after matching binding", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Ignore), false, true, false, []engineapi.RuleStatus{engineapi.RuleStatusFail, engineapi.RuleStatusSkip}, []string{"existing", "missing"}, []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusSkip}, []string{"existing", "missing"}, 99, true},
		{"deny with ignore continues to later matching binding", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Ignore), false, false, true, []engineapi.RuleStatus{engineapi.RuleStatusSkip, engineapi.RuleStatusFail}, []string{"missing", "existing"}, []engineapi.RuleStatus{engineapi.RuleStatusSkip, engineapi.RuleStatusPass}, []string{"missing", "existing"}, 99, true},
		{"deny after matching binding discards rolled-back pass", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Fail), true, true, false, []engineapi.RuleStatus{engineapi.RuleStatusFail, engineapi.RuleStatusError}, []string{"existing", "missing"}, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, 10, false},
		{"deny before matching binding evaluates later VAP binding and rolls back MAP", ptr.To(admissionregistrationv1.DenyAction), ptr.To(admissionregistrationv1.Fail), true, false, true, []engineapi.RuleStatus{engineapi.RuleStatusError, engineapi.RuleStatusFail}, []string{"missing", "existing"}, []engineapi.RuleStatus{engineapi.RuleStatusError}, []string{"missing"}, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resource := unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
				"spec":     map[string]interface{}{"replicas": int64(10)},
			}}
			param := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]interface{}{"name": "limits", "namespace": "default"},
			}}
			gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
			ref := &admissionregistrationv1.ParamRef{
				Namespace: "default", Name: "missing", ParameterNotFoundAction: tc.action,
			}
			if tc.selector {
				ref.Name = ""
				ref.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"purpose": "limits"}}
			}
			existingRef := &admissionregistrationv1.ParamRef{Namespace: "default", Name: "limits"}

			t.Run("validation", func(t *testing.T) {
				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: tc.failurePolicy,
						Validations:   []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name, ParamRef: ref,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy)
				if tc.bindExisting {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = existingRef
					data.AddBinding(existing)
				}
				data.AddBinding(binding)
				if tc.bindExistingAfter {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = existingRef
					data.AddBinding(existing)
				}
				data.AddParam(param)
				response, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.Len(t, response.PolicyResponse.Rules, len(tc.validationStatuses))
				for i, wantStatus := range tc.validationStatuses {
					require.Equal(t, wantStatus, response.PolicyResponse.Rules[i].Status())
					require.Equal(t, tc.validationBindingNames[i], response.PolicyResponse.Rules[i].ValidatingAdmissionPolicyBinding().Name)
				}
			})

			t.Run("mutation", func(t *testing.T) {
				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: (*admissionregistrationv1beta1.FailurePolicyType)(tc.failurePolicy),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name, ParamRef: convertParamRefToBeta(ref),
					},
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy)
				if tc.bindExisting {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = convertParamRefToBeta(existingRef)
					data.AddBinding(existing)
				}
				data.AddBinding(binding)
				if tc.bindExistingAfter {
					existing := *binding.DeepCopy()
					existing.Name = "existing"
					existing.Spec.ParamRef = convertParamRefToBeta(existingRef)
					data.AddBinding(existing)
				}
				data.AddParam(param)
				response, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.Len(t, response.PolicyResponse.Rules, len(tc.mutationStatuses))
				for i, wantStatus := range tc.mutationStatuses {
					require.Equal(t, wantStatus, response.PolicyResponse.Rules[i].Status())
					require.Equal(t, tc.mutationBindingNames[i], response.PolicyResponse.Rules[i].MutatingAdmissionPolicyBinding().Name)
				}
				require.Equal(t, tc.wantAppliedMutation, HasAppliedMutation(response))
				replicas, found, err := unstructured.NestedInt64(response.PatchedResource.Object, "spec", "replicas")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, tc.wantReplicas, replicas)
			})
		})
	}
}

func TestOfflineParameterNotFoundSkipsUnmatchedPolicyConstraints(t *testing.T) {
	t.Parallel()

	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	podOnlyConstraints := &admissionregistrationv1.MatchResources{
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
	}
	deploymentBindingMatch := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"apps"},
					APIVersions: []string{"v1"},
					Resources:   []string{"deployments"},
				},
			},
		}},
	}

	for _, action := range []*admissionregistrationv1.ParameterNotFoundActionType{
		ptr.To(admissionregistrationv1.DenyAction),
		ptr.To(admissionregistrationv1.AllowAction),
		nil,
	} {
		name := "omitted"
		if action != nil {
			name = string(*action)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ref := &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				Name:                    "missing",
				ParameterNotFoundAction: action,
			}

			t.Run("validation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-pods"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						MatchConstraints: podOnlyConstraints,
						ParamKind:        &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
						Validations:      []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        policy.Name,
						MatchResources:    deploymentBindingMatch,
						ParamRef:          ref,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					},
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy, binding)
				response, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.True(t, response.IsEmpty())
			})

			t.Run("mutation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "mutate-pods"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						MatchConstraints: ConvertMatchResourcesToBeta(podOnlyConstraints),
						ParamKind:        &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy:    ptr.To(admissionregistrationv1beta1.Fail),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "missing"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName:     policy.Name,
						MatchResources: ConvertMatchResourcesToBeta(deploymentBindingMatch),
						ParamRef:       convertParamRefToBeta(ref),
					},
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy, binding)
				response, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.True(t, response.IsEmpty())
			})
		})
	}
}

func TestOfflineParameterNotFoundMultiBindingOrder(t *testing.T) {
	t.Parallel()

	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	for _, tc := range []struct {
		name               string
		actions            []admissionregistrationv1.ParameterNotFoundActionType
		wantVAPStatuses    []engineapi.RuleStatus
		wantVAPBindings    []string
		wantMAPStatuses    []engineapi.RuleStatus
		wantMAPBindings    []string
		wantAppliedMutated bool
	}{
		{
			name:            "allow then allow keeps both rules",
			actions:         []admissionregistrationv1.ParameterNotFoundActionType{admissionregistrationv1.AllowAction, admissionregistrationv1.AllowAction},
			wantVAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusPass},
			wantVAPBindings: []string{"b0", "b1"},
			wantMAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusPass},
			wantMAPBindings: []string{"b0", "b1"},
		},
		{
			name:            "allow then deny",
			actions:         []admissionregistrationv1.ParameterNotFoundActionType{admissionregistrationv1.AllowAction, admissionregistrationv1.DenyAction},
			wantVAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusError},
			wantVAPBindings: []string{"b0", "b1"},
			wantMAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantMAPBindings: []string{"b1"},
		},
		{
			name:            "deny then allow",
			actions:         []admissionregistrationv1.ParameterNotFoundActionType{admissionregistrationv1.DenyAction, admissionregistrationv1.AllowAction},
			wantVAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusError, engineapi.RuleStatusPass},
			wantVAPBindings: []string{"b0", "b1"},
			wantMAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantMAPBindings: []string{"b0"},
		},
		{
			name:            "deny then deny keeps both errors",
			actions:         []admissionregistrationv1.ParameterNotFoundActionType{admissionregistrationv1.DenyAction, admissionregistrationv1.DenyAction},
			wantVAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusError, engineapi.RuleStatusError},
			wantVAPBindings: []string{"b0", "b1"},
			wantMAPStatuses: []engineapi.RuleStatus{engineapi.RuleStatusError, engineapi.RuleStatusError},
			wantMAPBindings: []string{"b0", "b1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			t.Run("validation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: ptr.To(admissionregistrationv1.Fail),
						Validations:   []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy)
				for i, action := range tc.actions {
					act := action
					data.AddBinding(admissionregistrationv1.ValidatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{Name: []string{"b0", "b1"}[i]},
						Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
							PolicyName:        policy.Name,
							ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
							ParamRef: &admissionregistrationv1.ParamRef{
								Namespace:               "default",
								Name:                    "missing",
								ParameterNotFoundAction: &act,
							},
						},
					})
				}

				resp, err := Validate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.Len(t, resp.PolicyResponse.Rules, len(tc.wantVAPStatuses))
				for i, wantStatus := range tc.wantVAPStatuses {
					require.Equal(t, wantStatus, resp.PolicyResponse.Rules[i].Status())
					require.Equal(t, tc.wantVAPBindings[i], resp.PolicyResponse.Rules[i].ValidatingAdmissionPolicyBinding().Name)
				}
			})

			t.Run("mutation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
						FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy)
				for i, action := range tc.actions {
					act := admissionregistrationv1beta1.ParameterNotFoundActionType(action)
					data.AddBinding(admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
						ObjectMeta: metav1.ObjectMeta{Name: []string{"b0", "b1"}[i]},
						Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
							PolicyName: policy.Name,
							ParamRef: &admissionregistrationv1beta1.ParamRef{
								Namespace:               "default",
								Name:                    "missing",
								ParameterNotFoundAction: &act,
							},
						},
					})
				}

				resp, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.Len(t, resp.PolicyResponse.Rules, len(tc.wantMAPStatuses))
				for i, wantStatus := range tc.wantMAPStatuses {
					require.Equal(t, wantStatus, resp.PolicyResponse.Rules[i].Status())
					require.Equal(t, tc.wantMAPBindings[i], resp.PolicyResponse.Rules[i].MutatingAdmissionPolicyBinding().Name)
				}
				require.Equal(t, tc.wantAppliedMutated, HasAppliedMutation(resp))
				replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, int64(10), replicas)
			})
		})
	}
}

func TestOfflineParamKindAndNamespaceScoping(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	deployGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	nsResource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]interface{}{"name": "team-a"},
	}}
	nsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}

	secretParam := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "limits", "namespace": "default"},
	}}
	foreignConfigMap := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "limits", "namespace": "other", "labels": map[string]interface{}{"purpose": "limits"}},
	}}
	defaultConfigMap := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "limits", "namespace": "default", "labels": map[string]interface{}{"purpose": "limits"}},
	}}
	clusterRoleParam := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
		"metadata": map[string]interface{}{"name": "limits"},
	}}
	crdV2Param := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.com/v2", "kind": "Limit",
		"metadata": map[string]interface{}{"name": "limits", "namespace": "default"},
	}}

	for _, tc := range []struct {
		name              string
		resource          unstructured.Unstructured
		gvr               schema.GroupVersionResource
		paramKind         *admissionregistrationv1.ParamKind
		paramRef          *admissionregistrationv1.ParamRef
		params            []*unstructured.Unstructured
		wantVAPStatus     engineapi.RuleStatus
		wantMAPStatus     engineapi.RuleStatus
		wantMAPReplicas   int64
		wantAppliedMutate bool
	}{
		{
			name:            "wrong paramKind kind triggers parameterNotFoundAction",
			resource:        deployment,
			gvr:             deployGVR,
			paramKind:       &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef:        &admissionregistrationv1.ParamRef{Name: "limits", Namespace: "default", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:          []*unstructured.Unstructured{secretParam},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 10,
		},
		{
			name:            "wrong paramKind apiVersion triggers parameterNotFoundAction",
			resource:        deployment,
			gvr:             deployGVR,
			paramKind:       &admissionregistrationv1.ParamKind{APIVersion: "example.com/v1", Kind: "Limit"},
			paramRef:        &admissionregistrationv1.ParamRef{Name: "limits", Namespace: "default", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:          []*unstructured.Unstructured{crdV2Param},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 10,
		},
		{
			name:            "omitted paramRef.namespace does not match param in another namespace",
			resource:        deployment,
			gvr:             deployGVR,
			paramKind:       &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef:        &admissionregistrationv1.ParamRef{Name: "limits", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:          []*unstructured.Unstructured{foreignConfigMap},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 10,
		},
		{
			name:      "omitted paramRef.namespace selector does not match param in another namespace",
			resource:  deployment,
			gvr:       deployGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef: &admissionregistrationv1.ParamRef{
				Selector:                &metav1.LabelSelector{MatchLabels: map[string]string{"purpose": "limits"}},
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
			},
			params:          []*unstructured.Unstructured{foreignConfigMap},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 10,
		},
		{
			name:              "omitted paramRef.namespace matches param in target resource namespace",
			resource:          deployment,
			gvr:               deployGVR,
			paramKind:         &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef:          &admissionregistrationv1.ParamRef{Name: "limits", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:            []*unstructured.Unstructured{foreignConfigMap, defaultConfigMap},
			wantVAPStatus:     engineapi.RuleStatusFail,
			wantMAPStatus:     engineapi.RuleStatusPass,
			wantMAPReplicas:   99,
			wantAppliedMutate: true,
		},
		{
			name:            "omitted paramRef.namespace does not match namespaced param for cluster-scoped resource",
			resource:        nsResource,
			gvr:             nsGVR,
			paramKind:       &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef:        &admissionregistrationv1.ParamRef{Name: "limits", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:          []*unstructured.Unstructured{defaultConfigMap},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 0,
		},
		{
			name:              "cluster-scoped paramKind matches namespaced target when paramRef.namespace is omitted",
			resource:          deployment,
			gvr:               deployGVR,
			paramKind:         &admissionregistrationv1.ParamKind{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
			paramRef:          &admissionregistrationv1.ParamRef{Name: "limits", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:            []*unstructured.Unstructured{clusterRoleParam},
			wantVAPStatus:     engineapi.RuleStatusFail,
			wantMAPStatus:     engineapi.RuleStatusPass,
			wantMAPReplicas:   99,
			wantAppliedMutate: true,
		},
		{
			name:            "cluster-scoped paramKind rejects explicit paramRef.namespace",
			resource:        deployment,
			gvr:             deployGVR,
			paramKind:       &admissionregistrationv1.ParamKind{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
			paramRef:        &admissionregistrationv1.ParamRef{Name: "limits", Namespace: "default", ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction)},
			params:          []*unstructured.Unstructured{clusterRoleParam},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 10,
		},
		{
			name:      "invalid label selector does not panic and triggers parameterNotFoundAction",
			resource:  deployment,
			gvr:       deployGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef: &admissionregistrationv1.ParamRef{
				Namespace: "default",
				Selector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "purpose", Operator: "InvalidOp"}},
				},
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
			},
			params:          []*unstructured.Unstructured{defaultConfigMap},
			wantVAPStatus:   engineapi.RuleStatusError,
			wantMAPStatus:   engineapi.RuleStatusError,
			wantMAPReplicas: 10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			t.Run("validation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						ParamKind:     tc.paramKind,
						FailurePolicy: ptr.To(admissionregistrationv1.Fail),
						Validations:   []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				binding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "binding"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        policy.Name,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
						ParamRef:          tc.paramRef,
					},
				}
				data := engineapi.NewValidatingAdmissionPolicyData(policy, binding)
				for _, p := range tc.params {
					data.AddParam(p.DeepCopy())
				}

				resp, err := Validate(data, tc.resource, tc.resource.GroupVersionKind(), tc.gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.Len(t, resp.PolicyResponse.Rules, 1)
				require.Equal(t, tc.wantVAPStatus, resp.PolicyResponse.Rules[0].Status())
			})

			t.Run("mutation", func(t *testing.T) {
				t.Parallel()

				policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: tc.paramKind.APIVersion, Kind: tc.paramKind.Kind},
						FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "binding"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name,
						ParamRef:   convertParamRefToBeta(tc.paramRef),
					},
				}
				data := engineapi.NewMutatingAdmissionPolicyData(policy, binding)
				for _, p := range tc.params {
					data.AddParam(p.DeepCopy())
				}

				resp, err := Mutate(data, tc.resource, tc.resource.GroupVersionKind(), tc.gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.Len(t, resp.PolicyResponse.Rules, 1)
				require.Equal(t, tc.wantMAPStatus, resp.PolicyResponse.Rules[0].Status())
				require.Equal(t, tc.wantAppliedMutate, HasAppliedMutation(resp))
				if tc.wantMAPReplicas > 0 {
					replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, tc.wantMAPReplicas, replicas)
				}
			})
		})
	}
}

func TestOfflineMAPMultiBindingChaining(t *testing.T) {
	t.Parallel()

	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "add-replicas"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
			ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
			Mutations: []admissionregistrationv1beta1.Mutation{{
				PatchType: admissionregistrationv1beta1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{
					Expression: "Object{spec: Object.spec{replicas: object.spec.replicas + int(params.data.delta)}}",
				},
			}},
		},
	}
	param1 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "delta-1", "namespace": "default"},
		"data":     map[string]interface{}{"delta": "5"},
	}}
	param2 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "delta-2", "namespace": "default"},
		"data":     map[string]interface{}{"delta": "7"},
	}}

	binding := func(name, paramName string, action *admissionregistrationv1beta1.ParameterNotFoundActionType) admissionregistrationv1beta1.MutatingAdmissionPolicyBinding {
		return admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
				PolicyName: policy.Name,
				ParamRef: &admissionregistrationv1beta1.ParamRef{
					Name:                    paramName,
					Namespace:               "default",
					ParameterNotFoundAction: action,
				},
			},
		}
	}

	t.Run("chains patched object across bindings", func(t *testing.T) {
		t.Parallel()

		data := engineapi.NewMutatingAdmissionPolicyData(
			policy,
			binding("first", "delta-1", ptr.To(admissionregistrationv1beta1.DenyAction)),
			binding("allow-missing", "missing", ptr.To(admissionregistrationv1beta1.AllowAction)),
			binding("second", "delta-2", ptr.To(admissionregistrationv1beta1.DenyAction)),
		)
		data.AddParam(param1.DeepCopy())
		data.AddParam(param2.DeepCopy())

		resp, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
		require.NoError(t, err)
		require.Len(t, resp.PolicyResponse.Rules, 3)
		for _, r := range resp.PolicyResponse.Rules {
			require.Equal(t, engineapi.RuleStatusPass, r.Status())
		}
		require.True(t, HasAppliedMutation(resp))
		replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, int64(22), replicas)
	})

	t.Run("rolls back chained mutations when a later binding denies missing parameter", func(t *testing.T) {
		t.Parallel()

		data := engineapi.NewMutatingAdmissionPolicyData(
			policy,
			binding("first", "delta-1", ptr.To(admissionregistrationv1beta1.DenyAction)),
			binding("second", "delta-2", ptr.To(admissionregistrationv1beta1.DenyAction)),
			binding("deny-missing", "missing", ptr.To(admissionregistrationv1beta1.DenyAction)),
		)
		data.AddParam(param1.DeepCopy())
		data.AddParam(param2.DeepCopy())

		resp, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
		require.NoError(t, err)
		require.Len(t, resp.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusError, resp.PolicyResponse.Rules[0].Status())
		require.Equal(t, "deny-missing", resp.PolicyResponse.Rules[0].MutatingAdmissionPolicyBinding().Name)
		require.False(t, HasAppliedMutation(resp))
		replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, int64(10), replicas)
	})
}

func TestOfflineMAPMutationEvaluationErrorRollback(t *testing.T) {
	t.Parallel()

	resource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	validParam := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "good", "namespace": "default"},
		"data":     map[string]interface{}{"delta": "5"},
	}}
	badParam := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "bad", "namespace": "default"},
		"data":     map[string]interface{}{"delta": "not-an-int"},
	}}

	binding := func(name, paramName string) admissionregistrationv1beta1.MutatingAdmissionPolicyBinding {
		return admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
				PolicyName: "add-replicas",
				ParamRef:   &admissionregistrationv1beta1.ParamRef{Name: paramName, Namespace: "default"},
			},
		}
	}

	for _, tc := range []struct {
		name           string
		failurePolicy  admissionregistrationv1beta1.FailurePolicyType
		bindings       []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding
		wantStatuses   []engineapi.RuleStatus
		wantBindings   []string
		wantReplicas   int64
		wantHasApplied bool
	}{
		{
			name:           "fail policy rolls back when bad binding follows good binding",
			failurePolicy:  admissionregistrationv1beta1.Fail,
			bindings:       []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{binding("good", "good"), binding("bad", "bad")},
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindings:   []string{"bad"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
		{
			name:           "fail policy rolls back when good binding follows bad binding",
			failurePolicy:  admissionregistrationv1beta1.Fail,
			bindings:       []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{binding("bad", "bad"), binding("good", "good")},
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindings:   []string{"bad"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
		{
			name:           "ignore policy skips bad binding after good binding",
			failurePolicy:  admissionregistrationv1beta1.Ignore,
			bindings:       []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{binding("good", "good"), binding("bad", "bad")},
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusSkip},
			wantBindings:   []string{"good", "bad"},
			wantReplicas:   15,
			wantHasApplied: true,
		},
		{
			name:           "ignore policy skips bad binding before good binding",
			failurePolicy:  admissionregistrationv1beta1.Ignore,
			bindings:       []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{binding("bad", "bad"), binding("good", "good")},
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusSkip, engineapi.RuleStatusPass},
			wantBindings:   []string{"bad", "good"},
			wantReplicas:   15,
			wantHasApplied: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fp := tc.failurePolicy
			policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "add-replicas"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
					ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
					FailurePolicy: &fp,
					Mutations: []admissionregistrationv1beta1.Mutation{{
						PatchType: admissionregistrationv1beta1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{
							Expression: "Object{spec: Object.spec{replicas: object.spec.replicas + int(params.data.delta)}}",
						},
					}},
				},
			}
			data := engineapi.NewMutatingAdmissionPolicyData(policy, tc.bindings...)
			data.AddParam(validParam.DeepCopy())
			data.AddParam(badParam.DeepCopy())

			resp, err := Mutate(data, resource, resource.GroupVersionKind(), gvr, nil, nil, nil, true, false)
			require.NoError(t, err)
			require.Len(t, resp.PolicyResponse.Rules, len(tc.wantStatuses))
			for i, wantStatus := range tc.wantStatuses {
				require.Equal(t, wantStatus, resp.PolicyResponse.Rules[i].Status())
				require.Equal(t, tc.wantBindings[i], resp.PolicyResponse.Rules[i].MutatingAdmissionPolicyBinding().Name)
			}
			require.Equal(t, tc.wantHasApplied, HasAppliedMutation(resp))
			replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, tc.wantReplicas, replicas)
		})
	}
}

func TestOfflineInvalidParamRefNotBypassedByAllow(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	deployGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	nsResource := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]interface{}{"name": "team-a"},
	}}
	nsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}

	for _, tc := range []struct {
		name      string
		resource  unstructured.Unstructured
		gvr       schema.GroupVersionResource
		paramKind *admissionregistrationv1.ParamKind
		paramRef  *admissionregistrationv1.ParamRef
	}{
		{
			name:      "invalid selector",
			resource:  deployment,
			gvr:       deployGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef: &admissionregistrationv1.ParamRef{
				Namespace: "default",
				Selector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "purpose", Operator: "InvalidOp"}},
				},
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.AllowAction),
			},
		},
		{
			name:      "both name and selector set",
			resource:  deployment,
			gvr:       deployGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef: &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				Name:                    "limits",
				Selector:                &metav1.LabelSelector{MatchLabels: map[string]string{"purpose": "limits"}},
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.AllowAction),
			},
		},
		{
			name:      "neither name nor selector set",
			resource:  deployment,
			gvr:       deployGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef: &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.AllowAction),
			},
		},
		{
			name:      "explicit namespace on cluster-scoped paramKind",
			resource:  deployment,
			gvr:       deployGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
			paramRef: &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				Name:                    "limits",
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.AllowAction),
			},
		},
		{
			name:      "namespaced paramKind with omitted namespace on cluster-scoped target",
			resource:  nsResource,
			gvr:       nsGVR,
			paramKind: &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			paramRef: &admissionregistrationv1.ParamRef{
				Name:                    "limits",
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.AllowAction),
			},
		},
	} {
		for _, fp := range []admissionregistrationv1.FailurePolicyType{admissionregistrationv1.Fail, admissionregistrationv1.Ignore} {
			wantStatus := engineapi.RuleStatusError
			if fp == admissionregistrationv1.Ignore {
				wantStatus = engineapi.RuleStatusSkip
			}
			t.Run(tc.name+"/"+string(fp), func(t *testing.T) {
				t.Parallel()

				failurePolicy := fp
				vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						ParamKind:     tc.paramKind,
						FailurePolicy: &failurePolicy,
						Validations:   []admissionregistrationv1.Validation{{Expression: "false"}},
					},
				}
				vapBinding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "binding"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        vap.Name,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
						ParamRef:          tc.paramRef,
					},
				}
				vapResp, err := Validate(engineapi.NewValidatingAdmissionPolicyData(vap, vapBinding), tc.resource, tc.resource.GroupVersionKind(), tc.gvr, nil, nil, nil, true)
				require.NoError(t, err)
				require.Len(t, vapResp.PolicyResponse.Rules, 1)
				require.Equal(t, wantStatus, vapResp.PolicyResponse.Rules[0].Status())

				betaFP := admissionregistrationv1beta1.FailurePolicyType(fp)
				mapPol := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
						ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: tc.paramKind.APIVersion, Kind: tc.paramKind.Kind},
						FailurePolicy: &betaFP,
						Mutations: []admissionregistrationv1beta1.Mutation{{
							PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
							ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
						}},
					},
				}
				mapBinding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "binding"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName: mapPol.Name,
						ParamRef:   convertParamRefToBeta(tc.paramRef),
					},
				}
				mapResp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(mapPol, mapBinding), tc.resource, tc.resource.GroupVersionKind(), tc.gvr, nil, nil, nil, true, false)
				require.NoError(t, err)
				require.Len(t, mapResp.PolicyResponse.Rules, 1)
				require.Equal(t, wantStatus, mapResp.PolicyResponse.Rules[0].Status())
				require.False(t, HasAppliedMutation(mapResp))
			})
		}
	}
}

func TestOfflineSelectorSingleMatchUnwrapsObject(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	param := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "limits",
			"namespace": "default",
			"labels":    map[string]interface{}{"purpose": "limits"},
		},
		"data": map[string]interface{}{"maxReplicas": "5"},
	}}

	for _, tc := range []struct {
		name     string
		selector *metav1.LabelSelector
	}{
		{"matching label selector", &metav1.LabelSelector{MatchLabels: map[string]string{"purpose": "limits"}}},
		{"empty selector matches single param", &metav1.LabelSelector{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ref := &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				Selector:                tc.selector,
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
			}

			vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
					FailurePolicy: ptr.To(admissionregistrationv1.Fail),
					Validations:   []admissionregistrationv1.Validation{{Expression: "object.spec.replicas <= int(params.data.maxReplicas)"}},
				},
			}
			vapData := engineapi.NewValidatingAdmissionPolicyData(vap, admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName:        vap.Name,
					ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					ParamRef:          ref,
				},
			})
			vapData.AddParam(param.DeepCopy())

			vapResp, err := Validate(vapData, deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true)
			require.NoError(t, err)
			require.Len(t, vapResp.PolicyResponse.Rules, 1)
			require.Equal(t, engineapi.RuleStatusFail, vapResp.PolicyResponse.Rules[0].Status())

			mapPol := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
					ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
					FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
					Mutations: []admissionregistrationv1beta1.Mutation{{
						PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: int(params.data.maxReplicas)}}"},
					}},
				},
			}
			mapData := engineapi.NewMutatingAdmissionPolicyData(mapPol, admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
					PolicyName: mapPol.Name,
					ParamRef:   convertParamRefToBeta(ref),
				},
			})
			mapData.AddParam(param.DeepCopy())

			mapResp, err := Mutate(mapData, deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true, false)
			require.NoError(t, err)
			require.Len(t, mapResp.PolicyResponse.Rules, 1)
			require.Equal(t, engineapi.RuleStatusPass, mapResp.PolicyResponse.Rules[0].Status())
			require.True(t, HasAppliedMutation(mapResp))
			replicas, found, err := unstructured.NestedInt64(mapResp.PatchedResource.Object, "spec", "replicas")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, int64(5), replicas)
		})
	}
}

func TestOfflineMAPMatchConditionsReceiveParam(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	enabledParam := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "enabled", "namespace": "default"},
		"data":     map[string]interface{}{"enabled": "true"},
	}}
	disabledParam := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "disabled", "namespace": "default"},
		"data":     map[string]interface{}{"enabled": "false"},
	}}

	policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "conditional-mutate"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
			ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
			MatchConditions: []admissionregistrationv1beta1.MatchCondition{{
				Name:       "param-enabled",
				Expression: "params.data.enabled == 'true'",
			}},
			Mutations: []admissionregistrationv1beta1.Mutation{{
				PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
			}},
		},
	}

	binding := func(name, paramName string) admissionregistrationv1beta1.MutatingAdmissionPolicyBinding {
		return admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
				PolicyName: policy.Name,
				ParamRef:   &admissionregistrationv1beta1.ParamRef{Name: paramName, Namespace: "default"},
			},
		}
	}

	data := engineapi.NewMutatingAdmissionPolicyData(policy, binding("enabled", "enabled"), binding("disabled", "disabled"))
	data.AddParam(enabledParam.DeepCopy())
	data.AddParam(disabledParam.DeepCopy())

	resp, err := Mutate(data, deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true, false)
	require.NoError(t, err)
	require.Len(t, resp.PolicyResponse.Rules, 2)
	require.Equal(t, engineapi.RuleStatusPass, resp.PolicyResponse.Rules[0].Status())
	require.Equal(t, engineapi.RuleStatusSkip, resp.PolicyResponse.Rules[1].Status())
	require.True(t, HasAppliedMutation(resp))
	replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(99), replicas)
}

func TestOfflineNamespaceMetadataNameSelector(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "prod"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	prodConstraints := &admissionregistrationv1.MatchResources{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": "prod"},
		},
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"apps"},
					APIVersions: []string{"v1"},
					Resources:   []string{"deployments"},
				},
			},
		}},
	}
	ref := &admissionregistrationv1.ParamRef{
		Name:                    "missing",
		Namespace:               "prod",
		ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
	}

	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-only-vap"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: prodConstraints,
			ParamKind:        &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			FailurePolicy:    ptr.To(admissionregistrationv1.Fail),
			Validations:      []admissionregistrationv1.Validation{{Expression: "false"}},
		},
	}
	vapBinding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "missing"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        vap.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			ParamRef:          ref,
		},
	}
	vapResp, err := Validate(engineapi.NewValidatingAdmissionPolicyData(vap, vapBinding), deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true)
	require.NoError(t, err)
	require.Len(t, vapResp.PolicyResponse.Rules, 1)
	require.Equal(t, engineapi.RuleStatusError, vapResp.PolicyResponse.Rules[0].Status())

	mapPol := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-only-map"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
			MatchConstraints: ConvertMatchResourcesToBeta(prodConstraints),
			ParamKind:        &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			FailurePolicy:    ptr.To(admissionregistrationv1beta1.Fail),
			Mutations: []admissionregistrationv1beta1.Mutation{{
				PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 99}}"},
			}},
		},
	}
	mapBinding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "missing"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
			PolicyName: mapPol.Name,
			ParamRef:   convertParamRefToBeta(ref),
		},
	}
	mapResp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(mapPol, mapBinding), deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true, false)
	require.NoError(t, err)
	require.Len(t, mapResp.PolicyResponse.Rules, 1)
	require.Equal(t, engineapi.RuleStatusError, mapResp.PolicyResponse.Rules[0].Status())
}

func TestOfflineParamRefIgnoredWhenParamKindUnset(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	ref := &admissionregistrationv1.ParamRef{
		Name:                    "missing",
		Namespace:               "default",
		ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
	}

	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "no-paramkind-vap"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			Validations:   []admissionregistrationv1.Validation{{Expression: "object.spec.replicas <= 5"}},
		},
	}
	vapBinding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        vap.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			ParamRef:          ref,
		},
	}
	vapResp, err := Validate(engineapi.NewValidatingAdmissionPolicyData(vap, vapBinding), deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true)
	require.NoError(t, err)
	require.Len(t, vapResp.PolicyResponse.Rules, 1)
	require.Equal(t, engineapi.RuleStatusFail, vapResp.PolicyResponse.Rules[0].Status())

	mapPol := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "no-paramkind-map"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
			Mutations: []admissionregistrationv1beta1.Mutation{{
				PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 3}}"},
			}},
		},
	}
	mapBinding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "binding"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
			PolicyName: mapPol.Name,
			ParamRef:   convertParamRefToBeta(ref),
		},
	}
	mapResp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(mapPol, mapBinding), deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true, false)
	require.NoError(t, err)
	require.Len(t, mapResp.PolicyResponse.Rules, 1)
	require.Equal(t, engineapi.RuleStatusPass, mapResp.PolicyResponse.Rules[0].Status())
	require.True(t, HasAppliedMutation(mapResp))
	replicas, found, err := unstructured.NestedInt64(mapResp.PatchedResource.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(3), replicas)
}

func TestProcessVAPWithClient_EmptySelectorParams(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	newClient := func(objects ...runtime.Object) dclient.Interface {
		scheme := runtime.NewScheme()
		cmGVK := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
		scheme.AddKnownTypeWithName(cmGVK, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			scheme,
			map[schema.GroupVersionResource]string{{Version: "v1", Resource: "configmaps"}: "ConfigMapList"},
			objects...,
		)
		kube := kubefake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		)
		return dclient.NewFakeClientWithDisco(dyn, kube, namespacedDisco{dclient.NewFakeDiscoveryClient(nil)})
	}

	matchingCM := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "existing",
			"namespace": "default",
			"labels":    map[string]interface{}{"present": "true"},
		},
		"data": map[string]interface{}{"maxReplicas": "5"},
	}}

	for _, tc := range []struct {
		name          string
		action        *admissionregistrationv1.ParameterNotFoundActionType
		failurePolicy *admissionregistrationv1.FailurePolicyType
		useName       bool
		secondBinding bool
		wantStatuses  []engineapi.RuleStatus
		wantBindNames []string
	}{
		{
			name:          "allow empty selector returns pass without panicking",
			action:        ptr.To(admissionregistrationv1.AllowAction),
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusPass},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "explicit deny empty selector with fail failurePolicy returns error",
			action:        ptr.To(admissionregistrationv1.DenyAction),
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "explicit deny empty selector with ignore failurePolicy returns skip",
			action:        ptr.To(admissionregistrationv1.DenyAction),
			failurePolicy: ptr.To(admissionregistrationv1.Ignore),
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusSkip},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "missing named param with allow returns pass",
			action:        ptr.To(admissionregistrationv1.AllowAction),
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			useName:       true,
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusPass},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "missing named param with deny and fail returns error",
			action:        ptr.To(admissionregistrationv1.DenyAction),
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			useName:       true,
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "missing named param with deny and ignore returns skip",
			action:        ptr.To(admissionregistrationv1.DenyAction),
			failurePolicy: ptr.To(admissionregistrationv1.Ignore),
			useName:       true,
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusSkip},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "omitted action defaults to deny with fail failurePolicy",
			action:        nil,
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "omitted action defaults to deny with default failurePolicy",
			action:        nil,
			failurePolicy: nil,
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "omitted action defaults to deny with ignore failurePolicy",
			action:        nil,
			failurePolicy: ptr.To(admissionregistrationv1.Ignore),
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusSkip},
			wantBindNames: []string{"empty-selector"},
		},
		{
			name:          "omitted action error is preserved when later binding evaluates",
			action:        nil,
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			secondBinding: true,
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusError, engineapi.RuleStatusFail},
			wantBindNames: []string{"empty-selector", "existing"},
		},
		{
			name:          "explicit deny error is preserved when later binding evaluates",
			action:        ptr.To(admissionregistrationv1.DenyAction),
			failurePolicy: ptr.To(admissionregistrationv1.Fail),
			secondBinding: true,
			wantStatuses:  []engineapi.RuleStatus{engineapi.RuleStatusError, engineapi.RuleStatusFail},
			wantBindNames: []string{"empty-selector", "existing"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "check-limits"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
					FailurePolicy: tc.failurePolicy,
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						}},
					},
					Validations: []admissionregistrationv1.Validation{{Expression: "object.spec.replicas <= int(params.data.maxReplicas)"}},
				},
			}
			firstRef := &admissionregistrationv1.ParamRef{
				Namespace:               "default",
				Selector:                &metav1.LabelSelector{MatchLabels: map[string]string{"does-not-match": "true"}},
				ParameterNotFoundAction: tc.action,
			}
			if tc.useName {
				firstRef.Selector = nil
				firstRef.Name = "missing-cm"
			}
			bindings := []admissionregistrationv1.ValidatingAdmissionPolicyBinding{{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-selector"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName:        policy.Name,
					ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					ParamRef:          firstRef,
				},
			}}
			var objs []runtime.Object
			if tc.secondBinding {
				objs = append(objs, matchingCM.DeepCopy())
				bindings = append(bindings, admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "existing"},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        policy.Name,
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
						ParamRef: &admissionregistrationv1.ParamRef{
							Namespace: "default",
							Selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"present": "true"}},
						},
					},
				})
			}
			data := engineapi.NewValidatingAdmissionPolicyData(policy, bindings...)
			resp, err := Validate(data, deployment, deployment.GroupVersionKind(), gvr, nil, newClient(objs...), nil, false)
			require.NoError(t, err)
			require.Len(t, resp.PolicyResponse.Rules, len(tc.wantStatuses))
			for i, wantStatus := range tc.wantStatuses {
				require.Equal(t, wantStatus, resp.PolicyResponse.Rules[i].Status())
				require.Equal(t, tc.wantBindNames[i], resp.PolicyResponse.Rules[i].ValidatingAdmissionPolicyBinding().Name)
			}
		})
	}
}

func TestProcessMAPWithClient_ParamNotFoundAndNilParamKind(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	newClient := func(objects ...runtime.Object) dclient.Interface {
		scheme := runtime.NewScheme()
		cmGVK := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
		scheme.AddKnownTypeWithName(cmGVK, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			scheme,
			map[schema.GroupVersionResource]string{{Version: "v1", Resource: "configmaps"}: "ConfigMapList"},
			objects...,
		)
		kube := kubefake.NewSimpleClientset(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		)
		return dclient.NewFakeClientWithDisco(dyn, kube, namespacedDisco{dclient.NewFakeDiscoveryClient(nil)})
	}

	matchingCM := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "existing",
			"namespace": "default",
			"labels":    map[string]interface{}{"present": "true"},
		},
		"data": map[string]interface{}{"replicas": "4"},
	}}

	t.Run("nil paramKind ignores binding paramRef without panicking", func(t *testing.T) {
		t.Parallel()

		policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "no-paramkind-live-map"},
			Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
				FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
				MatchConstraints: &admissionregistrationv1beta1.MatchResources{
					ResourceRules: []admissionregistrationv1beta1.NamedRuleWithOperations{{
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"apps"},
								APIVersions: []string{"v1"},
								Resources:   []string{"deployments"},
							},
						},
					}},
				},
				Mutations: []admissionregistrationv1beta1.Mutation{{
					PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
					ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: 3}}"},
				}},
			},
		}
		binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "binding"},
			Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
				PolicyName: policy.Name,
				ParamRef: &admissionregistrationv1beta1.ParamRef{
					Name:                    "missing",
					Namespace:               "default",
					ParameterNotFoundAction: ptr.To(admissionregistrationv1beta1.DenyAction),
				},
			},
		}
		resp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(policy, binding), deployment, deployment.GroupVersionKind(), gvr, nil, newClient(), nil, false, false)
		require.NoError(t, err)
		require.Len(t, resp.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusPass, resp.PolicyResponse.Rules[0].Status())
		require.True(t, HasAppliedMutation(resp))
		replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, int64(3), replicas)
	})

	for _, tc := range []struct {
		name           string
		action         *admissionregistrationv1beta1.ParameterNotFoundActionType
		failurePolicy  *admissionregistrationv1beta1.FailurePolicyType
		useName        bool
		priorBinding   bool
		wantStatuses   []engineapi.RuleStatus
		wantBindNames  []string
		wantReplicas   int64
		wantHasApplied bool
	}{
		{
			name:           "allow empty selector returns pass without mutation",
			action:         ptr.To(admissionregistrationv1beta1.AllowAction),
			failurePolicy:  ptr.To(admissionregistrationv1beta1.Fail),
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusPass},
			wantBindNames:  []string{"missing"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
		{
			name:           "missing named param with allow returns pass",
			action:         ptr.To(admissionregistrationv1beta1.AllowAction),
			failurePolicy:  ptr.To(admissionregistrationv1beta1.Fail),
			useName:        true,
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusPass},
			wantBindNames:  []string{"missing"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
		{
			name:           "omitted action with fail rolls back prior binding mutation",
			action:         nil,
			failurePolicy:  ptr.To(admissionregistrationv1beta1.Fail),
			priorBinding:   true,
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames:  []string{"missing"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
		{
			name:           "explicit deny with fail rolls back prior binding mutation",
			action:         ptr.To(admissionregistrationv1beta1.DenyAction),
			failurePolicy:  ptr.To(admissionregistrationv1beta1.Fail),
			priorBinding:   true,
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames:  []string{"missing"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
		{
			name:           "explicit deny with ignore skips and keeps prior mutation",
			action:         ptr.To(admissionregistrationv1beta1.DenyAction),
			failurePolicy:  ptr.To(admissionregistrationv1beta1.Ignore),
			priorBinding:   true,
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusPass, engineapi.RuleStatusSkip},
			wantBindNames:  []string{"existing", "missing"},
			wantReplicas:   4,
			wantHasApplied: true,
		},
		{
			name:           "missing named param with deny and fail returns error",
			action:         ptr.To(admissionregistrationv1beta1.DenyAction),
			failurePolicy:  ptr.To(admissionregistrationv1beta1.Fail),
			useName:        true,
			wantStatuses:   []engineapi.RuleStatus{engineapi.RuleStatusError},
			wantBindNames:  []string{"missing"},
			wantReplicas:   10,
			wantHasApplied: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "set-replicas"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
					ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
					FailurePolicy: tc.failurePolicy,
					MatchConstraints: &admissionregistrationv1beta1.MatchResources{
						ResourceRules: []admissionregistrationv1beta1.NamedRuleWithOperations{{
							RuleWithOperations: admissionregistrationv1.RuleWithOperations{
								Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
								Rule: admissionregistrationv1.Rule{
									APIGroups:   []string{"apps"},
									APIVersions: []string{"v1"},
									Resources:   []string{"deployments"},
								},
							},
						}},
					},
					Mutations: []admissionregistrationv1beta1.Mutation{{
						PatchType:          admissionregistrationv1beta1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{Expression: "Object{spec: Object.spec{replicas: int(params.data.replicas)}}"},
					}},
				},
			}
			var bindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding
			var objs []runtime.Object
			if tc.priorBinding {
				objs = append(objs, matchingCM.DeepCopy())
				bindings = append(bindings, admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "existing"},
					Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
						PolicyName: policy.Name,
						ParamRef: &admissionregistrationv1beta1.ParamRef{
							Namespace: "default",
							Selector:  &metav1.LabelSelector{MatchLabels: map[string]string{"present": "true"}},
						},
					},
				})
			}
			missingRef := &admissionregistrationv1beta1.ParamRef{
				Namespace:               "default",
				Selector:                &metav1.LabelSelector{MatchLabels: map[string]string{"does-not-match": "true"}},
				ParameterNotFoundAction: tc.action,
			}
			if tc.useName {
				missingRef.Selector = nil
				missingRef.Name = "missing-cm"
			}
			bindings = append(bindings, admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "missing"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
					PolicyName: policy.Name,
					ParamRef:   missingRef,
				},
			})

			resp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(policy, bindings...), deployment, deployment.GroupVersionKind(), gvr, nil, newClient(objs...), nil, false, false)
			require.NoError(t, err)
			require.Len(t, resp.PolicyResponse.Rules, len(tc.wantStatuses))
			for i, wantStatus := range tc.wantStatuses {
				require.Equal(t, wantStatus, resp.PolicyResponse.Rules[i].Status())
				require.Equal(t, tc.wantBindNames[i], resp.PolicyResponse.Rules[i].MutatingAdmissionPolicyBinding().Name)
			}
			require.Equal(t, tc.wantHasApplied, HasAppliedMutation(resp))
			replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, tc.wantReplicas, replicas)
		})
	}
}

func TestOfflineMAPWithParamKindAndOmittedParamRef(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "default"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	policy := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "optional-param-map"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
			ParamKind:     &admissionregistrationv1beta1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
			Mutations: []admissionregistrationv1beta1.Mutation{{
				PatchType: admissionregistrationv1beta1.PatchTypeApplyConfiguration,
				ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{
					Expression: "Object{spec: Object.spec{replicas: params == null ? 2 : int(params.data.replicas)}}",
				},
			}},
		},
	}
	binding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "no-paramref"},
		Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
			PolicyName: policy.Name,
		},
	}

	resp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(policy, binding), deployment, deployment.GroupVersionKind(), gvr, nil, nil, nil, true, false)
	require.NoError(t, err)
	require.Len(t, resp.PolicyResponse.Rules, 1)
	require.Equal(t, engineapi.RuleStatusPass, resp.PolicyResponse.Rules[0].Status())
	require.True(t, HasAppliedMutation(resp))
	replicas, found, err := unstructured.NestedInt64(resp.PatchedResource.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(2), replicas)
}

func TestOfflineNamespaceAnnotationsPreserved(t *testing.T) {
	t.Parallel()

	deployment := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "workload", "namespace": "prod"},
		"spec":     map[string]interface{}{"replicas": int64(10)},
	}}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	nsUnstructured := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]interface{}{
			"name":        "prod",
			"labels":      map[string]interface{}{"tier": "backend"},
			"annotations": map[string]interface{}{"environment": "prod"},
		},
	}}
	fakeClientWithUnstructured, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{}, nsUnstructured)
	require.NoError(t, err)

	fakeClientWithTyped := dclient.NewFakeClientWithDisco(
		nil,
		kubefake.NewSimpleClientset(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "prod",
				Labels:      map[string]string{"tier": "backend"},
				Annotations: map[string]string{"environment": "prod"},
			},
		}),
		nil,
	)

	for _, tc := range []struct {
		name   string
		client dclient.Interface
	}{
		{"unstructured dynamic fake client", fakeClientWithUnstructured},
		{"typed kube fake client", fakeClientWithTyped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "check-ns-annotation"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					FailurePolicy: ptr.To(admissionregistrationv1.Fail),
					Validations:   []admissionregistrationv1.Validation{{Expression: "namespaceObject.metadata.annotations['environment'] == 'prod'"}},
				},
			}
			vapBinding := admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding"},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName:        vap.Name,
					ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
				},
			}
			vapResp, err := Validate(engineapi.NewValidatingAdmissionPolicyData(vap, vapBinding), deployment, deployment.GroupVersionKind(), gvr, nil, tc.client, nil, true)
			require.NoError(t, err)
			require.Len(t, vapResp.PolicyResponse.Rules, 1)
			require.Equal(t, engineapi.RuleStatusPass, vapResp.PolicyResponse.Rules[0].Status())

			mapPol := &admissionregistrationv1beta1.MutatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "copy-ns-annotation"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicySpec{
					FailurePolicy: ptr.To(admissionregistrationv1beta1.Fail),
					Mutations: []admissionregistrationv1beta1.Mutation{{
						PatchType: admissionregistrationv1beta1.PatchTypeApplyConfiguration,
						ApplyConfiguration: &admissionregistrationv1beta1.ApplyConfiguration{
							Expression: "Object{metadata: Object.metadata{labels: {'env': namespaceObject.metadata.annotations['environment']}}}",
						},
					}},
				},
			}
			mapBinding := admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "binding"},
				Spec: admissionregistrationv1beta1.MutatingAdmissionPolicyBindingSpec{
					PolicyName: mapPol.Name,
				},
			}
			mapResp, err := Mutate(engineapi.NewMutatingAdmissionPolicyData(mapPol, mapBinding), deployment, deployment.GroupVersionKind(), gvr, nil, tc.client, nil, true, false)
			require.NoError(t, err)
			require.Len(t, mapResp.PolicyResponse.Rules, 1)
			require.Equal(t, engineapi.RuleStatusPass, mapResp.PolicyResponse.Rules[0].Status())
			require.Equal(t, "prod", mapResp.PatchedResource.GetLabels()["env"])
		})
	}
}
