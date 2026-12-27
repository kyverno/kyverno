package utils

import (
	"context"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/stretchr/testify/assert"
)

func TestPolicyNamesFromContext(t *testing.T) {
	tests := []struct {
		name   string
		params httprouter.Params
		want   []string
	}{
		{
			name: "no params in context",
			want: nil,
		},
		{
			name:   "empty policies param",
			params: httprouter.Params{{Key: "policies", Value: ""}},
			want:   nil,
		},
		{
			name:   "slash-only policies param",
			params: httprouter.Params{{Key: "policies", Value: "/"}},
			want:   nil,
		},
		{
			name:   "multiple slashes only",
			params: httprouter.Params{{Key: "policies", Value: "///"}},
			want:   nil,
		},
		{
			name:   "single policy with leading and trailing slashes",
			params: httprouter.Params{{Key: "policies", Value: "/pol/"}},
			want:   []string{"pol"},
		},
		{
			name:   "multiple policies",
			params: httprouter.Params{{Key: "policies", Value: "/pol-a/pol-b/"}},
			want:   []string{"pol-a", "pol-b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.params != nil {
				ctx = context.WithValue(ctx, httprouter.ParamsKey, tt.params)
			}
			assert.Equal(t, tt.want, PolicyNamesFromContext(ctx))
		})
	}
}
