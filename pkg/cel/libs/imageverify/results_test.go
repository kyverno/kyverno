package imageverify

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestImageVerificationResults_RecordPlatforms(t *testing.T) {
	t.Parallel()
	l := NewImageVerificationResults()
	img := "ghcr.io/kyverno/multiarch:v1"

	l.RecordPlatforms(img, []string{"sha256:a", "sha256:b"}, []string{"sha256:a"})
	verified, attempted := l.Status(img)
	assert.False(t, verified)
	assert.True(t, attempted)
	assert.Equal(t, []string{"sha256:b"}, l.UnverifiedPlatforms(img))

	l.RecordPlatforms(img, []string{"sha256:a", "sha256:b"}, []string{"sha256:b"})
	verified, _ = l.Status(img)
	assert.True(t, verified)
	assert.Empty(t, l.UnverifiedPlatforms(img))

	// The index gained a platform image since the earlier passes.
	l.RecordPlatforms(img, []string{"sha256:a", "sha256:b", "sha256:c"}, nil)
	verified, _ = l.Status(img)
	assert.False(t, verified)
	assert.Equal(t, []string{"sha256:c"}, l.UnverifiedPlatforms(img))
}

func TestImageVerificationResults_StatusDistinguishesNeverCheckedFromFailed(t *testing.T) {
	t.Parallel()
	l := NewImageVerificationResults()

	// never recorded
	verified, attempted := l.Status("ghcr.io/kyverno/unseen:latest")
	assert.False(t, verified)
	assert.False(t, attempted, "an image no expression checked must not look like a failed check")

	l.Record("ghcr.io/kyverno/failed:latest", false)
	verified, attempted = l.Status("ghcr.io/kyverno/failed:latest")
	assert.False(t, verified)
	assert.True(t, attempted, "a failed check must be distinguishable from no check at all")

	l.Record("ghcr.io/kyverno/ok:latest", true)
	verified, attempted = l.Status("ghcr.io/kyverno/ok:latest")
	assert.True(t, verified)
	assert.True(t, attempted)
}

// A policy's expressions all share one set of results, so an image verified by one
// expression must stay verified when a later expression checks it against a
// different attestor and fails. Without this the verdict would depend on the
// order the expressions happen to be written in.
func TestImageVerificationResults_RecordIsMonotonic(t *testing.T) {
	t.Parallel()
	const image = "ghcr.io/kyverno/test-verify-image:signed"

	t.Run("success then failure", func(t *testing.T) {
		t.Parallel()
		l := NewImageVerificationResults()
		l.Record(image, true)
		l.Record(image, false)
		verified, _ := l.Status(image)
		assert.True(t, verified, "a later failed check must not clear an earlier genuine verification")
	})

	t.Run("failure then success", func(t *testing.T) {
		t.Parallel()
		l := NewImageVerificationResults()
		l.Record(image, false)
		l.Record(image, true)
		verified, _ := l.Status(image)
		assert.True(t, verified)
	})
}

// The results are shared by every policy in an admission request, so they must be
// safe to write from more than one goroutine even though policies are evaluated
// sequentially today.
func TestImageVerificationResults_ConcurrentRecordAndStatus(t *testing.T) {
	t.Parallel()
	const image = "ghcr.io/kyverno/test-verify-image:signed"
	l := NewImageVerificationResults()

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			l.Record(image, i%2 == 0)
		}()
		go func() {
			defer wg.Done()
			l.Status(image)
		}()
	}
	wg.Wait()

	verified, attempted := l.Status(image)
	assert.True(t, verified)
	assert.True(t, attempted)
}

// The results are optional at the API boundary, so every method has to tolerate a
// nil receiver rather than panicking inside a CEL function.
func TestImageVerificationResults_NilReceiverIsSafe(t *testing.T) {
	t.Parallel()
	var l *ImageVerificationResults
	assert.NotPanics(t, func() {
		l.Record("ghcr.io/kyverno/test-verify-image:signed", true)
		verified, attempted := l.Status("ghcr.io/kyverno/test-verify-image:signed")
		assert.False(t, verified)
		assert.False(t, attempted)
	})
}

// Checks of one image that see different digests leave it unverified, whatever
// order they are recorded in.
func TestImageVerificationResults_conflicting_digests(t *testing.T) {
	t.Parallel()
	const img = "ghcr.io/kyverno/app:v1"
	for _, order := range [][2]string{{"ghcr.io/kyverno/app@sha256:a", "ghcr.io/kyverno/app@sha256:b"}, {"ghcr.io/kyverno/app@sha256:b", "ghcr.io/kyverno/app@sha256:a"}} {
		l := NewImageVerificationResults()
		l.RecordResolved(img, order[0], true)
		l.Resolve(img, order[1])
		l.RecordPlatforms(img, []string{"sha256:c"}, []string{"sha256:c"})
		verified, attempted := l.Status(img)
		assert.False(t, verified)
		assert.True(t, attempted)
		assert.Empty(t, l.UnverifiedPlatforms(img))
	}

	l := NewImageVerificationResults()
	l.RecordResolved(img, "ghcr.io/kyverno/app@sha256:a", false)
	l.RecordResolved(img, "ghcr.io/kyverno/app@sha256:a", true)
	verified, _ := l.Status(img)
	assert.True(t, verified, "the same digest keeps its results")
}

// A cache hit keeps the reference as the Pod spells it, while a fresh check
// gets the registry's normalized form. The same digest spelled two ways isn't
// a conflict.
func TestImageVerificationResults_same_digest_spelled_differently(t *testing.T) {
	t.Parallel()
	const img = "nginx@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	l := NewImageVerificationResults()
	l.RecordResolved(img, img, true)
	l.RecordResolved(img, "index.docker.io/library/"+img, true)
	verified, attempted := l.Status(img)
	assert.True(t, verified)
	assert.True(t, attempted)
}
