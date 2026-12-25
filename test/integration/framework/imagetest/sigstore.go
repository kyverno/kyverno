package imagetest

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	cosignbundle "github.com/sigstore/cosign/v3/pkg/cosign/bundle"
	"github.com/sigstore/cosign/v3/pkg/oci/mutate"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	ocistatic "github.com/sigstore/cosign/v3/pkg/oci/static"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	sigdsse "github.com/sigstore/sigstore/pkg/signature/dsse"
	"github.com/sigstore/sigstore/pkg/signature/payload"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// DefaultIssuer is the default OIDC issuer used by virtual Sigstore test helpers.
	DefaultIssuer = "https://issuer.example.com"
	// DefaultSubject is the default OIDC subject used by virtual Sigstore test helpers.
	DefaultSubject = "builder@example.com"
	// DefaultPredicateType is the default in-toto predicate type used when signing v0.3 bundles.
	DefaultPredicateType = "https://slsa.dev/provenance/v1"
)

// VirtualSigstore wraps sigstore-go's in-memory Fulcio CA and TSA for offline keyless testing.
type VirtualSigstore struct {
	*ca.VirtualSigstore
}

// NewVirtualSigstore creates a new ephemeral Sigstore instance (Fulcio CA + TSA).
func NewVirtualSigstore(t *testing.T) *VirtualSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	return &VirtualSigstore{VirtualSigstore: vs}
}

// RekorLogs returns this instance's Rekor log for a trusted root. The upstream helper stores
// the bytes of the hex-encoded key ID as the log ID, which the trusted-root JSON round trip
// hex-encodes again so that verifiers no longer find the log; the ID is normalized to the raw
// key ID here, as a real trusted root carries it.
func (vs *VirtualSigstore) RekorLogs() map[string]*root.TransparencyLog {
	logs := vs.VirtualSigstore.RekorLogs()
	for id, log := range logs {
		if raw, err := hex.DecodeString(id); err == nil {
			log.ID = raw
		}
	}
	return logs
}

// TrustedRootJSON returns a TrustedRoot JSON containing this instance's Fulcio CAs and TSAs,
// with no transparency or CT log entries.
func (vs *VirtualSigstore) TrustedRootJSON(t *testing.T) string {
	t.Helper()
	return ComposeTrustedRootJSON(t, vs, vs)
}

// ComposeTrustedRootJSON returns a TrustedRoot JSON with the Fulcio CAs of casFrom and the TSAs
// of tsasFrom (either may be nil), and no transparency or CT log entries.
func ComposeTrustedRootJSON(t *testing.T, casFrom, tsasFrom *VirtualSigstore) string {
	t.Helper()
	var cas []root.CertificateAuthority
	var tsas []root.TimestampingAuthority
	if casFrom != nil {
		cas = casFrom.FulcioCertificateAuthorities()
	}
	if tsasFrom != nil {
		tsas = tsasFrom.TimestampingAuthorities()
	}
	return TrustedRootJSONFrom(t, cas, tsas, nil)
}

// TrustedRootJSONFrom returns a TrustedRoot JSON with the given Fulcio CAs, TSAs and Rekor
// transparency logs (nil for none), and no CT log entries.
func TrustedRootJSONFrom(t *testing.T, cas []root.CertificateAuthority, tsas []root.TimestampingAuthority, tlogs map[string]*root.TransparencyLog) string {
	t.Helper()
	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01, cas, nil, tsas, tlogs)
	require.NoError(t, err)
	raw, err := tr.MarshalJSON()
	require.NoError(t, err)
	return string(raw)
}

// SignKeylessBundle builds a Sigstore v0.3 bundle containing a Fulcio leaf certificate and an
// RFC 3161 timestamp (no transparency log entry) over an in-toto v1 statement with an empty
// predicate for subjectDigestHex. An empty predicateType defaults to DefaultPredicateType.
func (vs *VirtualSigstore) SignKeylessBundle(t *testing.T, subjectDigestHex, subject, issuer, predicateType string) []byte {
	t.Helper()
	return vs.SignKeylessAttestationBundle(t, subjectDigestHex, subject, issuer, predicateType, map[string]any{})
}

