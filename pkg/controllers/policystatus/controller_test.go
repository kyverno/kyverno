package policystatus

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/admissionpolicy"
	auth "github.com/kyverno/kyverno/pkg/auth/checker"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformers "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	policiesv1beta1listers "github.com/kyverno/kyverno/pkg/client/listers/policies.kyverno.io/v1beta1"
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
	kubeinformers "k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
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

	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vapIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "vpol-test-vpol",
			Generation: 1,
		},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
			ObservedGeneration: 1,
		},
	}))
	vapBindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vapBindingIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vpol-test-vpol-binding",
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: "vpol-test-vpol",
		},
	}))

	c := controller{
		dclient:          dclient.NewEmptyFakeClient(),
		client:           versionedfake.NewSimpleClientset(),
		polStateRecorder: rec,
		vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
		vapbindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(vapBindingIndexer),
	}

	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-vpol"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: emptyMatchResources,
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{
					Enabled: boolPtr(true),
				},
			},
		},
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

	status, err := c.reconcileBeta1Conditions(ctx, engineapi.NewValidatingPolicy(vpol))
	require.NoError(t, err)

	cond := findCondition(status.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond, "WebhookConfigured condition should be set for a VAP-generated policy")
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "a stale False WebhookConfigured condition must be healed to True once the VAP is generated and observed")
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

			status, err := c.reconcileBeta1Conditions(ctx, engineapi.NewValidatingPolicy(vpol))
			require.NoError(t, err)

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

			status, err := c.reconcileBeta1Conditions(ctx, engineapi.NewValidatingPolicy(vpol))
			require.NoError(t, err)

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

func vapGenAutogenConfig() *policiesv1beta1.ValidatingPolicyAutogenConfiguration {
	return &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
		ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{
			Enabled: boolPtr(true),
		},
	}
}

func TestReconcile_ValidatingPolicy_VAPReadinessAndTypeChecking(t *testing.T) {
	t.Parallel()

	newGeneratedVPol := func() *policiesv1beta1.ValidatingPolicy {
		return &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "require-labels",
				UID:        "vpol-uid-1",
				Generation: 1,
			},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints:     emptyMatchResources,
				AutogenConfiguration: vapGenAutogenConfig(),
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{
				Generated: true,
			},
		}
	}

	validBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "vpol-require-labels-binding",
			Annotations: map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "policies.kyverno.io/v1beta1",
				Kind:       "ValidatingPolicy",
				Name:       "require-labels",
				UID:        "vpol-uid-1",
			}},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: "vpol-require-labels",
		},
	}

	tests := []struct {
		name           string
		vap            *admissionregistrationv1.ValidatingAdmissionPolicy
		binding        *admissionregistrationv1.ValidatingAdmissionPolicyBinding
		wantReady      bool
		wantCondStatus metav1.ConditionStatus
		wantCondSubstr string
		wantStatusMsg  string
	}{
		{
			name:           "generated=true but VAP does not exist yet",
			vap:            nil,
			binding:        validBinding,
			wantReady:      false,
			wantCondStatus: metav1.ConditionFalse,
			wantCondSubstr: `Generated ValidatingAdmissionPolicy "vpol-require-labels" is not yet available.`,
		},
		{
			name: "generated=true and VAP observed, but binding is missing",
			vap: &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "vpol-require-labels",
					Generation:      1,
					Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
					OwnerReferences: validBinding.OwnerReferences,
				},
				Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
			},
			binding:        nil,
			wantReady:      false,
			wantCondStatus: metav1.ConditionFalse,
			wantCondSubstr: `Generated ValidatingAdmissionPolicyBinding "vpol-require-labels-binding" is not yet available.`,
		},
		{
			name: "generated=true and VAP+binding exist, but API server has not observed VAP yet",
			vap: &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "vpol-require-labels",
					Generation:      1,
					Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
					OwnerReferences: validBinding.OwnerReferences,
				},
				Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 0},
			},
			binding:        validBinding,
			wantReady:      false,
			wantCondStatus: metav1.ConditionFalse,
			wantCondSubstr: "observedGeneration=0, generation=1",
		},
		{
			name: "generated=true and VAP updated, observedGeneration lags behind generation",
			vap: &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "vpol-require-labels",
					Generation:      2,
					Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
					OwnerReferences: validBinding.OwnerReferences,
				},
				Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
			},
			binding:        validBinding,
			wantReady:      false,
			wantCondStatus: metav1.ConditionFalse,
			wantCondSubstr: "observedGeneration=1, generation=2",
		},
		{
			name: "generated=true and VAP+binding observed with no typeChecking warnings",
			vap: &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "vpol-require-labels",
					Generation:      2,
					Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
					OwnerReferences: validBinding.OwnerReferences,
				},
				Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 2},
			},
			binding:        validBinding,
			wantReady:      true,
			wantCondStatus: metav1.ConditionTrue,
			wantCondSubstr: "Admission is enforced by the generated ValidatingAdmissionPolicy.",
			wantStatusMsg:  "",
		},
		{
			name: "generated=true and VAP+binding observed with typeChecking warnings",
			vap: &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "vpol-require-labels",
					Generation:      2,
					Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
					OwnerReferences: validBinding.OwnerReferences,
				},
				Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
					ObservedGeneration: 2,
					TypeChecking: &admissionregistrationv1.TypeChecking{
						ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
							{
								FieldRef: "spec.validations[0].expression",
								Warning:  "apps/v1, Kind=Deployment: undefined field 'nonexistent'\n",
							},
						},
					},
				},
			},
			binding:        validBinding,
			wantReady:      true,
			wantCondStatus: metav1.ConditionTrue,
			wantCondSubstr: "Type-checking warnings: spec.validations[0].expression: apps/v1, Kind=Deployment: undefined field 'nonexistent'",
			wantStatusMsg:  "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: apps/v1, Kind=Deployment: undefined field 'nonexistent'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			vpol := newGeneratedVPol()
			kyvernoClient := versionedfake.NewSimpleClientset(vpol)
			vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if tt.vap != nil {
				require.NoError(t, vapIndexer.Add(tt.vap.DeepCopy()))
			}
			bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if tt.binding != nil {
				require.NoError(t, bindingIndexer.Add(tt.binding.DeepCopy()))
			}

			dc := dclient.NewEmptyFakeClient()
			c := controller{
				dclient:          dc,
				client:           kyvernoClient,
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
				polStateRecorder: webhook.NewStateRecorder(nil),
				vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
				vapbindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer),
			}

			key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
			require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

			updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantReady, updated.Status.ConditionStatus.IsReady())
			assert.Equal(t, tt.wantStatusMsg, updated.Status.ConditionStatus.Message)

			cond := findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantCondStatus, cond.Status)
			assert.Contains(t, cond.Message, tt.wantCondSubstr)
		})
	}
}

