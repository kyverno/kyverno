package imageverify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// latencyImages is an ImageContext whose first Get of an image waits like a
// registry round trip. Like the real one, it keeps one ImageData per image.
type latencyImages struct {
	delay time.Duration
	mu    sync.Mutex
	data  map[string]*imagedataloader.ImageData
	names map[*imagedataloader.ImageData]string
	gets  atomic.Int32
}

func newLatencyImages(delay time.Duration) *latencyImages {
	return &latencyImages{delay: delay, data: map[string]*imagedataloader.ImageData{}, names: map[*imagedataloader.ImageData]string{}}
}

func (l *latencyImages) AddImages(context.Context, []string, []remote.Option, []name.Option) error {
	return nil
}

func (l *latencyImages) Get(_ context.Context, image string, _ []remote.Option, _ []name.Option) (*imagedataloader.ImageData, error) {
	l.mu.Lock()
	if d, ok := l.data[image]; ok {
		l.mu.Unlock()
		return d, nil
	}
	l.mu.Unlock()
	l.gets.Add(1)
	time.Sleep(l.delay)
	l.mu.Lock()
	defer l.mu.Unlock()
	if d, ok := l.data[image]; ok {
		return d, nil
	}
	d := &imagedataloader.ImageData{}
	l.data[image] = d
	l.names[d] = image
	return d, nil
}

func (l *latencyImages) nameOf(d *imagedataloader.ImageData) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.names[d]
}

// latencyVerifier waits like signature fetching, fails for unsigned images, and
// records how many verifications ran at once.
type latencyVerifier struct {
	delay    time.Duration
	images   *latencyImages
	unsigned map[string]bool
	calls    atomic.Int32
	inflight atomic.Int32
	peak     atomic.Int32
}

func (v *latencyVerifier) VerifyImageSignature(_ context.Context, img *imagedataloader.ImageData, _ *policiesv1beta1.Attestor) error {
	v.calls.Add(1)
	now := v.inflight.Add(1)
	defer v.inflight.Add(-1)
	for {
		peak := v.peak.Load()
		if now <= peak || v.peak.CompareAndSwap(peak, now) {
			break
		}
	}
	time.Sleep(v.delay)
	if image := v.images.nameOf(img); v.unsigned[image] {
		return fmt.Errorf("no signatures found for %s", image)
	}
	return nil
}

func (v *latencyVerifier) VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, *policiesv1beta1.Attestation, *policiesv1beta1.Attestor) error {
	return errors.New("not used")
}

type prefetchRun struct {
	counts      []any
	diagnostics string
	verified    []bool
	calls       int32
	peak        int32
	elapsed     time.Duration
}

// runPodImages evaluates, like an image validating policy would for a pod,
// images.map(i, verifyImageSignatures(i, attestors)) and returns what it saw.
// concurrency < 2 is today's behaviour; otherwise the prefetch runs first.
func runPodImages(t *testing.T, images []string, unsigned map[string]bool, fetchDelay, verifyDelay time.Duration, concurrency, evaluations int) prefetchRun {
	t.Helper()
	env, err := cel.NewEnv(Lib(), cel.Variable("images", cel.ListType(cel.StringType)), cel.Variable("attestors", cel.ListType(cel.DynType)))
	require.NoError(t, err)
	ast, issues := env.Compile(`images.map(i, verifyImageSignatures(i, attestors))`)
	require.NoError(t, issues.Err())
	program, err := env.Program(ast)
	require.NoError(t, err)

	policy := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "pod-images", UID: "pod-images"}}
	ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, nil, env.CELTypeAdapter(), nil)
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0))
	require.NoError(t, err)
	results := NewImageVerificationResults()
	imgs := newLatencyImages(fetchDelay)
	verifier := &latencyVerifier{delay: verifyDelay, images: imgs, unsigned: unsigned}
	r := NewRuntimeForPolicy(context.Background(), ivFuncs, imgs, cache, results)
	r.functions.cosignVerifier = verifier
	attestors := []policiesv1beta1.Attestor{{Name: "cosign-key", Cosign: &policiesv1beta1.Cosign{}}}

	run := prefetchRun{}
	start := time.Now()
	r.PrefetchImageSignatures(images, attestors, concurrency)
	for range evaluations {
		r.BeginValidation()
		out, _, err := program.Eval(map[string]any{RuntimeKey: r, "images": images, "attestors": attestors})
		require.NoError(t, err)
		native, err := out.ConvertToNative(sliceOfAny)
		require.NoError(t, err)
		run.counts = native.([]any)
		run.diagnostics = r.VerificationDiagnostics()
	}
	run.elapsed = time.Since(start)
	for _, image := range images {
		verified, _ := results.Status(image)
		run.verified = append(run.verified, verified)
	}
	run.calls = verifier.calls.Load()
	run.peak = verifier.peak.Load()
	return run
}

var sliceOfAny = reflect.TypeOf([]any{})