func isNilPredicate(predicate any) bool {
	if predicate == nil {
		return true
	}
	v := reflect.ValueOf(predicate)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// SignKeylessAttestationBundle builds a Sigstore v0.3 bundle containing a Fulcio leaf certificate
// and an RFC 3161 timestamp (no transparency log entry) over an in-toto v1 statement with the given
// predicateType and predicate payload for subjectDigestHex. An empty predicateType defaults to
// DefaultPredicateType, and a nil (including typed-nil) predicate defaults to an empty JSON object.
func (vs *VirtualSigstore) SignKeylessAttestationBundle(t *testing.T, subjectDigestHex, subject, issuer, predicateType string, predicate any) []byte {
	t.Helper()
	if predicateType == "" {
		predicateType = DefaultPredicateType
	}
	statement := inTotoStatementWithPredicate(t, subjectDigestHex, predicateType, predicate)
	entity, err := vs.Attest(subject, issuer, statement)
	require.NoError(t, err)

	vc, err := entity.VerificationContent()
	require.NoError(t, err)
	cert := vc.Certificate()
	require.NotNil(t, cert)
	sc, err := entity.SignatureContent()
	require.NoError(t, err)
	ec := sc.EnvelopeContent()
	require.NotNil(t, ec)
	envelope := ec.RawEnvelope()
	require.NotNil(t, envelope)
	timestamps, err := entity.Timestamps()
	require.NoError(t, err)
	require.NotEmpty(t, timestamps)

	require.NotEmpty(t, envelope.Signatures)
	sigs := make([]*protodsse.Signature, 0, len(envelope.Signatures))
	for _, s := range envelope.Signatures {
		raw, err := base64.StdEncoding.DecodeString(s.Sig)
		require.NoError(t, err)
		sigs = append(sigs, &protodsse.Signature{Sig: raw, Keyid: s.KeyID})
	}
	payloadBytes, err := base64.StdEncoding.DecodeString(envelope.Payload)
	require.NoError(t, err)
	return keylessBundle(t, cert, envelope.PayloadType, payloadBytes, sigs, timestamps)
}

// SignKeylessBundleWithLeaf builds a Sigstore v0.3 bundle like SignKeylessBundle, but signed with
// the given leaf certificate and key (for example one issued by a FulcioCA with extra extensions)
// and timestamped by this instance's TSA.
func (vs *VirtualSigstore) SignKeylessBundleWithLeaf(t *testing.T, subjectDigestHex, predicateType string, leaf *x509.Certificate, key crypto.Signer) []byte {
	t.Helper()
	if predicateType == "" {
		predicateType = DefaultPredicateType
	}
	statement := inTotoStatement(t, subjectDigestHex, predicateType)
	const payloadType = "application/vnd.in-toto+json"
	signer, err := signature.LoadSignerVerifier(key, crypto.SHA256)
	require.NoError(t, err)
	sig, err := signer.SignMessage(bytes.NewReader(dsse.PAE(payloadType, statement)))
	require.NoError(t, err)
	tsr, err := vs.TimestampResponse(sig)
	require.NoError(t, err)
	return keylessBundle(t, leaf, payloadType, statement, []*protodsse.Signature{{Sig: sig}}, [][]byte{tsr})
}

// inTotoStatement returns an in-toto v1 statement for subjectDigestHex with an empty predicate.
func inTotoStatement(t *testing.T, subjectDigestHex, predicateType string) []byte {
	t.Helper()
	return inTotoStatementWithPredicate(t, subjectDigestHex, predicateType, nil)
}

// inTotoStatementWithPredicate returns an in-toto v1 statement for subjectDigestHex with the given
// predicate payload. A nil (including typed-nil) predicate defaults to an empty JSON object.
func inTotoStatementWithPredicate(t *testing.T, subjectDigestHex, predicateType string, predicate any) []byte {
	t.Helper()
	if isNilPredicate(predicate) {
		predicate = map[string]any{}
	}
	statement, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"predicateType": predicateType,
		"subject": []map[string]any{{
			"name":   "subject",
			"digest": map[string]string{"sha256": subjectDigestHex},
		}},
		"predicate": predicate,
	})
	require.NoError(t, err)
	return statement
}

// keylessBundle assembles a Sigstore v0.3 bundle from a leaf certificate, a DSSE envelope and
// RFC 3161 timestamps, with no transparency log entry.
func keylessBundle(t *testing.T, cert *x509.Certificate, payloadType string, payload []byte, sigs []*protodsse.Signature, timestamps [][]byte) []byte {
	t.Helper()
	rfc3161 := make([]*protocommon.RFC3161SignedTimestamp, 0, len(timestamps))
	for _, ts := range timestamps {
		rfc3161 = append(rfc3161, &protocommon.RFC3161SignedTimestamp{SignedTimestamp: ts})
	}

	pb := &protobundle.Bundle{
		MediaType: BundleMediaType,
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_Certificate{
				Certificate: &protocommon.X509Certificate{RawBytes: cert.Raw},
			},
			TimestampVerificationData: &protobundle.TimestampVerificationData{Rfc3161Timestamps: rfc3161},
		},
		Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: &protodsse.Envelope{
			Payload:     payload,
			PayloadType: payloadType,
			Signatures:  sigs,
		}},
	}
	raw, err := protojson.Marshal(pb)
	require.NoError(t, err)
	return raw
}

