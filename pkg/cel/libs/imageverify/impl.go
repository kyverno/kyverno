package imageverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	"github.com/kyverno/kyverno/pkg/config"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	imagecredentials "github.com/kyverno/kyverno/pkg/image/verification/credentials"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/cosign"
	"github.com/kyverno/kyverno/pkg/image/verifiers/ivpol/notary"
	"github.com/kyverno/kyverno/pkg/registryconfig"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/kyverno/sdk/extensions/regcreds"
	"k8s.io/apimachinery/pkg/util/validation/field"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

type IvFuncs struct {
	types.Adapter

	logger logr.Logger
	imgCtx imagedataloader.ImageContext
	policy v1beta1.ImageValidatingPolicyLike
	// namespace scopes the secrets that inline attestors reference when there
	// is no policy, see NewStandaloneFuncs
	namespace string
	// inline is set when there is no ImageValidatingPolicy: the attestation
	// argument is the attestation type itself rather than a spec.attestations name
	inline          bool
	creds           *v1beta1.Credentials
	imgRules        []compiler.MatchImageReference
	attestationList map[string]v1beta1.Attestation
	cosignVerifier  cosignImageVerifier
	notaryVerifier  notaryImageVerifier
	ivCache         imageverifycache.Client
	// keychains coming from the policy (or flags) + the secrets in the pod (imagePullSecrets)
	keychains     []authn.Keychain
	nameOpts      []name.Option
	transport     http.RoundTripper
	verifications *ImageVerificationResults
	diagnostics   *verificationDiagnostics
	lister        corev1listers.SecretLister

	// requestCtx is the admission request's context. CEL function bindings only
	// receive their arguments, so the per-request copy made by
	// NewRuntimeForPolicy carries it.
	requestCtx context.Context //nolint:containedctx

	// when policies have a call to verifyAttestationSignatures we won't ever make
	// a registry call, hence get no ImageData. if the same policy then later calls
	// extractPayload(), then we get a bunch of attestations we aren't sure are signed
	// by the attestor in the policy. the ivCache however stores whatever signed attestations
	// we saw within its ttl period. this field stores them within the context of a single
	// admission event so we can push them to the ImageData type
	pendingIntotoRestores map[string]map[string][]byte

	// same, but for referrer attestors
	pendingReferrerRestores map[string][]gcrv1.Descriptor

	// verifiedPayloads keeps payloads scoped to the attestation that verified
	// them. ImageData stores these by type, which is not sufficient when two
	// attestations share a type.
	verifiedPayloads map[string]verifiedAttestationPayload

	// verifiedAttestors records, per image and attestation, the attestors a
	// verify call used, so extractPayload() with an arch can verify that
	// platform image with the same attestors.
	verifiedAttestors map[string][]v1beta1.Attestor

	// platformImagePayload marks, per image and attestation, a payload that was
	// verified on a platform image rather than on the index itself, so it is
	// never returned for a different platform.
	platformImagePayload map[string]bool

	// attestationVerified marks, per image and attestation, an attestation that
	// verified on that image in this request. An image stores verified payloads
	// by type, not by attestation, so extractPayload() with an arch reads a
	// platform image's payload only for an attestation marked here. Otherwise it
	// could return a document another attestation of the same type verified.
	attestationVerified map[string]bool

	// tracer records each verification call and the path it took for a decision
	// trace. It is nil unless the policy was compiled for tracing.
	tracer *verificationTracer

	// inlineAttestations records, per image and attestation type, the attestation
	// verifyAttestationSignatures resolved in inline mode, so a later extractPayload
	// in the same request reads the same kind (in-toto or referrer)
	inlineAttestations map[string]v1beta1.Attestation
}

