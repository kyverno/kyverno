package policystatus

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	auth "github.com/kyverno/kyverno/pkg/auth/checker"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/controllers/webhook"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// emptyMatchResources is a convenience for constructing policy specs with no resource rules.
var emptyMatchResources = &admissionregistrationv1.MatchResources{
	ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{},
}

func TestRetryStatusUpdate_swallowsNotFound(t *testing.T) {
	t.Parallel()
	err := retryStatusUpdate(logr.Discard(), func() error {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "validatingpolicies"}, "missing")
	})
	assert.NoError(t, err)
}

func TestRetryStatusUpdate_conflictsThenSucceeds(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	err := retryStatusUpdate(logr.Discard(), func() error {
		if calls.Add(1) == 1 {
			return apierrors.NewConflict(
				schema.GroupResource{Group: policiesv1beta1.SchemeGroupVersion.Group, Resource: "validatingpolicies"},
				"test",
				errors.New("the object has been modified"),
			)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load(), "RetryOnConflict should rerun the function after Conflict")
}

func TestReconcile_ValidatingPolicy_retriesOnUpdateStatusConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{},
			},
		},
	}

	client := versionedfake.NewSimpleClientset(vpol)

	var statusUpdateCalls atomic.Int32
	client.PrependReactor("update", "validatingpolicies", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		if statusUpdateCalls.Add(1) == 1 {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: policiesv1beta1.SchemeGroupVersion.Group, Resource: "validatingpolicies"},
				vpol.Name,
				errors.New("the object has been modified"),
			)
		}
		return false, nil, nil
	})

	dc := dclient.NewEmptyFakeClient()
	c := controller{
		dclient:          dc,
		client:           client,
		authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
		polStateRecorder: webhook.NewStateRecorder(nil),
	}

	key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
	err := c.reconcile(ctx, logr.Discard(), key, "", "")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, statusUpdateCalls.Load(), int32(2), "first UpdateStatus conflict should be retried")

	updated, err := client.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, updated.Status.ConditionStatus.Conditions)
}

// TestReconcile_SkipsPoliciesOwnedByOtherControllers verifies that reconcile() never writes
// status on a policy whose evaluation mode belongs to another controller, such as Kyverno Authz.
// TestReconcile_AllPolicyTypes covers the Kyverno-owned case for the same kinds.
func TestReconcile_SkipsPoliciesOwnedByOtherControllers(t *testing.T) {
	t.Parallel()

	vpolSpec := policiesv1beta1.ValidatingPolicySpec{
		MatchConstraints:        emptyMatchResources,
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: "Envoy"},
	}
	ivpolSpec := policiesv1beta1.ImageValidatingPolicySpec{
		MatchConstraints:        emptyMatchResources,
		EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: "Envoy"},
	}
	mpolSpec := policiesv1beta1.MutatingPolicySpec{
		MatchConstraints:        emptyMatchResources,
		EvaluationConfiguration: &policiesv1beta1.MutatingPolicyEvaluationConfiguration{Mode: "HTTP"},
	}
	tests := []struct {
		name   string
		key    string
		object runtime.Object
	}{
		{
			name:   "ValidatingPolicy",
			key:    webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "authz", ""),
			object: &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "authz"}, Spec: vpolSpec},
		},
		{
			name:   "NamespacedValidatingPolicy",
			key:    webhook.BuildRecorderKey(webhook.NamespacedValidatingPolicyType, "authz", "test-ns"),
			object: &policiesv1beta1.NamespacedValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "authz", Namespace: "test-ns"}, Spec: vpolSpec},
		},
		{
			name:   "ImageValidatingPolicy",
			key:    webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, "authz", ""),
			object: &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "authz"}, Spec: ivpolSpec},
		},
		{
			name:   "NamespacedImageValidatingPolicy",
			key:    webhook.BuildRecorderKey(webhook.NamespacedImageValidatingPolicyType, "authz", "test-ns"),
			object: &policiesv1beta1.NamespacedImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "authz", Namespace: "test-ns"}, Spec: ivpolSpec},
		},
		{
			name:   "MutatingPolicy",
			key:    webhook.BuildRecorderKey(webhook.MutatingPolicyType, "authz", ""),
			object: &policiesv1beta1.MutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "authz"}, Spec: mpolSpec},
		},
		{
			name:   "NamespacedMutatingPolicy",
			key:    webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, "authz", "test-ns"),
			object: &policiesv1beta1.NamespacedMutatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "authz", Namespace: "test-ns"}, Spec: mpolSpec},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := versionedfake.NewSimpleClientset(tt.object)
			var statusUpdateCalls atomic.Int32
			client.PrependReactor("update", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetSubresource() == "status" {
					statusUpdateCalls.Add(1)
				}
				return false, nil, nil
			})

			dc := dclient.NewEmptyFakeClient()
			c := controller{
				dclient:          dc,
				client:           client,
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
				polStateRecorder: webhook.NewStateRecorder(nil),
			}

			require.NoError(t, c.reconcile(context.Background(), logr.Discard(), tt.key, "", ""))
			assert.Equal(t, int32(0), statusUpdateCalls.Load())
		})
	}
}