// SignLegacyKeyless attaches a cosign v2 (non-bundle) keyless signature backed by a Fulcio leaf
// certificate from vs (no tlog entry) to the image at repo:tag.
func (vs *VirtualSigstore) SignLegacyKeyless(t *testing.T, repo name.Repository, tag, subject, issuer string) {
	t.Helper()
	leaf, priv, err := vs.GenerateLeafCert(subject, issuer)
	require.NoError(t, err)
	signer, ok := priv.(crypto.Signer)
	require.True(t, ok, "leaf key %T does not implement crypto.Signer", priv)
	SignLegacyKeylessWithLeaf(t, repo, tag, leaf, signer)
}

// SignLegacyKeylessWithLeaf attaches a cosign v2 (non-bundle) keyless signature backed by the
// given leaf certificate and key (no tlog entry) to the image at repo:tag.
func SignLegacyKeylessWithLeaf(t *testing.T, repo name.Repository, tag string, leaf *x509.Certificate, priv crypto.Signer) {
	t.Helper()
	se, err := ociremote.SignedEntity(repo.Tag(tag))
	require.NoError(t, err)
	digester, ok := se.(interface{ Digest() (v1.Hash, error) })
	require.True(t, ok, "signed entity %T does not implement Digest()", se)
	d, err := digester.Digest()
	require.NoError(t, err)

	payloadBytes, err := (&payload.Cosign{Image: repo.Digest(d.String())}).MarshalJSON()
	require.NoError(t, err)
	signer, err := signature.LoadSignerVerifier(priv, crypto.SHA256)
	require.NoError(t, err)
	sig, err := signer.SignMessage(bytes.NewReader(payloadBytes))
	require.NoError(t, err)
	leafPEM, err := cryptoutils.MarshalCertificateToPEM(leaf)
	require.NoError(t, err)

	ociSig, err := ocistatic.NewSignature(payloadBytes, base64.StdEncoding.EncodeToString(sig), ocistatic.WithCertChain(leafPEM, nil))
	require.NoError(t, err)
	newSE, err := mutate.AttachSignatureToEntity(se, ociSig)
	require.NoError(t, err)
	require.NoError(t, ociremote.WriteSignatures(repo, newSE))
}

