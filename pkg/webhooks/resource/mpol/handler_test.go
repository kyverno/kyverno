package mpol

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/julienschmidt/httprouter"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/webhooks/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1alpha1 "k8s.io/api/admissionregistration/v1alpha1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/utils/ptr"
)

type mockURGenerator struct {
	mu      sync.Mutex
	called  atomic.Int32
	applied []kyvernov2.UpdateRequestSpec
}

func (m *mockURGenerator) Apply(_ context.Context, spec kyvernov2.UpdateRequestSpec) error {
	m.mu.Lock()
	m.applied = append(m.applied, spec)
	m.mu.Unlock()
	m.called.Add(1)
	return nil
}

func (m *mockURGenerator) appliedPolicies() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.applied))
	for _, s := range m.applied {
		out = append(out, s.Policy)
	}
	return out
}

type mockReportsConfig struct{}

func (m *mockReportsConfig) ValidateReportsEnabled() bool                { return false }
func (m *mockReportsConfig) MutateReportsEnabled() bool                  { return false }
func (m *mockReportsConfig) MutateExistingReportsEnabled() bool          { return false }
func (m *mockReportsConfig) ImageVerificationReportsEnabled() bool       { return false }
func (m *mockReportsConfig) GenerateReportsEnabled() bool                { return false }
func (m *mockReportsConfig) IsStatusAllowed(_ engineapi.RuleStatus) bool { return false }

type mockEngine struct {
	matchedPolicies []string
	policies        map[string]mpolengine.Policy
	handleCalls     atomic.Int32
}

