package variables

import (
	"reflect"
	"testing"
)

func Test_unflatten(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]interface{}
		want map[string]interface{}
	}{
		{
			name: "flat to nested",
			in: map[string]interface{}{
				"a.b": "v",
			},
			want: map[string]interface{}{
				"a": map[string]interface{}{
					"b": "v",
				},
			},
		},
		{
			name: "already nested",
			in: map[string]interface{}{
				"a": map[string]interface{}{
					"b": "v",
				},
			},
			want: map[string]interface{}{
				"a": map[string]interface{}{
					"b": "v",
				},
			},
		},
		{
			name: "deep path",
			in: map[string]interface{}{
				"a.b.c": "v",
			},
			want: map[string]interface{}{
				"a": map[string]interface{}{
					"b": map[string]interface{}{
						"c": "v",
					},
				},
			},
		},
		{
			name: "conflict nested wins",
			in: map[string]interface{}{
				"a.b": "flat",
				"a": map[string]interface{}{
					"b": "nested",
				},
			},
			want: map[string]interface{}{
				"a": map[string]interface{}{
					"b": "nested",
				},
			},
		},
		{
			name: "nil input",
			in:   nil,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unflatten(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("unflatten() = %v, want %v", got, tt.want)
			}
		})
	}
}