// TestReconcile_AllPolicyTypes verifies that reconcile() correctly routes each
// policy type to its update function, writes a non-empty status, and that
// BuildRecorderKey produces a routable key for every type. A missing case in
// the reconcile switch or in BuildRecorderKey would leave status empty.
func TestReconcile_AllPolicyTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		key           string
		objects       []runtime.Object
		setupRecorder func(webhook.StateRecorder)
		checkFunc     func(t *testing.T, client *versionedfake.Clientset)
	}{
		{
			name: "ValidatingPolicy",
			key:  webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "test-vpol", ""),
			objects: []runtime.Object{
				&policiesv1beta1.ValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
					Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().ValidatingPolicies().Get(context.Background(), "test-vpol", metav1.GetOptions{})
				require.NoError(t, err)
				assert.NotEmpty(t, pol.Status.ConditionStatus.Conditions, "ValidatingPolicy status should have conditions")
			},
		},
		{
			name: "NamespacedValidatingPolicy",
			key:  webhook.BuildRecorderKey(webhook.NamespacedValidatingPolicyType, "test-nvpol", "test-ns"),
			objects: []runtime.Object{
				&policiesv1beta1.NamespacedValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-nvpol", Namespace: "test-ns"},
					Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().NamespacedValidatingPolicies("test-ns").Get(context.Background(), "test-nvpol", metav1.GetOptions{})
				require.NoError(t, err)
				assert.NotEmpty(t, pol.Status.ConditionStatus.Conditions, "NamespacedValidatingPolicy status should have conditions")
			},
		},
		{
			name: "ImageValidatingPolicy",
			key:  webhook.BuildRecorderKey(webhook.ImageValidatingPolicyType, "test-ivpol", ""),
			objects: []runtime.Object{
				&policiesv1beta1.ImageValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol"},
					Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().ImageValidatingPolicies().Get(context.Background(), "test-ivpol", metav1.GetOptions{})
				require.NoError(t, err)
				assert.NotEmpty(t, pol.Status.ConditionStatus.Conditions, "ImageValidatingPolicy status should have conditions")
			},
		},
		{
			name: "NamespacedImageValidatingPolicy",
			key:  webhook.BuildRecorderKey(webhook.NamespacedImageValidatingPolicyType, "test-nivpol", "test-ns"),
			objects: []runtime.Object{
				&policiesv1beta1.NamespacedImageValidatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-nivpol", Namespace: "test-ns"},
					Spec:       policiesv1beta1.ImageValidatingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().NamespacedImageValidatingPolicies("test-ns").Get(context.Background(), "test-nivpol", metav1.GetOptions{})
				require.NoError(t, err)
				assert.NotEmpty(t, pol.Status.ConditionStatus.Conditions, "NamespacedImageValidatingPolicy status should have conditions")
			},
		},
		{
			name: "MutatingPolicy",
			key:  webhook.BuildRecorderKey(webhook.MutatingPolicyType, "test-mpol", ""),
			objects: []runtime.Object{
				&policiesv1beta1.MutatingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-mpol"},
					Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().MutatingPolicies().Get(context.Background(), "test-mpol", metav1.GetOptions{})
				require.NoError(t, err)
				assert.NotEmpty(t, pol.Status.ConditionStatus.Conditions, "MutatingPolicy status should have conditions")
			},
		},
		{
			name: "NamespacedMutatingPolicy",
			key:  webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, "test-nmpol", "test-ns"),
			objects: []runtime.Object{
				&policiesv1beta1.NamespacedMutatingPolicy{
					TypeMeta:   metav1.TypeMeta{Kind: "NamespacedMutatingPolicy", APIVersion: "policies.kyverno.io/v1beta1"},
					ObjectMeta: metav1.ObjectMeta{Name: "test-nmpol", Namespace: "test-ns"},
					Spec:       policiesv1beta1.MutatingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			setupRecorder: func(r webhook.StateRecorder) {
				r.Record(webhook.BuildRecorderKey(webhook.NamespacedMutatingPolicyType, "test-nmpol", "test-ns"))
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().NamespacedMutatingPolicies("test-ns").Get(context.Background(), "test-nmpol", metav1.GetOptions{})
				require.NoError(t, err)
				var webhookCond *metav1.Condition
				for i := range pol.Status.ConditionStatus.Conditions {
					if pol.Status.ConditionStatus.Conditions[i].Type == string(policiesv1beta1.PolicyConditionTypeWebhookConfigured) {
						c := pol.Status.ConditionStatus.Conditions[i]
						webhookCond = &c
						break
					}
				}
				require.NotNil(t, webhookCond, "NamespacedMutatingPolicy WebhookConfigured condition should be set by the NMP branch in reconcileConditions")
				assert.Equal(t, metav1.ConditionTrue, webhookCond.Status, "WebhookConfigured should be True after recording the key")
			},
		},
		{
			name: "GeneratingPolicy",
			key:  webhook.BuildRecorderKey(webhook.GeneratingPolicyType, "test-gpol", ""),
			objects: []runtime.Object{
				&policiesv1beta1.GeneratingPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "test-gpol"},
					Spec:       policiesv1beta1.GeneratingPolicySpec{MatchConstraints: emptyMatchResources},
				},
			},
			checkFunc: func(t *testing.T, client *versionedfake.Clientset) {
				t.Helper()
				pol, err := client.PoliciesV1beta1().GeneratingPolicies().Get(context.Background(), "test-gpol", metav1.GetOptions{})
				require.NoError(t, err)
				assert.NotEmpty(t, pol.Status.ConditionStatus.Conditions, "GeneratingPolicy status should have conditions")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			client := versionedfake.NewSimpleClientset(tt.objects...)
			dc := dclient.NewEmptyFakeClient()
			recorder := webhook.NewStateRecorder(nil)
			if tt.setupRecorder != nil {
				tt.setupRecorder(recorder)
			}
			c := controller{
				dclient:          dc,
				client:           client,
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
				polStateRecorder: recorder,
			}

			err := c.reconcile(ctx, logr.Discard(), tt.key, "", "")
			require.NoError(t, err)
			tt.checkFunc(t, client)
		})
	}
}

