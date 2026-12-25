package assert

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name      string
		assertion any
		wantPaths []string
	}{{
		name:      "plain tree",
		assertion: map[string]any{"spec": map[string]any{"user": "alice"}},
	}, {
		name:      "valid expression key",
		assertion: map[string]any{"(object.spec.user.startsWith('system:'))": true},
	}, {
		name:      "valid expression value",
		assertion: map[string]any{"spec": map[string]any{"user": "(string('alice'))"}},
	}, {
		// a field the body may not have still compiles, object is dyn
		name:      "unknown field compiles",
		assertion: map[string]any{"(object.spec.usr.startsWith('x'))": true},
	}, {
		name:      "escaped key is not an expression",
		assertion: map[string]any{`\(not cel\)`: true},
	}, {
		name:      "syntax error in key",
		assertion: map[string]any{"(object.spec.user.startsWith('x)": true},
		wantPaths: []string{"match.(object.spec.user.startsWith('x)"},
	}, {
		name:      "syntax error in nested value",
		assertion: map[string]any{"spec": map[string]any{"user": "(object.)"}},
		wantPaths: []string{"match.spec.user"},
	}, {
		name:      "syntax error in slice item",
		assertion: map[string]any{"spec": map[string]any{"groups": []any{"a", "(1 +)"}}},
		wantPaths: []string{"match.spec.groups[1]"},
	}, {
		name:      "binding on RHS",
		assertion: map[string]any{"spec": "(object) -> x"},
		wantPaths: []string{"match.spec"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := Validate(context.TODO(), field.NewPath("match"), tt.assertion)
			var paths []string
			for _, err := range errs {
				paths = append(paths, err.Field)
			}
			assert.Equal(t, tt.wantPaths, paths)
		})
	}
}