type verifiedAttestationPayload struct {
	intoto    any
	hasIntoto bool
	referrers []gcrv1.Descriptor
}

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
// that belong to each other
func NewRuntimeForPolicy(ctx context.Context, f *IvFuncs, imgCtx imagedataloader.ImageContext, cache imageverifycache.Client, results *ImageVerificationResults, pullSecrets []string, namespace string) Runtime {
	newFuncs := *f
	newFuncs.requestCtx = cosign.WithCandidateStore(ctx)
	newFuncs.imgCtx = imgCtx
	newFuncs.ivCache = cache
	newFuncs.verifications = results
	newFuncs.pendingIntotoRestores = map[string]map[string][]byte{}
	newFuncs.pendingReferrerRestores = map[string][]gcrv1.Descriptor{}
	newFuncs.verifiedPayloads = map[string]verifiedAttestationPayload{}
	newFuncs.verifiedAttestors = map[string][]v1beta1.Attestor{}
	newFuncs.platformImagePayload = map[string]bool{}
	newFuncs.attestationVerified = map[string]bool{}
	newFuncs.inlineAttestations = map[string]v1beta1.Attestation{}
	newFuncs.diagnostics = &verificationDiagnostics{}
	newFuncs.tracer = nil
	// Clone before use so we don't mutate the original ivfuncs by adding to it keychains
	// from the resource we are evaluating now (it lives per compiled policy)
	keychains := slices.Clone(f.keychains)
	for _, secret := range pullSecrets {
		if secret != "" {
			keychains = append(keychains, regcreds.NewSecretsKeychain(f.lister, namespace, f.logger, secret))
		}
	}
	newFuncs.keychains = keychains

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
	logger logr.Logger,
	ivpol v1beta1.ImageValidatingPolicyLike,
	lister corev1listers.SecretLister,
	adapter types.Adapter,
	imgRules []compiler.MatchImageReference,
) (*IvFuncs, error) {
	ivpol, scopeErrs := imagecredentials.ScopePolicy(ivpol)
	if len(scopeErrs) != 0 {
		return nil, scopeErrs.ToAggregate()
	}
	lister = kubeutils.ScopeSecretLister(lister, ivpol.GetNamespace())
	// Resolve bare Secret names in the policy's own namespace; only a
	// cluster-scoped policy falls back to Kyverno's. See compiler.go for why
	// this is defence in depth rather than the thing correctness rests on.
	credentialNamespace := kubeutils.CredentialNamespace(lister, config.KyvernoNamespace())
	spec := ivpol.GetSpec()

	// by default, use the credentials configured globally from flags. replace them
	// if the policy has its own secrets
	cfg := registryconfig.Global()
	keychains, nameOpts := cfg.Keychains(), cfg.NameOptions()
	if spec.Credentials != nil {
		keychains = imagecredentials.Keychains(lister, *spec.Credentials, credentialNamespace, logger)
		nameOpts = imagecredentials.NameOptions(*spec.Credentials)
	}

	return &IvFuncs{
		Adapter:         adapter,
		logger:          logger,
		policy:          ivpol,
		creds:           spec.Credentials,
		imgRules:        imgRules,
		attestationList: attestationMap(ivpol),
		nameOpts:        nameOpts,
		keychains:       keychains,
		lister:          lister,
		transport:       cfg.Transport(),
		cosignVerifier:  cosign.NewVerifier(lister, logger),
		notaryVerifier:  notary.NewVerifier(logger),
	}, nil
}

// getImage fetches the ImageData of image with the policy's and the resource's
// credentials, within the request's context.
func (f *IvFuncs) getImage(ctx context.Context, image string) (*imagedataloader.ImageData, error) {
	opts, nameOpts, err := registryconfig.RemoteOptions(ctx, image, f.nameOpts, f.transport, f.keychains...)
	if err != nil {
		return nil, fmt.Errorf("failed to parse image reference: %w", err)
	}
	return f.imgCtx.Get(ctx, image, WithRequestContext(ctx, opts), nameOpts)
}

// pinnedImage fetches the ImageData that verification checks for image. For a
// tag, it is the ImageData of the digest the tag resolves to now, so the
// verifiers check that digest and don't resolve the tag again. Otherwise a tag
// that moves between the two reads would be verified at one digest and cached
// or recorded under another.
func (f *IvFuncs) pinnedImage(ctx context.Context, image string) (*imagedataloader.ImageData, error) {
	img, err := f.getImage(ctx, image)
	if err != nil || img.ResolvedImage == "" || img.ResolvedImage == image {
		return img, err
	}
	if _, err := name.NewDigest(image, f.nameOpts...); err == nil {
		return img, nil
	}
	return f.getImage(ctx, img.ResolvedImage)
}

// NewStandaloneFuncs builds the image verification functions for policies other
// than ImageValidatingPolicy, such as ValidatingPolicy. They accept any OCI
// reference, and the attestation argument is the attestation type: the in-toto
// predicate type for Cosign attestors, or the referrer artifact type for Notary
// attestors. A non-empty namespace confines secret lookups to that namespace.
func NewStandaloneFuncs(
	logger logr.Logger,
	namespace string,
	lister corev1listers.SecretLister,
	adapter types.Adapter,
) *IvFuncs {
	lister = kubeutils.ScopeSecretLister(lister, namespace)
	cfg := registryconfig.Global()
	return &IvFuncs{
		Adapter:        adapter,
		logger:         logger,
		namespace:      namespace,
		inline:         true,
		nameOpts:       cfg.NameOptions(),
		keychains:      cfg.Keychains(),
		lister:         lister,
		transport:      cfg.Transport(),
		cosignVerifier: cosign.NewVerifier(lister, logger),
		notaryVerifier: notary.NewVerifier(logger),
	}
}

func (f *IvFuncs) scopeAttestors(attestors []v1beta1.Attestor) ([]v1beta1.Attestor, error) {
	var errs field.ErrorList
	if f.policy != nil {
		attestors, errs = imagecredentials.ScopeAttestors(f.policy, attestors)
	} else {
		attestors, errs = imagecredentials.ScopeAttestorsToNamespace(f.namespace, attestors)
	}
	if len(errs) != 0 {
		return nil, errs.ToAggregate()
	}
	return attestors, nil
}

func (f *IvFuncs) policyName() string {
	if f.policy == nil {
		return ""
	}
	return f.policy.GetName()
}

