package admissionpolicy

import (
	"strings"
	"testing"
	"unicode/utf8"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestEvaluateValidatingAdmissionPolicyStatus(t *testing.T) {
	t.Parallel()
	const (
		policyName = "check-labels"
		vapName    = "vpol-check-labels"
		bindName   = "vpol-check-labels-binding"
		uid        = types.UID("uid-current")
	)
	now := metav1.Now()

	validVAP := func() *admissionregistrationv1.ValidatingAdmissionPolicy {
		return &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:       vapName,
				Generation: 2,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "policies.kyverno.io/v1beta1",
					Kind:       ValidatingPolicyKind,
					Name:       policyName,
					UID:        uid,
				}},
			},
			Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{
				ObservedGeneration: 2,
			},
		}
	}
	validBinding := func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
		return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name: bindName,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "policies.kyverno.io/v1beta1",
					Kind:       ValidatingPolicyKind,
					Name:       policyName,
					UID:        uid,
				}},
			},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName: vapName,
			},
		}
	}

	tests := []struct {
		name         string
		vap          func() *admissionregistrationv1.ValidatingAdmissionPolicy
		binding      func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding
		wantReady    bool
		wantCondSub  string
		wantTypeSub  string
		wantEmptyMsg bool
	}{
		{
			name:         "missing VAP",
			vap:          func() *admissionregistrationv1.ValidatingAdmissionPolicy { return nil },
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  `Generated ValidatingAdmissionPolicy "vpol-check-labels" is not yet available.`,
			wantEmptyMsg: true,
		},
		{
			name: "terminating VAP",
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.DeletionTimestamp = &now
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "is not yet available",
			wantEmptyMsg: true,
		},
		{
			name: "stale owner UID on VAP",
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.OwnerReferences[0].UID = "uid-old"
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "older policy instance",
			wantEmptyMsg: true,
		},
		{
			name:         "missing VAPBinding",
			vap:          validVAP,
			binding:      func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding { return nil },
			wantReady:    false,
			wantCondSub:  `Generated ValidatingAdmissionPolicyBinding "vpol-check-labels-binding" is not yet available.`,
			wantEmptyMsg: true,
		},
		{
			name: "terminating VAPBinding",
			vap:  validVAP,
			binding: func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
				b := validBinding()
				b.DeletionTimestamp = &now
				return b
			},
			wantReady:    false,
			wantCondSub:  "is not yet available",
			wantEmptyMsg: true,
		},
		{
			name: "stale owner UID on VAPBinding",
			vap:  validVAP,
			binding: func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
				b := validBinding()
				b.OwnerReferences[0].UID = "uid-old"
				return b
			},
			wantReady:    false,
			wantCondSub:  "older policy instance",
			wantEmptyMsg: true,
		},
		{
			name: "VAPBinding targets wrong policy name",
			vap:  validVAP,
			binding: func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
				b := validBinding()
				b.Spec.PolicyName = "vpol-other"
				return b
			},
			wantReady:    false,
			wantCondSub:  `targets policy "vpol-other"`,
			wantEmptyMsg: true,
		},
		{
			name: "VAP observedGeneration is zero",
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.Generation = 1
				v.Status.ObservedGeneration = 0
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "observedGeneration=0, generation=1",
			wantEmptyMsg: true,
		},
		{
			name: "VAP observedGeneration lags behind generation",
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.Generation = 3
				v.Status.ObservedGeneration = 2
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "observedGeneration=2, generation=3",
			wantEmptyMsg: true,
		},
		{
			name:         "VAP and binding observed with no type-checking warnings",
			vap:          validVAP,
			binding:      validBinding,
			wantReady:    true,
			wantCondSub:  VAPEnforcedMessage,
			wantEmptyMsg: true,
		},
		{
			name: "VAP observed with type-checking warnings",
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.Status.TypeChecking = &admissionregistrationv1.TypeChecking{
					ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
						{
							FieldRef: "spec.validations[0].expression",
							Warning:  "apps/v1, Kind=Deployment: undefined field 'foo'\n",
						},
						{
							FieldRef: "spec.variables[0].expression",
							Warning:  "apps/v1, Kind=Deployment: type mismatch",
						},
					},
				}
				return v
			},
			binding:     validBinding,
			wantReady:   true,
			wantCondSub: "spec.validations[0].expression: apps/v1, Kind=Deployment: undefined field 'foo'; spec.variables[0].expression: apps/v1, Kind=Deployment: type mismatch",
			wantTypeSub: "ValidatingAdmissionPolicy type-checking warnings: spec.validations[0].expression: apps/v1, Kind=Deployment: undefined field 'foo'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ready, condMsg, typeMsg := EvaluateValidatingAdmissionPolicyStatus(uid, policyName, tt.vap(), tt.binding())
			assert.Equal(t, tt.wantReady, ready)
			assert.Contains(t, condMsg, tt.wantCondSub)
			if tt.wantEmptyMsg {
				assert.Empty(t, typeMsg)
			} else {
				assert.Contains(t, typeMsg, tt.wantTypeSub)
			}
		})
	}
}