func TestReconcile_ValidatingPolicy_AutogenVAPReadiness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "require-labels",
			UID:        "vpol-autogen-uid",
			Generation: 2,
		},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}},
			},
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{Enabled: boolPtr(true)},
				PodControllers:            &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{"deployments"}},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: "true"}},
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
				Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
			},
		},
		Status: policiesv1beta1.ValidatingPolicyStatus{Generated: true},
	}

	canGen, _, autogenConfigs, _, err := admissionpolicy.CanGenerateVAP(vpol, nil)
	require.NoError(t, err)
	require.True(t, canGen)
	activeKeys := admissionpolicy.ActiveAutogenVAPConfigKeys(autogenConfigs)
	require.Len(t, activeKeys, 1)
	autogenVAPName := admissionpolicy.GeneratedAutogenValidatingAdmissionPolicyName(vpol.Name, activeKeys[0])
	autogenBindingName := autogenVAPName + "-binding"

	ownerRefs := []metav1.OwnerReference{{
		APIVersion: "policies.kyverno.io/v1beta1",
		Kind:       "ValidatingPolicy",
		Name:       vpol.Name,
		UID:        vpol.UID,
	}}
	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vapIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-require-labels",
			Generation:      1,
			Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "2"},
			OwnerReferences: ownerRefs,
		},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
	}))
	require.NoError(t, bindingIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-require-labels-binding",
			Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "2"},
			OwnerReferences: ownerRefs,
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "vpol-require-labels"},
	}))

	dc := dclient.NewEmptyFakeClient()
	kyvernoClient := versionedfake.NewSimpleClientset(vpol)
	c := controller{
		dclient:          dc,
		client:           kyvernoClient,
		authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
		polStateRecorder: webhook.NewStateRecorder(nil),
		vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
		vapbindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer),
	}
	key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
	reconcileAndGet := func() *policiesv1beta1.ValidatingPolicy {
		t.Helper()
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))
		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return updated
	}

	// Base VAP is observed, but autogen VAP is missing -> not ready.
	updated := reconcileAndGet()
	assert.False(t, updated.Status.ConditionStatus.IsReady())
	cond := findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, autogenVAPName)
	assert.Contains(t, cond.Message, "not yet available")

	// Observed current-generation autogen VAP without its binding -> not ready.
	observedNoBinding := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            autogenVAPName,
			Generation:      2,
			Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "2"},
			OwnerReferences: ownerRefs,
		},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 2},
	}
	require.NoError(t, vapIndexer.Add(observedNoBinding))
	updated = reconcileAndGet()
	assert.False(t, updated.Status.ConditionStatus.IsReady())
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, autogenBindingName)
	assert.Contains(t, cond.Message, "not yet available")

	// Adding the autogen binding recovers readiness.
	require.NoError(t, bindingIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            autogenBindingName,
			Annotations:     map[string]string{admissionpolicy.AnnotationPolicyGeneration: "2"},
			OwnerReferences: ownerRefs,
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: autogenVAPName},
	}))
	updated = reconcileAndGet()
	assert.True(t, updated.Status.ConditionStatus.IsReady())

	// Autogen VAP is not yet observed at its generation -> not ready.
	autogenVAP := observedNoBinding.DeepCopy()
	autogenVAP.Status.ObservedGeneration = 1
	require.NoError(t, vapIndexer.Update(autogenVAP))
	updated = reconcileAndGet()
	assert.False(t, updated.Status.ConditionStatus.IsReady())
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, "not yet been observed")

	// Autogen VAP observed, but policy-generation annotation is outdated -> not ready.
	staleAutogen := autogenVAP.DeepCopy()
	staleAutogen.Annotations[admissionpolicy.AnnotationPolicyGeneration] = "1"
	staleAutogen.Status.ObservedGeneration = 2
	require.NoError(t, vapIndexer.Update(staleAutogen))
	updated = reconcileAndGet()
	assert.False(t, updated.Status.ConditionStatus.IsReady())
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, "outdated for policy generation 2")

	// Autogen VAP observed at current policy generation -> ready with standard message.
	readyAutogen := autogenVAP.DeepCopy()
	readyAutogen.Status.ObservedGeneration = 2
	require.NoError(t, vapIndexer.Update(readyAutogen))
	updated = reconcileAndGet()
	assert.True(t, updated.Status.ConditionStatus.IsReady())
	assert.Empty(t, updated.Status.ConditionStatus.Message)
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, admissionpolicy.VAPEnforcedMessage, cond.Message)

	// Autogen-only type-checking warning surfaces in both condition and status messages, then clears.
	warnAutogen := readyAutogen.DeepCopy()
	warnAutogen.Status.TypeChecking = &admissionregistrationv1.TypeChecking{
		ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
			{FieldRef: "spec.validations[0].expression", Warning: "apps/v1, Kind=Deployment: autogen warning"},
		},
	}
	require.NoError(t, vapIndexer.Update(warnAutogen))
	updated = reconcileAndGet()
	assert.True(t, updated.Status.ConditionStatus.IsReady())
	assert.Contains(t, updated.Status.ConditionStatus.Message, "autogen warning")
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Contains(t, cond.Message, "autogen warning")

	require.NoError(t, vapIndexer.Update(readyAutogen.DeepCopy()))
	updated = reconcileAndGet()
	assert.True(t, updated.Status.ConditionStatus.IsReady())
	assert.Empty(t, updated.Status.ConditionStatus.Message)
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, admissionpolicy.VAPEnforcedMessage, cond.Message)

	// Obsolete owned autogen VAP or binding keeps readiness false until deleted (foreign-owned ignored).
	foreignAutogen := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "autogen-vpol-other-cronjobs",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "policies.kyverno.io/v1beta1",
				Kind:       "ValidatingPolicy",
				Name:       "other",
				UID:        "other-uid",
			}},
		},
	}
	require.NoError(t, vapIndexer.Add(foreignAutogen))
	updated = reconcileAndGet()
	assert.True(t, updated.Status.ConditionStatus.IsReady())

	obsoleteVAP := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            admissionpolicy.GeneratedAutogenValidatingAdmissionPolicyName(vpol.Name, "cronjobs"),
			OwnerReferences: ownerRefs,
		},
	}
	obsoleteBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            obsoleteVAP.Name + "-binding",
			OwnerReferences: ownerRefs,
		},
	}
	require.NoError(t, vapIndexer.Add(obsoleteVAP))
	require.NoError(t, bindingIndexer.Add(obsoleteBinding))
	updated = reconcileAndGet()
	assert.False(t, updated.Status.ConditionStatus.IsReady())
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, obsoleteVAP.Name)

	require.NoError(t, vapIndexer.Delete(obsoleteVAP))
	updated = reconcileAndGet()
	assert.False(t, updated.Status.ConditionStatus.IsReady())
	cond = findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, obsoleteBinding.Name)

	require.NoError(t, bindingIndexer.Delete(obsoleteBinding))
	updated = reconcileAndGet()
	assert.True(t, updated.Status.ConditionStatus.IsReady())
}

