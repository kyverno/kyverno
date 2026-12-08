package compiler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExceptionActivation(t *testing.T) {
	pod := map[string]any{"kind": "Pod"}
	data := map[string]any{
		NamespaceObjectKey: map[string]any{"name": "default"},
		ObjectKey:          pod,
		OldObjectKey:       nil,
		RequestKey:         map[string]any{"name": "pod"},
	}

	t.Run("without a target the data is used as is", func(t *testing.T) {
		got, err := ExceptionActivation(context.Background(), data)
		require.NoError(t, err)
		assert.Equal(t, data, got)
	})

	t.Run("a target replaces object, oldObject and request in a copy", func(t *testing.T) {
		workload := map[string]any{"kind": "JobSet"}
		ctx := WithExceptionTarget(context.Background(), ExceptionTarget{
			Object:  workload,
			Request: func() (map[string]any, error) { return map[string]any{"name": "jobset"}, nil },
		})
		got, err := ExceptionActivation(ctx, data)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			NamespaceObjectKey: map[string]any{"name": "default"},
			ObjectKey:          workload,
			OldObjectKey:       nil,
			RequestKey:         map[string]any{"name": "jobset"},
		}, got)
		// a missing side is a plain null, not a typed nil map
		assert.Nil(t, got[OldObjectKey])
		// the policy's own data is left untouched
		assert.Equal(t, pod, data[ObjectKey])
		assert.Equal(t, map[string]any{"name": "pod"}, data[RequestKey])
	})

	t.Run("a target without a request keeps the request", func(t *testing.T) {
		ctx := WithExceptionTarget(context.Background(), ExceptionTarget{Object: map[string]any{"kind": "JobSet"}})
		got, err := ExceptionActivation(ctx, data)
		require.NoError(t, err)
		assert.Equal(t, data[RequestKey], got[RequestKey])
	})

	t.Run("a request that cannot be built is an error", func(t *testing.T) {
		ctx := WithExceptionTarget(context.Background(), ExceptionTarget{
			Request: func() (map[string]any, error) { return nil, errors.New("boom") },
		})
		_, err := ExceptionActivation(ctx, data)
		require.EqualError(t, err, "boom")
	})
}
