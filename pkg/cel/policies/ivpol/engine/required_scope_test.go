package engine

import (
	"context"
	"testing"

	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	iveval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

// hitImageVerifyCache returns a cache hit for every image verification query so
// real compiled ImageValidatingPolicies exercise verifyImageSignatures() and
// ImageVerificationResults.Record() hermetically without registry network calls.
type hitImageVerifyCache struct{}

func (hitImageVerifyCache) Get(string, []policiesv1beta1.Attestor, *policiesv1beta1.Attestation) (bool, map[string][]byte, error) {
	return true, nil, nil
}

func (hitImageVerifyCache) Set(string, []policiesv1beta1.Attestor, *policiesv1beta1.Attestation, map[string][]byte) (bool, error) {
	return true, nil
}

func newRequiredTestSpec(
	actions []admissionregistrationv1.ValidationAction,
	required bool,
	withAttestor bool,
	validations ...admissionregistrationv1.Validation,
) policiesv1beta1.ImageValidatingPolicySpec {
	spec := policiesv1beta1.ImageValidatingPolicySpec{
		ValidationAction: actions,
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
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
			Mode: policieskyvernoio.EvaluationModeKubernetes,
		},
		ValidationConfigurations: policiesv1alpha1.ValidationConfiguration{
			VerifyDigest: ptr.To(false),
			MutateDigest: ptr.To(false),
			Required:     ptr.To(required),
		},
		MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "*"}},
		Validations:          validations,
	}
	if withAttestor {
		spec.Attestors = []policiesv1beta1.Attestor{{
			Name: "testkey",
			Cosign: &policiesv1beta1.Cosign{
				Key: &policiesv1beta1.Key{
					Data: "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE\n-----END PUBLIC KEY-----",
				},
			},
		}}
	}
	return spec
}

func podAdmissionRequest(namespace string) engine.EngineRequest {
	podJSON := `{
		"apiVersion": "v1",
		"kind": "Pod",
		"metadata": {"name": "test-pod", "namespace": "` + namespace + `"},
		"spec": {"containers": [{"name": "app", "image": "ghcr.io/kyverno/test-verify-image:signed"}]}
	}`
	return engine.EngineRequest{
		Request: v1.AdmissionRequest{
			Operation:       v1.Create,
			Namespace:       namespace,
			Name:            "test-pod",
			Kind:            metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			Resource:        metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
			RequestResource: &metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
			Object:          apiruntime.RawExtension{Raw: []byte(podJSON)},
			DryRun:          ptr.To(false),
		},
		Context: libs.NewFakeContextProvider(),
	}
}

