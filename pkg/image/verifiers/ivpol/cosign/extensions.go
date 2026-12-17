package cosign

import (
	stderrors "errors"
	"fmt"
	"maps"
	"slices"

	"github.com/sigstore/cosign/v3/pkg/cosign"
	"github.com/sigstore/cosign/v3/pkg/oci"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// fulcioIssuerV2OID is the Fulcio v2 OIDC issuer extension. Like its v1
// counterpart cosign.CertExtensionOIDCIssuer, the issuer is matched through
// identities rather than additionalExtensions.
var fulcioIssuerV2OID = certificate.OIDIssuerV2.String()

// fulcioIssuerNames are the friendly names of the issuer extension that are
// accepted as spellings only to point the user at identities.
var fulcioIssuerNames = []string{"issuer", "issuerV2"}

// fulcioV2Extension describes a Fulcio v2 certificate extension: its OID, the
// friendly name from the Fulcio OID specification, and the accessor returning
// its decoded value from a parsed certificate. Fulcio v2 values are DER-encoded
// UTF8Strings and cosign has no CheckOpts for them, so the verifier enforces
// them itself.
type fulcioV2Extension struct {
	oid   string
	name  string
	value func(certificate.Extensions) string
}

var fulcioV2Extensions = []fulcioV2Extension{
	{certificate.OIDBuildSignerURI.String(), "buildSignerURI", func(e certificate.Extensions) string { return e.BuildSignerURI }},
	{certificate.OIDBuildSignerDigest.String(), "buildSignerDigest", func(e certificate.Extensions) string { return e.BuildSignerDigest }},
	{certificate.OIDRunnerEnvironment.String(), "runnerEnvironment", func(e certificate.Extensions) string { return e.RunnerEnvironment }},
	{certificate.OIDSourceRepositoryURI.String(), "sourceRepositoryURI", func(e certificate.Extensions) string { return e.SourceRepositoryURI }},
	{certificate.OIDSourceRepositoryDigest.String(), "sourceRepositoryDigest", func(e certificate.Extensions) string { return e.SourceRepositoryDigest }},
	{certificate.OIDSourceRepositoryRef.String(), "sourceRepositoryRef", func(e certificate.Extensions) string { return e.SourceRepositoryRef }},
	{certificate.OIDSourceRepositoryIdentifier.String(), "sourceRepositoryIdentifier", func(e certificate.Extensions) string { return e.SourceRepositoryIdentifier }},
	{certificate.OIDSourceRepositoryOwnerURI.String(), "sourceRepositoryOwnerURI", func(e certificate.Extensions) string { return e.SourceRepositoryOwnerURI }},
	{certificate.OIDSourceRepositoryOwnerIdentifier.String(), "sourceRepositoryOwnerIdentifier", func(e certificate.Extensions) string { return e.SourceRepositoryOwnerIdentifier }},
	{certificate.OIDBuildConfigURI.String(), "buildConfigURI", func(e certificate.Extensions) string { return e.BuildConfigURI }},
	{certificate.OIDBuildConfigDigest.String(), "buildConfigDigest", func(e certificate.Extensions) string { return e.BuildConfigDigest }},
	{certificate.OIDBuildTrigger.String(), "buildTrigger", func(e certificate.Extensions) string { return e.BuildTrigger }},
	{certificate.OIDRunInvocationURI.String(), "runInvocationURI", func(e certificate.Extensions) string { return e.RunInvocationURI }},
	{certificate.OIDSourceRepositoryVisibilityAtSigning.String(), "sourceRepositoryVisibilityAtSigning", func(e certificate.Extensions) string { return e.SourceRepositoryVisibilityAtSigning }},
}

// fulcioV2ExtensionByOID returns the Fulcio v2 extension with the given OID.
func fulcioV2ExtensionByOID(oid string) (fulcioV2Extension, bool) {
	for _, ext := range fulcioV2Extensions {
		if ext.oid == oid {
			return ext, true
		}
	}
	return fulcioV2Extension{}, false
}

// canonicalExtensionOID resolves an OID or its friendly name to the OID, for
// the Fulcio v1 extensions cosign knows, the Fulcio v2 extensions and the
// issuer v2 extension.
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
	if key == fulcioIssuerV2OID || slices.Contains(fulcioIssuerNames, key) {
		return fulcioIssuerV2OID, true
	}
	for _, ext := range fulcioV2Extensions {
		if key == ext.oid || key == ext.name {
			return ext.oid, true
		}
	}
	return "", false
}

// extensionName returns the friendly name of a canonical extension OID.
func extensionName(oid string) string {
	if name, ok := cosign.CertExtensionMap[oid]; ok {
		return name
	}
	if ext, ok := fulcioV2ExtensionByOID(oid); ok {
		return ext.name
	}
	return ""
}

