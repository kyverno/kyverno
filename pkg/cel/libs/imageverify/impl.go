package imageverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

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
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/kyverno/sdk/extensions/registryclient"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

type IvFuncs struct {
	types.Adapter

	logger          logr.Logger
	imgCtx          imagedataloader.ImageContext
	policy          v1beta1.ImageValidatingPolicyLike
	creds           *v1beta1.Credentials
	imgRules        []compiler.MatchImageReference
	attestationList map[string]v1beta1.Attestation
	cosignVerifier  cosignImageVerifier
	notaryVerifier  notaryImageVerifier
	ivCache         imageverifycache.Client
	flights         *flightGroup
	authOpts        []remote.Option
	nameOpts        []name.Option
	verifications   *ImageVerificationResults
	diagnostics     *verificationDiagnostics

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

	// by default, try to use the options built globally from flags
	authOpts, nameOpts := registryclient.GlobalOptsOrDefault(context.Background())
	if spec.Credentials != nil {
		authOpts, nameOpts = imagecredentials.RemoteOptions(lister, *spec.Credentials, credentialNamespace, logger)
	}

	return &IvFuncs{
		Adapter:         adapter,
		logger:          logger,
		policy:          ivpol,
		creds:           spec.Credentials,
		imgRules:        imgRules,
		attestationList: attestationMap(ivpol),
		nameOpts:        nameOpts,
		authOpts:        authOpts,
		flights:         defaultVerifyFlights,
		cosignVerifier:  cosign.NewVerifier(lister, logger),
		notaryVerifier:  notary.NewVerifier(logger),
	}, nil
}

// pendingKey builds the request-scoped lookup key used by the
// pendingIntotoRestores map.
func pendingKey(image, attestation string) string {
	return image + "\x00" + attestation
}

func (f *IvFuncs) verify_image_signature_string_stringarray(image ref.Val, attestors ref.Val) ref.Val {
	ctx := f.requestContext()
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

		negScope, negScopeOK := negativeCacheScope(f.creds, f.policy)
		if f.ivCache != nil {
			if found, _, err := f.ivCache.Get(image, attestors, nil); err != nil {
				f.logger.Error(err, "error occurred during image verify cache get", "image", image)
			} else if found {
				f.logger.V(4).Info("image signature verification cache hit", "image", image, "policy", f.policy.GetName())
				f.verifications.Record(image, true)
				return f.NativeToValue(len(attestors))
			} else if negScopeOK {
				if negFound, negCount, negDiags, err := f.ivCache.GetNegative(image, attestors, nil, negScope); err != nil {
					f.logger.Error(err, "error occurred during image verify negative cache get", "image", image)
				} else if negFound {
					f.logger.V(4).Info("image signature verification negative cache hit", "image", image, "policy", f.policy.GetName())
					for _, d := range negDiags {
						f.diagnostics.record(image, d.Attestor, "", errors.New(d.Err))
					}
					if len(attestors) > 0 {
						f.verifications.Record(image, false)
					}
					return f.NativeToValue(negCount)
				}
			}
		}

		key := signatureFlightKey(image, attestors, f.creds, f.policy, f.imgCtx)
		res, _, err := doSingleflight(ctx, f.flightGroup(), key, func(flightCtx context.Context) (signatureFlightResult, error) {
			// Fetch image data once before the loop: the image reference and
			// credentials are the same for every attestor.
			img, err := f.imgCtx.Get(flightCtx, image, WithRequestContext(flightCtx, f.authOpts), f.nameOpts)
			if err != nil {
				return signatureFlightResult{}, err
			}

			var out signatureFlightResult
			for _, attestor := range attestors {
				if attestor.IsCosign() {
					f.logger.V(4).Info("verifying image signature", "image", image, "attestor", attestor.Name, "type", "cosign")
					if err := f.cosignVerifier.VerifyImageSignature(flightCtx, img, &attestor); err != nil {
						out.diags = append(out.diags, flightDiag{attestor: attestor.Name, err: err})
						f.logger.V(6).Info("image signature verification failed", "image", image, "attestor", attestor.Name, "type", "cosign", "error", err)
					} else {
						f.logger.V(4).Info("image signature verified", "image", image, "attestor", attestor.Name, "type", "cosign")
						out.count += 1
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
					if err := f.notaryVerifier.VerifyImageSignature(flightCtx, img, certs, tsaCerts); err != nil {
						out.diags = append(out.diags, flightDiag{attestor: attestor.Name, err: err})
						f.logger.V(6).Info("image signature verification failed", "image", image, "attestor", attestor.Name, "type", "notary", "error", err)
					} else {
						f.logger.V(4).Info("image signature verified", "image", image, "attestor", attestor.Name, "type", "notary")
						out.count += 1
					}
				}
			}
			f.logger.V(6).Info("verifyImageSignatures returning", "image", image, "verifiedCount", out.count)
			if f.ivCache != nil && len(attestors) > 0 {
				if out.count == len(attestors) {
					if _, err := f.ivCache.Set(image, attestors, nil, nil); err != nil {
						f.logger.Error(err, "error occurred during image verify cache set", "image", image)
					}
				} else if negScopeOK {
					negDiags := flightDiagsToNegDiags(out.diags)
					if !hasTransientDiag(negDiags) {
						if _, err := f.ivCache.SetNegative(image, attestors, nil, negScope, out.count, toNegativeDiags(negDiags)); err != nil {
							f.logger.Error(err, "error occurred during image verify negative cache set", "image", image)
						}
					}
				}
			}
			return out, nil
		})
		if err != nil {
			return types.NewErr("failed to get imagedata: %v", err)
		}
		for _, d := range res.diags {
			f.diagnostics.record(image, d.attestor, "", d.err)
		}
		if len(attestors) > 0 {
			f.verifications.Record(image, res.count == len(attestors))
		}
		return f.NativeToValue(res.count)
	}
}