// resolveAttestation returns the attestation that the attestation argument
// names. In inline mode the argument is the type: Notary attestors verify OCI
// referrers of that artifact type, Cosign attestors in-toto attestations of that
// predicate type, so one call can't mix the two.
func (f *IvFuncs) resolveAttestation(image, attestation string, attestors []v1beta1.Attestor) (v1beta1.Attestation, error) {
	if !f.inline {
		attest, ok := f.attestationList[attestation]
		if !ok {
			return v1beta1.Attestation{}, fmt.Errorf("attestation not found in policy: %s", attestation)
		}
		return attest, nil
	}
	var cosignCount, notaryCount int
	for _, attestor := range attestors {
		if attestor.IsNotary() {
			notaryCount++
		} else if attestor.IsCosign() {
			cosignCount++
		}
	}
	if cosignCount > 0 && notaryCount > 0 {
		return v1beta1.Attestation{}, errors.New("verifyAttestationSignatures can't mix cosign and notary attestors in one call")
	}
	attest := v1beta1.Attestation{Name: attestation, InToto: &v1beta1.InToto{Type: attestation}}
	if notaryCount > 0 {
		attest = v1beta1.Attestation{Name: attestation, Referrer: &v1beta1.Referrer{Type: attestation}}
	}
	if f.inlineAttestations != nil {
		f.inlineAttestations[pendingKey(image, attestation)] = attest
	}
	return attest, nil
}

// payloadAttestation returns the attestation extractPayload reads. In inline
// mode it's the one verifyAttestationSignatures resolved for the image earlier in
// the request, and an in-toto attestation otherwise.
func (f *IvFuncs) payloadAttestation(image, attestation string) (v1beta1.Attestation, error) {
	if !f.inline {
		attest, ok := f.attestationList[attestation]
		if !ok {
			return v1beta1.Attestation{}, fmt.Errorf("attestation not found in policy: %s", attestation)
		}
		return attest, nil
	}
	if attest, ok := f.inlineAttestations[pendingKey(image, attestation)]; ok {
		return attest, nil
	}
	return v1beta1.Attestation{Name: attestation, InToto: &v1beta1.InToto{Type: attestation}}, nil
}

// pendingKey builds the request-scoped lookup key used by the
// pendingIntotoRestores map.
func pendingKey(image, attestation string) string {
	return image + "\x00" + attestation
}

// verifyMode controls how a verification runs beyond the image and attestors it checks.
type verifyMode struct {
	// indexFallback verifies the platform images of an image index for an
	// attestor that fails on the index digest, for any reason.
	indexFallback bool
	// record records the result for the image, which EnforceRequired reads.
	record bool
}

// policyCall is how a CEL call without an arch verifies the image the policy named.
var policyCall = verifyMode{indexFallback: true, record: true}

func (f *IvFuncs) verify_image_signature_string_stringarray(image ref.Val, attestors ref.Val) ref.Val {
	return f.verifyImageSignatureCall(image, attestors, "")
}

func (f *IvFuncs) verify_image_signature_string_stringarray_string(image ref.Val, attestors ref.Val, arch ref.Val) ref.Val {
	a, err := utils.ConvertToNative[string](arch)
	if err != nil {
		return types.WrapErr(err)
	}
	return f.verifyImageSignatureCall(image, attestors, a)
}

func (f *IvFuncs) verifyImageSignatureCall(imageVal ref.Val, attestorsVal ref.Val, arch string) ref.Val {
	ctx := f.requestContext()
	image, err := utils.ConvertToNative[string](imageVal)
	if err != nil {
		return types.WrapErr(err)
	}
	attestors, err := convertAttestors(attestorsVal)
	if err != nil {
		return types.WrapErr(err)
	}
	attestors, err = f.scopeAttestors(attestors)
	if err != nil {
		return types.WrapErr(err)
	}
	if match, err := matching.MatchImage(ctx, image, f.imgRules...); err != nil {
		return types.WrapErr(err)
	} else if !match {
		f.logger.V(4).Info("skipping image, no matchImageReferences match", "image", image)
		return f.NativeToValue(0)
	}
	done := f.traceCall("verifyImageSignatures", image, "", arch, attestors)
	var count int
	if arch == "" {
		count, err = f.verifySignatures(ctx, image, attestors, policyCall)
	} else {
		count, err = f.verifyForArch(ctx, image, arch, attestors, func(ref string, attestors []v1beta1.Attestor) (int, error) {
			return f.verifySignatures(ctx, ref, attestors, verifyMode{})
		})
	}
	done(count, err)
	if err != nil {
		return types.NewErr("%s", err.Error())
	}
	return f.NativeToValue(count)
}

