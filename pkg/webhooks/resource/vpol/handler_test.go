package vpol

import (
	"context"
	"testing"

	"github.com/julienschmidt/httprouter"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPolicyNamesFromContext(t *testing.T) {
	tests := []struct {
		name  string
		ctx   context.Context
		want  []string
		empty bool
	}{
		{
			name:  "no params in context",
			ctx:   context.Background(),
			empty: true,
		},
		{
			name:  "empty policies value",
			ctx:   context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: ""}}),
			empty: true,
		},
		{
			name:  "single slash",
			ctx:   context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/"}}),
			empty: true,
		},
		{
			name:  "multiple slashes",
			ctx:   context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "///"}}),
			empty: true,
		},
		{
			name: "single policy",
			ctx:  context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/pol1"}}),
			want: []string{"pol1"},
		},
		{
			name: "single policy with trailing slash",
			ctx:  context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/pol1/"}}),
			want: []string{"pol1"},
		},
		{
			name: "multiple policies with trailing slash",
			ctx:  context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/pol1/pol2/"}}),
			want: []string{"pol1", "pol2"},
		},
	}

	policy := &policiesv1beta1.ValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "test-policy"}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := policyNamesFromContext(tc.ctx)
			if tc.empty {
				assert.Nil(t, got)
				assert.True(t, vpolengine.MatchNames(got...)(policy))
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