func TestReconcile_ValidatingPolicy_ClearsResolvedTypeCheckingWarnings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	vpol := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "require-labels"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints:     emptyMatchResources,
			AutogenConfiguration: vapGenAutogenConfig(),
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
				Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
			},
		},
		Status: policiesv1beta1.ValidatingPolicyStatus{
			Generated: true,
			ConditionStatus: policiesv1beta1.ConditionStatus{
				Message: "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: stale warning",
			},
		},
	}

	vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vapIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "vpol-require-labels", Generation: 3},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
			ObservedGeneration: 3,
			TypeChecking:       &admissionregistrationv1.TypeChecking{},
		},
	}))
	bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, bindingIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "vpol-require-labels-binding"},
		Spec:       admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "vpol-require-labels"},
	}))

	dc := dclient.NewEmptyFakeClient()
	kyvernoClient := versionedfake.NewSimpleClientset(vpol)
	c := controller{
		dclient:          dc,
		client:           kyvernoClient,
		authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
		polStateRecorder: webhook.NewStateRecorder(nil),
		vapLister:        admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
		vapbindingLister: admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer),
	}

	key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
	require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

	updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, updated.Status.ConditionStatus.IsReady())
	assert.Empty(t, updated.Status.ConditionStatus.Message)
	cond := findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
	require.NotNil(t, cond)
	assert.Equal(t, "Admission is enforced by the generated ValidatingAdmissionPolicy.", cond.Message)
}

