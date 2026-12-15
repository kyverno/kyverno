package imageverify

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedNotary is a notary fake that tracks how many signature checks run at the
// same time. The first checks wait until gate of them are running, so a missing
// concurrency limit shows up as more than gate running at once, without sleeps.
type gatedNotary struct {
	fakeNotary
	mu       sync.Mutex
	cond     *sync.Cond
	gate     int
	opened   bool
	fail     bool
	active   int
	peak     int
	started  int
	finished int
}

func newGatedNotary(gate int, fail bool) *gatedNotary {
	n := &gatedNotary{gate: gate, fail: fail}
	n.cond = sync.NewCond(&n.mu)
	return n
}

func (n *gatedNotary) VerifyImageSignature(context.Context, *imagedataloader.ImageData, string, string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.started++
	n.active++
	n.peak = max(n.peak, n.active)
	if n.active >= n.gate {
		n.opened = true
		n.cond.Broadcast()
	}
	for !n.opened && !n.fail {
		n.cond.Wait()
	}
	n.active--
	n.finished++
	if n.fail {
		return errors.New("no signature")
	}
	return nil
}

// newWideIndexTest pushes an index with count platform images, tagged wide.
func newWideIndexTest(t *testing.T, count int, notary notaryImageVerifier) *indexTest {
	t.Helper()
	it := newIndexTest(t, false)
	var idx gcrv1.ImageIndex = empty.Index
	for i := range count {
		img, err := random.Image(8, 1)
		require.NoError(t, err)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Descriptor: gcrv1.Descriptor{Platform: &gcrv1.Platform{OS: "linux", Architecture: "amd64", Variant: fmt.Sprintf("v%d", i)}}})
	}
	require.NoError(t, remote.WriteIndex(it.repo.Tag("wide"), idx))
	digest, err := idx.Digest()
	require.NoError(t, err)
	it.image = it.repo.Digest(digest.String()).String()
	it.base.notaryVerifier = notary
	return it
}

func Test_platform_images_verify_at_most_four_at_a_time(t *testing.T) {
	t.Parallel()
	notary := newGatedNotary(maxIndexChildConcurrency, false)
	it := newWideIndexTest(t, 2*maxIndexChildConcurrency, &indexDigestFails{notary})

	assert.Equal(t, int64(1), it.verifySignatures(it.runtime(t, true)))
	assert.Equal(t, maxIndexChildConcurrency, notary.peak, "the limit is reached and not exceeded")
	assert.Equal(t, 2*maxIndexChildConcurrency, notary.finished, "every platform image is verified")
}

// After a platform image fails, the platform images still queued don't start.
func Test_platform_images_stop_after_a_failure(t *testing.T) {
	t.Parallel()
	notary := newGatedNotary(1, true)
	it := newWideIndexTest(t, 2*maxIndexChildConcurrency, &indexDigestFails{notary})

	assert.Equal(t, int64(0), it.verifySignatures(it.runtime(t, true)))
	assert.LessOrEqual(t, notary.started, maxIndexChildConcurrency, "only the checks already running when the first one failed")
}

// indexDigestFails fails the index digest check without counting it, and passes
// the platform image checks to the wrapped fake.
type indexDigestFails struct {
	*gatedNotary
}

func (n *indexDigestFails) VerifyImageSignature(ctx context.Context, img *imagedataloader.ImageData, certs, tsaCerts string) error {
	if img.ImageIndex != nil {
		return errors.New("no signature")
	}
	return n.gatedNotary.VerifyImageSignature(ctx, img, certs, tsaCerts)
}
