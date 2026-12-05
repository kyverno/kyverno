package provider

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	"github.com/stretchr/testify/require"
)

func TestSetStatus(t *testing.T) {
	t.Parallel()
	var pol policiesv1alpha1.AuthorizingPolicy
	SetStatus(&pol, nil)
	require.True(t, *pol.Status.ConditionStatus.Ready)
	require.Empty(t, pol.Status.ConditionStatus.Message)
	SetStatus(&pol, errors.New("bad expression"))
	require.False(t, *pol.Status.ConditionStatus.Ready)
	require.Equal(t, "bad expression", pol.Status.ConditionStatus.Message)
}

func TestSetStatusTruncatesLongErrors(t *testing.T) {
	t.Parallel()
	var pol policiesv1alpha1.AuthorizingPolicy
	SetStatus(&pol, errors.New(strings.Repeat("é", maxConditionMessage)))
	msg := pol.Status.ConditionStatus.Message
	require.LessOrEqual(t, len(msg), maxConditionMessage)
	require.True(t, utf8.ValidString(msg))
	require.True(t, strings.HasSuffix(msg, "(truncated)"))
	require.Equal(t, msg, pol.Status.ConditionStatus.Conditions[0].Message)
}