// TestReconcileBeta1Conditions_WebhookConfiguredHealedWhenVAPGenerated verifies
// that once a ValidatingAdmissionPolicy has been generated for a ValidatingPolicy
// (status.generated=true), the WebhookConfigured condition is explicitly marked
// satisfied rather than evaluated against Kyverno's own webhook state. Admission
// for such a policy is enforced by the generated VAP, and the policy is
// deliberately excluded from Kyverno's webhook rules, so its state-recorder entry
// is stale (or, as reproduced here, left over as "false" from a prior Reset).
// Explicitly setting the condition - rather than merely skipping the check - also
// heals a policy whose status already carries a stale WebhookConfigured=False
// condition from before the VAP was generated, since nothing else in the write
// path ever clears it.
func TestReconcileBeta1Conditions_WebhookConfiguredHealedWhenVAPGenerated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "test-vpol", "")
	rec := webhook.NewStateRecorder(nil)
	// simulate a stale "not ready" entry left behind by a Reset() that occurred
	// while the policy still had a webhook rule, before the VAP was generated.
	rec.Record(key)
	rec.Reset()

	c := controller{
		dclient:          dclient.NewEmptyFakeClient(),
		client:           versionedfake.NewSimpleClientset(),
		polStateRecorder: rec,
	}

	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: emptyMatchResources},
		Status: policiesv1beta1.ValidatingPolicyStatus{
			Generated: true,
			ConditionStatus: policiesv1beta1.ConditionStatus{
				// a condition already persisted as False from before the VAP was
				// generated - this must be healed, not left stale.
				Conditions: []metav1.Condition{
					{
						Type:               string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
						Status:             metav1.ConditionFalse,
						Reason:             "Failed",
						Message:            "Policy is not configured in the webhook.",
						LastTransitionTime: metav1.Now(),
					},
				},
			},
		},
	}

	status := c.reconcileBeta1Conditions(ctx, engineapi.NewValidatingPolicy(vpol))

	cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond, "WebhookConfigured condition should be set for a VAP-generated policy")
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "a stale False WebhookConfigured condition must be healed to True once the VAP is generated")
}

