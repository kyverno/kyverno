package imageverify

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/sigstore/cosign/v3/pkg/oci/mutate"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	ocistatic "github.com/sigstore/cosign/v3/pkg/oci/static"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/signature/payload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cosignPredicateType = "https://cyclonedx.org/bom"

// cosignIndexTest signs the platform images of an indexTest index with a real
// cosign key, and verifies their signatures with the production cosign verifier.
type cosignIndexTest struct {
	*indexTest
	signer       signature.SignerVerifier
	attestations *fakeCosignAttestations
}

func newCosignIndexTest(t *testing.T) *cosignIndexTest {
	t.Helper()
	it := newIndexTest(t, false)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	require.NoError(t, err)
	signer, err := signature.LoadECDSASignerVerifier(priv, crypto.SHA256)
	require.NoError(t, err)

	it.attestors = []v1beta1.Attestor{{Name: "cosign", Cosign: &v1beta1.Cosign{
		Key:   &v1beta1.Key{Data: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))},
		CTLog: &v1beta1.CTLog{InsecureIgnoreTlog: true},
	}}}
	pol, ok := it.base.policy.(*v1beta1.ImageValidatingPolicy)
	require.True(t, ok)
	pol.Spec.Attestors = it.attestors
	pol.Spec.Attestations = []v1beta1.Attestation{{Name: "sbom", InToto: &v1beta1.InToto{Type: cosignPredicateType}}}
	it.base.attestationList = attestationMap(pol)
	attestations := &fakeCosignAttestations{cosignImageVerifier: cosign.NewVerifier(nil, logr.Discard()), predicates: map[string]map[string]any{}}
	it.base.cosignVerifier = attestations
	return &cosignIndexTest{indexTest: it, signer: signer, attestations: attestations}
}

func (it *cosignIndexTest) digestRef(t *testing.T, desc gcrv1.Descriptor) name.Digest {
	t.Helper()
	ref, err := name.NewDigest(it.repo.Digest(desc.Digest.String()).String())
	require.NoError(t, err)
	return ref
}

// sign attaches a cosign signature to the image desc describes.
func (it *cosignIndexTest) sign(t *testing.T, desc gcrv1.Descriptor) {
	t.Helper()
	ref := it.digestRef(t, desc)
	se, err := ociremote.SignedEntity(ref)
	require.NoError(t, err)
	body, err := (&payload.Cosign{Image: ref}).MarshalJSON()
	require.NoError(t, err)
	sig, err := it.signer.SignMessage(bytes.NewReader(body))
	require.NoError(t, err)
	ociSig, err := ocistatic.NewSignature(body, base64.StdEncoding.EncodeToString(sig))
	require.NoError(t, err)
	se, err = mutate.AttachSignatureToEntity(se, ociSig)
	require.NoError(t, err)
	require.NoError(t, ociremote.WriteSignatures(it.repo, se))
}

// fakeCosignAttestations stands in for the cosign verifier's attestation check,
// which needs a Rekor bundle the in-memory registry can't provide. Like the
// real verifier, it records the verified in-toto payload on the ImageData. It
// verifies an image whose digest has a predicate, if the predicate's "by" is
// unset or names the attestor, and uses the real verifier for signatures.
type fakeCosignAttestations struct {
	cosignImageVerifier
	mu         sync.Mutex
	predicates map[string]map[string]any
	calls      int
}

func (f *fakeCosignAttestations) VerifyAttestationSignature(_ context.Context, img *imagedataloader.ImageData, attest *v1beta1.Attestation, attestor *v1beta1.Attestor) error {
	f.mu.Lock()
	f.calls++
	predicate, ok := f.predicates[img.Digest]
	f.mu.Unlock()
	if by, set := predicate["by"]; !ok || (set && by != attestor.Name) {
		return errors.New("no matching attestations")
	}
	data, err := json.Marshal(predicate)
	if err != nil {
		return err
	}
	img.AddVerifiedIntotoPayloads(attest.InToto.Type, data)
	return nil
}

