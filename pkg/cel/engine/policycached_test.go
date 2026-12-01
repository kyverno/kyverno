package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func vpolConditionStatus(obj client.Object) *policiesv1beta1.ConditionStatus {
	return &obj.(*policiesv1beta1.ValidatingPolicy).Status.ConditionStatus
}

func TestUpdatePolicyCachedCondition_TruncatesMessage(t *testing.T) {
	scheme := kruntime.NewScheme()
	require.NoError(t, policiesv1beta1.Install(scheme))
	policy := &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).
		WithStatusSubresource(&policiesv1beta1.ValidatingPolicy{}).Build()
	ctx := context.Background()
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(policy), policy))
	before := policy.DeepCopy()

	// multi-byte runes make sure the cut never leaves invalid UTF-8 behind
	compileErr := errors.New(strings.Repeat("é", 2*maxPolicyCachedMessageLength))
	require.NoError(t, UpdatePolicyCachedCondition(ctx, cl, policy, vpolConditionStatus, compileErr))
	assert.Equal(t, before, policy, "the input policy must not be modified")

	var got policiesv1beta1.ValidatingPolicy
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(policy), &got))
	cond := meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
	require.NotNil(t, cond)
	assert.LessOrEqual(t, len(cond.Message), maxPolicyCachedMessageLength)
	assert.True(t, utf8.ValidString(cond.Message))
	assert.True(t, strings.HasSuffix(cond.Message, "..."))
}
