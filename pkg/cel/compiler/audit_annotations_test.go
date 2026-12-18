package compiler

import (
	"testing"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/stretchr/testify/assert"
)

func TestConvertAuditAnnotationValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   ref.Val
		want    string
		wantErr bool
	}{
		{name: "null", value: types.NullValue},
		{name: "empty string", value: types.String("")},
		{name: "string", value: types.String("value"), want: "value"},
		{name: "invalid type", value: types.Int(1), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ConvertAuditAnnotationValue(tt.value)
			assert.Equal(t, tt.want, got)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
