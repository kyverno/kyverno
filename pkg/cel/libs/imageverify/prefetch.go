package imageverify

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imagecredentials "github.com/kyverno/kyverno/pkg/image/verification/credentials"
	"github.com/kyverno/sdk/extensions/imagedataloader"
)

// prefetchConcurrency is the number of images whose signatures are verified in
// parallel before a policy's validations run. 0 or 1 disables prefetching, which
// keeps the original one-image-at-a-time behaviour.
var prefetchConcurrency atomic.Int64

// SetPrefetchConcurrency sets how many images are verified in parallel ahead of
// CEL evaluation. Values below 2 disable prefetching.
func SetPrefetchConcurrency(n int) {
	prefetchConcurrency.Store(int64(n))
}

// PrefetchConcurrency returns the configured prefetch concurrency.
func PrefetchConcurrency() int {
	return int(prefetchConcurrency.Load())
}

// prefetchStore holds signature verification outcomes computed ahead of CEL
// evaluation, keyed by image and attestor. It belongs to a single admission
// request (see NewRuntimeForPolicy). A result is consumed once: a later call for
// the same image and attestor verifies again, exactly as it did before
// prefetching existed.
type prefetchStore struct {
	mu      sync.Mutex
	results map[string]error
}

func newPrefetchStore() *prefetchStore {
	return &prefetchStore{results: map[string]error{}}
}

func (s *prefetchStore) put(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[key] = err
}

func (s *prefetchStore) take(key string) (error, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err, found := s.results[key]
	if found {
		delete(s.results, key)
	}
	return err, found
}

// prefetchKey identifies one image and one fully resolved attestor. The attestor
// is keyed by its whole content, so a result is only reused for exactly the
// attestor it was computed with.
func prefetchKey(image string, attestor v1beta1.Attestor) (string, bool) {
	b, err := json.Marshal(attestor)
	if err != nil {
		return "", false
	}
	return image + "\x00" + string(b), true
}

// PrefetchImageSignatures verifies the signatures of images against attestors
// with up to concurrency images in flight, and keeps the outcomes for the
// verifyImageSignatures calls that CEL makes afterwards, one image at a time.
//
// Only the registry and verification work moves earlier. Everything that has an
// order or is visible in the result - verification diagnostics, the
// request-wide verification results, the verification cache - is still done by
// verifyImageSignatures when CEL calls it, in CEL's order. Attestors of a single
// image are verified sequentially, because they share that image's ImageData.
//
// Failures are not reported here: a failed fetch leaves nothing behind, and the
// later call fetches again and reports the error as it always did.
func (r Runtime) PrefetchImageSignatures(images []string, attestors []v1beta1.Attestor, concurrency int) {
	f := r.functions
	if f == nil || f.prefetched == nil || f.imgCtx == nil || concurrency < 2 || len(images) < 2 || len(attestors) == 0 {
		return
	}
	scoped, scopeErrs := imagecredentials.ScopeAttestors(f.policy, attestors)
	if len(scopeErrs) != 0 {
		// leave it to verifyImageSignatures, which reports the error
		return
	}
	var usable []v1beta1.Attestor
	for _, attestor := range scoped {
		if attestor.IsCosign() || attestor.IsNotary() {
			usable = append(usable, attestor)
		}
	}
	if len(usable) == 0 {
		return
	}
	ctx := f.requestContext()
	seen := make(map[string]struct{}, len(images))
	// never more slots than images, whatever the configured concurrency
	sem := make(chan struct{}, min(concurrency, len(images)))
	var wg sync.WaitGroup
	for _, image := range images {
		if _, dup := seen[image]; dup {
			continue
		}
		seen[image] = struct{}{}
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// A panic in this goroutine would not be recovered by the request
			// handler and would stop the process. Drop the prefetch instead:
			// verifyImageSignatures then verifies the image on the request
			// goroutine, as it does without prefetching.
			defer func() {
				if r := recover(); r != nil {
					f.logger.Error(fmt.Errorf("panic: %v", r), "prefetch: signature verification panicked, verification will retry", "image", image)
				}
			}()
			f.prefetchImage(ctx, image, usable)
		}()
	}
	wg.Wait()
}

func (f *IvFuncs) prefetchImage(ctx context.Context, image string, attestors []v1beta1.Attestor) {
	if ctx.Err() != nil {
		return
	}
	if f.cached(image, attestors) {
		// verifyImageSignatures will be served from the cache
		return
	}
	img, err := f.imgCtx.Get(ctx, image, WithRequestContext(ctx, f.authOpts), f.nameOpts)
	if err != nil {
		f.logger.V(4).Info("prefetch: failed to get image data, verification will retry", "image", image, "error", err)
		return
	}
	for _, attestor := range attestors {
		key, ok := prefetchKey(image, attestor)
		if !ok {
			continue
		}
		f.prefetched.put(key, f.verifyAttestorSignature(ctx, img, attestor))
	}
}

// cached reports whether the verification cache already holds a result for the
// image that a verifyImageSignatures call could be served from. The cache is keyed
// on the exact attestor list of the call, and a validation may pass all of the
// policy's attestors or just one of them (for example [attestors.cosign]), so
// both forms are probed. On a hit the image is left to verifyImageSignatures,
// which is then sequential for that image at worst, never wrong.
func (f *IvFuncs) cached(image string, attestors []v1beta1.Attestor) bool {
	if f.ivCache == nil {
		return false
	}
	if found, _, err := f.ivCache.Get(image, attestors, nil); err == nil && found {
		return true
	}
	if len(attestors) < 2 {
		return false
	}
	for i := range attestors {
		if found, _, err := f.ivCache.Get(image, attestors[i:i+1], nil); err == nil && found {
			return true
		}
	}
	return false
}

// verifyAttestorSignature runs one attestor's signature verification against
// one image. It is shared by the prefetch and by verifyImageSignatures.
func (f *IvFuncs) verifyAttestorSignature(ctx context.Context, img *imagedataloader.ImageData, attestor v1beta1.Attestor) error {
	if attestor.IsCosign() {
		return f.cosignVerifier.VerifyImageSignature(ctx, img, &attestor)
	}
	var certs, tsaCerts string
	if attestor.Notary.Certs != nil {
		certs = attestor.Notary.Certs.Value
	}
	if attestor.Notary.TSACerts != nil {
		tsaCerts = attestor.Notary.TSACerts.Value
	}
	return f.notaryVerifier.VerifyImageSignature(ctx, img, certs, tsaCerts)
}

// signatureResult returns the prefetched outcome for image and attestor when
// there is one, and otherwise verifies now.
func (f *IvFuncs) signatureResult(ctx context.Context, image string, img *imagedataloader.ImageData, attestor v1beta1.Attestor) error {
	if f.prefetched != nil {
		if key, ok := prefetchKey(image, attestor); ok {
			if err, found := f.prefetched.take(key); found {
				f.logger.V(4).Info("using prefetched signature verification result", "image", image, "attestor", attestor.Name)
				return err
			}
		}
	}
	return f.verifyAttestorSignature(ctx, img, attestor)
}
