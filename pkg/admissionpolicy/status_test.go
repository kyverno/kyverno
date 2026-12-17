package admissionpolicy

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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
				Name:        vapName,
				Generation:  2,
				Annotations: map[string]string{AnnotationPolicyGeneration: "1"},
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
				Name:        bindName,
				Annotations: map[string]string{AnnotationPolicyGeneration: "1"},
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
		policyGen    int64
		vap          func() *admissionregistrationv1.ValidatingAdmissionPolicy
		binding      func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding
		wantReady    bool
		wantCondSub  string
		wantTypeSub  string
		wantEmptyMsg bool
	}{
		{
			name:         "missing VAP",
			policyGen:    1,
			vap:          func() *admissionregistrationv1.ValidatingAdmissionPolicy { return nil },
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  `Generated ValidatingAdmissionPolicy "vpol-check-labels" is not yet available.`,
			wantEmptyMsg: true,
		},
		{
			name:      "terminating VAP",
			policyGen: 1,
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
			name:      "stale owner UID on VAP",
			policyGen: 1,
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.OwnerReferences[0].UID = "uid-old"
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "does not belong to current policy instance",
			wantEmptyMsg: true,
		},
		{
			name:      "unowned VAP when policyUID is set",
			policyGen: 1,
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.OwnerReferences = nil
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "does not belong to current policy instance",
			wantEmptyMsg: true,
		},
		{
			name:         "outdated policy-generation annotation on VAP",
			policyGen:    2,
			vap:          validVAP,
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "outdated for policy generation 2",
			wantEmptyMsg: true,
		},
		{
			name:      "missing policy-generation annotation on VAP when policyGeneration > 0",
			policyGen: 1,
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.Annotations = nil
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "does not yet record policy generation 1",
			wantEmptyMsg: true,
		},
		{
			name:      "future policy-generation annotation on VAP",
			policyGen: 1,
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.Annotations[AnnotationPolicyGeneration] = "3"
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "built from generation 3",
			wantEmptyMsg: true,
		},
		{
			name:         "missing VAPBinding",
			policyGen:    1,
			vap:          validVAP,
			binding:      func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding { return nil },
			wantReady:    false,
			wantCondSub:  `Generated ValidatingAdmissionPolicyBinding "vpol-check-labels-binding" is not yet available.`,
			wantEmptyMsg: true,
		},
		{
			name:      "terminating VAPBinding",
			policyGen: 1,
			vap:       validVAP,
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
			name:      "stale owner UID on VAPBinding",
			policyGen: 1,
			vap:       validVAP,
			binding: func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
				b := validBinding()
				b.OwnerReferences[0].UID = "uid-old"
				return b
			},
			wantReady:    false,
			wantCondSub:  "does not belong to current policy instance",
			wantEmptyMsg: true,
		},
		{
			name:      "unowned VAPBinding when policyUID is set",
			policyGen: 1,
			vap:       validVAP,
			binding: func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
				b := validBinding()
				b.OwnerReferences = nil
				return b
			},
			wantReady:    false,
			wantCondSub:  "does not belong to current policy instance",
			wantEmptyMsg: true,
		},
		{
			name:      "VAPBinding targets wrong policy name",
			policyGen: 1,
			vap:       validVAP,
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
			name:      "outdated policy-generation annotation on VAPBinding",
			policyGen: 2,
			vap: func() *admissionregistrationv1.ValidatingAdmissionPolicy {
				v := validVAP()
				v.Annotations[AnnotationPolicyGeneration] = "2"
				return v
			},
			binding:      validBinding,
			wantReady:    false,
			wantCondSub:  "outdated for policy generation 2",
			wantEmptyMsg: true,
		},
		{
			name:      "missing policy-generation annotation on VAPBinding when policyGeneration > 0",
			policyGen: 1,
			vap:       validVAP,
			binding: func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
				b := validBinding()
				b.Annotations = nil
				return b
			},
			wantReady:    false,
			wantCondSub:  "does not yet record policy generation 1",
			wantEmptyMsg: true,
		},
		{
			name:      "VAP observedGeneration is zero",
			policyGen: 1,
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
			name:      "VAP observedGeneration lags behind generation",
			policyGen: 1,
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
			policyGen:    1,
			vap:          validVAP,
			binding:      validBinding,
			wantReady:    true,
			wantCondSub:  VAPEnforcedMessage,
			wantEmptyMsg: true,
		},
		{
			name:      "VAP observed with type-checking warnings",
			policyGen: 1,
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
			ready, condMsg, typeMsg := EvaluateValidatingAdmissionPolicyStatus(uid, policyName, tt.policyGen, tt.vap(), tt.binding())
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

func TestFormatVAPReadinessMessages(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		inputs         []*admissionregistrationv1.TypeChecking
		wantCondExact  string
		wantCondSubstr []string
		wantStatusSubs []string
		wantEmptyStat  bool
	}{
		{
			name:          "no warnings and nil inputs",
			inputs:        []*admissionregistrationv1.TypeChecking{nil, {}},
			wantCondExact: VAPEnforcedMessage,
			wantEmptyStat: true,
		},
		{
			name: "aggregates distinct warnings across multiple VAPs",
			inputs: []*admissionregistrationv1.TypeChecking{
				nil,
				{
					ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
						{FieldRef: "spec.validations[0].expression", Warning: "base warning"},
					},
				},
				{
					ExpressionWarnings: []admissionregistrationv1.ExpressionWarning{
						{FieldRef: "spec.validations[1].expression", Warning: "autogen warning"},
					},
				},
			},
			wantCondSubstr: []string{VAPEnforcedMessage, "base warning", "autogen warning"},
			wantStatusSubs: []string{TypeCheckingWarningsPrefix, "base warning", "autogen warning"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			condMsg, statusMsg := FormatVAPReadinessMessages(tt.inputs...)
			if tt.wantCondExact != "" {
				assert.Equal(t, tt.wantCondExact, condMsg)
			}
			for _, sub := range tt.wantCondSubstr {
				assert.Contains(t, condMsg, sub)
			}
			if tt.wantEmptyStat {
				assert.Empty(t, statusMsg)
			}
			for _, sub := range tt.wantStatusSubs {
				assert.Contains(t, statusMsg, sub)
			}
		})
	}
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

