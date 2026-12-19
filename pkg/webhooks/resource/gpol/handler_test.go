package gpol

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/julienschmidt/httprouter"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

type mockURGenerator struct {
	called atomic.Int32
}

func (m *mockURGenerator) Apply(_ context.Context, _ kyvernov2.UpdateRequestSpec) error {
	m.called.Add(1)
	return nil
}

type mockGeneratingPolicyLister struct {
	policies map[string]*policiesv1beta1.GeneratingPolicy
}

func (m *mockGeneratingPolicyLister) List(_ labels.Selector) ([]*policiesv1beta1.GeneratingPolicy, error) {
	result := make([]*policiesv1beta1.GeneratingPolicy, 0, len(m.policies))
	for _, policy := range m.policies {
		result = append(result, policy)
	}
	return result, nil
}

func (m *mockGeneratingPolicyLister) Get(name string) (*policiesv1beta1.GeneratingPolicy, error) {
	if policy, ok := m.policies[name]; ok {
		return policy, nil
	}
	return nil, fmt.Errorf("policy %s not found", name)
}

func TestGenerate_DryRunDoesNotCreateUpdateRequests(t *testing.T) {
	mock := &mockURGenerator{}
	h := New(mock, nil, nil, "system:serviceaccount:kyverno:kyverno-background-controller")

	ctx := context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{
		{Key: "policies", Value: "/test-policy"},
	})
	req := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			DryRun:    ptr.To(true),
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: "test-user"},
		},
	}

	resp := h.Generate(ctx, logr.Discard(), req, "", time.Now())
	assert.True(t, resp.Allowed)

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(0), mock.called.Load(), "dry-run request must not create UpdateRequests")
}

func TestGenerate_BackgroundRequestSkippedByDefault(t *testing.T) {
	mock := &mockURGenerator{}
	backgroundSA := "system:serviceaccount:kyverno:kyverno-background-controller"
	h := New(
		mock,
		&mockGeneratingPolicyLister{
			policies: map[string]*policiesv1beta1.GeneratingPolicy{
				"test-policy": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
				},
			},
		},
		nil,
		backgroundSA,
	)

	ctx := context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{
		{Key: "policies", Value: "/test-policy"},
	})
	req := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: backgroundSA},
		},
	}

	resp := h.Generate(ctx, logr.Discard(), req, "", time.Now())
	assert.True(t, resp.Allowed)

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(0), mock.called.Load(), "background request must be skipped by default")
}

func TestGenerate_BackgroundRequestAllowedWhenDisabled(t *testing.T) {
	mock := &mockURGenerator{}
	backgroundSA := "system:serviceaccount:kyverno:kyverno-background-controller"
	h := New(
		mock,
		&mockGeneratingPolicyLister{
			policies: map[string]*policiesv1beta1.GeneratingPolicy{
				"test-policy": {
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
					Spec: policiesv1beta1.GeneratingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
							SkipBackgroundRequests: ptr.To(false),
						},
					},
				},
			},
		},
		nil,
		backgroundSA,
	)

	ctx := context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{
		{Key: "policies", Value: "/test-policy"},
	})
	req := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: backgroundSA},
		},
	}

	resp := h.Generate(ctx, logr.Discard(), req, "", time.Now())
	assert.True(t, resp.Allowed)

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(1), mock.called.Load(), "background request must be processed when explicitly disabled")
}

type recordingURGenerator struct {
	mu       sync.Mutex
	requests []kyvernov2.UpdateRequestSpec
}

func (m *recordingURGenerator) Apply(_ context.Context, spec kyvernov2.UpdateRequestSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, spec)
	return nil
}

func (m *recordingURGenerator) Requests() []kyvernov2.UpdateRequestSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]kyvernov2.UpdateRequestSpec(nil), m.requests...)
}

