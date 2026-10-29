package imageverify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/config"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	imagecredentials "github.com/kyverno/kyverno/pkg/image/verification/credentials"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/notary"
	"github.com/kyverno/kyverno/pkg/logging"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/kyverno/sdk/extensions/registryclient"
	"k8s.io/apimachinery/pkg/util/validation/field"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

const (
	signatureCacheRule   = "verifyImageSignatures"
	attestationCacheRule = "verifyAttestationSignatures"
)

type ivfuncs struct {
	types.Adapter

	logger          logr.Logger
	imgCtx          imagedataloader.ImageContext
	policy          v1beta1.ImageValidatingPolicyLike
	creds           *v1beta1.Credentials
	imgRules        []compiler.MatchImageReference
	attestationList map[string]v1beta1.Attestation
<<<<<<< HEAD
	cosignVerifier  *cosign.Verifier
	notaryVerifier  *notary.Verifier
=======
	cosignVerifier  cosignImageVerifier
	notaryVerifier  notaryImageVerifier
>>>>>>> 79927727e (fix(imageverify): restore verified referrers on a cache hit (#18318))
	ivCache         imageverifycache.Client
	authOpts        []remote.Option
	nameOpts        []name.Option
	verifications   *ImageVerificationResults

	// pendingIntotoRestores holds intoto payloads read back from the cache on
	// a verifyAttestationSignatures() hit, keyed by "<image>\x00<attestation>".
	// Applying them to ImageData (which needs an imgCtx.Get()) is deferred
	// until extractPayload() actually asks for that image+attestation, so a
	// policy that only calls verifyAttestationSignatures() never pays for it.
	//
	// The cache *write* on a miss stays eager (see
	// verify_image_attestations_string_string_stringarray): img is already
	// in memory at that point, so caching the payload costs no extra I/O,
	// and deferring it to extractPayload() would mean a verify-only policy
	// never completes the write -- so it would never get a real cache hit
	// again, defeating caching entirely for that common case.
	pendingIntotoRestores map[string]map[string][]byte

	// pendingReferrerRestores is pendingIntotoRestores for verified referrer
	// descriptors.
	pendingReferrerRestores map[string][]gcrv1.Descriptor
}

<<<<<<< HEAD
func ImageVerifyCELFuncs(
=======
// cosignImageVerifier exists only so tests can swap in a fake verifier;
// production always uses *cosign.Verifier.
type cosignImageVerifier interface {
	VerifyImageSignature(context.Context, *imagedataloader.ImageData, *v1beta1.Attestor) error
	VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, *v1beta1.Attestation, *v1beta1.Attestor) error
}

// notaryImageVerifier exists only so tests can swap in a fake verifier;
// production always uses *notary.Verifier.
type notaryImageVerifier interface {
	VerifyImageSignature(ctx context.Context, image *imagedataloader.ImageData, certsData, tsaCertsData string) error
	VerifyAttestationSignature(ctx context.Context, image *imagedataloader.ImageData, referrerType, certsData, tsaCertsData string) ([]gcrv1.Descriptor, error)
}

// Runtime holds state owned by a single request. NewRuntimeForPolicy creates a
// policy-local function implementation, so deferred payload restoration is never shared.
type Runtime struct {
	functions *IvFuncs
}

// NewRuntimeForPolicy copies the policy's IvFuncs and attaches request-owned
// state to the copy. This is needed because the same compiled policy can be used
// by two admission requests, and those shouldn't replace stateful fields in IvFuncs
// that belong to eachother
func NewRuntimeForPolicy(ctx context.Context, f *IvFuncs, imgCtx imagedataloader.ImageContext, cache imageverifycache.Client, results *ImageVerificationResults) Runtime {
	newFuncs := *f
	newFuncs.requestCtx = cosign.WithCandidateStore(ctx)
	newFuncs.imgCtx = imgCtx
	newFuncs.ivCache = cache
	newFuncs.verifications = results
	newFuncs.pendingIntotoRestores = map[string]map[string][]byte{}
	newFuncs.pendingReferrerRestores = map[string][]gcrv1.Descriptor{}
	newFuncs.diagnostics = &verificationDiagnostics{}

	return Runtime{functions: &newFuncs}
}

// requestContext returns the admission request's context, so registry and
// verification work stops when the request is cancelled or times out.
func (f *IvFuncs) requestContext() context.Context {
	if f.requestCtx != nil {
		return f.requestCtx
	}
	return context.Background()
}

// WithRequestContext returns opts with remote.WithContext(ctx) appended last.
// go-containerregistry applies options in order, so this overrides the context
// that registryclient.GlobalOptsOrDefault puts into the options when a policy is
// compiled. The slice is clipped first because compiled policies share their
// options across admission requests.
func WithRequestContext(ctx context.Context, opts []remote.Option) []remote.Option {
	return append(slices.Clip(opts), remote.WithContext(ctx))
}

func NewIvFuncs(
>>>>>>> 79927727e (fix(imageverify): restore verified referrers on a cache hit (#18318))
	logger logr.Logger,
	imgCtx imagedataloader.ImageContext,
	ivpol v1beta1.ImageValidatingPolicyLike,
	lister corev1listers.SecretLister,
	ivCache imageverifycache.Client,
	adapter types.Adapter,
	verifications *ImageVerificationResults,
) (*ivfuncs, error) {
	if ivpol == nil {
		return nil, fmt.Errorf("nil image verification policy")
	}
	ivpol, scopeErrs := imagecredentials.ScopePolicy(ivpol)
	if len(scopeErrs) != 0 {
		return nil, scopeErrs.ToAggregate()
	}
	lister = kubeutils.ScopeSecretLister(lister, ivpol.GetNamespace())
	// Resolve bare Secret names in the policy's own namespace; only a
	// cluster-scoped policy falls back to Kyverno's. See compiler.go for why
	// this is defence in depth rather than the thing correctness rests on.
	credentialNamespace := kubeutils.CredentialNamespace(lister, config.KyvernoNamespace())
	env, err := compiler.NewMatchImageEnv()
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL image verification env: %v", err)
	}

	spec := ivpol.GetSpec()
	imgRules, errs := compiler.CompileMatchImageReferences(field.NewPath("spec", "MatchImageReferences"), env, spec.MatchImageReferences...)
	if errs != nil {
		return nil, fmt.Errorf("failed to compile matches: %v", errs.ToAggregate())
	}

	// by default, try to use the options built globally from flags
	authOpts, nameOpts := registryclient.GlobalOptsOrDefault(context.Background())
	if spec.Credentials != nil {
		authOpts, nameOpts = imagecredentials.RemoteOptions(lister, *spec.Credentials, credentialNamespace, logging.WithName("imageverify"))
	}

	return &ivfuncs{
		Adapter:               adapter,
		logger:                logger,
		imgCtx:                imgCtx,
		policy:                ivpol,
		creds:                 spec.Credentials,
		imgRules:              imgRules,
		attestationList:       attestationMap(ivpol),
		cosignVerifier:        cosign.NewVerifier(lister, logger),
		notaryVerifier:        notary.NewVerifier(logger),
		ivCache:               ivCache,
		nameOpts:              nameOpts,
		authOpts:              authOpts[:],
		verifications:         verifications,
		pendingIntotoRestores: map[string]map[string][]byte{},
	}, nil
}

// attestorCacheRule builds a cache key from a CEL function name, a qualifier
// (the attestation name in practice) and the group of attestors.
//
// The attestors are hashed whole rather than by name. An attestor's name is a
// label chosen by the policy author, while its key, certificate and trusted
// root are resolved per request from CEL expressions, so keying on the name
// alone would serve one request's verdict to another that resolved different
// material under the same name. Returns an error if an attestor cannot be
// encoded; the caller must then skip the cache rather than key on a partial
// rule.
func attestorCacheRule(fn string, qualifier string, attestors []v1beta1.Attestor) (string, error) {
	digests := make([]string, 0, len(attestors))
	for _, attestor := range attestors {
		encoded, err := json.Marshal(attestor)
		if err != nil {
			return "", fmt.Errorf("failed to encode attestor %q: %w", attestor.GetKey(), err)
		}
		sum := sha256.Sum256(encoded)
		digests = append(digests, hex.EncodeToString(sum[:]))
	}
	sort.Strings(digests)
	var b strings.Builder
	writeCacheKeyPart(&b, fn)
	writeCacheKeyPart(&b, qualifier)
	for _, digest := range digests {
		writeCacheKeyPart(&b, digest)
	}
	return b.String(), nil
}

func writeCacheKeyPart(b *strings.Builder, part string) {
	fmt.Fprintf(b, "%d:%s|", len(part), part)
}

// pendingKey builds the request-scoped lookup key used by the
// pendingIntotoRestores map.
func pendingKey(image, attestation string) string {
	return image + "\x00" + attestation
}

// attestorsHaveUnbindableKeyMaterial reports whether any attestor verifies with
// key material the cache rule cannot bind. A KMS url names a key that is
// fetched during verification, after the rule is derived, so rotating what sits
// behind the url leaves the rule unchanged and the old verdict live. Inline and
// expression-derived keys are materialized before hashing and so are bound.
func attestorsHaveUnbindableKeyMaterial(attestors []v1beta1.Attestor) bool {
	for _, attestor := range attestors {
		if attestor.Cosign == nil || attestor.Cosign.Key == nil {
			continue
		}
		if attestor.Cosign.Key.KMS != "" {
			return true
		}
	}
	return false
}

func (f *ivfuncs) verify_image_signature_string_stringarray(image ref.Val, attestors ref.Val) ref.Val {
	ctx := context.TODO()
	if image, err := utils.ConvertToNative[string](image); err != nil {
		return types.WrapErr(err)
	} else if attestors, err := utils.ConvertToNative[[]v1beta1.Attestor](attestors); err != nil {
		return types.WrapErr(err)
	} else {
		attestors, scopeErrs := imagecredentials.ScopeAttestors(f.policy, attestors)
		if len(scopeErrs) != 0 {
			return types.WrapErr(scopeErrs.ToAggregate())
		}
		count := 0
		if match, err := matching.MatchImage(ctx, image, f.imgRules...); err != nil {
			return types.WrapErr(err)
		} else if !match {
			f.logger.V(4).Info("skipping image, no matchImageReferences match", "image", image)
			return f.NativeToValue(count)
		}
		f.logger.V(4).Info("verifyImageSignatures called", "image", image, "attestorCount", len(attestors))

		// create a rule with the given attestors
		cacheRule, cacheRuleErr := attestorCacheRule(signatureCacheRule, "", attestors)
		if cacheRuleErr != nil {
			f.logger.Error(cacheRuleErr, "caching disabled: failed to derive cache rule", "image", image)
		}
		cacheable := cacheRuleErr == nil && !attestorsHaveUnbindableKeyMaterial(attestors)
		if cacheRuleErr == nil && !cacheable {
			f.logger.V(2).Info("caching disabled: attestor verifies with key material the cache rule cannot bind", "image", image)
		}
		if f.ivCache != nil && cacheable {
			if found, err := f.ivCache.Get(ctx, f.policy, cacheRule, image, true); err != nil {
				f.logger.Error(err, "error occurred during image verify cache get", "image", image)
			} else if found {
				f.logger.V(4).Info("image signature verification cache hit", "image", image, "policy", f.policy.GetName())
				f.verifications.Record(image, true)
				return f.NativeToValue(len(attestors))
			}
		}

		// Fetch image data once before the loop: the image reference and
		// credentials are the same for every attestor.
		img, err := f.imgCtx.Get(ctx, image, f.authOpts, f.nameOpts)
		if err != nil {
			return types.NewErr("failed to get imagedata: %v", err)
		}

		for _, attestor := range attestors {
			if attestor.IsCosign() {
				f.logger.V(4).Info("verifying image signature", "image", image, "attestor", attestor.Name, "type", "cosign")
				if err := f.cosignVerifier.VerifyImageSignature(ctx, img, &attestor); err != nil {
					f.logger.V(6).Info("image signature verification failed", "image", image, "attestor", attestor.Name, "type", "cosign", "error", err)
				} else {
					f.logger.V(4).Info("image signature verified", "image", image, "attestor", attestor.Name, "type", "cosign")
					count += 1
				}
			} else if attestor.IsNotary() {
				var certs, tsaCerts string
				if attestor.Notary.Certs != nil {
					certs = attestor.Notary.Certs.Value
				}
				if attestor.Notary.TSACerts != nil {
					tsaCerts = attestor.Notary.TSACerts.Value
				}
				f.logger.V(4).Info("verifying image signature", "image", image, "attestor", attestor.Name, "type", "notary")
				if err := f.notaryVerifier.VerifyImageSignature(ctx, img, certs, tsaCerts); err != nil {
					f.logger.V(6).Info("image signature verification failed", "image", image, "attestor", attestor.Name, "type", "notary", "error", err)
				} else {
					f.logger.V(4).Info("image signature verified", "image", image, "attestor", attestor.Name, "type", "notary")
					count += 1
				}
			}
		}
		f.logger.V(6).Info("verifyImageSignatures returning", "image", image, "verifiedCount", count)
		if f.ivCache != nil && cacheable && len(attestors) > 0 && count == len(attestors) {
			if _, err := f.ivCache.Set(ctx, f.policy, cacheRule, image, true); err != nil {
				f.logger.Error(err, "error occurred during image verify cache set", "image", image)
			}
		}
		if len(attestors) > 0 {
			f.verifications.Record(image, count > 0)
		}
		return f.NativeToValue(count)
	}
}

func (f *ivfuncs) verify_image_attestations_string_string_stringarray(args ...ref.Val) ref.Val {
	ctx := context.TODO()
	if len(args) != 3 {
		return types.NewErr("function usage: <image> <attestation> <attestor list>")
	}
	if image, err := utils.ConvertToNative[string](args[0]); err != nil {
		return types.WrapErr(err)
	} else if attestation, err := utils.ConvertToNative[string](args[1]); err != nil {
		return types.WrapErr(err)
	} else if attestors, err := utils.ConvertToNative[[]v1beta1.Attestor](args[2]); err != nil {
		return types.WrapErr(err)
	} else {
		attestors, scopeErrs := imagecredentials.ScopeAttestors(f.policy, attestors)
		if len(scopeErrs) != 0 {
			return types.WrapErr(scopeErrs.ToAggregate())
		}
		count := 0
		if match, err := matching.MatchImage(ctx, image, f.imgRules...); err != nil {
			return types.WrapErr(err)
		} else if !match {
			f.logger.V(4).Info("skipping image, no matchImageReferences match", "image", image)
			return f.NativeToValue(count)
		}
		f.logger.V(4).Info("verifyAttestationSignatures called", "image", image, "attestation", attestation, "attestorCount", len(attestors))
		attest, ok := f.attestationList[attestation]
		if !ok {
			return types.NewErr("attestation not found in policy: %s", attestation)
		}
		cacheRule, cacheRuleErr := attestorCacheRule(attestationCacheRule, attestation, attestors)
		if cacheRuleErr != nil {
			f.logger.Error(cacheRuleErr, "caching disabled: failed to derive cache rule", "image", image)
		}
		cacheable := cacheRuleErr == nil && !attestorsHaveUnbindableKeyMaterial(attestors)
		if cacheRuleErr == nil && !cacheable {
			f.logger.V(2).Info("caching disabled: attestor verifies with key material the cache rule cannot bind", "image", image)
		}
		if f.ivCache != nil && cacheable {
			if found, payloads, err := f.ivCache.GetWithPayload(ctx, f.policy, cacheRule, image, true); err != nil {
				f.logger.Error(err, "error occurred during image verify cache get", "image", image)
			} else if found {
				usable := len(payloads) > 0
				var referrers []gcrv1.Descriptor
				if attest.IsReferrer() {
					referrers, usable = decodeVerifiedReferrers(payloads[attest.Referrer.Type], attest.Referrer.Type)
				}
				if !usable {
					// A degraded entry (cached "found" but no payload to
					// restore) can't be trusted as a hit -- we can't safely
					// defer this decision since we don't know yet whether
					// extractPayload() will be called later in this same
					// evaluation. Fall back to full re-verification below
					// rather than denying an admission that was already
					// verified once.
					f.logger.V(4).Info("cache hit has no payload to restore, falling back to re-verification", "image", image, "attestation", attestation)
				} else {
					// Defer applying the payload to ImageData (which
					// needs an imgCtx.Get()) until extractPayload()
					// actually asks for it -- a verify-only policy
					// never pays for it.
					if len(referrers) > 0 {
						f.pendingReferrerRestores[pendingKey(image, attestation)] = referrers
					} else if len(payloads) > 0 {
						f.pendingIntotoRestores[pendingKey(image, attestation)] = payloads
					}
					f.logger.V(4).Info("image attestation verification cache hit", "image", image, "policy", f.policy.GetName())
					f.verifications.Record(image, true)
					return f.NativeToValue(len(attestors))
				}
			}
		}
		img, err := f.imgCtx.Get(ctx, image, f.authOpts, f.nameOpts)
		if err != nil {
			return types.NewErr("failed to get imagedata: %v", err)
		}

		var verifiedReferrers []gcrv1.Descriptor
		for _, attestor := range attestors {
			if attestor.IsCosign() {
				f.logger.V(4).Info("verifying attestation signature", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "cosign")
				if err := f.cosignVerifier.VerifyAttestationSignature(ctx, img, &attest, &attestor); err != nil {
					f.logger.V(6).Info("attestation signature verification failed", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "cosign", "error", err)
				} else {
					f.logger.V(4).Info("attestation signature verified", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "cosign")
					count += 1
				}
			} else if attestor.IsNotary() {
				if attest.Referrer == nil {
					return types.NewErr("notary verifier only supports oci 1.1 referrers as attestations")
				}
				var certs, tsaCerts string
				if attestor.Notary.Certs != nil {
					certs = attestor.Notary.Certs.Value
				}
				if attestor.Notary.TSACerts != nil {
					tsaCerts = attestor.Notary.TSACerts.Value
				}
				f.logger.V(4).Info("verifying attestation signature", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "notary")
<<<<<<< HEAD
				if err := f.notaryVerifier.VerifyAttestationSignature(ctx, img, attest.Referrer.Type, certs, tsaCerts); err != nil {
=======
				if verified, err := f.notaryVerifier.VerifyAttestationSignature(ctx, img, attest.Referrer.Type, certs, tsaCerts); err != nil {
					f.diagnostics.record(image, attestor.Name, attestation, err)
>>>>>>> 79927727e (fix(imageverify): restore verified referrers on a cache hit (#18318))
					f.logger.V(6).Info("attestation signature verification failed", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "notary", "error", err)
				} else {
					f.logger.V(4).Info("attestation signature verified", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "notary")
					verifiedReferrers = append(verifiedReferrers, verified...)
					count += 1
				}
			}
		}
		f.logger.V(6).Info("verifyAttestationSignatures returning", "image", image, "attestation", attestation, "verifiedCount", count)
		if f.ivCache != nil && cacheable && len(attestors) > 0 && count == len(attestors) {
			// The write stays eager: img is already in memory (fetched
			// above for verification), so extracting the payload here costs
			// no extra I/O -- unlike the read-side restore, which does.
			// Deferring this write to extractPayload() would mean a
			// verify-only policy (which never calls it) never completes
			// the write, so it would never get a real cache hit again.
			payloads := intotoPayloadsFromImage(img, attest)
			if attest.IsReferrer() {
				payloads = verifiedReferrersPayload(attest, verifiedReferrers)
			}
			if len(payloads) == 0 {
				// Verification succeeded but we couldn't capture the payload to
				// cache alongside it. Skip the cache write entirely rather than
				// recording a presence-only hit: a future admission would see
				// "found" but have nothing to restore. Leaving this uncached
				// means the next request re-verifies from scratch instead of
				// degrading.
				f.logger.Error(nil, "skipping cache write: failed to capture attestation payload after successful verification", "image", image, "attestation", attestation)
			} else if _, err := f.ivCache.SetWithPayload(ctx, f.policy, cacheRule, image, true, payloads); err != nil {
				f.logger.Error(err, "error occurred during image verify cache set", "image", image)
			}
		}
		if len(attestors) > 0 {
			f.verifications.Record(image, count > 0)
		}
		return f.NativeToValue(count)
	}
}

// intotoPayloadsFromImage reads verified intoto payloads from ImageData after a
// successful Cosign attestation verify. ImageData does not expose a getter for
// the raw map, so we round-trip through GetPayload + json.Marshal.
//
// Safe degrade: if GetPayload (or Marshal) fails, we return nil and the
// caller skips caching this result entirely rather than recording a
// presence-only entry.
func intotoPayloadsFromImage(img *imagedataloader.ImageData, attest v1beta1.Attestation) map[string][]byte {
	if img == nil || !attest.IsInToto() || attest.InToto == nil {
		return nil
	}
	payload, err := img.GetPayload(attest)
	if err != nil {
		return nil
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return map[string][]byte{attest.InToto.Type: b}
}

<<<<<<< HEAD
func (f *ivfuncs) payload_string_string(image ref.Val, attestation ref.Val) ref.Val {
	ctx := context.TODO()
=======
// verifiedReferrersPayload caches the descriptors of the referrers Notary
// verified, not their content: extractPayload() restores them onto ImageData,
// which fetches the content by digest. It is a list so every verified referrer
// of a type can be cached (#17892). Each referrer is cached once, and only with
// the fields the restore needs, so registry-supplied annotations or embedded
// data can't inflate the entry.
func verifiedReferrersPayload(attest v1beta1.Attestation, verified []gcrv1.Descriptor) map[string][]byte {
	var descs []gcrv1.Descriptor
	for _, d := range verified {
		if !slices.ContainsFunc(descs, func(e gcrv1.Descriptor) bool { return e.Digest == d.Digest }) {
			descs = append(descs, gcrv1.Descriptor{MediaType: d.MediaType, Digest: d.Digest, Size: d.Size, ArtifactType: d.ArtifactType})
		}
	}
	if len(descs) == 0 {
		return nil
	}
	b, err := json.Marshal(descs)
	if err != nil {
		return nil
	}
	return map[string][]byte{attest.Referrer.Type: b}
}

// decodeVerifiedReferrers decodes what verifiedReferrersPayload cached. Each
// descriptor needs a digest to fetch by, and must be of artifactType, the type
// ImageData records it under.
func decodeVerifiedReferrers(data []byte, artifactType string) ([]gcrv1.Descriptor, bool) {
	var descs []gcrv1.Descriptor
	if err := json.Unmarshal(data, &descs); err != nil || len(descs) == 0 {
		return nil, false
	}
	for _, d := range descs {
		if d.Digest.Hex == "" || d.ArtifactType != artifactType {
			return nil, false
		}
	}
	return descs, true
}

func (f *IvFuncs) payload_string_string(image ref.Val, attestation ref.Val) ref.Val {
	ctx := f.requestContext()
>>>>>>> 79927727e (fix(imageverify): restore verified referrers on a cache hit (#18318))
	if image, err := utils.ConvertToNative[string](image); err != nil {
		return types.WrapErr(err)
	} else if attestation, err := utils.ConvertToNative[string](attestation); err != nil {
		return types.WrapErr(err)
	} else {
		attest, ok := f.attestationList[attestation]
		if !ok {
			return types.NewErr("attestation not found in policy: %s", attestation)
		}
		img, err := f.imgCtx.Get(ctx, image, f.authOpts, f.nameOpts)
		if err != nil {
			return types.NewErr("failed to get imagedata: %v", err)
		}
		key := pendingKey(image, attestation)

		// Complete a deferred restore from a same-request cache hit: only
		// now, since extractPayload() was actually called, apply the cached
		// payload to this fresh ImageData.
		if payloads, ok := f.pendingIntotoRestores[key]; ok {
			for predicateType, data := range payloads {
				img.AddVerifiedIntotoPayloads(predicateType, data)
			}
			delete(f.pendingIntotoRestores, key)
		}
		if referrers, ok := f.pendingReferrerRestores[key]; ok {
			for _, desc := range referrers {
				img.AddVerifiedReferrer(desc)
			}
			delete(f.pendingReferrerRestores, key)
		}

		payload, err := img.GetPayload(attest)
		if err != nil {
			return types.NewErr("failed to get payload: %v", err)
		}

		return f.NativeToValue(payload)
	}
}

func (f *ivfuncs) get_image_data_string(image ref.Val) ref.Val {
	ctx := context.TODO()
	if image, err := utils.ConvertToNative[string](image); err != nil {
		return types.WrapErr(err)
	} else {
		img, err := f.imgCtx.Get(ctx, image, f.authOpts, f.nameOpts)
		if err != nil {
			return types.NewErr("failed to get imagedata: %v", err)
		}
		// Convert through JSON: since cel-go v0.31 (#17067) NativeToValue only converts
		// registered native types, and imagedataloader.ImageData is not one.
		data, err := utils.GetValue(img.Data())
		if err != nil {
			return types.NewErr("failed to convert imagedata: %v", err)
		}
		return f.NativeToValue(data)
	}
}