func podImages(n int) ([]string, map[string]bool) {
	images := make([]string, 0, n)
	unsigned := map[string]bool{}
	for i := range n {
		image := fmt.Sprintf("registry.example.com/client-%02d:1.0.%d", i, i)
		images = append(images, image)
		if i%4 == 3 {
			unsigned[image] = true
		}
	}
	return images, unsigned
}

func TestPrefetchSameOutcome(t *testing.T) {
	t.Parallel()
	images, unsigned := podImages(20)
	const fetch, verify = 40 * time.Millisecond, 40 * time.Millisecond

	sequential := runPodImages(t, images, unsigned, fetch, verify, 1, 1)
	parallel := runPodImages(t, images, unsigned, fetch, verify, 10, 1)

	require.Equal(t, sequential.counts, parallel.counts, "per-image results must not change")
	require.Equal(t, sequential.diagnostics, parallel.diagnostics, "diagnostics must keep CEL's order")
	require.NotEmpty(t, parallel.diagnostics)
	require.Equal(t, sequential.verified, parallel.verified, "request-wide verification results must not change")
	require.Equal(t, int32(20), sequential.calls)
	require.Equal(t, int32(20), parallel.calls, "a prefetched image must not be verified again")
	require.Equal(t, int32(1), sequential.peak)
	require.LessOrEqual(t, parallel.peak, int32(10), "concurrency must be bounded")
	require.Greater(t, parallel.peak, int32(1))
	t.Logf("20 images: sequential %s, parallel(10) %s", sequential.elapsed.Round(time.Millisecond), parallel.elapsed.Round(time.Millisecond))
}

func TestPrefetchResultUsedOnce(t *testing.T) {
	t.Parallel()
	images, unsigned := podImages(6)
	sequential := runPodImages(t, images, unsigned, time.Millisecond, time.Millisecond, 1, 2)
	parallel := runPodImages(t, images, unsigned, time.Millisecond, time.Millisecond, 4, 2)
	// a second evaluation verifies again, with or without prefetching
	require.Equal(t, int32(12), sequential.calls)
	require.Equal(t, int32(12), parallel.calls)
	require.Equal(t, sequential.counts, parallel.counts)
	require.Equal(t, sequential.diagnostics, parallel.diagnostics)
}

func TestPrefetchDisabled(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(Lib())
	require.NoError(t, err)
	policy := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "off", UID: "off"}}
	ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, nil, env.CELTypeAdapter(), nil)
	images, _ := podImages(5)
	imgs := newLatencyImages(0)
	verifier := &latencyVerifier{images: imgs}
	r := NewRuntimeForPolicy(context.Background(), ivFuncs, imgs, nil, NewImageVerificationResults())
	r.functions.cosignVerifier = verifier
	attestors := []policiesv1beta1.Attestor{{Name: "cosign-key", Cosign: &policiesv1beta1.Cosign{}}}
	for _, n := range []int{0, 1} {
		r.PrefetchImageSignatures(images, attestors, n)
	}
	r.PrefetchImageSignatures(images[:1], attestors, 10)
	require.Zero(t, verifier.calls.Load())
	require.Zero(t, imgs.gets.Load())
}

// TestPrefetchDemo replays the latencies of a registry pull-through cache: about
// 1.5s to resolve an image that is not cached yet, and about 1.5s for its
// signature. Timing is only logged, never asserted. Opt in with KYVERNO_PREFETCH_DEMO=1;
// KYVERNO_PREFETCH_DEMO_IMAGES and KYVERNO_PREFETCH_DEMO_CONCURRENCY tune it.
func TestPrefetchDemo(t *testing.T) {
	if os.Getenv("KYVERNO_PREFETCH_DEMO") == "" {
		t.Skip("set KYVERNO_PREFETCH_DEMO=1 to run")
	}
	n, concurrency := 20, 10
	if v, err := strconv.Atoi(os.Getenv("KYVERNO_PREFETCH_DEMO_IMAGES")); err == nil {
		n = v
	}
	if v, err := strconv.Atoi(os.Getenv("KYVERNO_PREFETCH_DEMO_CONCURRENCY")); err == nil {
		concurrency = v
	}
	images, unsigned := podImages(n)
	const fetch, verify = 1500 * time.Millisecond, 1500 * time.Millisecond
	sequential := runPodImages(t, images, unsigned, fetch, verify, 1, 1)
	parallel := runPodImages(t, images, unsigned, fetch, verify, concurrency, 1)
	require.Equal(t, sequential.counts, parallel.counts)
	require.Equal(t, sequential.diagnostics, parallel.diagnostics)
	t.Logf("%d images, %d unsigned, 1.5s fetch + 1.5s signature per image", n, len(unsigned))
	t.Logf("  today (one image at a time): %s", sequential.elapsed.Round(10*time.Millisecond))
	t.Logf("  prefetch, %d in parallel:     %s", concurrency, parallel.elapsed.Round(10*time.Millisecond))
	t.Logf("  same per-image results: %v", parallel.counts)
}