// verifySignatures returns how many of attestors verify the image signature of image.
func (f *IvFuncs) verifySignatures(ctx context.Context, image string, attestors []v1beta1.Attestor, mode verifyMode) (int, error) {
	f.logger.V(4).Info("verifyImageSignatures called", "image", image, "attestorCount", len(attestors))
	cacheKey, img, err := f.cacheRef(ctx, image)
	if err != nil {
		return 0, err
	}
	if f.ivCache != nil {
		if found, _, err := f.ivCache.Get(cacheKey, attestors, nil); err != nil {
			f.logger.Error(err, "error occurred during image verify cache get", "image", image)
		} else if found {
			f.logger.V(4).Info("image signature verification cache hit", "image", image, "policy", f.policyName())
			f.traceStep(trace.VerificationStep{Path: trace.VerifyPathCache, Image: image, Result: trace.StepPass, Detail: "verified recently"})
			if mode.record {
				f.record(image, cacheKey, true)
			}
			return len(attestors), nil
		}
	}
	if found, n := f.cachedFailure(cacheKey, image, attestors, nil, "", mode); found {
		return n, nil
	}

	// Fetch image data once before the loop: the image reference and
	// credentials are the same for every attestor.
	if img == nil {
		if img, err = f.pinnedImage(ctx, image); err != nil {
			return 0, fmt.Errorf("failed to get imagedata: %v", err)
		}
	}

	count := 0
	var failures []negDiag
	for _, attestor := range attestors {
		if !attestor.IsCosign() && !attestor.IsNotary() {
			continue
		}
		f.logger.V(4).Info("verifying image signature", "image", image, "attestor", attestor.Name, "type", attestorType(attestor))
		err := f.verifySignature(ctx, img, attestor)
		f.traceDigestStep(image, img, attestor.Name, err)
		if err != nil && mode.indexFallback {
			_, attempted, childErr := f.verifyIndexChildren(ctx, img, attestor.Name, func(ctx context.Context, child *imagedataloader.ImageData) error {
				return f.verifySignature(ctx, child, attestor)
			})
			if attempted {
				if childErr == nil {
					f.logger.V(4).Info("image signature verified on every platform image of the index", "image", image, "attestor", attestor.Name)
					err = nil
				} else {
					err = fmt.Errorf("%w; platform images: %w", err, childErr)
				}
			}
		}
		if err != nil {
			failures = append(failures, negDiag{attestor: attestor.Name, err: err})
			f.diagnostics.record(image, attestor.Name, "", err)
			f.logger.V(6).Info("image signature verification failed", "image", image, "attestor", attestor.Name, "type", attestorType(attestor), "error", err)
		} else {
			f.logger.V(4).Info("image signature verified", "image", image, "attestor", attestor.Name, "type", attestorType(attestor))
			count += 1
		}
	}
	f.logger.V(6).Info("verifyImageSignatures returning", "image", image, "verifiedCount", count)
	if f.ivCache != nil && len(attestors) > 0 && count == len(attestors) {
		if _, err := f.ivCache.Set(cacheKey, attestors, nil, nil); err != nil {
			f.logger.Error(err, "error occurred during image verify cache set", "image", image)
		}
	}
	if count < len(attestors) && ctx.Err() == nil && cacheableFailure(img, mode) {
		f.cacheFailure(cacheKey, attestors, nil, count, failures)
	}
	if mode.record && len(attestors) > 0 {
		f.record(image, resolvedRef(image, img), count == len(attestors))
	}
	return count, nil
}

func (f *IvFuncs) verify_image_attestations_string_string_stringarray(args ...ref.Val) ref.Val {
	if len(args) != 3 {
		return types.NewErr("function usage: <image> <attestation> <attestor list>")
	}
	return f.verifyAttestationCall(args[0], args[1], args[2], "")
}

func (f *IvFuncs) verify_image_attestations_string_string_stringarray_string(args ...ref.Val) ref.Val {
	if len(args) != 4 {
		return types.NewErr("function usage: <image> <attestation> <attestor list> <arch>")
	}
	arch, err := utils.ConvertToNative[string](args[3])
	if err != nil {
		return types.WrapErr(err)
	}
	return f.verifyAttestationCall(args[0], args[1], args[2], arch)
}

func (f *IvFuncs) verifyAttestationCall(imageVal, attestationVal, attestorsVal ref.Val, arch string) ref.Val {
	ctx := f.requestContext()
	image, err := utils.ConvertToNative[string](imageVal)
	if err != nil {
		return types.WrapErr(err)
	}
	attestation, err := utils.ConvertToNative[string](attestationVal)
	if err != nil {
		return types.WrapErr(err)
	}
	attestors, err := convertAttestors(attestorsVal)
	if err != nil {
		return types.WrapErr(err)
	}
	attestors, err = f.scopeAttestors(attestors)
	if err != nil {
		return types.WrapErr(err)
	}
	if match, err := matching.MatchImage(ctx, image, f.imgRules...); err != nil {
		return types.WrapErr(err)
	} else if !match {
		f.logger.V(4).Info("skipping image, no matchImageReferences match", "image", image)
		return f.NativeToValue(0)
	}
	// extractPayload() with an arch may verify that platform image later in the
	// request, with the attestors the policy used here.
	f.rememberAttestors(pendingKey(image, attestation), attestors)
	done := f.traceCall("verifyAttestationSignatures", image, attestation, arch, attestors)
	var count int
	if arch == "" {
		count, err = f.verifyAttestations(ctx, image, attestation, attestors, policyCall)
	} else {
		count, err = f.verifyForArch(ctx, image, arch, attestors, func(ref string, attestors []v1beta1.Attestor) (int, error) {
			n, err := f.verifyAttestations(ctx, ref, attestation, attestors, verifyMode{})
			if err == nil && n > 0 && ref != image {
				// verified on a platform image, as the fallback does, so
				// extractPayload() without arch asks for one
				f.markPlatformImagePayload(pendingKey(image, attestation))
			}
			return n, err
		})
	}
	done(count, err)
	if err != nil {
		return types.NewErr("%s", err.Error())
	}
	return f.NativeToValue(count)
}