func TestHandleValidating_RequiredVerificationScoping(t *testing.T) {
	verifyExpr := admissionregistrationv1.Validation{
		Expression: "images.containers.all(img, verifyImageSignatures(img, [attestors.testkey]) > 0)",
		Message:    "image signature verification failed",
	}
	verifyAndFailLabelExpr := admissionregistrationv1.Validation{
		Expression: "images.containers.all(img, verifyImageSignatures(img, [attestors.testkey]) > 0) && object.metadata.?labels['trusted-release'].orValue('') == 'true'",
		Message:    "missing trusted-release label",
	}
	catchAllTrueExpr := admissionregistrationv1.Validation{
		Expression: "true",
		Message:    "catch-all required check",
	}

	clusterPol := func(name string, spec policiesv1beta1.ImageValidatingPolicySpec) *policiesv1beta1.ImageValidatingPolicy {
		return &policiesv1beta1.ImageValidatingPolicy{
			TypeMeta:   metav1.TypeMeta{Kind: "ImageValidatingPolicy", APIVersion: policiesv1beta1.SchemeGroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       spec,
		}
	}
	namespacedPol := func(name, ns string, spec policiesv1beta1.ImageValidatingPolicySpec) *policiesv1beta1.NamespacedImageValidatingPolicy {
		return &policiesv1beta1.NamespacedImageValidatingPolicy{
			TypeMeta:   metav1.TypeMeta{Kind: "NamespacedImageValidatingPolicy", APIVersion: policiesv1beta1.SchemeGroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       spec,
		}
	}

	tests := []struct {
		name         string
		namespace    string
		policies     []policiesv1beta1.ImageValidatingPolicyLike
		wantStatuses map[string]engineapi.RuleStatus
	}{
		{
			name:      "audit policy does not satisfy deny required policy",
			namespace: "default",
			policies: []policiesv1beta1.ImageValidatingPolicyLike{
				clusterPol("audit-signer", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
					true, true, verifyExpr,
				)),
				clusterPol("require-verified", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
			},
			wantStatuses: map[string]engineapi.RuleStatus{
				"audit-signer":     engineapi.RuleStatusPass,
				"require-verified": engineapi.RuleStatusFail,
			},
		},
		{
			name:      "warn policy does not satisfy deny required policy",
			namespace: "default",
			policies: []policiesv1beta1.ImageValidatingPolicyLike{
				clusterPol("warn-signer", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn},
					true, true, verifyExpr,
				)),
				clusterPol("require-verified", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
			},
			wantStatuses: map[string]engineapi.RuleStatus{
				"warn-signer":      engineapi.RuleStatusPass,
				"require-verified": engineapi.RuleStatusFail,
			},
		},
		{
			name:      "failing deny policy that verified image before failing predicate does not satisfy required policy",
			namespace: "default",
			policies: []policiesv1beta1.ImageValidatingPolicyLike{
				clusterPol("failing-signer", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, true, verifyAndFailLabelExpr,
				)),
				clusterPol("require-verified", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
			},
			wantStatuses: map[string]engineapi.RuleStatus{
				"failing-signer":   engineapi.RuleStatusFail,
				"require-verified": engineapi.RuleStatusFail,
			},
		},
		{
			name:      "passing deny policy satisfies both deny and audit required policies",
			namespace: "default",
			policies: []policiesv1beta1.ImageValidatingPolicyLike{
				clusterPol("deny-signer", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, true, verifyExpr,
				)),
				clusterPol("require-deny", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
				clusterPol("require-audit", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
					true, false, catchAllTrueExpr,
				)),
			},
			wantStatuses: map[string]engineapi.RuleStatus{
				"deny-signer":   engineapi.RuleStatusPass,
				"require-deny":  engineapi.RuleStatusPass,
				"require-audit": engineapi.RuleStatusPass,
			},
		},
		{
			name:      "namespaced policy does not satisfy cluster policy or other namespace policy, but satisfies same namespace",
			namespace: "tenant-a",
			policies: []policiesv1beta1.ImageValidatingPolicyLike{
				namespacedPol("tenant-a-signer", "tenant-a", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, true, verifyExpr,
				)),
				namespacedPol("tenant-a-require", "tenant-a", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
				namespacedPol("tenant-b-require", "tenant-b", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
				clusterPol("cluster-require", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
			},
			wantStatuses: map[string]engineapi.RuleStatus{
				"tenant-a-signer":  engineapi.RuleStatusPass,
				"tenant-a-require": engineapi.RuleStatusPass,
				"tenant-b-require": engineapi.RuleStatusFail,
				"cluster-require":  engineapi.RuleStatusFail,
			},
		},
		{
			name:      "cluster deny policy satisfies namespaced deny required policy",
			namespace: "tenant-a",
			policies: []policiesv1beta1.ImageValidatingPolicyLike{
				clusterPol("cluster-signer", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, true, verifyExpr,
				)),
				namespacedPol("tenant-a-require", "tenant-a", newRequiredTestSpec(
					[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
					true, false, catchAllTrueExpr,
				)),
			},
			wantStatuses: map[string]engineapi.RuleStatus{
				"cluster-signer":   engineapi.RuleStatusPass,
				"tenant-a-require": engineapi.RuleStatusPass,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prov, err := NewProvider(iveval.NewCompiler(nil), tc.policies, nil, engine.ExceptionScopeAll)
			require.NoError(t, err)

			eng := NewEngine(
				prov,
				nsResolver,
				matching.NewMatcher(),
				nil,
				hitImageVerifyCache{},
				config.NewDefaultConfiguration(false),
			).(*engineImpl)
			eng.newImageContext = func() (imagedataloader.ImageContext, error) {
				return fakeImageContext{}, nil
			}

			resp, err := eng.HandleValidating(context.Background(), podAdmissionRequest(tc.namespace), nil)
			require.NoError(t, err)
			require.Len(t, resp.Policies, len(tc.wantStatuses))
			for _, polResp := range resp.Policies {
				want, ok := tc.wantStatuses[polResp.Policy.GetName()]
				require.True(t, ok, "unexpected policy %q in response", polResp.Policy.GetName())
				assert.Equal(t, want, polResp.Result.Status(), "policy %q message=%q", polResp.Policy.GetName(), polResp.Result.Message())
			}
		})
	}
}

func TestHandleValidating_RequiredVerificationScoping_OverlappingAutogenFailureDoesNotSatisfyRequired(t *testing.T) {
	signerSpec := newRequiredTestSpec(
		[]admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		true,
		true,
		admissionregistrationv1.Validation{
			// Passes on the defaults Deployment variant (which sees Deployment) and
			// verifies the image, then fails on the extraction Pod variant (which sees
			// synthesized Pod), leaving the policy's overall status as Fail.
			Expression: "images.containers.all(img, verifyImageSignatures(img, [attestors.testkey]) > 0) && object.kind == 'Deployment'",
			Message:    "expected Deployment",
		},
	)
	signerSpec.AutogenConfiguration = &policiesv1beta1.ImageValidatingPolicyAutogenConfiguration{
		PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
			Controllers: []string{"deployments", "deployments.v1.apps"},
		},
	}

	requireSpec := policiesv1beta1.ImageValidatingPolicySpec{
		ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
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
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
			Mode: policieskyvernoio.EvaluationModeKubernetes,
		},
		ValidationConfigurations: policiesv1alpha1.ValidationConfiguration{
			VerifyDigest: ptr.To(false),
			MutateDigest: ptr.To(false),
			Required:     ptr.To(true),
		},
		MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "*"}},
		Validations:          []admissionregistrationv1.Validation{{Expression: "true"}},
	}

	policies := []policiesv1beta1.ImageValidatingPolicyLike{
		&policiesv1beta1.ImageValidatingPolicy{
			TypeMeta:   metav1.TypeMeta{Kind: "ImageValidatingPolicy", APIVersion: policiesv1beta1.SchemeGroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Name: "overlapping-signer"},
			Spec:       signerSpec,
		},
		&policiesv1beta1.ImageValidatingPolicy{
			TypeMeta:   metav1.TypeMeta{Kind: "ImageValidatingPolicy", APIVersion: policiesv1beta1.SchemeGroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Name: "require-verified"},
			Spec:       requireSpec,
		},
	}

	prov, err := NewProvider(iveval.NewCompiler(nil), policies, nil, engine.ExceptionScopeAll)
	require.NoError(t, err)

	eng := NewEngine(
		prov,
		nsResolver,
		matching.NewMatcher(),
		nil,
		hitImageVerifyCache{},
		config.NewDefaultConfiguration(false),
	).(*engineImpl)
	eng.newImageContext = func() (imagedataloader.ImageContext, error) {
		return fakeImageContext{}, nil
	}

	deploymentJSON := `{
		"apiVersion": "apps/v1",
		"kind": "Deployment",
		"metadata": {"name": "test-deployment", "namespace": "default"},
		"spec": {
			"template": {
				"metadata": {"name": "test-pod"},
				"spec": {"containers": [{"name": "app", "image": "ghcr.io/kyverno/test-verify-image:signed"}]}
			}
		}
	}`
	req := engine.EngineRequest{
		Request: v1.AdmissionRequest{
			Operation:       v1.Create,
			Namespace:       "default",
			Name:            "test-deployment",
			Kind:            metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			Resource:        metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			RequestResource: &metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			Object:          apiruntime.RawExtension{Raw: []byte(deploymentJSON)},
			DryRun:          ptr.To(false),
		},
		Context: libs.NewFakeContextProvider(),
	}

	resp, err := eng.HandleValidating(context.Background(), req, nil)
	require.NoError(t, err)
	require.Len(t, resp.Policies, 2)

	statuses := make(map[string]engineapi.RuleStatus, len(resp.Policies))
	for _, p := range resp.Policies {
		statuses[p.Policy.GetName()] = p.Result.Status()
	}
	assert.Equal(t, engineapi.RuleStatusFail, statuses["overlapping-signer"])
	assert.Equal(t, engineapi.RuleStatusFail, statuses["require-verified"])
}