func (f *IvFuncs) verify_image_attestations_string_string_stringarray(args ...ref.Val) ref.Val {
	ctx := f.requestContext()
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
		negScope, negScopeOK := negativeCacheScope(f.creds, f.policy)
		if f.ivCache != nil {
			if found, payloads, err := f.ivCache.Get(image, attestors, &attest); err != nil {
				f.logger.Error(err, "error occurred during image verify cache get", "image", image)
			} else if found {
				usable := len(payloads) > 0
				var referrers []gcrv1.Descriptor
				if attest.IsReferrer() {
					referrers, usable = decodeVerifiedReferrers(payloads[attest.Referrer.Type], attest.Referrer.Type)
				}
				if !usable {
					// there are verified payloads in the cache but they are unusable. fetch the image from the start
					f.logger.V(4).Info("cache hit has no payload to restore, falling back to re-verification", "image", image, "attestation", attestation)
				} else {
					// store payloads in case a subsequent call to extractPayload is gonna
					// happen in that admission request
					if len(referrers) > 0 {
						f.pendingReferrerRestores[pendingKey(image, attestation)] = referrers
					} else if len(payloads) > 0 {
						f.pendingIntotoRestores[pendingKey(image, attestation)] = payloads
					}
					f.logger.V(4).Info("image attestation verification cache hit", "image", image, "policy", f.policy.GetName())
					f.verifications.Record(image, true)
					return f.NativeToValue(len(attestors))
				}
			} else if negScopeOK {
				if negFound, negCount, negDiags, err := f.ivCache.GetNegative(image, attestors, &attest, negScope); err != nil {
					f.logger.Error(err, "error occurred during image verify negative cache get", "image", image)
				} else if negFound {
					f.logger.V(4).Info("image attestation verification negative cache hit", "image", image, "attestation", attestation, "policy", f.policy.GetName())
					for _, d := range negDiags {
						f.diagnostics.record(image, d.Attestor, attestation, errors.New(d.Err))
					}
					if len(attestors) > 0 {
						f.verifications.Record(image, false)
					}
					return f.NativeToValue(negCount)
				}
			}
		}
		for _, attestor := range attestors {
			if attestor.IsNotary() && attest.Referrer == nil {
				return types.NewErr("notary verifier only supports oci 1.1 referrers as attestations")
			}
		}
		key := attestationFlightKey(image, attestors, attest, f.creds, f.policy, f.imgCtx)
		res, shared, err := doSingleflight(ctx, f.flightGroup(), key, func(flightCtx context.Context) (attestationFlightResult, error) {
			img, err := f.imgCtx.Get(flightCtx, image, WithRequestContext(flightCtx, f.authOpts), f.nameOpts)
			if err != nil {
				return attestationFlightResult{}, err
			}

			var out attestationFlightResult
			var verifiedReferrers []gcrv1.Descriptor
			for _, attestor := range attestors {
				if attestor.IsCosign() {
					f.logger.V(4).Info("verifying attestation signature", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "cosign")
					if err := f.cosignVerifier.VerifyAttestationSignature(flightCtx, img, &attest, &attestor); err != nil {
						out.diags = append(out.diags, flightDiag{attestor: attestor.Name, err: err})
						f.logger.V(6).Info("attestation signature verification failed", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "cosign", "error", err)
					} else {
						f.logger.V(4).Info("attestation signature verified", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "cosign")
						out.count += 1
					}
				} else if attestor.IsNotary() {
					var certs, tsaCerts string
					if attestor.Notary.Certs != nil {
						certs = attestor.Notary.Certs.Value
					}
					if attestor.Notary.TSACerts != nil {
						tsaCerts = attestor.Notary.TSACerts.Value
					}
					f.logger.V(4).Info("verifying attestation signature", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "notary")
					if verified, err := f.notaryVerifier.VerifyAttestationSignature(flightCtx, img, attest.Referrer.Type, certs, tsaCerts); err != nil {
						out.diags = append(out.diags, flightDiag{attestor: attestor.Name, err: err})
						f.logger.V(6).Info("attestation signature verification failed", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "notary", "error", err)
					} else {
						f.logger.V(4).Info("attestation signature verified", "image", image, "attestation", attestation, "attestor", attestor.Name, "type", "notary")
						verifiedReferrers = append(verifiedReferrers, verified...)
						out.count += 1
					}
				}
			}
			f.logger.V(6).Info("verifyAttestationSignatures returning", "image", image, "attestation", attestation, "verifiedCount", out.count)
			if len(attestors) > 0 && out.count > 0 {
				if attest.IsReferrer() {
					out.referrers = dedupReferrers(verifiedReferrers)
				} else if attest.IsInToto() {
					out.intotoPayloads = intotoPayloadsFromImage(img, attest)
				}
			}
			if f.ivCache != nil && len(attestors) > 0 {
				if out.count == len(attestors) {
					// extract verified payloads (attestations) from the verified image
					// so we can put it in the ivCache
					payloads := out.intotoPayloads
					if attest.IsReferrer() {
						payloads = verifiedReferrersPayload(attest, out.referrers)
					}
					if len(payloads) == 0 {
						// we couldn't capture payloads. don't set anything in the cache. the next admission request
						// will verify from scratch
						f.logger.Error(nil, "skipping cache write: failed to capture attestation payload after successful verification", "image", image, "attestation", attestation)
					} else if _, err := f.ivCache.Set(image, attestors, &attest, payloads); err != nil {
						f.logger.Error(err, "error occurred during image verify cache set", "image", image)
					}
				} else if negScopeOK {
					negDiags := flightDiagsToNegDiags(out.diags)
					if !hasTransientDiag(negDiags) {
						if _, err := f.ivCache.SetNegative(image, attestors, &attest, negScope, out.count, toNegativeDiags(negDiags)); err != nil {
							f.logger.Error(err, "error occurred during image verify negative cache set", "image", image)
						}
					}
				}
			}
			return out, nil
		})
		if err != nil {
			return types.NewErr("failed to get imagedata: %v", err)
		}
		for _, d := range res.diags {
			f.diagnostics.record(image, d.attestor, attestation, d.err)
		}
		if shared {
			pKey := pendingKey(image, attestation)
			if len(res.referrers) > 0 {
				f.pendingReferrerRestores[pKey] = dedupReferrers(append(f.pendingReferrerRestores[pKey], res.referrers...))
			} else if len(res.intotoPayloads) > 0 {
				f.pendingIntotoRestores[pKey] = res.intotoPayloads
			}
		}
		if len(attestors) > 0 {
			f.verifications.Record(image, res.count == len(attestors))
		}
		return f.NativeToValue(res.count)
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

// verifiedReferrersPayload caches the descriptors of the referrers Notary
// verified, not their content: extractPayload() restores them onto ImageData,
// which fetches the content by digest. It is a list so every verified referrer
// of a type can be cached (#17892). Each referrer is cached once, and only with
// the fields the restore needs, so registry-supplied annotations or embedded
// data can't inflate the entry.
func verifiedReferrersPayload(attest v1beta1.Attestation, verified []gcrv1.Descriptor) map[string][]byte {
	descs := dedupReferrers(verified)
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
	if image, err := utils.ConvertToNative[string](image); err != nil {
		return types.WrapErr(err)
	} else if attestation, err := utils.ConvertToNative[string](attestation); err != nil {
		return types.WrapErr(err)
	} else {
		attest, ok := f.attestationList[attestation]
		if !ok {
			return types.NewErr("attestation not found in policy: %s", attestation)
		}
		img, err := f.imgCtx.Get(ctx, image, WithRequestContext(ctx, f.authOpts), f.nameOpts)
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

func (f *IvFuncs) get_image_data_string(image ref.Val) ref.Val {
	ctx := f.requestContext()
	if image, err := utils.ConvertToNative[string](image); err != nil {
		return types.WrapErr(err)
	} else {
		key := imageDataFlightKey(image, f.creds, f.policy, f.imgCtx)
		data, _, err := doSingleflight(ctx, f.flightGroup(), key, func(flightCtx context.Context) (any, error) {
			img, err := f.imgCtx.Get(flightCtx, image, WithRequestContext(flightCtx, f.authOpts), f.nameOpts)
			if err != nil {
				return nil, fmt.Errorf("failed to get imagedata: %w", err)
			}
			// Convert through JSON: since cel-go v0.31 (#17067) NativeToValue only converts
			// registered native types, and imagedataloader.ImageData is not one.
			val, err := utils.GetValue(img.Data())
			if err != nil {
				return nil, fmt.Errorf("failed to convert imagedata: %w", err)
			}
			return val, nil
		})
		if err != nil {
			return types.WrapErr(err)
		}
		return f.NativeToValue(data)
	}
}

func flightDiagsToNegDiags(diags []flightDiag) []negDiag {
	out := make([]negDiag, 0, len(diags))
	for _, d := range diags {
		out = append(out, negDiag{attestor: d.attestor, err: d.err})
	}
	return out
}
