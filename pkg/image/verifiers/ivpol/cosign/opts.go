package cosign

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	imagecredentials "github.com/kyverno/kyverno/pkg/image/verification/credentials"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/kyverno/pkg/sigstoretuf"
	kubeutils "github.com/kyverno/kyverno/pkg/utils/kube"
	"github.com/sigstore/cosign/v3/pkg/blob"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	sigs "github.com/sigstore/cosign/v3/pkg/signature"
	rekor "github.com/sigstore/rekor/pkg/client"
	"github.com/sigstore/rekor/pkg/generated/client"
	"github.com/sigstore/sigstore-go/pkg/root"
	sigstoreTuf "github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore/pkg/fulcioroots"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/tuf"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

var (
	tufInitializeFn = func(ctx context.Context, mirror string, rootBytes []byte) error {
		return tuf.Initialize(ctx, mirror, rootBytes)
	}
	getRekorPubsFn = func(ctx context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return cosign.GetRekorPubs(ctx)
	}
	getCTLogPubsFn = func(ctx context.Context) (*cosign.TrustedTransparencyLogPubKeys, error) {
		return cosign.GetCTLogPubs(ctx)
	}
	getFulcioRootsFn        = func() (*x509.CertPool, error) { return fulcioroots.Get() }
	getFulcioIntermedFn     = func() (*x509.CertPool, error) { return fulcioroots.GetIntermediates() }
	getTrustedRootFromTUFFn = func(ctx context.Context, t *v1beta1.TUF) (*root.TrustedRoot, error) {
		return getTrustedRootFromTUF(ctx, t)
	}
)

// maxIntermediateCerts limits the number of intermediate certificates accepted
// from user-provided certificate chains to mitigate CVE-2026-32280 (DoS via
// unbounded work in crypto/x509 certificate chain building).
const maxIntermediateCerts = 10

// maxTrustedRootJSONSize limits the size of an inline trustedRoot JSON value
// (att.TrustedRoot.Value) accepted for parsing. This value can be
// user-controlled (e.g. sourced via a CEL expression reading a ConfigMap), so
// an unbounded size could cause excessive memory/CPU usage during policy
// evaluation. 1 MiB is generous relative to real-world trusted root
// documents (GitHub's is ~26 KB).
const maxTrustedRootJSONSize = 1 << 20 // 1 MiB

// pemCertBlockHeader is the PEM block header used to count certificate blocks
// cheaply before full ASN.1 parsing.
var pemCertBlockHeader = []byte("-----BEGIN CERTIFICATE-----")

type tsaTrustedMaterial struct {
	*root.BaseTrustedMaterial
	timestampingAuthority *root.SigstoreTimestampingAuthority
}

func (t tsaTrustedMaterial) TimestampingAuthorities() []root.TimestampingAuthority {
	return []root.TimestampingAuthority{t.timestampingAuthority}
}

// countPEMCertBlocks returns the number of CERTIFICATE PEM blocks in the input
// using a cheap byte scan, so we can reject oversized chains before doing the
// expensive PEM/ASN.1 parsing work.
func countPEMCertBlocks(pem []byte) int {
	return bytes.Count(pem, pemCertBlockHeader)
}