func TestReconcile_ValidatingPolicy_PropagatesTransientVAPLookupError(t *testing.T) {
	t.Parallel()

	for _, resource := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"} {
		t.Run(resource, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			vpol := &policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "require-labels"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints:     emptyMatchResources,
					AutogenConfiguration: vapGenAutogenConfig(),
				},
				Status: policiesv1beta1.ValidatingPolicyStatus{Generated: true},
			}

			dc := dclient.NewEmptyFakeClient()
			kube := dc.GetKubeClient().(*kubefake.Clientset)
			_, err := kube.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "vpol-require-labels", Generation: 1},
				Status:     admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "vpol-require-labels-binding"},
				Spec:       admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "vpol-require-labels"},
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			failing := true
			kube.PrependReactor("get", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
				if failing {
					return true, nil, apierrors.NewInternalError(errors.New("transient apiserver error"))
				}
				return false, nil, nil
			})

			kyvernoClient := versionedfake.NewSimpleClientset(vpol)
			c := controller{
				dclient:          dc,
				client:           kyvernoClient,
				authChecker:      auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
				polStateRecorder: webhook.NewStateRecorder(nil),
			}

			key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
			err = c.reconcile(ctx, logr.Discard(), key, "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "transient apiserver error")

			afterErr, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			assert.Empty(t, afterErr.Status.ConditionStatus.Conditions, "persisted status must remain unchanged when lookup fails")

			failing = false
			require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))
			recovered, getErr := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
			require.NoError(t, getErr)
			assert.True(t, recovered.Status.ConditionStatus.IsReady(), "readiness must recover once transient lookup error clears")
		})
	}
}