func TestIsNoOpUpdate(t *testing.T) {
	object := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":            "test",
				"namespace":       "default",
				"uid":             "d4ba2952-e07b-46e0-9f33-bf5304e4466e",
				"resourceVersion": "31796",
				"managedFields": []interface{}{
					map[string]interface{}{"manager": "kubectl-create"},
				},
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	bookkeepingChangedObject := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":            "test",
				"namespace":       "default",
				"uid":             "d4ba2952-e07b-46e0-9f33-bf5304e4466e",
				"resourceVersion": "31797",
				"managedFields": []interface{}{
					map[string]interface{}{"manager": "kubectl-patch"},
				},
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	changedObject := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":            "test",
				"namespace":       "default",
				"uid":             "d4ba2952-e07b-46e0-9f33-bf5304e4466e",
				"resourceVersion": "31796",
				"managedFields": []interface{}{
					map[string]interface{}{"manager": "kubectl-create"},
				},
			},
			"data": map[string]interface{}{
				"key": "changed",
			},
		},
	}

	changedMetadataObject := unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name":            "test",
				"namespace":       "default",
				"uid":             "d4ba2952-e07b-46e0-9f33-bf5304e4466e",
				"resourceVersion": "31796",
				"managedFields": []interface{}{
					map[string]interface{}{"manager": "kubectl-create"},
				},
				"labels": map[string]interface{}{
					"changed": "true",
				},
			},
			"data": map[string]interface{}{
				"key": "value",
			},
		},
	}

	tests := []struct {
		name       string
		operation  admissionv1.Operation
		trigger    unstructured.Unstructured
		oldTrigger unstructured.Unstructured
		expected   bool
	}{
		{
			name:       "identical update",
			operation:  admissionv1.Update,
			trigger:    object,
			oldTrigger: object,
			expected:   true,
		},
		{
			name:       "unchanged content with bookkeeping metadata drift",
			operation:  admissionv1.Update,
			trigger:    bookkeepingChangedObject,
			oldTrigger: object,
			expected:   true,
		},
		{
			name:       "changed update",
			operation:  admissionv1.Update,
			trigger:    changedObject,
			oldTrigger: object,
			expected:   false,
		},
		{
			name:       "changed non-bookkeeping metadata is an update",
			operation:  admissionv1.Update,
			trigger:    changedMetadataObject,
			oldTrigger: object,
			expected:   false,
		},
		{
			name:       "create",
			operation:  admissionv1.Create,
			trigger:    object,
			oldTrigger: object,
			expected:   false,
		},
		{
			name:       "update with empty old object",
			operation:  admissionv1.Update,
			trigger:    object,
			oldTrigger: unstructured.Unstructured{},
			expected:   false,
		},
		{
			name:       "update with empty new object",
			operation:  admissionv1.Update,
			trigger:    unstructured.Unstructured{},
			oldTrigger: object,
			expected:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isNoOpUpdate(tt.operation, tt.trigger, tt.oldTrigger))
		})
	}
}