func checkOptions(ctx context.Context, att *v1beta1.Cosign, baseROpts []remote.Option, baseNOpts []name.Option, secretLister corev1listers.SecretLister) (*cosign.CheckOpts, error) {
	// Each verification owns the options appended for its source and context.
	baseROpts = slices.Clone(baseROpts)
	// Key/certificate verification with the transparency log ignored needs no
	// Sigstore infrastructure (TUF, Rekor, CTLog), mirroring cosign.
	ignoreTlog := att.CTLog != nil && att.CTLog.InsecureIgnoreTlog
	keyOrCert := att.Keyless == nil && (att.Key != nil || att.Certificate != nil)
	skipSigstoreInfra := keyOrCert && ignoreTlog
	cosignRemoteOpts := []ociremote.Option{}

	if att.Source != nil {
		remoteOpts, err := sourceRemoteOpts(secretLister, att.Source)
		if err != nil {
			return nil, err
		}
		baseROpts = append(baseROpts, remoteOpts...)
		if len(att.Source.Repository) > 0 {
			signatureRepo, err := name.NewRepository(att.Source.Repository)
			if err != nil {
				return nil, fmt.Errorf("failed to parse signature repository %s: %w", att.Source.Repository, err)
			}

			cosignRemoteOpts = append(cosignRemoteOpts, ociremote.WithTargetRepository(signatureRepo))
		}
		if len(att.Source.TagPrefix) != 0 {
			cosignRemoteOpts = append(cosignRemoteOpts, ociremote.WithPrefix(att.Source.TagPrefix))
		}
	}
	// A cached image may carry older registry options; verification owns the request context.
	baseROpts = append(baseROpts, remote.WithContext(ctx))
	cosignRemoteOpts = append(cosignRemoteOpts, ociremote.WithRemoteOptions(baseROpts...), ociremote.WithNameOptions(baseNOpts...))

	var err error
	var trust *sigstoreTrustMaterial
	opts := &cosign.CheckOpts{
		RegistryClientOpts: cosignRemoteOpts,
	}

	if !skipSigstoreInfra {
		if att.TrustedRoot != nil && att.TrustedRoot.Value != "" {
			// An inline trusted root replaces the TUF-distributed one and
			// takes precedence over the tuf field, so the TUF repository is
			// never contacted: a cluster without egress verifies against the
			// inline root alone.
			tr, err := parseInlineTrustedRoot(att.TrustedRoot.Value)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve trusted material: %w", err)
			}
			trust = trustFromTrustedRoot(tr)
			if err := checkInlineTrustedRootCoverage(att, trust); err != nil {
				return nil, err
			}
		} else {
			// initTUFAndFetch initializes the TUF singleton and reads all
			// TUF-derived trust material (Rekor/CTLog pubkeys, trusted root,
			// Fulcio roots) in a single mutex acquisition, so no concurrent
			// goroutine can reinitialize the singleton with a different mirror
			// between the init step and the reads.
			trust, err = initTUFAndFetch(ctx, att.TUF)
			if err != nil {
				return nil, err
			}
		}

		rekorClient, rekorPubKeys, ctlogPubKey, err := getRekor(ctx, att.CTLog, trust.rekorPubKeys, trust.ctlogPubKeys)
		if err != nil {
			return nil, fmt.Errorf("getting Rekor public keys:  %w", err)
		}
		opts.RekorClient = rekorClient
		opts.RekorPubKeys = rekorPubKeys
		opts.CTLogPubKeys = ctlogPubKey

		if opts.RekorClient == nil {
			if opts.RekorPubKeys != nil {
				opts.Offline = true
			}
		}

		opts.TrustedMaterial = trust.trustedRoot
	}

	// An inline trustedRoot carries its own Sigstore trust material, so it is
	// honored on the fast path too: skipping TUF, Rekor and CTLog does not make
	// the inline root unnecessary, and with no TUF-derived root to fall back to
	// it is the only trust material available. Resolving before the TSA block
	// below also lets a timestamping authority wrap an inline root. Without an
	// inline root TrustedMaterial stays an untyped nil, so callers that branch on
	// TrustedMaterial != nil (cosign's "a trusted root is required" guard, the
	// TSA wrapping below, shouldUseSignedTimestamps) behave as before.
	if skipSigstoreInfra && att.TrustedRoot != nil && att.TrustedRoot.Value != "" {
		tr, err := parseInlineTrustedRoot(att.TrustedRoot.Value)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve trusted material: %w", err)
		}
		opts.TrustedMaterial = tr
		// cosign ignores RootCerts once TrustedMaterial is set, so a certChain on
		// a certificate attestor would no longer be enforced. Keep it enforced by
		// requiring signing certificates to chain to both the inline root and
		// certChain.
		if att.Certificate != nil && att.Certificate.CertificateChain != nil && att.Certificate.CertificateChain.Value != "" {
			chainPEM := []byte(att.Certificate.CertificateChain.Value)
			if n := countPEMCertBlocks(chainPEM); n > maxIntermediateCerts+1 {
				return nil, fmt.Errorf("certificate chain too long (%d), maximum allowed is %d", n, maxIntermediateCerts+1)
			}
			chainRoots, err := certPoolFromBytes(chainPEM)
			if err != nil {
				return nil, fmt.Errorf("failed to load certificates: %w", err)
			}
			opts.TrustedMaterial = certChainConstrainedMaterial{TrustedMaterial: tr, chainRoots: chainRoots}
		}
	}

	if att.CTLog != nil {
		opts.IgnoreSCT = att.CTLog.InsecureIgnoreSCT
		opts.IgnoreTlog = att.CTLog.InsecureIgnoreTlog
		if att.CTLog.TSACertChain != "" {
			// Cheap pre-check on the raw PEM to reject oversized chains
			// before expensive ASN.1 parsing (CVE-2026-32280).
			if n := countPEMCertBlocks([]byte(att.CTLog.TSACertChain)); n > maxIntermediateCerts+2 {
				return nil, fmt.Errorf("TSA certificate chain contains too many certificates (%d), maximum allowed is %d", n, maxIntermediateCerts+2)
			}
			leaves, intermediates, roots, err := splitCertChain([]byte(att.CTLog.TSACertChain))
			if err != nil {
				return nil, fmt.Errorf("error splitting tsa certificates: %w", err)
			}
			if len(leaves) > 1 {
				return nil, fmt.Errorf("certificate chain must contain at most one TSA certificate")
			}
			if len(intermediates) > maxIntermediateCerts {
				return nil, fmt.Errorf("TSA certificate chain contains too many intermediate certificates (%d), maximum allowed is %d", len(intermediates), maxIntermediateCerts)
			}
			if len(leaves) == 1 {
				opts.TSACertificate = leaves[0]
			}
			opts.TSAIntermediateCertificates = intermediates
			opts.TSARootCertificates = roots
			opts.UseSignedTimestamps = true
			if opts.TrustedMaterial != nil && len(roots) > 0 {
				trustedMaterials := root.TrustedMaterialCollection{opts.TrustedMaterial}
				for _, tsaRoot := range roots {
					tsa := &root.SigstoreTimestampingAuthority{
						Root:          tsaRoot,
						Intermediates: intermediates,
						Leaf:          opts.TSACertificate,
					}
					trustedMaterials = append(trustedMaterials, tsaTrustedMaterial{BaseTrustedMaterial: &root.BaseTrustedMaterial{}, timestampingAuthority: tsa})
				}
				opts.TrustedMaterial = trustedMaterials
			}
		}
	}

	if att.Keyless != nil {
		for _, id := range att.Keyless.Identities {
			opts.Identities = append(opts.Identities,
				cosign.Identity{
					Issuer:        id.Issuer,
					Subject:       id.Subject,
					IssuerRegExp:  id.IssuerRegExp,
					SubjectRegExp: id.SubjectRegExp,
				})
		}
		if err := applyAdditionalExtensions(opts, att.Keyless.AdditionalExtensions); err != nil {
			return nil, err
		}
		// trust is always non-nil when att.Keyless != nil because
		// skipSigstoreInfra requires keyOrCert=true (att.Keyless==nil).
		opts.RootCerts = trust.fulcioRoots
		opts.IntermediateCerts = trust.fulcioIntermediates
		if att.Keyless.Roots != "" {
			cp, err := certPoolFromBytes([]byte(att.Keyless.Roots))
			if err != nil {
				return nil, fmt.Errorf("failed to load Root certificates: %w", err)
			}
			opts.RootCerts = cp
		}

		return opts, nil
	}

	if att.Key != nil {
		if len(att.Key.Data) > 0 {
			opts.SigVerifier, err = decodePEM([]byte(att.Key.Data), signatureAlgorithmMap[att.Key.HashAlgorithm])
			if err != nil {
				return nil, fmt.Errorf("failed to load public key from PEM: %w", err)
			}
		} else if len(att.Key.KMS) != 0 {
			opts.SigVerifier, err = sigs.PublicKeyFromKeyRefWithHashAlgo(ctx, att.Key.KMS, signatureAlgorithmMap[att.Key.HashAlgorithm])
			if err != nil {
				return nil, fmt.Errorf("failed to load public key from %s: %w", att.Key.KMS, err)
			}
		} else {
			// A key attestor with neither data nor kms carries no verifier material.
			// data, kms and expression are all optional in the CRD with no one-of
			// rule, and an expression is resolved into Data before checkOptions runs
			// (variables.CompiledAttestor.Evaluate), so nothing can populate it later.
			//
			// This used to fail closed only incidentally: TrustedMaterial stayed nil
			// on this path, so cosign's "a trusted root is required" guard tripped.
			// Now that an inline trustedRoot is resolved here, the trusted root alone
			// would satisfy that guard and cosign would attempt identity-based
			// verification with no key and no identities configured, since Identities
			// is only populated for a keyless attestor. Reject it explicitly instead.
			//
			// Only the key branch is checked. A certificate attestor legitimately
			// leaves SigVerifier nil when it supplies certChain without a leaf cert,
			// which is the identity-based configuration issue #17562 is about.
			return nil, fmt.Errorf("key attestor requires one of data, kms or expression")
		}
		return opts, nil
	}

	if att.Certificate != nil {
		hasCert := att.Certificate.Certificate != nil && att.Certificate.Certificate.Value != ""
		hasChain := att.Certificate.CertificateChain != nil && att.Certificate.CertificateChain.Value != ""
		if hasCert {
			// load cert and optionally a cert chain as a verifier
			cert, err := certFromBytes([]byte(att.Certificate.Certificate.Value))
			if err != nil {
				return nil, fmt.Errorf("failed to load certificate from %s: %w", att.Certificate.Certificate, err)
			}

			if att.Certificate.CertificateChain == nil || att.Certificate.CertificateChain.Value == "" {
				opts.SigVerifier, err = signature.LoadVerifier(cert.PublicKey, signatureAlgorithmMap[""])
				if err != nil {
					return nil, fmt.Errorf("failed to load signature from certificate: %w", err)
				}
			} else {
				// Verify certificate with chain.
				// Cheap pre-check on the raw PEM to reject oversized chains
				// before expensive ASN.1 parsing (CVE-2026-32280).
				if n := countPEMCertBlocks([]byte(att.Certificate.CertificateChain.Value)); n > maxIntermediateCerts+1 {
					return nil, fmt.Errorf("certificate chain too long (%d), maximum allowed is %d", n, maxIntermediateCerts+1)
				}
				chain, err := certChainFromBytes([]byte(att.Certificate.CertificateChain.Value))
				if err != nil {
					return nil, fmt.Errorf("failed to load certificate chain: %w", err)
				}
				if len(chain) > maxIntermediateCerts+1 {
					return nil, fmt.Errorf("certificate chain too long (%d), maximum allowed is %d", len(chain), maxIntermediateCerts+1)
				}
				opts.SigVerifier, err = cosign.ValidateAndUnpackCertWithChain(cert, chain, opts)
				if err != nil {
					return nil, fmt.Errorf("failed to load validate certificate chain: %w", err)
				}
			}
		}
		if att.Certificate.CertificateChain != nil && att.Certificate.CertificateChain.Value != "" {
			// load cert chain as roots
			cp, err := certPoolFromBytes([]byte(att.Certificate.CertificateChain.Value))
			if err != nil {
				return nil, fmt.Errorf("failed to load certificates: %w", err)
			}
			opts.RootCerts = cp
		}
		if !hasCert && !hasChain {
			// A certificate attestor with neither certificate nor certChain carries
			// no verifier material, for the same reasons as the key attestor above:
			// with an inline trustedRoot it would accept any certificate that
			// chains to that root. A certChain-only attestor stays valid.
			return nil, fmt.Errorf("certificate attestor requires a certificate or certChain")
		}

		return opts, nil
	}
	return nil, fmt.Errorf("cosign verifier needs to have one key, keyless or certificate fields set")
}

