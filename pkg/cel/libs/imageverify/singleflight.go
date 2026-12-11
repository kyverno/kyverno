package imageverify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"golang.org/x/sync/singleflight"
)

const defaultFlightTimeout = 2 * time.Minute

type flightEntry struct {
	waiters int
	ctx     context.Context //nolint:containedctx
	cancel  context.CancelFunc
}

type flightGroup struct {
	group  singleflight.Group
	mu     sync.Mutex
	active map[string]*flightEntry
}

// defaultVerifyFlights coalesces concurrent in-flight registry and verification
// calls across policies and admission requests in the same process.
var defaultVerifyFlights = &flightGroup{}

type flightDiag struct {
	attestor string
	err      error
}

type signatureFlightResult struct {
	count int
	diags []flightDiag
}

type attestationFlightResult struct {
	count          int
	diags          []flightDiag
	intotoPayloads map[string][]byte
	referrers      []gcrv1.Descriptor
}

func isRealImageContext(imgCtx imagedataloader.ImageContext) bool {
	return strings.Contains(fmt.Sprintf("%T", imgCtx), "imagedataloader.")
}

func (f *IvFuncs) flightGroup() *flightGroup {
	if f.flights != nil && f.flights != defaultVerifyFlights {
		return f.flights
	}
	// Only coalesce across the process-wide default group when using the real
	// imagedataloader.ImageContext; unit tests that swap in mock ImageContext
	// implementations expect per-call isolation.
	if !isRealImageContext(f.imgCtx) {
		return nil
	}
	if f.flights != nil {
		return f.flights
	}
	return defaultVerifyFlights
}

// doSingleflight executes fn at most once for concurrent callers sharing key.
// Each caller waits on its own ctx without cancelling the shared flight while
// peer waiters remain; if all waiters cancel, the shared flight context is
// cancelled and the key is forgotten immediately.
func doSingleflight[T any](ctx context.Context, fg *flightGroup, key string, fn func(context.Context) (T, error)) (T, bool, error) {
	if fg == nil || key == "" {
		v, err := fn(ctx)
		return v, false, err
	}

	fg.mu.Lock()
	if fg.active == nil {
		fg.active = make(map[string]*flightEntry)
	}
	entry := fg.active[key]
	if entry == nil {
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultFlightTimeout)
		flightCtx = cosign.WithFreshCandidateStore(flightCtx)
		entry = &flightEntry{
			ctx:    flightCtx,
			cancel: cancel,
		}
		fg.active[key] = entry
	}
	entry.waiters++
	ch := fg.group.DoChan(key, func() (any, error) {
		defer func() {
			fg.mu.Lock()
			if fg.active[key] == entry {
				delete(fg.active, key)
			}
			fg.mu.Unlock()
			// Keep entry.ctx alive briefly after completion because imagedataloader
			// retains the first request's context on cached ImageData for subsequent
			// extractPayload calls in the same evaluation.
			time.AfterFunc(defaultFlightTimeout, entry.cancel)
		}()
		var (
			res T
			err error
		)
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("singleflight function panicked: %v", r)
				}
			}()
			res, err = fn(entry.ctx)
		}()
		return res, err
	})
	fg.mu.Unlock()

	select {
	case <-ctx.Done():
		fg.mu.Lock()
		entry.waiters--
		if entry.waiters == 0 {
			if fg.active[key] == entry {
				delete(fg.active, key)
				fg.group.Forget(key)
			}
			entry.cancel()
		}
		fg.mu.Unlock()
		var zero T
		return zero, false, ctx.Err()
	case res := <-ch:
		fg.mu.Lock()
		entry.waiters--
		if entry.waiters == 0 && fg.active[key] == entry {
			delete(fg.active, key)
		}
		fg.mu.Unlock()
		if res.Err != nil {
			var zero T
			return zero, res.Shared, res.Err
		}
		val, _ := res.Val.(T)
		return val, res.Shared, nil
	}
}

func canonicalImageKey(imageRef string) string {
	d, err := name.NewDigest(imageRef)
	if err != nil {
		// Do not share verification or metadata flights across ImageContexts
		// on a mutable tag alone; two contexts can hold different digests.
		return ""
	}
	return d.Name()
}