// boolPtr is a small helper for setting optional *bool spec fields.
func boolPtr(b bool) *bool { return &b }

// findCondition returns the condition of the given type, or nil.
func findCondition(conds []metav1.Condition, condType policiesv1beta1.PolicyConditionType) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == string(condType) {
			return &conds[i]
		}
	}
	return nil
}

// TestReconcileBeta1Conditions_RBACGatedOnBackground verifies that the
// RBACPermissionsGranted condition (which reflects the reports controller's
// ability to get/list/watch the matched resources for background scanning) is
// only evaluated when background scanning is enabled. When background is
// disabled the permission check must be skipped so an admission-only policy is
// not marked not-ready for lacking reporting permissions.
//
// The controller is built with a non-empty reports service account and a
// SubjectAccessReview reactor that denies every access review, so the RBAC
// check — when it runs — always fails.
func TestReconcileBeta1Conditions_RBACGatedOnBackground(t *testing.T) {
	t.Parallel()

	secretsRule := []admissionregistrationv1.NamedRuleWithOperations{
		{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{""},
					APIVersions: []string{"v1"},
					Resources:   []string{"secrets"},
				},
			},
		},
	}

	tests := []struct {
		name          string
		spec          policiesv1beta1.ValidatingPolicySpec
		wantRBAC      metav1.ConditionStatus
		wantMsgSubstr string
	}{
		{
			name: "background enabled with rules: permission check runs and fails",
			spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: secretsRule},
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(true)},
				},
			},
			wantRBAC:      metav1.ConditionFalse,
			wantMsgSubstr: "missing permissions",
		},
		{
			name: "background disabled with rules: permission check skipped",
			spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: secretsRule},
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			wantRBAC:      metav1.ConditionTrue,
			wantMsgSubstr: "Background scanning disabled",
		},
		{
			name: "background unset defaults to enabled: permission check runs and fails",
			spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: secretsRule},
			},
			wantRBAC:      metav1.ConditionFalse,
			wantMsgSubstr: "missing permissions",
		},
		{
			name: "background disabled with no rules: permission check skipped",
			spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			wantRBAC:      metav1.ConditionTrue,
			wantMsgSubstr: "Background scanning disabled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			dc := dclient.NewEmptyFakeClient()
			// Deny every SubjectAccessReview so the RBAC check fails whenever it runs.
			kube := dc.GetKubeClient().(*kubefake.Clientset)
			kube.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, &authorizationv1.SubjectAccessReview{
					Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false, Reason: "denied by test"},
				}, nil
			})

			c := controller{
				dclient: dc,
				client:  versionedfake.NewSimpleClientset(),
				// Non-empty user so the SubjectChecker actually issues reviews
				// (an empty user short-circuits with ErrNoServiceAccount).
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "system:serviceaccount:kyverno:reports-controller", nil),
				polStateRecorder: webhook.NewStateRecorder(nil),
			}

			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
				Spec:       tt.spec,
			}

			status := c.reconcileBeta1Conditions(ctx, engineapi.NewValidatingPolicy(vpol))

			cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted)
			require.NotNil(t, cond, "RBACPermissionsGranted condition should always be set")
			assert.Equal(t, tt.wantRBAC, cond.Status, "RBACPermissionsGranted status")
			assert.Contains(t, cond.Message, tt.wantMsgSubstr, "RBACPermissionsGranted message")
		})
	}
}

