package cache

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_SetFailure_round_trips_reason(t *testing.T) {
	t.Parallel()
	c := newTestCache(t)
	require.NoError(t, c.SetFailure(testDigestA, testAttestors, testAttestation, "no signed referrer"))

	found, reason, err := c.GetFailure(testDigestA, testAttestors, testAttestation)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "no signed referrer", reason)
}

func Test_failure_entry_is_separate_from_success_entry(t *testing.T) {
	t.Parallel()
	c := newTestCache(t)
	require.NoError(t, c.SetFailure(testDigestA, testAttestors, testAttestation, "failed"))

	found, _, err := c.Get(testDigestA, testAttestors, testAttestation)
	require.NoError(t, err)
	assert.False(t, found, "a failure must never read as a success")

	found, _, err = c.GetFailure(testDigestA, testAttestors, nil)
	require.NoError(t, err)
	assert.False(t, found, "a failed attestation is not a failed signature")

	found, _, err = c.GetFailure(testDigestB, testAttestors, testAttestation)
	require.NoError(t, err)
	assert.False(t, found)
}

func Test_failure_entry_expires_after_failure_ttl(t *testing.T) {
	t.Parallel()
	c := newTestCache(t, WithFailureTTLDuration(50*time.Millisecond))
	require.NoError(t, c.SetFailure(testDigestA, testAttestors, nil, "failed"))
	found, _, err := c.GetFailure(testDigestA, testAttestors, nil)
	require.NoError(t, err)
	require.True(t, found)

	assert.Eventually(t, func() bool {
		found, _, err := c.GetFailure(testDigestA, testAttestors, nil)
		return err == nil && !found
	}, 5*time.Second, 25*time.Millisecond)
}

func Test_zero_failure_ttl_disables_failure_caching(t *testing.T) {
	t.Parallel()
	c := newTestCache(t, WithFailureTTLDuration(0))
	require.NoError(t, c.SetFailure(testDigestA, testAttestors, nil, "failed"))
	found, _, err := c.GetFailure(testDigestA, testAttestors, nil)
	require.NoError(t, err)
	assert.False(t, found)
}

func Test_negative_failure_ttl_is_rejected(t *testing.T) {
	t.Parallel()
	_, err := New(WithFailureTTLDuration(-time.Second))
	assert.Error(t, err)
}

func Test_failure_entry_refuses_tag_references(t *testing.T) {
	t.Parallel()
	c := newTestCache(t)
	require.NoError(t, c.SetFailure(testTagRef, testAttestors, nil, "failed"))
	found, _, err := c.GetFailure(testTagRef, testAttestors, nil)
	require.NoError(t, err)
	assert.False(t, found, "a tag can move, so its failure must not be cached")
}

func Test_failure_reason_is_bounded(t *testing.T) {
	t.Parallel()
	c := newTestCache(t)
	require.NoError(t, c.SetFailure(testDigestA, testAttestors, nil, strings.Repeat("x", 10*maxFailureReason)))
	found, reason, err := c.GetFailure(testDigestA, testAttestors, nil)
	require.NoError(t, err)
	require.True(t, found)
	assert.Len(t, reason, maxFailureReason)
}