// attest gives the image desc describes a verified attestation with predicate.
func (it *cosignIndexTest) attest(desc gcrv1.Descriptor, predicate map[string]any) {
	it.attestations.mu.Lock()
	defer it.attestations.mu.Unlock()
	it.attestations.predicates[desc.Digest.String()] = predicate
}

func Test_cosign_signature_fallback(t *testing.T) {
	t.Parallel()
	it := newCosignIndexTest(t)
	it.sign(t, it.children[0])
	assert.Equal(t, int64(0), it.verifySignatures(it.runtime(t, true)), "the arm64 platform image isn't signed")

	it.sign(t, it.children[1])
	assert.Equal(t, int64(1), it.verifySignatures(it.runtime(t, true)))
	assert.Equal(t, int64(0), it.verifySignatures(it.runtime(t, false)), "the index digest isn't signed")
}

// The fallback exposes a cosign in-toto payload verified on the first platform
// image through extractPayload.
func Test_cosign_attestation_fallback_and_payload(t *testing.T) {
	t.Parallel()
	it := newCosignIndexTest(t)
	it.attest(it.children[0], map[string]any{"arch": "amd64"})
	assert.Equal(t, int64(0), it.verifyAttestations(it.runtime(t, true)), "the arm64 platform image has no attestation")

	it.attest(it.children[1], map[string]any{"arch": "arm64"})
	f := it.runtime(t, true)
	require.Equal(t, int64(1), it.verifyAttestations(f))
	assertNeedsArch(t, it.extractPayload(f), "without arch")
	assert.Equal(t, map[string]any{"arch": "arm64"}, it.payloadForArch(f, "arm64"))
	assert.Equal(t, int64(1), it.verifyAttestationsForArch(it.runtime(t, true), "arm64"))
}

// When one attestor falls back to the platform images and another verifies the
// index for the same predicate type, extractPayload returns the first platform
// image's payload, in either attestor order, and again from the cache.
func Test_cosign_fallback_payload_survives_an_index_check(t *testing.T) {
	t.Parallel()
	for _, order := range [][]string{{"platforms", "index"}, {"index", "platforms"}} {
		t.Run(strings.Join(order, "-then-"), func(t *testing.T) {
			t.Parallel()
			it := newCosignIndexTest(t)
			it.attest(it.indexDescriptor(t), map[string]any{"by": "index", "on": "index"})
			it.attest(it.children[0], map[string]any{"by": "platforms", "arch": "amd64"})
			it.attest(it.children[1], map[string]any{"by": "platforms", "arch": "arm64"})
			it.image = it.repo.Digest(it.index.String()).String()
			var attestors []v1beta1.Attestor
			for _, name := range order {
				a := it.attestors[0]
				a.Name = name
				attestors = append(attestors, a)
			}
			want := map[string]any{"by": "platforms", "arch": "amd64"}
			cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(time.Hour))
			require.NoError(t, err)
			verify := func(f *IvFuncs) any {
				return f.verify_image_attestations_string_string_stringarray(f.NativeToValue(it.image), f.NativeToValue("sbom"), f.NativeToValue(attestors)).Value()
			}

			cold := it.runtimeWithCache(t, cache)
			require.Equal(t, int64(2), verify(cold))
			assertNeedsArch(t, it.extractPayload(cold), "cold")
			assert.Equal(t, want, it.payloadForArch(cold, "amd64"), "cold")

			warm := it.runtimeWithCache(t, cache)
			calls := it.attestations.calls
			require.Equal(t, int64(2), verify(warm))
			require.Equal(t, calls, it.attestations.calls, "the second call is a cache hit")
			assertNeedsArch(t, it.extractPayload(warm), "from the cache")
			assert.Equal(t, want, it.payloadForArch(warm, "amd64"), "from the cache")
		})
	}
}