// TestReconcileBeta1Conditions_RBACChecksAutogenTargets verifies that the
// RBACPermissionsGranted condition also covers autogen'd custom-CRD extraction
// targets (Status.Autogen.Configs), not just the policy's own matchConstraints.
// Before this, a policy autogen'd for e.g. Argo Rollout could show
// RBACPermissionsGranted: True purely because its own matchConstraints target
// "pods" (always readable), while the reports controller silently fails to
// watch "rollouts" with a Forbidden error - this test pins the fix.
func TestReconcileBeta1Conditions_RBACChecksAutogenTargets(t *testing.T) {
	t.Parallel()

	podsRule := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
					},
				},
			},
		},
	}
	autogenForRollout := &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
		PodControllers: &policiesv1beta1.PodControllersGenerationConfiguration{
			Controllers: []string{"rollouts.v1alpha1.argoproj.io"},
		},
	}

	tests := []struct {
		name         string
		allowRollout bool
		wantRBAC     metav1.ConditionStatus
	}{
		{
			name:         "RBAC missing for the autogen'd custom CRD target: not ready",
			allowRollout: false,
			wantRBAC:     metav1.ConditionFalse,
		},
		{
			name:         "RBAC granted for the autogen'd custom CRD target: ready",
			allowRollout: true,
			wantRBAC:     metav1.ConditionTrue,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			dc := dclient.NewEmptyFakeClient()
			// Allow "pods" (the policy's own matchConstraints) always; gate
			// "rollouts" (the autogen'd extraction target) on tt.allowRollout.
			kube := dc.GetKubeClient().(*kubefake.Clientset)
			kube.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				attrs := sar.Spec.ResourceAttributes
				allowed := attrs.Resource == "pods" || (attrs.Resource == "rollouts" && tt.allowRollout)
				return true, &authorizationv1.SubjectAccessReview{
					Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed, Reason: "test"},
				}, nil
			})

			c := controller{
				dclient:          dc,
				client:           versionedfake.NewSimpleClientset(),
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "system:serviceaccount:kyverno:reports-controller", nil),
				polStateRecorder: webhook.NewStateRecorder(nil),
			}

			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "test-vpol-autogen-crd"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints:     podsRule,
					AutogenConfiguration: autogenForRollout,
					Validations: []admissionregistrationv1.Validation{
						{Expression: "true"},
					},
				},
			}

			status := c.reconcileBeta1Conditions(ctx, engineapi.NewValidatingPolicy(vpol))

			cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted)
			require.NotNil(t, cond, "RBACPermissionsGranted condition should always be set")
			assert.Equal(t, tt.wantRBAC, cond.Status, "RBACPermissionsGranted status")
			if tt.wantRBAC == metav1.ConditionFalse {
				assert.Contains(t, cond.Message, "missing permissions", "RBACPermissionsGranted message")
				assert.Contains(t, cond.Message, "extraResources", "RBACPermissionsGranted message should point at the RBAC grant mechanism")
			}
		})
	}
}