func TestNewController_VAPAndPolexInformerEventsEnqueuePolicy(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dc := dclient.NewEmptyFakeClient()
	kyvernoClient := versionedfake.NewSimpleClientset()
	kubeClient := kubefake.NewSimpleClientset()
	kyvernoInformer := kyvernoinformers.NewSharedInformerFactory(kyvernoClient, 0)
	kubeInformer := kubeinformers.NewSharedInformerFactory(kubeClient, 0)

	vapInformer := kubeInformer.Admissionregistration().V1().ValidatingAdmissionPolicies()
	vapBindingInformer := kubeInformer.Admissionregistration().V1().ValidatingAdmissionPolicyBindings()
	celpolexInformer := kyvernoInformer.Policies().V1beta1().PolicyExceptions()

	ctrl := NewController(
		dc,
		kyvernoClient,
		kyvernoInformer.Policies().V1beta1().ValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().ImageValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedImageValidatingPolicies(),
		kyvernoInformer.Policies().V1beta1().MutatingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedMutatingPolicies(),
		kyvernoInformer.Policies().V1beta1().GeneratingPolicies(),
		kyvernoInformer.Policies().V1beta1().NamespacedGeneratingPolicies(),
		celpolexInformer,
		vapInformer,
		vapBindingInformer,
		"",
		webhook.NewStateRecorder(nil),
		true,
		"*",
	).(*controller)
	defer ctrl.queue.ShutDown()

	kubeInformer.Start(ctx.Done())
	kyvernoInformer.Start(ctx.Done())
	for _, ok := range kubeInformer.WaitForCacheSync(ctx.Done()) {
		require.True(t, ok)
	}
	for _, ok := range kyvernoInformer.WaitForCacheSync(ctx.Done()) {
		require.True(t, ok)
	}

	ownerRef := []metav1.OwnerReference{{
		APIVersion: "policies.kyverno.io/v1beta1",
		Kind:       "ValidatingPolicy",
		Name:       "owned-vpol",
	}}
	expectedKey := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "owned-vpol", "")

	drainExpectedKey := func() {
		t.Helper()
		require.Eventually(t, func() bool {
			return ctrl.queue.Len() > 0
		}, 5*time.Second, 10*time.Millisecond)
		gotKey, shutdown := ctrl.queue.Get()
		require.False(t, shutdown)
		ctrl.queue.Done(gotKey)
		ctrl.queue.Forget(gotKey)
		assert.Equal(t, expectedKey, gotKey)
	}

	// Unowned VAP should not enqueue anything.
	_, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "unowned-vap", ResourceVersion: "1"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, getErr := ctrl.vapLister.Get("unowned-vap")
		return getErr == nil
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, 0, ctrl.queue.Len())

	// Creating an owned VAP enqueues the owning ValidatingPolicy.
	createdVAP, err := kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-owned-vpol",
			ResourceVersion: "1",
			Generation:      1,
			OwnerReferences: ownerRef,
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	drainExpectedKey()

	// A status-only update (ObservedGeneration advancing + TypeChecking populated) enqueues the owning ValidatingPolicy.
	updatedStatusVAP := createdVAP.DeepCopy()
	updatedStatusVAP.ResourceVersion = "2"
	updatedStatusVAP.Status = admissionregistrationv1.ValidatingAdmissionPolicyStatus{
		ObservedGeneration: 1,
		TypeChecking: &admissionregistrationv1.TypeChecking{
			ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
				{FieldRef: "spec.validations[0].expression", Warning: "type mismatch"},
			},
		},
	}
	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().UpdateStatus(ctx, updatedStatusVAP, metav1.UpdateOptions{})
	require.NoError(t, err)
	drainExpectedKey()

	// Creating and deleting an owned VAPBinding also enqueues the owning ValidatingPolicy.
	_, err = kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "vpol-owned-vpol-binding",
			ResourceVersion: "1",
			OwnerReferences: ownerRef,
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	drainExpectedKey()

	require.NoError(t, kubeClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Delete(ctx, "vpol-owned-vpol-binding", metav1.DeleteOptions{}))
	drainExpectedKey()

	// Creating, updating (changing target policyRef), and deleting a CEL PolicyException enqueues both old and new referenced ValidatingPolicies.
	createdPolex, err := kyvernoClient.PoliciesV1beta1().PolicyExceptions("default").Create(ctx, &policiesv1beta1.PolicyException{
		ObjectMeta: metav1.ObjectMeta{Name: "ex-1", Namespace: "default", ResourceVersion: "1"},
		Spec: policiesv1beta1.PolicyExceptionSpec{
			PolicyRefs: []policiesv1beta1.PolicyRef{{Name: "owned-vpol", Kind: "ValidatingPolicy"}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	drainExpectedKey()

	updatedPolex := createdPolex.DeepCopy()
	updatedPolex.ResourceVersion = "2"
	updatedPolex.Spec.PolicyRefs = []policiesv1beta1.PolicyRef{{Name: "other-vpol", Kind: "ValidatingPolicy"}}
	_, err = kyvernoClient.PoliciesV1beta1().PolicyExceptions("default").Update(ctx, updatedPolex, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return ctrl.queue.Len() >= 2
	}, 5*time.Second, 10*time.Millisecond)
	seen := map[any]bool{}
	for range 2 {
		gotKey, shutdown := ctrl.queue.Get()
		require.False(t, shutdown)
		ctrl.queue.Done(gotKey)
		ctrl.queue.Forget(gotKey)
		seen[gotKey] = true
	}
	assert.True(t, seen[expectedKey], "old referenced policy must be enqueued when removed from PolicyException")
	assert.True(t, seen[webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "other-vpol", "")], "new referenced policy must be enqueued")

	require.NoError(t, kyvernoClient.PoliciesV1beta1().PolicyExceptions("default").Delete(ctx, "ex-1", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		return ctrl.queue.Len() > 0
	}, 5*time.Second, 10*time.Millisecond)
	gotDelKey, shutdown := ctrl.queue.Get()
	require.False(t, shutdown)
	ctrl.queue.Done(gotDelKey)
	ctrl.queue.Forget(gotDelKey)
	assert.Equal(t, webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "other-vpol", ""), gotDelKey)
}