// verifyAttestations returns how many of attestors verify attestation on image.
func (f *IvFuncs) verifyAttestations(ctx context.Context, image, attestation string, attestors []v1beta1.Attestor, mode verifyMode) (int, error) {
	f.logger.V(4).Info("verifyAttestationSignatures called", "image", image, "attestation", attestation, "attestorCount", len(attestors))
	attest, err := f.resolveAttestation(image, attestation, attestors)
	if err != nil {
		return 0, err
	}
	key := pendingKey(image, attestation)
	cacheKey, img, err := f.cacheRef(ctx, image)
	if err != nil {
		return 0, err
	}
	if f.ivCache != nil {
		if found, payloads, err := f.ivCache.Get(cacheKey, attestors, &attest); err != nil {
			f.logger.Error(err, "error occurred during image verify cache get", "image", image)
		} else if found {
			if _, ok := payloads[platformImagePayloadKey]; ok {
				f.markPlatformImagePayload(key)
				delete(payloads, platformImagePayloadKey)
			}
			usable := len(payloads) > 0
			var referrers []gcrv1.Descriptor
			var cachedIntoto any
			if attest.IsReferrer() {
				referrers, usable = decodeVerifiedReferrers(payloads[attest.Referrer.Type], attest.Referrer.Type)
			} else if attest.IsInToto() {
				data, ok := payloads[attest.InToto.Type]
				if !ok || json.Unmarshal(data, &cachedIntoto) != nil {
					usable = false
				}
			}
			if !usable {
				// there are verified payloads in the cache but they are unusable. fetch the image from the start
				f.logger.V(4).Info("cache hit has no payload to restore, falling back to re-verification", "image", image, "attestation", attestation)
			} else {
				if attest.IsReferrer() {
					f.storeVerifiedReferrers(key, referrers)
				} else if attest.IsInToto() {
					f.storeVerifiedIntoto(key, cachedIntoto)
				}
				// store payloads in case a subsequent call to extractPayload is gonna
				// happen in that admission request
				if len(referrers) > 0 {
					f.pendingReferrerRestores[key] = referrers
				} else if len(payloads) > 0 {
					f.pendingIntotoRestores[key] = payloads
				}
				f.logger.V(4).Info("image attestation verification cache hit", "image", image, "policy", f.policyName())
				f.traceStep(trace.VerificationStep{Path: trace.VerifyPathCache, Image: image, Result: trace.StepPass, Detail: "verified recently"})
				if mode.record {
					f.record(image, cacheKey, true)
				}
				f.markAttestationVerified(key)
				return len(attestors), nil
			}
		}
	}
	if found, n := f.cachedFailure(cacheKey, image, attestors, &attest, attestation, mode); found {
		return n, nil
	}
	if img == nil {
		if img, err = f.pinnedImage(ctx, image); err != nil {
			return 0, fmt.Errorf("failed to get imagedata: %v", err)
		}
	}

	count := 0
	var failures []negDiag
	var verifiedReferrers []gcrv1.Descriptor
	fellBack := false
	// fallbackPayloads is the in-toto payload of the first platform image, set by
	// the first attestor that falls back. It is kept off the index's ImageData,
	// which stores payloads by type, not by attestation.
	var fallbackPayloads map[string][]byte
	for _, attestor := range attestors {
		if !attestor.IsCosign() && !attestor.IsNotary() {
			continue
		}
		if attestor.IsNotary() && attest.Referrer == nil {
			return 0, errors.New("notary verifier only supports oci 1.1 referrers as attestations")
		}
		f.logger.V(4).Info("verifying attestation signature", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", attestorType(attestor))
		verified, err := f.verifyAttestation(ctx, img, &attest, attestor)
		fellBackForAttestor := false
		f.traceDigestStep(image, img, attestor.Name, err)
		if err != nil && mode.indexFallback {
			// childReferrers holds the referrers this attestor verified on each
			// platform image, not ones other checks verified on it before.
			var mu sync.Mutex
			childReferrers := map[*imagedataloader.ImageData][]gcrv1.Descriptor{}
			children, attempted, childErr := f.verifyIndexChildren(ctx, img, attestor.Name, func(ctx context.Context, child *imagedataloader.ImageData) error {
				referrers, err := f.verifyAttestation(ctx, child, &attest, attestor)
				if err == nil {
					mu.Lock()
					childReferrers[child] = referrers
					mu.Unlock()
				}
				return err
			})
			if attempted {
				if childErr == nil {
					f.logger.V(4).Info("attestation signature verified on every platform image of the index", "image", image, "attestation", attestation, "attestor", attestor.Name)
					// The index's ImageData is left alone: extractPayload() refuses
					// a payload verified on the platform images, and the cache entry
					// is built from the first platform image's referrers or payload.
					if !fellBack {
						if attest.IsInToto() {
							payload, payloadErr := children[0].GetPayload(attest)
							if payloadErr == nil {
								f.storeVerifiedIntoto(key, payload)
								fallbackPayloads = intotoPayloadsFromVerifiedPayload(f.verifiedPayloads[key], attest)
							}
						}
					}
					verified, err, fellBack = slices.Clone(childReferrers[children[0]]), nil, true
					fellBackForAttestor = true
					f.markPlatformImagePayload(key)
				} else {
					err = fmt.Errorf("%w; platform images: %w", err, childErr)
				}
			}
		}
		if err != nil {
			failures = append(failures, negDiag{attestor: attestor.Name, err: err})
			f.diagnostics.record(image, attestor.Name, attestation, err)
			f.logger.V(6).Info("attestation signature verification failed", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", attestorType(attestor), "error", err)
		} else {
			f.logger.V(4).Info("attestation signature verified", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", attestorType(attestor))
			verifiedReferrers = append(verifiedReferrers, verified...)
			if attest.IsInToto() && !fellBackForAttestor {
				payload, payloadErr := img.GetPayload(attest)
				if payloadErr != nil {
					f.logger.Error(payloadErr, "failed to capture verified in-toto payload", "image", image, "attestation", attestation)
				} else {
					f.storeVerifiedIntoto(key, payload)
				}
			}
			count += 1
		}
	}
	if count > 0 && attest.IsReferrer() {
		f.storeVerifiedReferrers(key, verifiedReferrers)
	}
	f.logger.V(6).Info("verifyAttestationSignatures returning", "image", image, "attestation", attestation, "verifiedCount", count)
	if f.ivCache != nil && len(attestors) > 0 && count == len(attestors) {
		// extract verified payloads (attestations) from the verified image
		// so we can put it in the ivCache
		payloads := intotoPayloadsFromVerifiedPayload(f.verifiedPayloads[key], attest)
		if fellBack {
			payloads = fallbackPayloads
		}
		if attest.IsReferrer() {
			payloads = verifiedReferrersPayload(attest, verifiedReferrers)
		}
		if len(payloads) == 0 {
			// we couldn't capture payloads. don't set anything in the cache. the next admission request
			// will verify from scratch
			f.logger.Error(nil, "skipping cache write: failed to capture attestation payload after successful verification", "image", image, "attestation", attestation)
		} else {
			if f.platformImagePayload[key] {
				payloads[platformImagePayloadKey] = []byte{1}
			}
			if _, err := f.ivCache.Set(cacheKey, attestors, &attest, payloads); err != nil {
				f.logger.Error(err, "error occurred during image verify cache set", "image", image)
			}
		}
	}
	// A partial result isn't cached: a hit restores the count but not the
	// payloads the verified attestors exposed, so extractPayload() would fail on
	// a later evaluation where it succeeded on this one.
	if count == 0 && ctx.Err() == nil && cacheableFailure(img, mode) {
		f.cacheFailure(cacheKey, attestors, &attest, count, failures)
	}
	if mode.record && len(attestors) > 0 {
		f.record(image, resolvedRef(image, img), count == len(attestors))
	}
	if count > 0 {
		f.markAttestationVerified(key)
	}
	return count, nil
}

// intotoPayloadsFromVerifiedPayload encodes the request-scoped payload for the verification
// cache. ImageData stores payloads by type, so the value must have been captured
// immediately after this attestation verified.
//
// Safe degrade: if Marshal fails, the caller skips caching this result entirely
// rather than recording a presence-only entry.
func intotoPayloadsFromVerifiedPayload(verified verifiedAttestationPayload, attest v1beta1.Attestation) map[string][]byte {
	if !attest.IsInToto() || attest.InToto == nil || !verified.hasIntoto {
		return nil
	}
	b, err := json.Marshal(verified.intoto)
	if err != nil {
		return nil
	}
	return map[string][]byte{attest.InToto.Type: b}
}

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
	return f.payloadCall(image, attestation, "")
}

func (f *IvFuncs) payload_string_string_string(image ref.Val, attestation ref.Val, arch ref.Val) ref.Val {
	a, err := utils.ConvertToNative[string](arch)
	if err != nil {
		return types.WrapErr(err)
	}
	return f.payloadCall(image, attestation, a)
}

func (f *IvFuncs) payloadCall(imageVal, attestationVal ref.Val, arch string) ref.Val {
	ctx := f.requestContext()
	image, err := utils.ConvertToNative[string](imageVal)
	if err != nil {
		return types.WrapErr(err)
	}
	attestation, err := utils.ConvertToNative[string](attestationVal)
	if err != nil {
		return types.WrapErr(err)
	}
	done := f.traceCall("extractPayload", image, attestation, arch, nil)
	var payload any
	if arch == "" {
		if f.platformImagePayload[pendingKey(image, attestation)] {
			// The platform images can carry different payloads, so returning one of
			// them would let a content check pass on another platform's document.
			err = fmt.Errorf("attestation %s of image %s was verified on its platform images, which can carry different payloads: pass an arch to extractPayload to choose one", attestation, image)
		} else {
			payload, err = f.payload(ctx, image, attestation)
		}
	} else {
		payload, err = f.payloadForArch(ctx, image, attestation, arch)
	}
	done(0, err)
	if err != nil {
		return types.NewErr("%s", err.Error())
	}
	return f.NativeToValue(payload)
}

// payload returns the payload of attestation verified on image in this request.
func (f *IvFuncs) payload(ctx context.Context, image, attestation string) (any, error) {
	attest, err := f.payloadAttestation(image, attestation)
	if err != nil {
		return nil, err
	}
	img, err := f.pinnedImage(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("failed to get imagedata: %v", err)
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

	verified, ok := f.verifiedPayloads[key]
	if !ok {
		return nil, fmt.Errorf("failed to get payload: attestation %s was not verified on image %s", attestation, image)
	}
	if attest.IsReferrer() {
		if len(verified.referrers) == 0 {
			return nil, fmt.Errorf("failed to get payload: no verified referrer payload for attestation %s on image %s", attestation, image)
		}
		data, _, err := img.FetchReferrerData(verified.referrers[0])
		if err != nil {
			return nil, fmt.Errorf("failed to fetch verified referrer payload: %v", err)
		}
		var payload any
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, fmt.Errorf("failed to decode verified referrer payload: %v", err)
		}
		if f.platformImagePayload[key] {
			f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPayload, Detail: "verified on the platform images; this is the first platform's payload, pass an arch to choose one"})
		}
		return payload, nil
	}
	if !verified.hasIntoto {
		return nil, fmt.Errorf("failed to get payload: no verified in-toto payload for attestation %s on image %s", attestation, image)
	}
	if f.platformImagePayload[key] {
		f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPayload, Detail: "verified on the platform images; this is the first platform's payload, pass an arch to choose one"})
	}
	return verified.intoto, nil
}

