package internal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenreportsFlagDefault(t *testing.T) {
	t.Parallel()
	f := initOpenreportsFlagSet().Lookup("openreportsEnabled")
	require.NotNil(t, f)
	assert.Equal(t, "true", f.DefValue)
}
