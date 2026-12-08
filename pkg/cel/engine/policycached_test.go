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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var (
	errStatusWriteRejected = errors.New("status write rejected")
	longCompileErr         = errors.New(strings.Repeat("é", 2*maxPolicyCachedMessageLength))
)

func vpolConditionStatus(obj client.Object) *policiesv1beta1.ConditionStatus {
	return &obj.(*policiesv1beta1.ValidatingPolicy).Status.ConditionStatus
}

// newPolicyCachedClient returns a fake client holding policy that rejects the first
// rejectWrites status updates.
func newPolicyCachedClient(t *testing.T, policy *policiesv1beta1.ValidatingPolicy, rejectWrites int) client.Client {
	t.Helper()
	scheme := kruntime.NewScheme()
	require.NoError(t, policiesv1beta1.Install(scheme))
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&policiesv1beta1.ValidatingPolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if rejectWrites > 0 {
					rejectWrites--
					return errStatusWriteRejected
				}
				return c.SubResource(subResource).Update(ctx, obj, opts...)
			},
		}).
		Build()
}

func TestUpdatePolicyCachedCondition(t *testing.T) {
	tests := []struct {
		name         string
		rejectWrites int
		compileErr   error
		wantStatus   metav1.ConditionStatus
	}{
		{name: "failure is written", compileErr: errors.New("boom"), wantStatus: metav1.ConditionFalse},
		{name: "failure is written on retry", rejectWrites: 1, compileErr: errors.New("boom"), wantStatus: metav1.ConditionFalse},
		{
			name:       "long message is truncated to valid UTF-8",
			compileErr: longCompileErr,
			wantStatus: metav1.ConditionFalse,
		},
	}
	// make sure the fixture exercises the UTF-8 handling: a plain byte cut must split a rune
	raw := "Policy failed to compile: " + longCompileErr.Error()
	require.False(t, utf8.ValidString(raw[:maxPolicyCachedMessageLength-3]))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cl := newPolicyCachedClient(t, &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}, tt.rejectWrites)
			key := client.ObjectKey{Name: "p"}

			for i := 0; i <= tt.rejectWrites; i++ {
				var policy policiesv1beta1.ValidatingPolicy
				require.NoError(t, cl.Get(ctx, key, &policy))
				before := policy.DeepCopy()
				err := UpdatePolicyCachedCondition(ctx, cl, &policy, vpolConditionStatus, tt.compileErr)
				assert.Equal(t, before, &policy, "the input policy must not be modified")
				if i < tt.rejectWrites {
					require.ErrorIs(t, err, errStatusWriteRejected)
					continue
				}
				require.NoError(t, err)
			}

			var got policiesv1beta1.ValidatingPolicy
			require.NoError(t, cl.Get(ctx, key, &got))
			cond := meta.FindStatusCondition(got.Status.ConditionStatus.Conditions, string(policiesv1beta1.PolicyConditionTypePolicyCached))
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.LessOrEqual(t, len(cond.Message), maxPolicyCachedMessageLength)
			assert.True(t, utf8.ValidString(cond.Message))
			require.NotNil(t, got.Status.ConditionStatus.Ready)
			assert.False(t, *got.Status.ConditionStatus.Ready)
		})
	}
}