// SignLegacyKeylessAttestationWithLeaf attaches a cosign v2 (non-bundle) keyless in-toto
// attestation for predicateType to the image at repo:tag: a DSSE envelope on the `.att` tag
// signed with the given leaf certificate and key, carrying a Rekor bundle (entry + signed entry
// timestamp) from this instance's log, as `cosign attest` produced before Sigstore bundles.
// Verify it against a trusted root that includes RekorLogs().
func (vs *VirtualSigstore) SignLegacyKeylessAttestationWithLeaf(t *testing.T, repo name.Repository, tag, predicateType string, leaf *x509.Certificate, priv crypto.Signer) {
	t.Helper()
	if predicateType == "" {
		predicateType = DefaultPredicateType
	}
	se, err := ociremote.SignedEntity(repo.Tag(tag))
	require.NoError(t, err)
	digester, ok := se.(interface{ Digest() (v1.Hash, error) })
	require.True(t, ok, "signed entity %T does not implement Digest()", se)
	d, err := digester.Digest()
	require.NoError(t, err)

	signer, err := signature.LoadSignerVerifier(priv, crypto.SHA256)
	require.NoError(t, err)
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok, "leaf public key %T is not ECDSA", leaf.PublicKey)
	envelopeSigner, err := dsse.NewEnvelopeSigner(&sigdsse.SignerAdapter{SignatureSigner: signer, Pub: pub})
	require.NoError(t, err)
	envelope, err := envelopeSigner.SignPayload(context.Background(), "application/vnd.in-toto+json", inTotoStatement(t, d.Hex, predicateType))
	require.NoError(t, err)
	sig, err := base64.StdEncoding.DecodeString(envelope.Signatures[0].Sig)
	require.NoError(t, err)

	// The Rekor dsse entry hashes json.Marshal(envelope); the attestation payload must be the
	// same bytes for cosign to match the bundle to the payload. The entry keeps its signed
	// entry timestamp private, so it is signed again over the same payload.
	entry, err := vs.GenerateTlogEntry(leaf, envelope, sig, time.Now().Unix(), false)
	require.NoError(t, err)
	tle := entry.TransparencyLogEntry()
	rekorPayload := tlog.RekorPayload{
		Body:           base64.StdEncoding.EncodeToString(tle.GetCanonicalizedBody()),
		IntegratedTime: tle.GetIntegratedTime(),
		LogIndex:       tle.GetLogIndex(),
		LogID:          hex.EncodeToString(tle.GetLogId().GetKeyId()),
	}
	set, err := vs.RekorSignPayload(rekorPayload)
	require.NoError(t, err)
	rekorBundle := &cosignbundle.RekorBundle{
		SignedEntryTimestamp: set,
		Payload: cosignbundle.RekorPayload{
			Body:           rekorPayload.Body,
			IntegratedTime: rekorPayload.IntegratedTime,
			LogIndex:       rekorPayload.LogIndex,
			LogID:          rekorPayload.LogID,
		},
	}
	payload, err := json.Marshal(envelope)
	require.NoError(t, err)
	leafPEM, err := cryptoutils.MarshalCertificateToPEM(leaf)
	require.NoError(t, err)

	att, err := ocistatic.NewAttestation(payload, ocistatic.WithCertChain(leafPEM, nil), ocistatic.WithBundle(rekorBundle))
	require.NoError(t, err)
	newSE, err := mutate.AttachAttestationToEntity(se, att)
	require.NoError(t, err)
	require.NoError(t, ociremote.WriteAttestations(repo, newSE))
}

// FulcioCA is an in-memory Fulcio-style certificate authority (root and intermediate) whose
// leaf certificates can carry arbitrary extensions, such as the Fulcio v2 ones.
type FulcioCA struct {
	ca              *root.FulcioCertificateAuthority
	intermediateKey *ecdsa.PrivateKey
}

// NewFulcioCA creates a new ephemeral Fulcio-style CA.
func NewFulcioCA(t *testing.T) *FulcioCA {
	t.Helper()
	rootCert, rootKey, err := ca.GenerateRootCa()
	require.NoError(t, err)
	intermediate, intermediateKey, err := ca.GenerateFulcioIntermediate(rootCert, rootKey)
	require.NoError(t, err)
	return &FulcioCA{
		ca: &root.FulcioCertificateAuthority{
			Root:                rootCert,
			Intermediates:       []*x509.Certificate{intermediate},
			ValidityPeriodStart: time.Now().Add(-5 * time.Hour),
			ValidityPeriodEnd:   time.Now().Add(time.Hour),
			URI:                 "https://custom.fulcio.example.com",
		},
		intermediateKey: intermediateKey,
	}
}

// CertificateAuthorities returns this CA for use in a trusted root.
func (f *FulcioCA) CertificateAuthorities() []root.CertificateAuthority {
	return []root.CertificateAuthority{f.ca}
}

// IssueLeaf issues a short-lived code-signing leaf certificate for subject, carrying both issuer
// extensions Fulcio emits (the deprecated raw v1 one and the DER-encoded v2 one) and the given
// extra extensions.
func (f *FulcioCA) IssueLeaf(t *testing.T, subject, issuer string, extra ...pkix.Extension) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:   big.NewInt(1),
		EmailAddresses: []string{subject},
		NotBefore:      now,
		NotAfter:       now.Add(10 * time.Minute),
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		IsCA:           false,
		ExtraExtensions: append([]pkix.Extension{
			{Id: certificate.OIDIssuer, Value: []byte(issuer)},
			DERStringExtension(t, certificate.OIDIssuerV2, issuer),
		}, extra...),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, f.ca.Intermediates[0], &key.PublicKey, f.intermediateKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return leaf, key
}

// DERStringExtension returns a certificate extension whose value is a DER-encoded UTF8String,
// the encoding Fulcio uses for its v2 extensions.
func DERStringExtension(t *testing.T, oid asn1.ObjectIdentifier, value string) pkix.Extension {
	t.Helper()
	der, err := asn1.MarshalWithParams(value, "utf8")
	require.NoError(t, err)
	return pkix.Extension{Id: oid, Value: der}
}