// TestReconcileConditions_GeneratingPolicy_ReportsRBACCheckSkipped verifies that GeneratingPolicy
// and NamespacedGeneratingPolicy do not require reports-controller RBAC permissions on matched
// trigger resources (e.g. sensitive kinds like Secrets). Because the reports-controller does not
// scan GeneratingPolicy trigger resources, the reports-controller RBAC check is not required and
// is reported as satisfied, preventing policies from getting stuck not-ready (#18351).
// It also verifies that when admission is disabled, WebhookConfigured does not gate policy readiness,
// and any previously persisted WebhookConfigured condition is cleared.
func TestReconcileConditions_GeneratingPolicy_ReportsRBACCheckSkipped(t *testing.T) {
	t.Parallel()

	secretsRule := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"secrets"},
					},
				},
			},
		},
	}

	staleWebhookCond := metav1.Condition{
		Type:               string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
		Status:             metav1.ConditionFalse,
		Reason:             "Failed",
		Message:            "Policy is not configured in the webhook.",
		LastTransitionTime: metav1.Now(),
	}

	tests := []struct {
		name               string
		policy             engineapi.GenericPolicy
		expectWebhookFalse bool
	}{
		{
			name: "GeneratingPolicy with secrets trigger and admission enabled",
			policy: engineapi.NewGeneratingPolicy(&policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "secret-gpol"},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: secretsRule,
				},
			}),
			expectWebhookFalse: true,
		},
		{
			name: "NamespacedGeneratingPolicy with secrets trigger and admission enabled",
			policy: engineapi.NewNamespacedGeneratingPolicy(&policiesv1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "secret-ngpol", Namespace: "test-ns"},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: secretsRule,
				},
			}),
			expectWebhookFalse: true,
		},
		{
			name: "GeneratingPolicy with admission disabled is not gated on webhook configured",
			policy: engineapi.NewGeneratingPolicy(&policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "generate-existing-gpol"},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: secretsRule,
					EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
						Admission: &policiesv1beta1.AdmissionConfiguration{
							Enabled: boolPtr(false),
						},
					},
				},
			}),
			expectWebhookFalse: false,
		},
		{
			name: "NamespacedGeneratingPolicy with admission disabled is not gated on webhook configured",
			policy: engineapi.NewNamespacedGeneratingPolicy(&policiesv1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "generate-existing-ngpol", Namespace: "test-ns"},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: secretsRule,
					EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
						Admission: &policiesv1beta1.AdmissionConfiguration{
							Enabled: boolPtr(false),
						},
					},
				},
			}),
			expectWebhookFalse: false,
		},
		{
			name: "GeneratingPolicy transitioning to admission disabled clears stale WebhookConfigured condition",
			policy: engineapi.NewGeneratingPolicy(&policiesv1beta1.GeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "stale-gpol"},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: secretsRule,
					EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
						Admission: &policiesv1beta1.AdmissionConfiguration{
							Enabled: boolPtr(false),
						},
					},
				},
				Status: policiesv1beta1.GeneratingPolicyStatus{
					ConditionStatus: policiesv1beta1.ConditionStatus{
						Conditions: []metav1.Condition{staleWebhookCond},
					},
				},
			}),
			expectWebhookFalse: false,
		},
		{
			name: "NamespacedGeneratingPolicy transitioning to admission disabled clears stale WebhookConfigured condition",
			policy: engineapi.NewNamespacedGeneratingPolicy(&policiesv1beta1.NamespacedGeneratingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "stale-ngpol", Namespace: "test-ns"},
				Spec: policiesv1beta1.GeneratingPolicySpec{
					MatchConstraints: secretsRule,
					EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
						Admission: &policiesv1beta1.AdmissionConfiguration{
							Enabled: boolPtr(false),
						},
					},
				},
				Status: policiesv1beta1.GeneratingPolicyStatus{
					ConditionStatus: policiesv1beta1.ConditionStatus{
						Conditions: []metav1.Condition{staleWebhookCond},
					},
				},
			}),
			expectWebhookFalse: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			dc := dclient.NewEmptyFakeClient()
			// Deny every SubjectAccessReview so any reports SA RBAC check would fail if run.
			kube := dc.GetKubeClient().(*kubefake.Clientset)
			kube.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				return true, &authorizationv1.SubjectAccessReview{
					Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false, Reason: "denied by test"},
				}, nil
			})

			key := webhook.BuildRecorderKey(tt.policy.GetKind(), tt.policy.GetName(), tt.policy.GetNamespace())
			rec := webhook.NewStateRecorder(nil)
			// Simulate a recorded webhook failure by recording and resetting the key.
			rec.Record(key)
			rec.Reset()

			c := controller{
				dclient:          dc,
				client:           versionedfake.NewSimpleClientset(),
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "system:serviceaccount:kyverno:reports-controller", nil),
				polStateRecorder: rec,
			}

			status := c.reconcileConditions(ctx, tt.policy)

			cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted)
			require.NotNil(t, cond, "RBACPermissionsGranted condition should always be set")
			assert.Equal(t, metav1.ConditionTrue, cond.Status, "RBACPermissionsGranted should be True for GeneratingPolicy")
			assert.Equal(t, "The reports-controller does not scan GeneratingPolicy trigger resources, so it does not need read access to them.", cond.Message)

			webhookCond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
			if tt.expectWebhookFalse {
				require.NotNil(t, webhookCond, "WebhookConfigured condition should be set when admission is enabled")
				assert.Equal(t, metav1.ConditionFalse, webhookCond.Status, "WebhookConfigured condition should be False when webhook configuration fails")
			} else {
				assert.Nil(t, webhookCond, "WebhookConfigured condition should not be set or retained when admission is disabled")
			}
		})
	}
}