// canonicalAdditionalExtensions canonicalizes friendly names to OIDs so that
// both spellings of the same extension collapse to one entry, rejecting
// conflicting values, unknown extensions and the issuer, which is matched
// through identities. A Fulcio v2 extension must have a non-empty value: cosign
// treats an empty v1 value as unconstrained, and silently doing the same for a
// v2 key would hide a policy mistake.
func canonicalAdditionalExtensions(extensions map[string]string) (map[string]string, error) {
	byOID := make(map[string]string, len(extensions))
	for _, key := range slices.Sorted(maps.Keys(extensions)) {
		oid, ok := canonicalExtensionOID(key) // translate a friendly key to an OID
		if !ok {
			return nil, fmt.Errorf("invalid certificate extension %q in additionalExtensions", key)
		}
		if oid == cosign.CertExtensionOIDCIssuer || oid == fulcioIssuerV2OID {
			return nil, fmt.Errorf("additionalExtensions key %q is not supported, use identities issuer or issuerRegExp", key)
		}
		value := extensions[key]
		if _, isV2 := fulcioV2ExtensionByOID(oid); isV2 && value == "" {
			return nil, fmt.Errorf("additionalExtensions key %q requires a non-empty value", key)
		}
		if prev, isDuplicated := byOID[oid]; isDuplicated && prev != value {
			return nil, fmt.Errorf("additionalExtensions contains conflicting values for certificate extension %s (%s): %q and %q",
				oid, extensionName(oid), prev, value)
		}
		byOID[oid] = value
	}
	return byOID, nil
}

// requiredExtensions maps Fulcio v2 extension OIDs to the value the signing
// certificate of a signature must carry.
type requiredExtensions map[string]string

// requiredFulcioV2Extensions returns the Fulcio v2 extensions requested in
// additionalExtensions, keyed by OID, or nil when none are requested.
func requiredFulcioV2Extensions(extensions map[string]string) (requiredExtensions, error) {
	byOID, err := canonicalAdditionalExtensions(extensions)
	if err != nil {
		return nil, err
	}
	var required requiredExtensions
	for oid, value := range byOID {
		if _, ok := fulcioV2ExtensionByOID(oid); !ok {
			continue
		}
		if required == nil {
			required = make(requiredExtensions)
		}
		required[oid] = value
	}
	return required, nil
}

// check reports the required extensions that the Fulcio extensions of a
// signing certificate do not satisfy: a value matches only when it is present
// and equal, as cosign does for the Fulcio v1 values.
func (r requiredExtensions) check(ext certificate.Extensions) error {
	var errs []error
	for _, oid := range slices.Sorted(maps.Keys(r)) {
		def, ok := fulcioV2ExtensionByOID(oid)
		if !ok {
			errs = append(errs, fmt.Errorf("unknown certificate extension %s", oid))
			continue
		}
		expected := r[oid]
		switch got := def.value(ext); got {
		case expected:
		case "":
			errs = append(errs, fmt.Errorf("certificate extension %s (%s) not found in certificate", def.name, def.oid))
		default:
			errs = append(errs, fmt.Errorf("certificate extension %s (%s) expected %q, got %q", def.name, def.oid, expected, got))
		}
	}
	return stderrors.Join(errs...)
}

// signatureExtensions returns the Fulcio extensions of a legacy signature's
// signing certificate.
func signatureExtensions(sig oci.Signature) (certificate.Extensions, error) {
	cert, err := sig.Cert()
	if err != nil {
		return certificate.Extensions{}, err
	}
	if cert == nil {
		return certificate.Extensions{}, stderrors.New("no certificate")
	}
	return certificate.ParseExtensions(cert.Extensions)
}

// resultExtensions returns the Fulcio extensions of the leaf certificate a
// bundle was verified with, which sigstore-go summarizes in its result.
func resultExtensions(res *verify.VerificationResult) (certificate.Extensions, error) {
	if res == nil || res.Signature == nil || res.Signature.Certificate == nil {
		return certificate.Extensions{}, stderrors.New("no certificate")
	}
	return res.Signature.Certificate.Extensions, nil
}

// matchingSignatures returns the indexes of the signatures whose signing
// certificate, as read by extensionsOf, carries every required extension, or
// an error naming what each signature lacks when none does.
func matchingSignatures[T any](items []T, required requiredExtensions, extensionsOf func(T) (certificate.Extensions, error)) ([]int, error) {
	if len(items) == 0 {
		return nil, stderrors.New("no signatures to check against the required certificate extensions")
	}
	var matched []int
	var errs []error
	for i, item := range items {
		ext, err := extensionsOf(item)
		if err == nil {
			err = required.check(ext)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("signature %d: %w", i, err))
			continue
		}
		matched = append(matched, i)
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("no signature matched the required certificate extensions: %w", stderrors.Join(errs...))
	}
	return matched, nil
}

// selectIndexes returns the items at the given indexes, keeping a nil slice
// nil so that the legacy path, which has no bundles or results, stays empty.
func selectIndexes[T any](items []T, indexes []int) []T {
	if items == nil {
		return nil
	}
	out := make([]T, 0, len(indexes))
	for _, i := range indexes {
		if i < len(items) {
			out = append(out, items[i])
		}
	}
	return out
}

// filterByExtensions keeps the verified signatures whose signing certificate
// carries every required Fulcio v2 extension, together with the bundles and
// verification results aligned with them. On the legacy path bundles and
// results are nil and the certificate is read from the signature itself; on
// the bundle path it is read from the verification result. Signatures without
// a certificate never match.
func filterByExtensions(sigs []oci.Signature, bundles []*sgbundle.Bundle, results []*verify.VerificationResult, required requiredExtensions) ([]oci.Signature, []*sgbundle.Bundle, []*verify.VerificationResult, error) {
	var matched []int
	var err error
	if len(results) > 0 {
		matched, err = matchingSignatures(results, required, resultExtensions)
	} else {
		matched, err = matchingSignatures(sigs, required, signatureExtensions)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return selectIndexes(sigs, matched), selectIndexes(bundles, matched), selectIndexes(results, matched), nil
}