func TestJSONMutationAdmissionFailurePolicy(t *testing.T) {
	for _, failurePolicy := range []admissionregistrationv1.FailurePolicyType{admissionregistrationv1.Ignore, admissionregistrationv1.Fail} {
		for _, mutation := range []struct {
			name       string
			expression string
		}{
			{"evaluation error", `[JSONPatch{op:"add",path:"/data/value",value:object.missing}]`},
			{"patch error", `[JSONPatch{op:"remove",path:"/missing"}]`},
		} {
			t.Run(string(failurePolicy)+"/"+mutation.name, func(t *testing.T) {
				policy := &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "json-policy"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						FailurePolicy:           ptr.To(failurePolicy),
						EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: policieskyvernoio.EvaluationModeJSON},
						Mutations: []admissionregistrationv1alpha1.Mutation{{
							PatchType: admissionregistrationv1alpha1.PatchTypeJSONPatch,
							JSONPatch: &admissionregistrationv1alpha1.JSONPatch{Expression: mutation.expression},
						}},
					},
				}
				provider, err := mpolengine.NewProvider(mpolcompiler.NewCompiler(), []policiesv1beta1.MutatingPolicyLike{policy}, nil, nil, celengine.ExceptionScopeAll)
				require.NoError(t, err)
				engine := mpolengine.NewEngine(provider, nil, matching.NewMatcher(), nil, nil)
				request := celengine.RequestFromAdmission(nil, admissionv1.AdmissionRequest{
					UID:       "test-uid",
					Name:      "input",
					Operation: admissionv1.Create,
					Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
					Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"input"},"data":{}}`)},
				})
				result, err := engine.Handle(context.Background(), request, nil)
				require.NoError(t, err, "admission evaluation must return policy errors as rule results")
				require.Len(t, result.Policies, 1)
				require.Len(t, result.Policies[0].Rules, 1)
				require.Equal(t, engineapi.RuleStatusError, result.Policies[0].Rules[0].Status())
				require.Nil(t, result.PatchedResource)

				response, err := (&handler{}).admissionResponse(request, result)
				require.Equal(t, failurePolicy == admissionregistrationv1.Ignore, response.Allowed)
				require.Equal(t, failurePolicy == admissionregistrationv1.Fail, err != nil)
				require.Empty(t, response.Patch)
			})
		}
	}
}

func (m *mockEngine) Handle(_ context.Context, _ celengine.EngineRequest, _ mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	m.handleCalls.Add(1)
	return mpolengine.EngineResponse{}, nil
}

func (m *mockEngine) Evaluate(_ context.Context, _ admission.Attributes, _ admissionv1.AdmissionRequest, _ mpolengine.Predicate) (mpolengine.EngineResponse, error) {
	return mpolengine.EngineResponse{}, nil
}

func (m *mockEngine) MatchedMutateExistingPolicies(_ context.Context, _ celengine.EngineRequest) []string {
	return m.matchedPolicies
}

func (m *mockEngine) GetCompiledPolicy(name string) (mpolengine.Policy, error) {
	if p, ok := m.policies[name]; ok {
		return p, nil
	}
	return mpolengine.Policy{}, fmt.Errorf("policy %s not found", name)
}

func (m *mockEngine) GetCompiledPolicies(names ...string) map[string]mpolengine.Policy {
	policies := make(map[string]mpolengine.Policy, len(names))
	for _, name := range names {
		if p, ok := m.policies[name]; ok {
			policies[name] = p
		}
	}
	return policies
}

func TestMutate_DryRunDoesNotFireMutateExistingURs(t *testing.T) {
	urMock := &mockURGenerator{}
	engineMock := &mockEngine{
		matchedPolicies: []string{"test-policy"},
		policies: map[string]mpolengine.Policy{
			"test-policy": {
				Policy: &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
				},
			},
		},
	}
	h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, "system:serviceaccount:kyverno:kyverno-background-controller", nil)

	request := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			DryRun:    ptr.To(true),
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: "test-user"},
		},
	}

	h.validate(context.Background(), logr.Discard(), request, []string{"test-policy"}, "")

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(0), urMock.called.Load(), "dry-run request must not create mutate-existing UpdateRequests")
}

func TestMutate_DoesNotCreateMutateExistingURs(t *testing.T) {
	urMock := &mockURGenerator{}
	engineMock := &mockEngine{
		matchedPolicies: []string{"test-policy"},
		policies: map[string]mpolengine.Policy{
			"test-policy": {
				Policy: &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
				},
			},
		},
	}
	h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, "system:serviceaccount:kyverno:kyverno-background-controller", nil)

	request := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: "test-user"},
		},
	}

	h.mutate(context.Background(), logr.Discard(), request, []string{"test-policy"}, mpolengine.MatchNames("test-policy"))

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(1), engineMock.handleCalls.Load(), "ordinary synchronous mutation must still run in mutating phase")
	assert.Equal(t, int32(0), urMock.called.Load(), "mutating admission must no longer create CELMutate UpdateRequests")
}

func TestMutate_BackgroundRequestSkippedByDefault(t *testing.T) {
	urMock := &mockURGenerator{}
	backgroundSA := "system:serviceaccount:kyverno:kyverno-background-controller"
	engineMock := &mockEngine{
		matchedPolicies: []string{"test-policy"},
		policies: map[string]mpolengine.Policy{
			"test-policy": {
				Policy: &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
				},
			},
		},
	}
	h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, backgroundSA, nil)

	request := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: backgroundSA},
		},
	}

	h.mutate(context.Background(), logr.Discard(), request, []string{"test-policy"}, mpolengine.MatchNames("test-policy"))

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(0), engineMock.handleCalls.Load(), "background request should skip policy by default")
	assert.Equal(t, int32(0), urMock.called.Load(), "background request should not create UR by default")
}

func TestMutate_BackgroundRequestAllowedWhenDisabled(t *testing.T) {
	urMock := &mockURGenerator{}
	backgroundSA := "system:serviceaccount:kyverno:kyverno-background-controller"
	engineMock := &mockEngine{
		matchedPolicies: []string{"test-policy"},
		policies: map[string]mpolengine.Policy{
			"test-policy": {
				Policy: &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
							SkipBackgroundRequests: ptr.To(false),
						},
					},
				},
			},
		},
	}
	h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, backgroundSA, nil)

	request := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: backgroundSA},
		},
	}

	h.mutate(context.Background(), logr.Discard(), request, []string{"test-policy"}, mpolengine.MatchNames("test-policy"))

	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(1), engineMock.handleCalls.Load(), "background request should evaluate policy when explicitly disabled")
	assert.Equal(t, int32(0), urMock.called.Load(), "mutating admission must not create mutate-existing URs")
}

func TestValidate_BackgroundRequestSkippedByDefault(t *testing.T) {
	urMock := &mockURGenerator{}
	backgroundSA := "system:serviceaccount:kyverno:kyverno-background-controller"
	engineMock := &mockEngine{
		matchedPolicies: []string{"test-policy"},
		policies: map[string]mpolengine.Policy{
			"test-policy": {
				Policy: &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
				},
			},
		},
	}
	h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, backgroundSA, nil)

	request := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","uid":"obj-uid-1","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: backgroundSA},
		},
	}

	resp := h.validate(context.Background(), logr.Discard(), request, []string{"test-policy"}, "")
	assert.True(t, resp.Allowed)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(0), urMock.called.Load(), "validating handler must skip background request by default")
}

func TestValidate_BackgroundRequestAllowedWhenDisabled(t *testing.T) {
	urMock := &mockURGenerator{}
	backgroundSA := "system:serviceaccount:kyverno:kyverno-background-controller"
	engineMock := &mockEngine{
		matchedPolicies: []string{"test-policy"},
		policies: map[string]mpolengine.Policy{
			"test-policy": {
				Policy: &policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-policy"},
					Spec: policiesv1beta1.MutatingPolicySpec{
						EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
							SkipBackgroundRequests: ptr.To(false),
						},
					},
				},
			},
		},
	}
	h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, backgroundSA, nil)

	request := handlers.AdmissionRequest{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       types.UID("test-uid"),
			Operation: admissionv1.Create,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test","uid":"obj-uid-1","namespace":"default"}}`)},
			UserInfo:  authenticationv1.UserInfo{Username: backgroundSA},
		},
	}

	resp := h.validate(context.Background(), logr.Discard(), request, []string{"test-policy"}, "")
	assert.True(t, resp.Allowed)
	require.Eventually(t, func() bool { return urMock.called.Load() == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"test-policy"}, urMock.appliedPolicies())
}