// TestReconcile_GeneratingPolicy_AdmissionDisabled_TransitionClearsStaleWebhookConditionAndMarksReady verifies
// that when an existing GeneratingPolicy or NamespacedGeneratingPolicy transitions from admission-enabled
// (with a persisted WebhookConfigured=False condition) to admission-disabled, reconcile clears the stale
// condition and marks the policy ready (#18351, #18662).
func TestReconcile_GeneratingPolicy_AdmissionDisabled_TransitionClearsStaleWebhookConditionAndMarksReady(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	staleWebhookCond := metav1.Condition{
		Type:               string(policiesv1beta1.PolicyConditionTypeWebhookConfigured),
		Status:             metav1.ConditionFalse,
		Reason:             "Failed",
		Message:            "Policy is not configured in the webhook.",
		LastTransitionTime: metav1.Now(),
	}

	gpol := &policiesv1beta1.GeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gpol-transition"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: emptyMatchResources,
			EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				Admission: &policiesv1beta1.AdmissionConfiguration{
					Enabled: boolPtr(false),
				},
			},
		},
		Status: policiesv1beta1.GeneratingPolicyStatus{
			ConditionStatus: policiesv1beta1.ConditionStatus{
				Ready:      boolPtr(false),
				Conditions: []metav1.Condition{staleWebhookCond},
			},
		},
	}

	ngpol := &policiesv1beta1.NamespacedGeneratingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ngpol-transition", Namespace: "test-ns"},
		Spec: policiesv1beta1.GeneratingPolicySpec{
			MatchConstraints: emptyMatchResources,
			EvaluationConfiguration: &policiesv1beta1.GeneratingPolicyEvaluationConfiguration{
				Admission: &policiesv1beta1.AdmissionConfiguration{
					Enabled: boolPtr(false),
				},
			},
		},
		Status: policiesv1beta1.GeneratingPolicyStatus{
			ConditionStatus: policiesv1beta1.ConditionStatus{
				Ready:      boolPtr(false),
				Conditions: []metav1.Condition{staleWebhookCond},
			},
		},
	}

	gpolKey := webhook.BuildRecorderKey(webhook.GeneratingPolicyType, gpol.Name, "")
	ngpolKey := webhook.BuildRecorderKey(webhook.NamespacedGeneratingPolicyType, ngpol.Name, ngpol.Namespace)

	rec := webhook.NewStateRecorder(nil)
	rec.Record(gpolKey)
	rec.Record(ngpolKey)
	rec.Reset()

	client := versionedfake.NewSimpleClientset(gpol, ngpol)
	dc := dclient.NewEmptyFakeClient()
	c := controller{
		dclient:          dc,
		client:           client,
		authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
		polStateRecorder: rec,
	}

	err := c.reconcile(ctx, logr.Discard(), gpolKey, "", "")
	require.NoError(t, err)

	updatedGpol, err := client.PoliciesV1beta1().GeneratingPolicies().Get(ctx, gpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updatedGpol.Status.ConditionStatus.IsReady(), "GeneratingPolicy should be ready when admission is disabled")
	assert.Nil(t, findCondition(updatedGpol.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured), "stale WebhookConfigured condition should be removed from GeneratingPolicy")
	gpolRbac := findCondition(updatedGpol.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted)
	require.NotNil(t, gpolRbac)
	assert.Equal(t, metav1.ConditionTrue, gpolRbac.Status)
	assert.Equal(t, "The reports-controller does not scan GeneratingPolicy trigger resources, so it does not need read access to them.", gpolRbac.Message)

	err = c.reconcile(ctx, logr.Discard(), ngpolKey, "", "")
	require.NoError(t, err)

	updatedNgpol, err := client.PoliciesV1beta1().NamespacedGeneratingPolicies(ngpol.Namespace).Get(ctx, ngpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updatedNgpol.Status.ConditionStatus.IsReady(), "NamespacedGeneratingPolicy should be ready when admission is disabled")
	assert.Nil(t, findCondition(updatedNgpol.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured), "stale WebhookConfigured condition should be removed from NamespacedGeneratingPolicy")
	ngpolRbac := findCondition(updatedNgpol.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeRBACPermissionsGranted)
	require.NotNil(t, ngpolRbac)
	assert.Equal(t, metav1.ConditionTrue, ngpolRbac.Status)
	assert.Equal(t, "The reports-controller does not scan GeneratingPolicy trigger resources, so it does not need read access to them.", ngpolRbac.Message)
}
