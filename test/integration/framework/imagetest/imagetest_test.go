package imagetest

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry_PushSubjectReferrerAndPinnedRef(t *testing.T) {
	reg := NewRegistry(t)
	subject := reg.PushSubject(t, "v1")
	require.NotEmpty(t, subject.Digest.Hex)
	assert.Greater(t, subject.Size, int64(0))

	assert.Equal(t, reg.Repo.Tag("v1").String()+"@"+subject.Digest.String(), reg.PinnedRef("v1", subject))
	assert.Equal(t, reg.Repo.Digest(subject.Digest.String()).String(), reg.PinnedRef("", subject))

	payload := []byte(`{"test":"bundle"}`)
	reg.PushReferrer(t, subject, payload, BundleMediaType, BundleMediaType)

	index, err := remote.Referrers(reg.Repo.Digest(subject.Digest.String()))
	require.NoError(t, err)
	im, err := index.IndexManifest()
	require.NoError(t, err)
	require.Len(t, im.Manifests, 1)

	refDesc, err := remote.Get(reg.Repo.Digest(im.Manifests[0].Digest.String()))
	require.NoError(t, err)
	refImg, err := refDesc.Image()
	require.NoError(t, err)
	refManifest, err := refImg.Manifest()
	require.NoError(t, err)
	assert.Equal(t, BundleMediaType, refManifest.ArtifactType)
	require.Len(t, refManifest.Layers, 1)
	assert.Equal(t, BundleMediaType, string(refManifest.Layers[0].MediaType))
	assert.Equal(t, int64(len(payload)), refManifest.Layers[0].Size)

	// Fetching the image config blob exercises the BlobGets counter on GET /blobs/sha256:...
	img, err := remote.Image(reg.Repo.Tag("v1"))
	require.NoError(t, err)
	_, err = img.RawConfigFile()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, reg.BlobGets.Load(), int64(1))
}