func TestValidate_RouteAndScopeFiltering(t *testing.T) {
	matched := []string{
		"",
		"shared",
		"ns-a/shared",
		"ns-b/shared",
		"ns-a/only-a",
		"other-cluster",
	}

	t.Run("cluster-scoped matches only bare names in route", func(t *testing.T) {
		got := filterMatchedPoliciesByRouteAndScope(matched, sets.New("shared"), "")
		assert.Equal(t, []string{"shared"}, got)
	})

	t.Run("namespaced matches only matching namespace and route name", func(t *testing.T) {
		got := filterMatchedPoliciesByRouteAndScope(matched, sets.New("shared", "only-a"), "ns-a")
		assert.Equal(t, []string{"ns-a/shared", "ns-a/only-a"}, got)
	})

	t.Run("different namespace with same name is excluded", func(t *testing.T) {
		got := filterMatchedPoliciesByRouteAndScope(matched, sets.New("shared"), "ns-b")
		assert.Equal(t, []string{"ns-b/shared"}, got)
	})

	t.Run("handler does not create duplicate URs for policies outside route", func(t *testing.T) {
		urMock := &mockURGenerator{}
		engineMock := &mockEngine{
			matchedPolicies: []string{"shared", "ns-a/shared", "ns-b/shared", "ns-a/other"},
		}
		h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, "", nil)
		request := handlers.AdmissionRequest{
			AdmissionRequest: admissionv1.AdmissionRequest{
				UID:       types.UID("req-1"),
				Operation: admissionv1.Create,
				Namespace: "ns-a",
				Name:      "pod-abcde",
				Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
				Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
				Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"pod-abcde","generateName":"pod-","uid":"pod-uid-1","namespace":"ns-a"}}`)},
			},
		}
		resp := h.validate(context.Background(), logr.Discard(), request, []string{"shared"}, "ns-a")
		assert.True(t, resp.Allowed)
		require.Eventually(t, func() bool { return urMock.called.Load() == 1 }, time.Second, 10*time.Millisecond)
		assert.Equal(t, []string{"ns-a/shared"}, urMock.appliedPolicies())
		urMock.mu.Lock()
		ar := urMock.applied[0].Context.AdmissionRequestInfo.AdmissionRequest
		urMock.mu.Unlock()
		require.NotNil(t, ar)
		assert.Equal(t, "pod-abcde", ar.Name)
		assert.Contains(t, string(ar.Object.Raw), "pod-uid-1")
	})

	t.Run("ValidateNamespaced routes and guards", func(t *testing.T) {
		cases := []struct {
			name        string
			requestNS   string
			routeParam  string
			wantAllowed bool
			wantPolicy  []string
		}{
			{
				name:        "matching namespace selects namespaced policy key",
				requestNS:   "ns-a",
				routeParam:  "/shared",
				wantAllowed: true,
				wantPolicy:  []string{"ns-a/shared"},
			},
			{
				name:        "different namespace with identical policy name selects its own key",
				requestNS:   "ns-b",
				routeParam:  "/shared",
				wantAllowed: true,
				wantPolicy:  []string{"ns-b/shared"},
			},
			{
				name:        "empty request namespace skips UR creation",
				requestNS:   "",
				routeParam:  "/shared",
				wantAllowed: true,
				wantPolicy:  nil,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				urMock := &mockURGenerator{}
				engineMock := &mockEngine{
					matchedPolicies: []string{"shared", "ns-a/shared", "ns-b/shared", "ns-a/other"},
				}
				h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, "", nil)
				ctx := context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{
					{Key: "policies", Value: tc.routeParam},
				})
				request := handlers.AdmissionRequest{
					AdmissionRequest: admissionv1.AdmissionRequest{
						UID:       types.UID("req-ns-1"),
						Operation: admissionv1.Create,
						Namespace: tc.requestNS,
						Name:      "pod-abcde",
						Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
						Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
						Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"pod-abcde","generateName":"pod-","uid":"pod-uid-1","namespace":"` + tc.requestNS + `"}}`)},
					},
				}
				resp := h.ValidateNamespaced(ctx, logr.Discard(), request, "", time.Now())
				assert.Equal(t, tc.wantAllowed, resp.Allowed)
				if len(tc.wantPolicy) == 0 {
					time.Sleep(100 * time.Millisecond)
					assert.Equal(t, int32(0), urMock.called.Load(), "empty namespace must not create UpdateRequests")
					return
				}
				require.Eventually(t, func() bool { return urMock.called.Load() == int32(len(tc.wantPolicy)) }, time.Second, 10*time.Millisecond)
				assert.Equal(t, tc.wantPolicy, urMock.appliedPolicies())
			})
		}
	})
}