func TestCanGenerateVAP(t *testing.T) {
	t.Parallel()

	podsRule := &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
			RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			},
		}},
	}

	ok, reason, _, _, err := CanGenerateVAP(nil, nil)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Contains(t, reason, "not enabled")

	// Unset ValidatingAdmissionPolicy block (Enabled == nil) is treated as disabled.
	vpolUnset := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec:       policiesv1beta1.ValidatingPolicySpec{MatchConstraints: podsRule},
	}
	listCalled := false
	ok, reason, _, _, err = CanGenerateVAP(vpolUnset, func() ([]policiesv1beta1.PolicyException, error) {
		listCalled = true
		return nil, nil
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.False(t, listCalled, "listExceptions must not run when VAP generation is not enabled")
	assert.Contains(t, reason, "not enabled")

	// Admission evaluation disabled skips VAP generation even when validatingAdmissionPolicy.enabled is true.
	vpolAdmissionOff := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: podsRule,
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{
				Admission: &policiesv1beta1.AdmissionConfiguration{Enabled: ptr.To(false)},
			},
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				PodControllers:            &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{}},
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{Enabled: ptr.To(true)},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	ok, reason, _, _, err = CanGenerateVAP(vpolAdmissionOff, func() ([]policiesv1beta1.PolicyException, error) {
		listCalled = true
		return nil, nil
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.False(t, listCalled, "listExceptions must not run when admission evaluation is disabled")
	assert.Contains(t, reason, "admission evaluation is disabled")

	// Standard pod-controller autogen is eligible for native VAP generation and returns autogen configs.
	vpolAutogen := &policiesv1beta1.ValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec: policiesv1beta1.ValidatingPolicySpec{
			MatchConstraints: podsRule,
			AutogenConfiguration: &policiesv1beta1.ValidatingPolicyAutogenConfiguration{
				ValidatingAdmissionPolicy: &policiesv1beta1.VapGenerationConfiguration{Enabled: ptr.To(true)},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}
	ok, reason, autogenConfigs, _, err := CanGenerateVAP(vpolAutogen, func() ([]policiesv1beta1.PolicyException, error) {
		listCalled = true
		return nil, nil
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, reason)
	assert.True(t, listCalled, "listExceptions must run when pod-controller autogen is eligible")
	assert.NotEmpty(t, autogenConfigs)

	// Unresolved pod-controller autogen target skips VAP generation without calling listExceptions.
	listCalled = false
	vpolUnresolvedAutogen := vpolAutogen.DeepCopy()
	vpolUnresolvedAutogen.Spec.AutogenConfiguration.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{
		Controllers: []string{"nonexistent-custom-controller"},
	}
	ok, reason, _, _, err = CanGenerateVAP(vpolUnresolvedAutogen, func() ([]policiesv1beta1.PolicyException, error) {
		listCalled = true
		return nil, nil
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.False(t, listCalled, "listExceptions must not run when an autogen controller cannot be resolved")
	assert.Contains(t, reason, "cannot be resolved")

	// Eligible policy with blocking CEL PolicyException returns false.
	vpolEligible := vpolAutogen.DeepCopy()
	vpolEligible.Spec.AutogenConfiguration.PodControllers = &policiesv1beta1.PodControllersGenerationConfiguration{Controllers: []string{}}
	ok, reason, _, _, err = CanGenerateVAP(vpolEligible, func() ([]policiesv1beta1.PolicyException, error) {
		return []policiesv1beta1.PolicyException{{
			ObjectMeta: metav1.ObjectMeta{Name: "ex"},
			Spec: policiesv1beta1.PolicyExceptionSpec{
				Validations: []admissionregistrationv1.Validation{{Expression: "false"}},
			},
		}}, nil
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Contains(t, reason, "skip generating ValidatingAdmissionPolicy:")

	// Exception-list callback failure propagates a non-nil error.
	sentinelErr := errors.New("polex list failed")
	ok, _, _, _, err = CanGenerateVAP(vpolEligible, func() ([]policiesv1beta1.PolicyException, error) {
		return nil, sentinelErr
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "polex list failed")
	assert.False(t, ok)

	// Eligible policy with compatible exceptions returns true.
	ok, reason, _, _, err = CanGenerateVAP(vpolEligible, func() ([]policiesv1beta1.PolicyException, error) {
		return nil, nil
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestDefaultValidatingAdmissionPolicy(t *testing.T) {
	t.Parallel()

	vap := &admissionregistrationv1.ValidatingAdmissionPolicy{
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{}},
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					ResourceNames: []string{},
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}},
				ExcludeResourceRules: []admissionregistrationv1.NamedRuleWithOperations{},
			},
			Variables:        []admissionregistrationv1.Variable{},
			AuditAnnotations: []admissionregistrationv1.AuditAnnotation{},
			MatchConditions:  []admissionregistrationv1.MatchCondition{},
			Validations:      []admissionregistrationv1.Validation{{Expression: "true"}},
		},
	}

	DefaultValidatingAdmissionPolicy(vap)

	require.NotNil(t, vap.Spec.FailurePolicy)
	assert.Equal(t, admissionregistrationv1.Fail, *vap.Spec.FailurePolicy)
	require.NotNil(t, vap.Spec.MatchConstraints.MatchPolicy)
	assert.Equal(t, admissionregistrationv1.Equivalent, *vap.Spec.MatchConstraints.MatchPolicy)
	assert.Equal(t, &metav1.LabelSelector{}, vap.Spec.MatchConstraints.NamespaceSelector)
	assert.Equal(t, &metav1.LabelSelector{}, vap.Spec.MatchConstraints.ObjectSelector)
	require.NotNil(t, vap.Spec.MatchConstraints.ResourceRules[0].Scope)
	assert.Equal(t, admissionregistrationv1.AllScopes, *vap.Spec.MatchConstraints.ResourceRules[0].Scope)
	assert.Nil(t, vap.Spec.MatchConstraints.ResourceRules[0].ResourceNames)
	assert.Nil(t, vap.Spec.MatchConstraints.ExcludeResourceRules)
	assert.Nil(t, vap.Spec.Variables)
	assert.Nil(t, vap.Spec.AuditAnnotations)
	assert.Nil(t, vap.Spec.MatchConditions)

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "vpol-test",
			ParamRef:          &admissionregistrationv1.ParamRef{Name: "cfg"},
			MatchResources:    &admissionregistrationv1.MatchResources{},
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
		},
	}
	DefaultValidatingAdmissionPolicyBinding(binding)
	require.NotNil(t, binding.Spec.ParamRef.ParameterNotFoundAction)
	assert.Equal(t, admissionregistrationv1.DenyAction, *binding.Spec.ParamRef.ParameterNotFoundAction)
	require.NotNil(t, binding.Spec.MatchResources.MatchPolicy)
	assert.Equal(t, admissionregistrationv1.Equivalent, *binding.Spec.MatchResources.MatchPolicy)
}
