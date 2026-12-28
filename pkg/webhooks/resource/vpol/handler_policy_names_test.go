package vpol

import (
	"context"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/stretchr/testify/assert"
)

func TestPolicyNamesFromContext(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{name: "no params", ctx: context.Background(), want: nil},
		{name: "empty value", ctx: context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: ""}}), want: nil},
		{name: "slash only", ctx: context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/"}}), want: nil},
		{name: "multiple slashes", ctx: context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "///"}}), want: nil},
		{name: "single policy", ctx: context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/pol"}}), want: []string{"pol"}},
		{name: "trailing slash", ctx: context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/pol/"}}), want: []string{"pol"}},
		{name: "multiple policies", ctx: context.WithValue(context.Background(), httprouter.ParamsKey, httprouter.Params{{Key: "policies", Value: "/pol-a/pol-b/"}}), want: []string{"pol-a", "pol-b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, policyNamesFromContext(tc.ctx))
		})
	}
}
