package imageverify

import (
	"context"
	"strings"
	"testing"
	"time"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	amd64Payload = `{"signed":true,"arch":"amd64"}`
	arm64Payload = `{"signed":true,"arch":"arm64"}`
)

func Test_cached_failure_keeps_reason_and_skips_registry(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], amd64Payload)
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)

	require.Equal(t, int64(0), it.verifyAttestations(it.runtimeWithCache(t, cache)))
	calls := it.notary.calls

	second := it.runtimeWithCache(t, cache)
	require.Equal(t, int64(0), it.verifyAttestations(second))
	assert.Equal(t, calls, it.notary.calls, "a recent failure is not retried")
	diagnostics := strings.Join(second.diagnostics.entries, "\n")
	assert.Contains(t, diagnostics, "platform image "+it.children[1].Digest.String())
}

func (it *indexTest) indexDescriptor(t *testing.T) gcrv1.Descriptor {
	t.Helper()
	desc, err := remote.Head(it.repo.Digest(it.index.String()))
	require.NoError(t, err)
	return *desc
}

func (it *indexTest) runtimeWithCache(t *testing.T, cache imageverifycache.Client) *IvFuncs {
	t.Helper()
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)
	ctx := toggle.NewContext(context.Background(), indexChildrenToggles{enabled: true})
	return NewRuntimeForPolicy(ctx, it.base, imgCtx, cache, NewImageVerificationResults(), nil, "").functions
}