// sigstoreTrustMaterial holds all TUF-derived trust material fetched by
// initTUFAndFetch in a single locked operation.
type sigstoreTrustMaterial struct {
	rekorPubKeys        *cosign.TrustedTransparencyLogPubKeys
	ctlogPubKeys        *cosign.TrustedTransparencyLogPubKeys
	trustedRoot         *root.TrustedRoot
	fulcioRoots         *x509.CertPool
	fulcioIntermediates *x509.CertPool
}

// take extensions that exist in the policy's definition and use them to populate
// attestation opts
func applyAdditionalExtensions(opts *cosign.CheckOpts, extensions map[string]string) error {
	// canonicalize friendly names to OIDs so that both spellings of the same
	// extension collapse to one entry, rejecting conflicting values
	byOID := make(map[string]string, len(extensions))
	for _, key := range slices.Sorted(maps.Keys(extensions)) {
		oid, ok := canonicalExtensionOID(key) // translate a friendly key to an OID
		if !ok {
			return fmt.Errorf("invalid certificate extension %q in additionalExtensions", key)
		}
		if oid == cosign.CertExtensionOIDCIssuer {
			return fmt.Errorf("additionalExtensions key %q is not supported, use identities issuer or issuerRegExp", key)
		}
		value := extensions[key]
		if prev, isDuplicated := byOID[oid]; isDuplicated && prev != value {
			return fmt.Errorf("additionalExtensions contains conflicting values for certificate extension %s (%s): %q and %q",
				oid, cosign.CertExtensionMap[oid], prev, value)
		}
		byOID[oid] = value
	}
	for oid, value := range byOID {
		switch oid {
		case cosign.CertExtensionGithubWorkflowTrigger:
			opts.CertGithubWorkflowTrigger = value
		case cosign.CertExtensionGithubWorkflowSha:
			opts.CertGithubWorkflowSha = value
		case cosign.CertExtensionGithubWorkflowName:
			opts.CertGithubWorkflowName = value
		case cosign.CertExtensionGithubWorkflowRepository:
			opts.CertGithubWorkflowRepository = value
		case cosign.CertExtensionGithubWorkflowRef:
			opts.CertGithubWorkflowRef = value
		}
	}
	return nil
}