func TestPolicyMayEvaluateUpdate(t *testing.T) {
	rule := func(operations []admissionregistrationv1.OperationType, groups, versions, resources []string) admissionregistrationv1.NamedRuleWithOperations {
		return admissionregistrationv1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: operations,
				Rule: admissionregistrationv1.Rule{
					APIGroups:   groups,
					APIVersions: versions,
					Resources:   resources,
				},
			},
		}
	}
	request := func(group, version, resource string) admissionv1.AdmissionRequest {
		return admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			Namespace: "default",
			Name:      "test",
			Resource:  metav1.GroupVersionResource{Group: group, Version: version, Resource: resource},
		}
	}
	createOnlyConfigMaps := rule(
		[]admissionregistrationv1.OperationType{admissionregistrationv1.Create},
		[]string{""}, []string{"v1"}, []string{"configmaps"},
	)
	updateConfigMaps := rule(
		[]admissionregistrationv1.OperationType{admissionregistrationv1.Update},
		[]string{""}, []string{"v1"}, []string{"configmaps"},
	)
	updateSecrets := rule(
		[]admissionregistrationv1.OperationType{admissionregistrationv1.Update},
		[]string{""}, []string{"v1"}, []string{"secrets"},
	)

	tests := []struct {
		name           string
		matchResources *admissionregistrationv1.MatchResources
		request        admissionv1.AdmissionRequest
		expected       bool
	}{
		{
			name:     "nil match constraints",
			request:  request("", "v1", "configmaps"),
			expected: true,
		},
		{
			name:           "empty resource rules match every operation",
			matchResources: &admissionregistrationv1.MatchResources{},
			request:        request("", "v1", "configmaps"),
			expected:       true,
		},
		{
			name: "create only for request resource",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{createOnlyConfigMaps},
			},
			request:  request("", "v1", "configmaps"),
			expected: false,
		},
		{
			name: "update rule for request resource",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{updateConfigMaps},
			},
			request:  request("", "v1", "configmaps"),
			expected: true,
		},
		{
			name: "update rule for another resource",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{updateConfigMaps},
			},
			request:  request("", "v1", "secrets"),
			expected: false,
		},
		{
			name: "multi-rule policy does not match request resource on update",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{createOnlyConfigMaps, updateSecrets},
			},
			request:  request("", "v1", "configmaps"),
			expected: false,
		},
		{
			name: "multi-rule policy matches request resource on update",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{createOnlyConfigMaps, updateSecrets},
			},
			request:  request("", "v1", "secrets"),
			expected: true,
		},
		{
			name: "wildcard rule",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					rule(
						[]admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						[]string{"*"}, []string{"*"}, []string{"*"},
					),
				},
			},
			request:  request("apps", "v1", "deployments"),
			expected: true,
		},
		{
			name: "operation all for request resource",
			matchResources: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					rule(
						[]admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
						[]string{""}, []string{"v1"}, []string{"configmaps"},
					),
				},
			},
			request:  request("", "v1", "configmaps"),
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := policiesv1beta1.GeneratingPolicySpec{MatchConstraints: tt.matchResources}
			assert.Equal(t, tt.expected, policyMayEvaluateUpdate(spec, tt.request))
		})
	}
}

func testGeneratingPolicySpec(synchronized, matchesUpdate, unrelatedUpdateRule bool) policiesv1beta1.GeneratingPolicySpec {
	operations := []admissionregistrationv1.OperationType{admissionregistrationv1.Create}
	if matchesUpdate {
		operations = append(operations, admissionregistrationv1.Update)
	}
	spec := policiesv1beta1.GeneratingPolicySpec{
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: operations,
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"configmaps"},
					},
				},
			}},
		},
	}
	if unrelatedUpdateRule {
		spec.MatchConstraints.ResourceRules = append(spec.MatchConstraints.ResourceRules, admissionregistrationv1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"secrets"},
				},
			},
		})
	}
	if synchronized {
		spec.EvaluationConfiguration = &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
			SynchronizationConfiguration: &policiesv1beta1.SynchronizationConfiguration{
				Enabled: ptr.To(true),
			},
		}
	}
	return spec
}

func testGeneratingPolicy(name string, synchronized, matchesUpdate, unrelatedUpdateRule bool) *policiesv1beta1.GeneratingPolicy {
	return &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       testGeneratingPolicySpec(synchronized, matchesUpdate, unrelatedUpdateRule),
	}
}

func testNamespacedGeneratingPolicy(namespace, name string, synchronized, matchesUpdate, unrelatedUpdateRule bool) *policiesv1beta1.NamespacedGeneratingPolicy {
	return &policiesv1beta1.NamespacedGeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       testGeneratingPolicySpec(synchronized, matchesUpdate, unrelatedUpdateRule),
	}
}