// attestorSetCache is a verification cache that remembers which attestor lists
// (by name) were cached for an image, matching the real cache's exact-list keys.
type attestorSetCache struct {
	entries map[string]bool
}

func attestorSetKey(image string, attestors []policiesv1beta1.Attestor) string {
	key := image
	for _, a := range attestors {
		key += "|" + a.Name
	}
	return key
}

func (c *attestorSetCache) Get(image string, attestors []policiesv1beta1.Attestor, _ *policiesv1beta1.Attestation) (bool, map[string][]byte, error) {
	return c.entries[attestorSetKey(image, attestors)], nil, nil
}

func (c *attestorSetCache) Set(image string, attestors []policiesv1beta1.Attestor, _ *policiesv1beta1.Attestation, _ map[string][]byte) (bool, error) {
	c.entries[attestorSetKey(image, attestors)] = true
	return true, nil
}

func TestPrefetchSkipsCachedImages(t *testing.T) {
	t.Parallel()
	cosignA := policiesv1beta1.Attestor{Name: "a", Cosign: &policiesv1beta1.Cosign{}}
	cosignB := policiesv1beta1.Attestor{Name: "b", Cosign: &policiesv1beta1.Cosign{}}
	both := []policiesv1beta1.Attestor{cosignA, cosignB}
	images, _ := podImages(4)
	tests := []struct {
		name string
		// attestor lists already cached for every image
		cached [][]policiesv1beta1.Attestor
		// verifications the prefetch is expected to run
		calls int32
	}{
		{name: "nothing cached", calls: int32(2 * len(images))},
		{name: "cached for all attestors", cached: [][]policiesv1beta1.Attestor{both}},
		// a validation calling verifyImageSignatures(image, [attestors.a]) is served from this entry
		{name: "cached for one attestor", cached: [][]policiesv1beta1.Attestor{{cosignA}}},
		{name: "cached for the other attestor", cached: [][]policiesv1beta1.Attestor{{cosignB}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env, err := cel.NewEnv(Lib())
			require.NoError(t, err)
			policy := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cached", UID: "cached"}}
			ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, nil, env.CELTypeAdapter(), nil)
			cache := &attestorSetCache{entries: map[string]bool{}}
			for _, image := range images {
				for _, attestors := range tt.cached {
					_, err := cache.Set(image, attestors, nil, nil)
					require.NoError(t, err)
				}
			}
			imgs := newLatencyImages(0)
			verifier := &latencyVerifier{images: imgs}
			r := NewRuntimeForPolicy(context.Background(), ivFuncs, imgs, cache, NewImageVerificationResults())
			r.functions.cosignVerifier = verifier
			r.PrefetchImageSignatures(images, both, 4)
			require.Equal(t, tt.calls, verifier.calls.Load())
			if tt.calls == 0 {
				require.Zero(t, imgs.gets.Load(), "a cached image must not be fetched")
			}
		})
	}
}

// panickingVerifier panics for one image and records the images it verified.
type panickingVerifier struct {
	images *latencyImages
	panics string
	mu     sync.Mutex
	done   map[string]bool
}

func (v *panickingVerifier) VerifyImageSignature(_ context.Context, img *imagedataloader.ImageData, _ *policiesv1beta1.Attestor) error {
	image := v.images.nameOf(img)
	if image == v.panics {
		panic("verifier bug")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.done[image] = true
	return nil
}

func (v *panickingVerifier) VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, *policiesv1beta1.Attestation, *policiesv1beta1.Attestor) error {
	return errors.New("not used")
}

// TestPrefetchRecoversFromPanic checks that a panic while prefetching one image
// does not take the process down, leaves no result for that image, and does not
// stop the other images from being prefetched.
func TestPrefetchRecoversFromPanic(t *testing.T) {
	t.Parallel()
	env, err := cel.NewEnv(Lib())
	require.NoError(t, err)
	policy := &policiesv1beta1.ImageValidatingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "panic", UID: "panic"}}
	ivFuncs := mustNewIvFuncs(t, logr.Discard(), policy, nil, env.CELTypeAdapter(), nil)
	images, _ := podImages(4)
	imgs := newLatencyImages(0)
	verifier := &panickingVerifier{images: imgs, panics: images[1], done: map[string]bool{}}
	r := NewRuntimeForPolicy(context.Background(), ivFuncs, imgs, nil, NewImageVerificationResults())
	r.functions.cosignVerifier = verifier
	attestor := policiesv1beta1.Attestor{Name: "cosign-key", Cosign: &policiesv1beta1.Cosign{}}

	require.NotPanics(t, func() { r.PrefetchImageSignatures(images, []policiesv1beta1.Attestor{attestor}, 4) })
	for i, image := range images {
		key, ok := prefetchKey(image, attestor)
		require.True(t, ok)
		_, found := r.functions.prefetched.take(key)
		require.Equal(t, i != 1, found, image)
		require.Equal(t, i != 1, verifier.done[image], image)
	}
}