func canonicalizeAttestorForFlight(attestor v1beta1.Attestor) v1beta1.Attestor {
	material := *attestor.DeepCopy()
	// Keep Name in the flight key because replayed diagnostics are caller-specific.
	if material.Cosign != nil {
		if material.Cosign.Key != nil {
			material.Cosign.Key.Expression = ""
		}
		if material.Cosign.Certificate != nil {
			if material.Cosign.Certificate.Certificate != nil {
				material.Cosign.Certificate.Certificate.Expression = ""
			}
			if material.Cosign.Certificate.CertificateChain != nil {
				material.Cosign.Certificate.CertificateChain.Expression = ""
			}
		}
		if material.Cosign.TrustedRoot != nil {
			material.Cosign.TrustedRoot.Expression = ""
		}
	}
	if material.Notary != nil {
		if material.Notary.Certs != nil {
			material.Notary.Certs.Expression = ""
		}
		if material.Notary.TSACerts != nil {
			material.Notary.TSACerts.Expression = ""
		}
	}
	return material
}

func hashFlightJSON(v any) (string, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func writeFlightKeyPart(b *strings.Builder, part string) {
	fmt.Fprintf(b, "%d:%s|", len(part), part)
}

func credentialScopeKey(creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike) (string, error) {
	var ns string
	if policy != nil {
		ns = policy.GetNamespace()
	}
	if creds == nil {
		return ns + ":", nil
	}
	credsHash, err := hashFlightJSON(creds)
	if err != nil {
		return "", err
	}
	return ns + ":" + credsHash, nil
}

func signatureFlightKey(imageRef string, attestors []v1beta1.Attestor, creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike, imgCtx imagedataloader.ImageContext) string {
	return buildFlightKey("sig", imageRef, attestors, nil, creds, policy, imgCtx, true, true)
}

func attestationFlightKey(imageRef string, attestors []v1beta1.Attestor, attestation v1beta1.Attestation, creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike, imgCtx imagedataloader.ImageContext) string {
	return buildFlightKey("att", imageRef, attestors, &attestation, creds, policy, imgCtx, false, true)
}

func imageDataFlightKey(imageRef string, creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike, imgCtx imagedataloader.ImageContext) string {
	// Require exact imageRef match for getImageData so callers never receive
	// another caller's input string in metadata.image.
	if canonicalImageKey(imageRef) == "" {
		return ""
	}
	return buildFlightKey("imgdata", imageRef, nil, nil, creds, policy, imgCtx, true, false)
}

func buildFlightKey(kind, imageRef string, attestors []v1beta1.Attestor, attestation *v1beta1.Attestation, creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike, imgCtx imagedataloader.ImageContext, sortAttestors, canonicalizeImg bool) string {
	imageKey := imageRef
	if canonicalizeImg {
		imageKey = canonicalImageKey(imageRef)
		if imageKey == "" {
			return ""
		}
	}
	credKey, err := credentialScopeKey(creds, policy)
	if err != nil {
		return ""
	}
	var attestationDigest string
	if attestation != nil {
		definition := *attestation
		definition.Name = ""
		digest, err := hashFlightJSON(definition)
		if err != nil {
			return ""
		}
		attestationDigest = digest
	}
	digests := make([]string, 0, len(attestors))
	for _, attestor := range attestors {
		digest, err := hashFlightJSON(canonicalizeAttestorForFlight(attestor))
		if err != nil {
			return ""
		}
		digests = append(digests, digest)
	}
	if sortAttestors {
		sort.Strings(digests)
	}

	var b strings.Builder
	writeFlightKeyPart(&b, kind)
	writeFlightKeyPart(&b, fmt.Sprintf("%T", imgCtx))
	writeFlightKeyPart(&b, credKey)
	writeFlightKeyPart(&b, attestationDigest)
	for _, digest := range digests {
		writeFlightKeyPart(&b, digest)
	}
	writeFlightKeyPart(&b, imageKey)
	return b.String()
}

func dedupReferrers(verified []gcrv1.Descriptor) []gcrv1.Descriptor {
	var descs []gcrv1.Descriptor
	for _, d := range verified {
		if !slices.ContainsFunc(descs, func(e gcrv1.Descriptor) bool { return e.Digest == d.Digest }) {
			descs = append(descs, gcrv1.Descriptor{
				MediaType:    d.MediaType,
				Digest:       d.Digest,
				Size:         d.Size,
				ArtifactType: d.ArtifactType,
			})
		}
	}
	return descs
}