func testUpdateRequest(namespace, current, previous string) handlers.AdmissionRequest {
	return handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Update,
			Namespace: namespace,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Object:    runtime.RawExtension{Raw: []byte(current)},
			OldObject: runtime.RawExtension{Raw: []byte(previous)},
			UserInfo:  authenticationv1.UserInfo{Username: "test-user"},
		},
	}
}

func TestGeneratePolicies_UpdateHandling(t *testing.T) {
	const namespace = "default"
	const unchanged = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"},"data":{"key":"value"}}`
	const unchangedWithBookkeepingDrift = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default","resourceVersion":"10","managedFields":[{"manager":"kubectl-patch"}]},"data":{"key":"value"}}`
	const changed = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"},"data":{"key":"changed"}}`

	tests := []struct {
		name                string
		synchronized        bool
		matchesUpdate       bool
		unrelatedUpdateRule bool
		current             string
		previous            string
		wantRequests        int
		wantSynchronize     bool
	}{
		{
			name:          "synchronized create-only no-op update is skipped",
			synchronized:  true,
			matchesUpdate: false,
			current:       unchanged,
			previous:      unchanged,
			wantRequests:  0,
		},
		{
			name:          "synchronized create-only no-op update with bookkeeping metadata drift is skipped",
			synchronized:  true,
			matchesUpdate: false,
			current:       unchangedWithBookkeepingDrift,
			previous:      unchanged,
			wantRequests:  0,
		},
		{
			name:                "synchronized create-only no-op update with unrelated UPDATE rule is skipped",
			synchronized:        true,
			matchesUpdate:       false,
			unrelatedUpdateRule: true,
			current:             unchanged,
			previous:            unchanged,
			wantRequests:        0,
		},
		{
			name:            "synchronized create-only changed update creates a synchronized request",
			synchronized:    true,
			matchesUpdate:   false,
			current:         changed,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "synchronized UPDATE-matching no-op update is still evaluated",
			synchronized:    true,
			matchesUpdate:   true,
			current:         unchanged,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "synchronized UPDATE-matching no-op update with bookkeeping metadata drift is still evaluated",
			synchronized:    true,
			matchesUpdate:   true,
			current:         unchangedWithBookkeepingDrift,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "synchronized UPDATE-matching changed update creates a synchronized request",
			synchronized:    true,
			matchesUpdate:   true,
			current:         changed,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "unsynchronized UPDATE-matching no-op update still creates a request",
			synchronized:    false,
			matchesUpdate:   true,
			current:         unchanged,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: false,
		},
		{
			name:            "unsynchronized UPDATE-matching changed update creates a request",
			synchronized:    false,
			matchesUpdate:   true,
			current:         changed,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: false,
		},
		{
			name:            "unsynchronized create-only no-op update still creates a request",
			synchronized:    false,
			matchesUpdate:   false,
			current:         unchanged,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			})
			assert.NoError(t, indexer.Add(testGeneratingPolicy("test-policy", tt.synchronized, tt.matchesUpdate, tt.unrelatedUpdateRule)))
			generator := &recordingURGenerator{}
			h := New(generator, policiesv1beta1listers.NewGeneratingPolicyLister(indexer), nil, "")

			req := testUpdateRequest(namespace, tt.current, tt.previous)
			h.generatePolicies(context.Background(), logr.Discard(), req, []string{"test-policy"})

			requests := generator.Requests()
			if !assert.Len(t, requests, tt.wantRequests) {
				return
			}
			if tt.wantRequests == 1 {
				assert.Equal(t, kyvernov2.CELGenerate, requests[0].Type)
				assert.Equal(t, "test-policy", requests[0].Policy)
				assert.Len(t, requests[0].RuleContext, 1)
				assert.Equal(t, tt.wantSynchronize, requests[0].RuleContext[0].Synchronize)
				assert.False(t, requests[0].RuleContext[0].DeleteDownstream)
				assert.Equal(t, "test", requests[0].RuleContext[0].Trigger.Name)
			}
		})
	}
}