func TestVirtualSigstore_TrustedRootAndSigning(t *testing.T) {
	reg := NewRegistry(t)
	vs := NewVirtualSigstore(t)

	t.Run("trusted root composition", func(t *testing.T) {
		fullTR, err := root.NewTrustedRootFromJSON([]byte(vs.TrustedRootJSON(t)))
		require.NoError(t, err)
		assert.NotEmpty(t, fullTR.FulcioCertificateAuthorities())
		assert.NotEmpty(t, fullTR.TimestampingAuthorities())
		assert.Empty(t, fullTR.RekorLogs())
		assert.Empty(t, fullTR.CTLogs())

		caOnlyTR, err := root.NewTrustedRootFromJSON([]byte(ComposeTrustedRootJSON(t, vs, nil)))
		require.NoError(t, err)
		assert.NotEmpty(t, caOnlyTR.FulcioCertificateAuthorities())
		assert.Empty(t, caOnlyTR.TimestampingAuthorities())

		tsaOnlyTR, err := root.NewTrustedRootFromJSON([]byte(ComposeTrustedRootJSON(t, nil, vs)))
		require.NoError(t, err)
		assert.Empty(t, tsaOnlyTR.FulcioCertificateAuthorities())
		assert.NotEmpty(t, tsaOnlyTR.TimestampingAuthorities())
	})

	type decodedStatement struct {
		Type          string `json:"_type"`
		PredicateType string `json:"predicateType"`
		Subject       []struct {
			Digest map[string]string `json:"digest"`
		} `json:"subject"`
		Predicate map[string]any `json:"predicate"`
	}
	decodeBundleStatement := func(t *testing.T, raw []byte, wantDigestHex string) decodedStatement {
		t.Helper()
		var parsed struct {
			MediaType            string `json:"mediaType"`
			VerificationMaterial struct {
				Certificate struct {
					RawBytes string `json:"rawBytes"`
				} `json:"certificate"`
				TimestampVerificationData struct {
					RFC3161Timestamps []struct {
						SignedTimestamp string `json:"signedTimestamp"`
					} `json:"rfc3161Timestamps"`
				} `json:"timestampVerificationData"`
			} `json:"verificationMaterial"`
			DSSEEnvelope struct {
				Payload     string `json:"payload"`
				PayloadType string `json:"payloadType"`
				Signatures  []struct {
					Sig string `json:"sig"`
				} `json:"signatures"`
			} `json:"dsseEnvelope"`
		}
		require.NoError(t, json.Unmarshal(raw, &parsed))
		assert.Equal(t, BundleMediaType, parsed.MediaType)
		assert.NotEmpty(t, parsed.VerificationMaterial.Certificate.RawBytes)
		require.NotEmpty(t, parsed.VerificationMaterial.TimestampVerificationData.RFC3161Timestamps)
		assert.NotEmpty(t, parsed.VerificationMaterial.TimestampVerificationData.RFC3161Timestamps[0].SignedTimestamp)
		assert.Equal(t, "application/vnd.in-toto+json", parsed.DSSEEnvelope.PayloadType)
		require.NotEmpty(t, parsed.DSSEEnvelope.Signatures)
		assert.NotEmpty(t, parsed.DSSEEnvelope.Signatures[0].Sig)

		payloadBytes, err := base64.StdEncoding.DecodeString(parsed.DSSEEnvelope.Payload)
		require.NoError(t, err)
		var stmt decodedStatement
		require.NoError(t, json.Unmarshal(payloadBytes, &stmt))
		assert.Equal(t, "https://in-toto.io/Statement/v1", stmt.Type)
		require.Len(t, stmt.Subject, 1)
		assert.Equal(t, wantDigestHex, stmt.Subject[0].Digest["sha256"])
		return stmt
	}

	bundleSubject := reg.PushSubject(t, "bundle")

	t.Run("sign keyless v0.3 bundle with default and custom predicate", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{name: "default predicateType", input: "", want: DefaultPredicateType},
			{name: "custom predicateType", input: "https://example.com/custom/v1", want: "https://example.com/custom/v1"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				raw := vs.SignKeylessBundle(t, bundleSubject.Digest.Hex, DefaultSubject, DefaultIssuer, tt.input)
				stmt := decodeBundleStatement(t, raw, bundleSubject.Digest.Hex)
				assert.Equal(t, tt.want, stmt.PredicateType)
				assert.Equal(t, map[string]any{}, stmt.Predicate)
			})
		}
	})

	t.Run("sign keyless attestation bundle with custom and nil predicate", func(t *testing.T) {
		var (
			typedNilMap  map[string]any
			typedNilFunc func()
			typedNilChan chan struct{}
		)
		tests := []struct {
			name          string
			predicateType string
			predicate     any
			wantType      string
			wantPredicate map[string]any
		}{
			{
				name:          "custom predicate",
				predicateType: "https://example.com/custom/v1",
				predicate:     map[string]any{"buildType": "https://example.com/build"},
				wantType:      "https://example.com/custom/v1",
				wantPredicate: map[string]any{"buildType": "https://example.com/build"},
			},
			{
				name:          "untyped nil predicate falls back to empty object",
				predicateType: "",
				predicate:     nil,
				wantType:      DefaultPredicateType,
				wantPredicate: map[string]any{},
			},
			{
				name:          "typed nil map predicate falls back to empty object",
				predicateType: "",
				predicate:     typedNilMap,
				wantType:      DefaultPredicateType,
				wantPredicate: map[string]any{},
			},
			{
				name:          "typed nil func predicate falls back to empty object",
				predicateType: "",
				predicate:     typedNilFunc,
				wantType:      DefaultPredicateType,
				wantPredicate: map[string]any{},
			},
			{
				name:          "typed nil chan predicate falls back to empty object",
				predicateType: "",
				predicate:     typedNilChan,
				wantType:      DefaultPredicateType,
				wantPredicate: map[string]any{},
			},
			{
				name:          "struct predicate",
				predicateType: "https://example.com/struct/v1",
				predicate: struct {
					Builder string `json:"builder"`
				}{Builder: "kyverno"},
				wantType:      "https://example.com/struct/v1",
				wantPredicate: map[string]any{"builder": "kyverno"},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				raw := vs.SignKeylessAttestationBundle(t, bundleSubject.Digest.Hex, DefaultSubject, DefaultIssuer, tt.predicateType, tt.predicate)
				stmt := decodeBundleStatement(t, raw, bundleSubject.Digest.Hex)
				assert.Equal(t, tt.wantType, stmt.PredicateType)
				assert.Equal(t, tt.wantPredicate, stmt.Predicate)
			})
		}
	})

	t.Run("sign legacy v2 keyless signature", func(t *testing.T) {
		subject := reg.PushSubject(t, "legacy")
		vs.SignLegacyKeyless(t, reg.Repo, "legacy", DefaultSubject, DefaultIssuer)

		sigTag := strings.Replace(subject.Digest.String(), ":", "-", 1) + ".sig"
		sigImg, err := remote.Image(reg.Repo.Tag(sigTag))
		require.NoError(t, err)
		layers, err := sigImg.Layers()
		require.NoError(t, err)
		require.Len(t, layers, 1)
	})
}