func TestValidate_PreservesUpdateAndDeleteContext(t *testing.T) {
	tests := []struct {
		name      string
		operation admissionv1.Operation
		objRaw    string
		oldObjRaw string
	}{
		{
			name:      "update preserves old and new object",
			operation: admissionv1.Update,
			objRaw:    `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm-1","uid":"uid-1","namespace":"default","resourceVersion":"10"},"data":{"k":"new"}}`,
			oldObjRaw: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm-1","uid":"uid-1","namespace":"default","resourceVersion":"10"},"data":{"k":"old"}}`,
		},
		{
			name:      "delete preserves old object identity",
			operation: admissionv1.Delete,
			oldObjRaw: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm-1","uid":"uid-1","namespace":"default"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			urMock := &mockURGenerator{}
			engineMock := &mockEngine{matchedPolicies: []string{"test-policy"}}
			h := New(nil, engineMock, nil, &mockReportsConfig{}, urMock, "", nil)
			request := handlers.AdmissionRequest{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID:       types.UID("req-uid"),
					Operation: tt.operation,
					Namespace: "default",
					Name:      "cm-1",
					Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
					Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
					Object:    runtime.RawExtension{Raw: []byte(tt.objRaw)},
					OldObject: runtime.RawExtension{Raw: []byte(tt.oldObjRaw)},
				},
			}
			resp := h.validate(context.Background(), logr.Discard(), request, []string{"test-policy"}, "")
			assert.True(t, resp.Allowed)
			require.Eventually(t, func() bool { return urMock.called.Load() == 1 }, time.Second, 10*time.Millisecond)
			urMock.mu.Lock()
			spec := urMock.applied[0]
			urMock.mu.Unlock()
			assert.Equal(t, kyvernov2.CELMutate, spec.Type)
			assert.Equal(t, tt.operation, spec.Context.AdmissionRequestInfo.Operation)
			assert.Equal(t, tt.objRaw, string(spec.Context.AdmissionRequestInfo.AdmissionRequest.Object.Raw))
			assert.Equal(t, tt.oldObjRaw, string(spec.Context.AdmissionRequestInfo.AdmissionRequest.OldObject.Raw))
		})
	}
}

// Admission-disabled policies are excluded from admission-driven UR creation
// inside the engine's MatchesMutateExisting (see the reconciler/provider tests);
// the handler creates URs for whatever the engine returns.