func TestGenerateNamespacedPolicies_UpdateHandling(t *testing.T) {
	const namespace = "tenant-a"
	const unchanged = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"tenant-a"},"data":{"key":"value"}}`
	const unchangedWithBookkeepingDrift = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"tenant-a","resourceVersion":"10","managedFields":[{"manager":"kubectl-patch"}]},"data":{"key":"value"}}`
	const changed = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"tenant-a"},"data":{"key":"changed"}}`

	tests := []struct {
		name                string
		synchronized        bool
		matchesUpdate       bool
		unrelatedUpdateRule bool
		current             string
		previous            string
		wantRequests        int
		wantSynchronize     bool
	}{
		{
			name:          "synchronized create-only no-op update is skipped",
			synchronized:  true,
			matchesUpdate: false,
			current:       unchanged,
			previous:      unchanged,
			wantRequests:  0,
		},
		{
			name:          "synchronized create-only no-op update with bookkeeping metadata drift is skipped",
			synchronized:  true,
			matchesUpdate: false,
			current:       unchangedWithBookkeepingDrift,
			previous:      unchanged,
			wantRequests:  0,
		},
		{
			name:                "synchronized create-only no-op update with unrelated UPDATE rule is skipped",
			synchronized:        true,
			matchesUpdate:       false,
			unrelatedUpdateRule: true,
			current:             unchanged,
			previous:            unchanged,
			wantRequests:        0,
		},
		{
			name:            "synchronized create-only changed update creates a synchronized request",
			synchronized:    true,
			matchesUpdate:   false,
			current:         changed,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "synchronized UPDATE-matching no-op update is still evaluated",
			synchronized:    true,
			matchesUpdate:   true,
			current:         unchanged,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "synchronized UPDATE-matching no-op update with bookkeeping metadata drift is still evaluated",
			synchronized:    true,
			matchesUpdate:   true,
			current:         unchangedWithBookkeepingDrift,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "synchronized UPDATE-matching changed update creates a synchronized request",
			synchronized:    true,
			matchesUpdate:   true,
			current:         changed,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: true,
		},
		{
			name:            "unsynchronized UPDATE-matching no-op update still creates a request",
			synchronized:    false,
			matchesUpdate:   true,
			current:         unchanged,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: false,
		},
		{
			name:            "unsynchronized UPDATE-matching changed update creates a request",
			synchronized:    false,
			matchesUpdate:   true,
			current:         changed,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: false,
		},
		{
			name:            "unsynchronized create-only no-op update still creates a request",
			synchronized:    false,
			matchesUpdate:   false,
			current:         unchanged,
			previous:        unchanged,
			wantRequests:    1,
			wantSynchronize: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			})
			assert.NoError(t, indexer.Add(testNamespacedGeneratingPolicy(namespace, "test-policy", tt.synchronized, tt.matchesUpdate, tt.unrelatedUpdateRule)))
			generator := &recordingURGenerator{}
			h := New(generator, nil, policiesv1beta1listers.NewNamespacedGeneratingPolicyLister(indexer), "")

			req := testUpdateRequest(namespace, tt.current, tt.previous)
			h.generateNamespacedPolicies(context.Background(), logr.Discard(), req, []string{"test-policy"}, namespace)

			requests := generator.Requests()
			if !assert.Len(t, requests, tt.wantRequests) {
				return
			}
			if tt.wantRequests == 1 {
				assert.Equal(t, kyvernov2.CELGenerate, requests[0].Type)
				assert.Equal(t, "tenant-a/test-policy", requests[0].Policy)
				assert.Len(t, requests[0].RuleContext, 1)
				assert.Equal(t, tt.wantSynchronize, requests[0].RuleContext[0].Synchronize)
				assert.False(t, requests[0].RuleContext[0].DeleteDownstream)
				assert.Equal(t, "test", requests[0].RuleContext[0].Trigger.Name)
			}
		})
	}
}