func TestReconcile_ValidatingPolicy_GenerationEligibilityAndHandoffs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newObservedControllers := func(t *testing.T, obj runtime.Object, exceptions ...*policiesv1beta1.PolicyException) (controller, *versionedfake.Clientset) {
		t.Helper()
		vapIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, vapIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "vpol-require-labels",
				Generation:  1,
				Annotations: map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
			},
			Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
		}))
		bindingIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, bindingIndexer.Add(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "vpol-require-labels-binding",
				Annotations: map[string]string{admissionpolicy.AnnotationPolicyGeneration: "1"},
			},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "vpol-require-labels"},
		}))
		polexIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, ex := range exceptions {
			require.NoError(t, polexIndexer.Add(ex.DeepCopy()))
		}
		dc := dclient.NewEmptyFakeClient()
		kyvernoClient := versionedfake.NewSimpleClientset(obj)
		c := controller{
			dclient:            dc,
			client:             kyvernoClient,
			authChecker:        auth.NewSubjectChecker(dc.GetKubeClient().AuthorizationV1().SubjectAccessReviews(), "", nil),
			polStateRecorder:   webhook.NewStateRecorder(nil),
			celpolexLister:     policiesv1beta1listers.NewPolicyExceptionLister(polexIndexer),
			vapLister:          admissionregistrationv1listers.NewValidatingAdmissionPolicyLister(vapIndexer),
			vapbindingLister:   admissionregistrationv1listers.NewValidatingAdmissionPolicyBindingLister(bindingIndexer),
			polexEnabled:       true,
			exceptionNamespace: "*",
		}
		return c, kyvernoClient
	}

	t.Run("keeps ready false when policy generation advances ahead of generated VAP annotation", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels", Generation: 2},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints:     emptyMatchResources,
				AutogenConfiguration: vapGenAutogenConfig(),
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{Generated: true},
		}

		c, kyvernoClient := newObservedControllers(t, vpol)
		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.ConditionStatus.IsReady())
		cond := findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Contains(t, cond.Message, "outdated for policy generation 2")
	})

	t.Run("keeps ready false when VAP generation block is removed (Enabled == nil) pending deletion", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels", Generation: 1},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{Generated: true},
		}

		c, kyvernoClient := newObservedControllers(t, vpol)
		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.ConditionStatus.IsReady())
	})

	t.Run("keeps ready false when CEL PolicyException blocks native generation pending deletion", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels", Generation: 1},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints:     emptyMatchResources,
				AutogenConfiguration: vapGenAutogenConfig(),
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{Generated: true},
		}
		blockingPolex := &policiesv1beta1.PolicyException{
			ObjectMeta: metav1.ObjectMeta{Name: "block-vap", Namespace: "default"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				PolicyRefs:  []policiesv1beta1.PolicyRef{{Name: vpol.Name, Kind: "ValidatingPolicy"}},
				Validations: []admissionregistrationv1.Validation{{Expression: "false"}},
			},
		}

		c, kyvernoClient := newObservedControllers(t, vpol, blockingPolex)
		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.ConditionStatus.IsReady())
	})

	t.Run("admission-enabled policy clears VAP WebhookConfigured=True on generated true->false handoff", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels", Generation: 2},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{
				Generated: false,
			},
		}
		vpol.Status.ConditionStatus.SetReadyByCondition(
			policiesv1beta1.PolicyConditionTypeWebhookConfigured,
			metav1.ConditionTrue,
			admissionpolicy.VAPEnforcedMessage,
		)
		vpol.Status.ConditionStatus.Ready = boolPtr(true)

		c, kyvernoClient := newObservedControllers(t, vpol)
		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.ConditionStatus.IsReady(), "ready must become false until webhook controller records the policy")
		cond := findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
	})

	t.Run("background-only policy (admission: false) clears WebhookConfigured and becomes ready when VAP generation turns off", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels", Generation: 2},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Admission:  &policiesv1beta1.AdmissionConfiguration{Enabled: boolPtr(false)},
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(true)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{
				Generated: false,
			},
		}
		vpol.Status.ConditionStatus.SetReadyByCondition(
			policiesv1beta1.PolicyConditionTypeWebhookConfigured,
			metav1.ConditionFalse,
			"Removing generated ValidatingAdmissionPolicy; waiting for webhook reconciliation.",
		)
		vpol.Status.ConditionStatus.Ready = boolPtr(false)

		c, kyvernoClient := newObservedControllers(t, vpol)
		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.ConditionStatus.IsReady(), "background-only policy must become ready once VAP generation is turned off")
		assert.Nil(t, findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured))
	})

	t.Run("disabling admission while VAP is still generated marks WebhookConfigured=False until VAP is removed", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels", Generation: 2},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints:     emptyMatchResources,
				AutogenConfiguration: vapGenAutogenConfig(),
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Admission:  &policiesv1beta1.AdmissionConfiguration{Enabled: boolPtr(false)},
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(true)},
				},
			},
			Status: policiesv1beta1.ValidatingPolicyStatus{
				Generated: true,
			},
		}

		c, kyvernoClient := newObservedControllers(t, vpol)
		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))

		updated, err := kyvernoClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updated.Status.ConditionStatus.IsReady(), "must not report ready while generated VAP is still being removed after disabling admission")
		cond := findCondition(updated.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Contains(t, cond.Message, "admission evaluation is disabled")
	})

	t.Run("MutatingPolicy with Generated=true stays ready", func(t *testing.T) {
		t.Parallel()
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "mutate-labels"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: emptyMatchResources,
			},
			Status: policiesv1beta1.MutatingPolicyStatus{
				Generated: true,
			},
		}

		c, kyvernoClient := newObservedControllers(t, mpol)
		key := webhook.BuildRecorderKey(webhook.MutatingPolicyType, mpol.Name, "")
		// Even if previously recorded as WebhookConfigured=True and removed via ResetScope/Unrecord,
		// Ready(key) is (false, false) and MutatingPolicy with Generated=true stays ready.
		c.polStateRecorder.Record(key)
		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))
		c.polStateRecorder.Unrecord(key)

		require.NoError(t, c.reconcile(ctx, logr.Discard(), key, "", ""))
		updated, err := kyvernoClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, mpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, updated.Status.ConditionStatus.IsReady(), "MutatingPolicy with MAP generated must remain ready")
	})

	t.Run("webhook-configured policies removed via Unrecord/ResetScope transition WebhookConfigured to False", func(t *testing.T) {
		t.Parallel()
		vpol := &policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "require-labels"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: emptyMatchResources,
				EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
					Background: &policiesv1beta1.BackgroundConfiguration{Enabled: boolPtr(false)},
				},
			},
		}
		mpol := &policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "mutate-labels"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				MatchConstraints: emptyMatchResources,
			},
			Status: policiesv1beta1.MutatingPolicyStatus{
				Generated: false,
			},
		}

		vpolCtrl, vpolClient := newObservedControllers(t, vpol)
		mpolCtrl, mpolClient := newObservedControllers(t, mpol)
		vpolKey := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, vpol.Name, "")
		mpolKey := webhook.BuildRecorderKey(webhook.MutatingPolicyType, mpol.Name, "")

		// Step 1: Both policies are recorded in Kyverno's webhooks -> WebhookConfigured=True ("Webhook configured."), ready=true.
		vpolCtrl.polStateRecorder.Record(vpolKey)
		mpolCtrl.polStateRecorder.Record(mpolKey)
		require.NoError(t, vpolCtrl.reconcile(ctx, logr.Discard(), vpolKey, "", ""))
		require.NoError(t, mpolCtrl.reconcile(ctx, logr.Discard(), mpolKey, "", ""))

		updatedVPol, err := vpolClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, updatedVPol.Status.ConditionStatus.IsReady())
		updatedMPol, err := mpolClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, mpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, updatedMPol.Status.ConditionStatus.IsReady())

		// Step 2: Webhook controller removes both keys via Unrecord/ResetScope -> Ready(key) returns (false, false).
		vpolCtrl.polStateRecorder.Unrecord(vpolKey)
		mpolCtrl.polStateRecorder.Unrecord(mpolKey)
		require.NoError(t, vpolCtrl.reconcile(ctx, logr.Discard(), vpolKey, "", ""))
		require.NoError(t, mpolCtrl.reconcile(ctx, logr.Discard(), mpolKey, "", ""))

		updatedVPol, err = vpolClient.PoliciesV1beta1().ValidatingPolicies().Get(ctx, vpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updatedVPol.Status.ConditionStatus.IsReady(), "ValidatingPolicy removed from webhook must become not-ready")
		vpolCond := findCondition(updatedVPol.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, vpolCond)
		assert.Equal(t, metav1.ConditionFalse, vpolCond.Status)
		assert.Equal(t, "Policy is not configured in the webhook.", vpolCond.Message)

		updatedMPol, err = mpolClient.PoliciesV1beta1().MutatingPolicies().Get(ctx, mpol.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, updatedMPol.Status.ConditionStatus.IsReady(), "non-generated MutatingPolicy removed from webhook must become not-ready")
		mpolCond := findCondition(updatedMPol.Status.ConditionStatus.Conditions, policiesv1beta1.PolicyConditionTypeWebhookConfigured)
		require.NotNil(t, mpolCond)
		assert.Equal(t, metav1.ConditionFalse, mpolCond.Status)
		assert.Equal(t, "Policy is not configured in the webhook.", mpolCond.Message)
	})
}