func TestFormatTypeCheckingWarnings_UTF8SafeTruncation(t *testing.T) {
	t.Parallel()
	// Repeat a 4-byte UTF-8 rune past maxConditionMessageLength to verify rune-boundary safety.
	huge := strings.Repeat("🔒", maxConditionMessageLength)
	tc := &admissionregistrationv1.TypeChecking{
		ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
			{FieldRef: "spec.validations[0].expression", Warning: huge},
		},
	}
	msg := FormatTypeCheckingWarnings(tc)
	require.LessOrEqual(t, len(msg), maxConditionMessageLength)
	assert.True(t, utf8.ValidString(msg), "truncated warning message must remain valid UTF-8")
	assert.True(t, strings.HasSuffix(msg, "..."))
}

func TestOwningValidatingPolicyName(t *testing.T) {
	t.Parallel()
	name, ok := OwningValidatingPolicyName(nil)
	assert.False(t, ok)
	assert.Empty(t, name)

	unrelated := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "native-vap",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "example.io/v1",
				Kind:       "OtherKind",
				Name:       "other",
			}},
		},
	}
	name, ok = OwningValidatingPolicyName(unrelated)
	assert.False(t, ok)
	assert.Empty(t, name)

	owned := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vpol-require-labels",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "policies.kyverno.io/v1beta1",
				Kind:       "ValidatingPolicy",
				Name:       "require-labels",
			}},
		},
	}
	name, ok = OwningValidatingPolicyName(owned)
	assert.True(t, ok)
	assert.Equal(t, "require-labels", name)
}

func TestEvaluateValidatingAdmissionPolicyStatusForGeneration_AndReconcilingMarker(t *testing.T) {
	t.Parallel()

	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "vpol-require-labels",
			Generation:  1,
			Annotations: map[string]string{AnnotationPolicyGeneration: "1"},
		},
		Status: admissionregistrationv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "vpol-require-labels-binding",
			Annotations: map[string]string{AnnotationPolicyGeneration: "1"},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: "vpol-require-labels"},
	}

	ready, msg, _ := EvaluateValidatingAdmissionPolicyStatusForGeneration("uid-1", "require-labels", 1, vap, binding)
	assert.True(t, ready)
	assert.Equal(t, VAPEnforcedMessage, msg)

	// Advancing policyGeneration to 2 makes the generation-1 VAP report outdated.
	ready, msg, _ = EvaluateValidatingAdmissionPolicyStatusForGeneration("uid-1", "require-labels", 2, vap, binding)
	assert.False(t, ready)
	assert.Contains(t, msg, "outdated for policy generation 2")

	// Updating VAP annotation to 2 while binding is still 1 makes the binding report outdated.
	vapGen2 := vap.DeepCopy()
	vapGen2.Annotations[AnnotationPolicyGeneration] = "2"
	ready, msg, _ = EvaluateValidatingAdmissionPolicyStatusForGeneration("uid-1", "require-labels", 2, vapGen2, binding)
	assert.False(t, ready)
	assert.Contains(t, msg, "outdated for policy generation 2")

	// Durable Reconciling marker round-trip.
	var cs policiesv1beta1.ConditionStatus
	assert.False(t, IsWebhookConfiguredReconciling(&cs))
	SetWebhookConfiguredReconciling(&cs, "Updating generated ValidatingAdmissionPolicy.")
	assert.True(t, IsWebhookConfiguredReconciling(&cs))
	assert.False(t, cs.IsReady())
}