// canonicalExtensionOID resolves an OID or its friendly name to the OID.
func canonicalExtensionOID(key string) (string, bool) {
	// its an oid, return that directly
	if _, ok := cosign.CertExtensionMap[key]; ok {
		return key, true
	}
	// if its a friendly name, iterate on the extensions map and check
	// if the value is equal to the passed key, then return that map key
	for oid, name := range cosign.CertExtensionMap {
		if name == key {
			return oid, true
		}
	}
	return "", false
}

// initTUFAndFetch pre-reads any file-based TUF root (pure I/O), then
// atomically initializes the TUF singleton and fetches all TUF-derived
// trust material within a single sigstoretuf.WithLock acquisition.
// This prevents a concurrent goroutine from reinitializing the singleton
// with a different mirror between the initialization and the reads.
//
// Uses the sigstore-go TUF client (go-tuf/v2) for trusted_root.json to
// support TAP-15 succinct_roles (hash-bin delegations), and falls back
// to trusted_root.json when individual TUF targets are missing.
func initTUFAndFetch(ctx context.Context, t *v1beta1.TUF) (*sigstoreTrustMaterial, error) {
	// Step 1: read optional root bytes — pure I/O, no TUF lock needed.
	var rootBytes []byte
	mirror := tuf.DefaultRemoteRoot
	if t != nil {
		var err error
		if t.Root.Path != "" {
			rootBytes, err = blob.LoadFileOrURL(t.Root.Path)
			if err != nil {
				return nil, fmt.Errorf("failed to read alternate TUF root file %q: %w", t.Root.Path, err)
			}
		} else if t.Root.Data != "" {
			rootBytes, err = base64.StdEncoding.DecodeString(t.Root.Data)
			if err != nil {
				return nil, fmt.Errorf("failed to base64-decode inline TUF root data: %w", err)
			}
		}
		if t.Mirror != "" {
			mirror = t.Mirror
		}
	}

	// Step 2: hold the process-wide TUF mutex for init + all reads so
	// that no other goroutine can reinitialize the singleton between them.
	// Note: fn must call sigstore/TUF functions directly (not through
	// sigstoretuf wrappers) to avoid deadlocking on the same mutex.
	var m sigstoreTrustMaterial
	err := sigstoretuf.WithLock(func() error {
		if err := tufInitializeFn(ctx, mirror, rootBytes); err != nil {
			return fmt.Errorf("failed to initialize TUF client (mirror=%q): %w", mirror, err)
		}

		// Fetch trusted_root.json via sigstore-go TUF client (go-tuf/v2)
		// instead of tuf.NewFromEnv (go-tuf v0.7.0) to support TAP-15
		// succinct_roles (hash-bin delegations).
		tr, trustedRootErr := getTrustedRootFromTUFFn(ctx, t)
		if trustedRootErr != nil {
			return fmt.Errorf("getting trusted root: %w", trustedRootErr)
		}
		m.trustedRoot = tr

		// Fetch Rekor public keys — may fail for private TUF mirrors
		// that don't serve individual targets; fall back to trusted root.
		var err error
		m.rekorPubKeys, err = getRekorPubsFn(ctx)
		if err != nil {
			m.rekorPubKeys, err = rekorPubsFromTrustedRoot(m.trustedRoot)
			if err != nil {
				return fmt.Errorf("getting Rekor public keys: %w", err)
			}
		}

		// Fetch CTLog public keys — same caveat as Rekor.
		m.ctlogPubKeys, err = getCTLogPubsFn(ctx)
		if err != nil {
			m.ctlogPubKeys, err = ctLogPubsFromTrustedRoot(m.trustedRoot)
			if err != nil {
				return fmt.Errorf("getting CTLog public keys: %w", err)
			}
		}

		// Fetch Fulcio material — individual targets may be absent.
		var rootsErr, intermedErr error
		m.fulcioRoots, rootsErr = getFulcioRootsFn()
		m.fulcioIntermediates, intermedErr = getFulcioIntermedFn()
		if rootsErr != nil || intermedErr != nil {
			fRoots, fIntermediates, fErr := fulcioRootsFromTrustedRoot(m.trustedRoot)
			if fErr != nil {
				return fmt.Errorf("failed to fetch Fulcio material and trusted root fallback also failed: %w", fErr)
			}
			if rootsErr != nil {
				m.fulcioRoots = fRoots
			}
			if intermedErr != nil {
				m.fulcioIntermediates = fIntermediates
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func sourceRemoteOpts(secretLister corev1listers.SecretLister, src *v1beta1.Source) ([]remote.Option, error) {
	opts := make([]remote.Option, 0)
	if len(src.SignaturePullSecrets) > 0 {
		signaturePullSecrets := make([]string, 0, len(src.SignaturePullSecrets))
		for _, s := range src.SignaturePullSecrets {
			signaturePullSecrets = append(signaturePullSecrets, s.Name)
		}
		// No policy is in scope here, so take the namespace from the lister the
		// verifier was built with: NewIvFuncs confines it to the policy
		// namespace for a namespaced policy and leaves it unconfined for a
		// cluster-scoped one, which is exactly the distinction a bare
		// signaturePullSecrets name needs.
		namespace := kubeutils.CredentialNamespace(secretLister, config.KyvernoNamespace())
		kc := imagecredentials.NewSecretsKeychain(secretLister, namespace, logging.GlobalLogger(), signaturePullSecrets...)
		opts = append(opts, remote.WithAuthFromKeychain(kc))
	}
	return opts, nil
}

// getRekor resolves the Rekor client and the Rekor/CTLog transparency log
// public keys used to verify signed entry timestamps (SET) and signed
// certificate timestamps (SCT).
//
// When ctlog.InsecureIgnoreTlog is set, no Rekor URL or client is required:
// the transparency log verification will be skipped entirely by cosign, so
// building a Rekor client (which requires a URL) is unnecessary and should
// not fail policy evaluation. Similarly, when ctlog.InsecureIgnoreSCT is set,
// fetching CT log public keys is skipped.
//
// defaultRekorPubKeys/defaultCtlogPubKeys are the Rekor/CTLog public keys
// already fetched atomically alongside TUF initialization by
// initTUFAndFetch; they are reused here (when the policy does not override
// them explicitly) to avoid an extra TUF lock acquisition.
func getRekor(_ context.Context, ctlog *v1beta1.CTLog, defaultRekorPubKeys, defaultCtlogPubKeys *cosign.TrustedTransparencyLogPubKeys) (*client.Rekor, *cosign.TrustedTransparencyLogPubKeys, *cosign.TrustedTransparencyLogPubKeys, error) {
	// When CTLog is nil, default to the Rekor/CTLog pubkeys already fetched
	// atomically with initTUFAndFetch.
	if ctlog == nil {
		return nil, defaultRekorPubKeys, defaultCtlogPubKeys, nil
	}

	var (
		rekorClient *client.Rekor
		rekorPubKey *cosign.TrustedTransparencyLogPubKeys
		ctlogPubKey *cosign.TrustedTransparencyLogPubKeys
		err         error
	)

	if !ctlog.InsecureIgnoreTlog {
		if len(ctlog.URL) == 0 {
			return nil, nil, nil, fmt.Errorf("rekor URL must be provided")
		}
		rekorClient, err = rekor.GetRekorClient(ctlog.URL)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("error creating Rekor client: %w", err)
		}
		if ctlog.RekorPubKey == "" {
			// Reuse pre-fetched defaults to avoid an extra TUF lock acquisition.
			rekorPubKey = defaultRekorPubKeys
		} else {
			key := cosign.NewTrustedTransparencyLogPubKeys()
			if err := key.AddTransparencyLogPubKey([]byte(ctlog.RekorPubKey), tuf.Active); err != nil {
				return nil, nil, nil, fmt.Errorf("failed to parse rekor public keys: %w", err)
			}
			rekorPubKey = &key
		}
	}
	if !ctlog.InsecureIgnoreSCT {
		if ctlog.CTLogPubKey == "" {
			// Reuse pre-fetched defaults to avoid an extra TUF lock acquisition.
			ctlogPubKey = defaultCtlogPubKeys
		} else {
			key := cosign.NewTrustedTransparencyLogPubKeys()
			if err := key.AddTransparencyLogPubKey([]byte(ctlog.CTLogPubKey), tuf.Active); err != nil {
				return nil, nil, nil, fmt.Errorf("failed to parse ctlog public keys: %w", err)
			}
			ctlogPubKey = &key
		}
	}

	return rekorClient, rekorPubKey, ctlogPubKey, nil
}

// getTrustedRootFromTUF fetches trusted_root.json from the TUF repository
// using the sigstore-go TUF client (go-tuf/v2) which supports TAP-15
// succinct_roles (hash-bin delegations). This is the core fix for private
// Sigstore TUF mirrors (e.g. RSTUF) that serve targets via hash-bin
// delegations.
func getTrustedRootFromTUF(ctx context.Context, t *v1beta1.TUF) (*root.TrustedRoot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts := sigstoreTuf.DefaultOptions().WithContext(ctx)
	if t != nil {
		if t.Mirror != "" {
			opts.RepositoryBaseURL = t.Mirror
		}
		if t.Root.Path != "" {
			rootBytes, err := blob.LoadFileOrURL(t.Root.Path)
			if err != nil {
				return nil, fmt.Errorf("loading TUF root: %w", err)
			}
			opts.Root = rootBytes
		} else if t.Root.Data != "" {
			rootBytes, err := base64.StdEncoding.DecodeString(t.Root.Data)
			if err != nil {
				return nil, fmt.Errorf("decoding TUF root: %w", err)
			}
			opts.Root = rootBytes
		}
	}
	client, err := sigstoreTuf.New(opts)
	if err != nil {
		return nil, fmt.Errorf("creating sigstore-go TUF client: %w", err)
	}
	targetBytes, err := client.GetTarget("trusted_root.json")
	if err != nil {
		return nil, fmt.Errorf("getting trusted_root.json from TUF: %w", err)
	}
	trustedRoot, err := root.NewTrustedRootFromJSON(targetBytes)
	if err != nil {
		return nil, fmt.Errorf("parsing trusted root: %w", err)
	}
	return trustedRoot, nil
}

// rekorPubsFromTrustedRoot extracts Rekor transparency log public keys from
// a TrustedRoot, used as a fallback when individual TUF targets (rekor.pub)
// are unavailable.
func rekorPubsFromTrustedRoot(tr *root.TrustedRoot) (*cosign.TrustedTransparencyLogPubKeys, error) {
	if tr == nil {
		return nil, fmt.Errorf("trusted root not available")
	}
	keys := cosign.NewTrustedTransparencyLogPubKeys()
	added := 0
	var lastErr error
	for _, tlog := range tr.RekorLogs() {
		pemBytes, err := publicKeyToPEM(tlog.PublicKey)
		if err != nil {
			lastErr = fmt.Errorf("failed to encode Rekor public key: %w", err)
			continue
		}
		if err := keys.AddTransparencyLogPubKey(pemBytes, logKeyStatus(tlog.ValidityPeriodStart, tlog.ValidityPeriodEnd)); err != nil {
			lastErr = fmt.Errorf("failed to add Rekor public key: %w", err)
			continue
		}
		added++
	}
	if added == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("no Rekor public keys found in trusted root")
	}
	return &keys, nil
}

// ctLogPubsFromTrustedRoot extracts CT log public keys from a TrustedRoot,
// used as a fallback when individual TUF targets (ctfe.pub) are unavailable.
func ctLogPubsFromTrustedRoot(tr *root.TrustedRoot) (*cosign.TrustedTransparencyLogPubKeys, error) {
	if tr == nil {
		return nil, fmt.Errorf("trusted root not available")
	}
	keys := cosign.NewTrustedTransparencyLogPubKeys()
	added := 0
	var lastErr error
	for _, tlog := range tr.CTLogs() {
		pemBytes, err := publicKeyToPEM(tlog.PublicKey)
		if err != nil {
			lastErr = fmt.Errorf("failed to encode CTLog public key: %w", err)
			continue
		}
		if err := keys.AddTransparencyLogPubKey(pemBytes, logKeyStatus(tlog.ValidityPeriodStart, tlog.ValidityPeriodEnd)); err != nil {
			lastErr = fmt.Errorf("failed to add CTLog public key: %w", err)
			continue
		}
		added++
	}
	if added == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("no CTLog public keys found in trusted root")
	}
	return &keys, nil
}

// fulcioRootsFromTrustedRoot extracts Fulcio root and intermediate
// certificates from a TrustedRoot, used as a fallback when individual
// TUF targets (fulcio_v1.crt.pem) are unavailable.
func fulcioRootsFromTrustedRoot(tr *root.TrustedRoot) (*x509.CertPool, *x509.CertPool, error) {
	if tr == nil {
		return nil, nil, fmt.Errorf("trusted root not available")
	}
	cas := tr.FulcioCertificateAuthorities()
	if len(cas) == 0 {
		return nil, nil, fmt.Errorf("no certificate authority in trusted root")
	}
	roots := x509.NewCertPool()
	intermediates := x509.NewCertPool()
	rootsAdded := 0
	for _, ca := range cas {
		fca, ok := ca.(*root.FulcioCertificateAuthority)
		if !ok {
			continue
		}
		if logKeyStatus(fca.ValidityPeriodStart, fca.ValidityPeriodEnd) == tuf.Expired {
			continue
		}
		if fca.Root != nil {
			roots.AddCert(fca.Root)
			rootsAdded++
		}
		for _, inter := range fca.Intermediates {
			if inter != nil {
				intermediates.AddCert(inter)
			}
		}
	}
	if rootsAdded == 0 {
		return nil, nil, fmt.Errorf("no Fulcio root certificates found in trusted root")
	}
	return roots, intermediates, nil
}

func publicKeyToPEM(pubKey interface{}) ([]byte, error) {
	derBytes, err := x509.MarshalPKIXPublicKey(pubKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: derBytes,
	}), nil
}

func logKeyStatus(start, end time.Time) tuf.StatusKind {
	now := time.Now()
	if !start.IsZero() && now.Before(start) {
		return tuf.Expired
	}
	if !end.IsZero() && now.After(end) {
		return tuf.Expired
	}
	return tuf.Active
}

// parseInlineTrustedRoot parses an inline trustedRoot JSON value
// (att.TrustedRoot.Value, possibly resolved from a CEL expression reading a
// ConfigMap, see variables.CompiledAttestor). This allows verifying
// attestations/signatures from private Sigstore instances (e.g. GitHub's)
// that don't operate a TUF server.
func parseInlineTrustedRoot(value string) (*root.TrustedRoot, error) {
	if n := len(value); n > maxTrustedRootJSONSize {
		return nil, fmt.Errorf("inline trustedRoot JSON is too large (%d bytes), maximum allowed is %d bytes", n, maxTrustedRootJSONSize)
	}
	tr, err := root.NewTrustedRootFromJSON([]byte(value))
	if err != nil {
		return nil, fmt.Errorf("parsing inline trustedRoot JSON: %w", err)
	}
	return tr, nil
}

// trustFromTrustedRoot derives from an inline trusted root the material that
// initTUFAndFetch would otherwise read from TUF. A trusted root need not
// describe every service (GitHub's has no transparency or CT logs), so a
// missing piece is left nil instead of failing here: cosign verifies against
// TrustedMaterial and rejects any signature whose evidence the root cannot
// vouch for, and checkInlineTrustedRootCoverage rejects keyless configurations
// that require a missing log up front.
func trustFromTrustedRoot(tr *root.TrustedRoot) *sigstoreTrustMaterial {
	m := &sigstoreTrustMaterial{trustedRoot: tr}
	m.rekorPubKeys, _ = rekorPubsFromTrustedRoot(tr)
	m.ctlogPubKeys, _ = ctLogPubsFromTrustedRoot(tr)
	m.fulcioRoots, m.fulcioIntermediates, _ = fulcioRootsFromTrustedRoot(tr)
	return m
}

// checkInlineTrustedRootCoverage turns a keyless attestor that requires
// evidence the inline trusted root cannot verify into a configuration error,
// instead of every signature being refused at verification time. With a
// trusted root, cosign checks tlog entries and embedded SCTs against the
// root's own logs (no detached SCT is ever passed), so neither
// ctlog.rekorPubKey nor ctlog.ctLogPubKey makes up for a log the root does
// not carry.
func checkInlineTrustedRootCoverage(att *v1beta1.Cosign, trust *sigstoreTrustMaterial) error {
	if att.Keyless == nil {
		return nil
	}
	if (att.CTLog == nil || !att.CTLog.InsecureIgnoreTlog) && trust.rekorPubKeys == nil {
		return fmt.Errorf("inline trustedRoot has no usable transparency log, but the keyless attestor requires one: set ctlog.insecureIgnoreTlog or use a trusted root that includes tlogs")
	}
	if (att.CTLog == nil || !att.CTLog.InsecureIgnoreSCT) && trust.ctlogPubKeys == nil {
		return fmt.Errorf("inline trustedRoot has no usable CT log, but the keyless attestor requires an SCT: set ctlog.insecureIgnoreSCT or use a trusted root that includes ctlogs")
	}
	return nil
}