func (f *IvFuncs) get_image_data_string(image ref.Val) ref.Val {
	ctx := f.requestContext()
	if image, err := utils.ConvertToNative[string](image); err != nil {
		return types.WrapErr(err)
	} else {
		img, err := f.getImage(ctx, image)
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

// traceDigestStep records the check of image by its own digest: an index or a single image.
func (f *IvFuncs) traceDigestStep(image string, img *imagedataloader.ImageData, attestor string, err error) {
	if !f.tracing() {
		return
	}
	path := trace.VerifyPathImage
	if img.ImageIndex != nil {
		path = trace.VerifyPathIndex
	}
	result, detail := stepResult(err)
	f.traceStep(trace.VerificationStep{Path: path, Image: image, Attestor: attestor, Result: result, Detail: detail})
}

func attestorType(attestor v1beta1.Attestor) string {
	if attestor.IsCosign() {
		return "cosign"
	}
	return "notary"
}

// verifySignature verifies the image signature of img with a cosign or notary attestor.
func (f *IvFuncs) verifySignature(ctx context.Context, img *imagedataloader.ImageData, attestor v1beta1.Attestor) error {
	if attestor.IsCosign() {
		return f.cosignVerifier.VerifyImageSignature(ctx, img, &attestor)
	}
	if attestor.IsNotary() {
		var certs, tsaCerts string
		if attestor.Notary.Certs != nil {
			certs = attestor.Notary.Certs.Value
		}
		if attestor.Notary.TSACerts != nil {
			tsaCerts = attestor.Notary.TSACerts.Value
		}
		return f.notaryVerifier.VerifyImageSignature(ctx, img, certs, tsaCerts)
	}
	return errors.New("unsupported attestor")
}

// verifyAttestation verifies attest on img with a cosign or notary attestor.
// For notary it returns the referrers it verified.
func (f *IvFuncs) verifyAttestation(ctx context.Context, img *imagedataloader.ImageData, attest *v1beta1.Attestation, attestor v1beta1.Attestor) ([]gcrv1.Descriptor, error) {
	if attestor.IsCosign() {
		return nil, f.cosignVerifier.VerifyAttestationSignature(ctx, img, attest, &attestor)
	}
	if attestor.IsNotary() {
		var certs, tsaCerts string
		if attestor.Notary.Certs != nil {
			certs = attestor.Notary.Certs.Value
		}
		if attestor.Notary.TSACerts != nil {
			tsaCerts = attestor.Notary.TSACerts.Value
		}
		return f.notaryVerifier.VerifyAttestationSignature(ctx, img, attest.Referrer.Type, certs, tsaCerts)
	}
	return nil, errors.New("unsupported attestor")
}

// record records the result of a check of image, which resolved to the digest
// reference resolved, for EnforceRequired.
func (f *IvFuncs) record(image, resolved string, verified bool) {
	f.verifications.RecordResolved(image, resolved, verified)
}

// resolvedRef returns the digest reference image resolved to, as fetched in img.
func resolvedRef(image string, img *imagedataloader.ImageData) string {
	if img != nil && img.ResolvedImage != "" {
		return img.ResolvedImage
	}
	return image
}

// rememberAttestors and markPlatformImagePayload tolerate an IvFuncs built
// without NewRuntimeForPolicy, as some tests do.
func (f *IvFuncs) rememberAttestors(key string, attestors []v1beta1.Attestor) {
	if f.verifiedAttestors == nil {
		f.verifiedAttestors = map[string][]v1beta1.Attestor{}
	}
	f.verifiedAttestors[key] = attestors
}

func (f *IvFuncs) markAttestationVerified(key string) {
	if f.attestationVerified == nil {
		f.attestationVerified = map[string]bool{}
	}
	f.attestationVerified[key] = true
}

func (f *IvFuncs) storeVerifiedIntoto(key string, payload any) {
	if f.verifiedPayloads == nil {
		f.verifiedPayloads = map[string]verifiedAttestationPayload{}
	}
	verified := f.verifiedPayloads[key]
	verified.intoto = payload
	verified.hasIntoto = true
	f.verifiedPayloads[key] = verified
}

func (f *IvFuncs) storeVerifiedReferrers(key string, referrers []gcrv1.Descriptor) {
	if f.verifiedPayloads == nil {
		f.verifiedPayloads = map[string]verifiedAttestationPayload{}
	}
	verified := f.verifiedPayloads[key]
	verified.referrers = slices.Clone(referrers)
	f.verifiedPayloads[key] = verified
}

func (f *IvFuncs) markPlatformImagePayload(key string) {
	if f.platformImagePayload == nil {
		f.platformImagePayload = map[string]bool{}
	}
	f.platformImagePayload[key] = true
}

// cacheRef returns the reference the verification cache keys image by. The
// cache keeps only digest references, since a tag can move. So for a tag it
// resolves the tag to the digest it points to now, without fetching that digest:
// the caller fetches it with pinnedImage on a cache miss. It returns the
// ImageData it fetched only when that is already the image to verify, and no
// ImageData when there is no cache or image is already a digest reference.
func (f *IvFuncs) cacheRef(ctx context.Context, image string) (string, *imagedataloader.ImageData, error) {
	if f.ivCache == nil {
		return image, nil, nil
	}
	if _, err := name.NewDigest(image, f.nameOpts...); err == nil {
		return image, nil, nil
	}
	// Resolve the tag only. The digest-pinned image is fetched on a cache miss,
	// so a cache hit costs one registry read.
	img, err := f.getImage(ctx, image)
	if err != nil {
		return "", nil, fmt.Errorf("failed to get imagedata: %v", err)
	}
	if img.ResolvedImage == "" || img.ResolvedImage == image {
		return image, img, nil
	}
	return img.ResolvedImage, nil, nil
}

// cachedFailure reports whether the negative cache holds a recent failed
// verification of image under cacheKey (see --imageVerifyNegativeCacheTTL), and
// how many attestors verified then. On a hit it restores the recorded failures as
// diagnostics, so a denial still says why, and records the result like a fresh
// verification would.
func (f *IvFuncs) cachedFailure(cacheKey, image string, attestors []v1beta1.Attestor, attest *v1beta1.Attestation, attestation string, mode verifyMode) (bool, int) {
	if f.ivCache == nil || len(attestors) == 0 {
		return false, 0
	}
	scope, ok := negativeCacheScope(f.creds, f.policy)
	if !ok {
		return false, 0
	}
	found, count, diags, err := f.ivCache.GetNegative(cacheKey, attestors, attest, scope)
	if err != nil {
		f.logger.Error(err, "error occurred during image verify negative cache get", "image", image)
		return false, 0
	}
	if !found {
		return false, 0
	}
	f.logger.V(4).Info("image verification negative cache hit", "image", image, "attestation", attestation, "policy", f.policyName())
	reasons := make([]string, 0, len(diags))
	for _, d := range diags {
		f.diagnostics.record(image, d.Attestor, attestation, errors.New(d.Err))
		reasons = append(reasons, fmt.Sprintf("attestor %q: %s", d.Attestor, d.Err))
	}
	f.traceStep(trace.VerificationStep{Path: trace.VerifyPathFailureCache, Image: cacheKey, Result: trace.StepFail, Detail: strings.Join(reasons, "; ")})
	if mode.record {
		f.record(image, cacheKey, false)
	}
	return true, count
}

// cacheFailure records in the negative cache that only count of attestors
// verified image, with the failures of the others. A failure that may not
// recur, such as a timeout or a registry error, is not cached.
func (f *IvFuncs) cacheFailure(image string, attestors []v1beta1.Attestor, attest *v1beta1.Attestation, count int, failures []negDiag) {
	if f.ivCache == nil || len(attestors) == 0 || hasTransientDiag(failures) {
		return
	}
	scope, ok := negativeCacheScope(f.creds, f.policy)
	if !ok {
		return
	}
	if _, err := f.ivCache.SetNegative(image, attestors, attest, scope, count, toNegativeDiags(failures)); err != nil {
		f.logger.Error(err, "error occurred during image verify negative cache set", "image", image)
	}
}

// cacheableFailure reports whether a failure is the result of a full
// verification of img, so it can be cached. A check of an index digest without
// the platform-image fallback, as an arch call makes first, is not: caching it
// under the same key would make a later call without arch deny the image without
// checking its platform images.
func cacheableFailure(img *imagedataloader.ImageData, mode verifyMode) bool {
	return mode.indexFallback || img == nil || img.ImageIndex == nil
}