func TestWatchdog_DeliversPendingAndChannelNotifications(t *testing.T) {
	t.Parallel()

	t.Run("cancellation without notifications exits cleanly without enqueueing", func(t *testing.T) {
		t.Parallel()
		notifyChan := make(chan string, 1)
		rec := webhook.NewStateRecorder(notifyChan)
		q := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[any](),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: "watchdog-cancel-test"},
		)
		defer q.ShutDown()

		ctrl := &controller{polStateRecorder: rec, queue: q}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			ctrl.watchdog(ctx, logr.Discard())
			close(done)
		}()

		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("watchdog did not exit after context cancellation")
		}
		assert.Equal(t, 0, q.Len())
	})

	t.Run("enqueues ordinary non-empty channel notification when pending is empty", func(t *testing.T) {
		t.Parallel()
		notifyChan := make(chan string, 1)
		rec := webhook.NewStateRecorder(notifyChan)
		q := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[any](),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: "watchdog-normal-notify-test"},
		)
		defer q.ShutDown()

		ctrl := &controller{polStateRecorder: rec, queue: q}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			ctrl.watchdog(ctx, logr.Discard())
			close(done)
		}()

		key := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "ordinary-policy", "")
		rec.Record(key)

		require.Eventually(t, func() bool {
			return q.Len() == 1
		}, 2*time.Second, 10*time.Millisecond)
		got, _ := q.Get()
		q.Done(got)
		assert.Equal(t, key, got)

		cancel()
		<-done
	})

	t.Run("drains startup pending keys, post-notification overflow keys, and skips empty sentinel", func(t *testing.T) {
		t.Parallel()
		// 2-slot buffer lets Record(key1) and Record(key2) fill notifyChan so Unrecord(key2) overflows into pending.
		notifyChan := make(chan string, 2)
		rec := webhook.NewStateRecorder(notifyChan)

		key1 := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "p1", "")
		key2 := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "p2", "")
		key3 := webhook.BuildRecorderKey(webhook.ValidatingPolicyType, "p3", "")

		// Fill both buffer slots so Unrecord(key2) overflows into pending before watchdog starts.
		rec.Record(key1)
		rec.Record(key2)
		rec.Unrecord(key2) // overflows into pending

		// Drain both Record notifications from notifyChan so key2 is ONLY in pending when watchdog starts.
		<-notifyChan
		<-notifyChan

		q := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[any](),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: "watchdog-drain-test"},
		)
		defer q.ShutDown()

		ctrl := &controller{polStateRecorder: rec, queue: q}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			ctrl.watchdog(ctx, logr.Discard())
			close(done)
		}()

		// key2 was only in pending at startup -> startup DrainPending loop must enqueue it.
		require.Eventually(t, func() bool {
			return q.Len() >= 1
		}, 2*time.Second, 10*time.Millisecond)
		gotStartup, _ := q.Get()
		q.Done(gotStartup)
		q.Forget(gotStartup)
		assert.Equal(t, key2, gotStartup)

		// Now simulate an empty sentinel "" on notifyChan plus an overflowed key3:
		// First block notifyChan momentarily with "" and overflow key3, then let watchdog read both.
		// Using a controlled fake StateRecorder verifies empty sentinel "" is never queued and
		// post-notification DrainPending() is queued.
		cancel()
		<-done

		fakeCh := make(chan string, 2)
		fakeRec := &fakePendingRecorder{
			ch:          fakeCh,
			postPending: []string{key3},
		}
		q2 := workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[any](),
			workqueue.TypedRateLimitingQueueConfig[any]{Name: "watchdog-sentinel-test"},
		)
		defer q2.ShutDown()

		ctrl2 := &controller{polStateRecorder: fakeRec, queue: q2}
		ctx2, cancel2 := context.WithCancel(context.Background())
		done2 := make(chan struct{})
		go func() {
			ctrl2.watchdog(ctx2, logr.Discard())
			close(done2)
		}()

		// Send empty wake-up sentinel ""; watchdog must NOT enqueue "" and MUST drain key3.
		fakeCh <- ""
		require.Eventually(t, func() bool {
			return q2.Len() >= 1
		}, 2*time.Second, 10*time.Millisecond)

		cancel2()
		<-done2

		var queued []any
		for q2.Len() > 0 {
			item, _ := q2.Get()
			queued = append(queued, item)
			q2.Done(item)
		}
		assert.Equal(t, []any{key3}, queued, "empty sentinel must be skipped while post-notification pending key is queued")
	})
}

type fakePendingRecorder struct {
	webhook.StateRecorder
	ch          chan string
	calls       atomic.Int32
	postPending []string
}

func (f *fakePendingRecorder) NotifyChannel() <-chan string {
	return f.ch
}

func (f *fakePendingRecorder) DrainPending() []string {
	// Return nil on the startup call (call 1) and postPending on call 2 (after channel wakeup).
	if f.calls.Add(1) == 2 {
		out := f.postPending
		f.postPending = nil
		return out
	}
	return nil
}
