package imageverify

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// admitStandalone evaluates verifyAttestationSignatures() then extractPayload()
// with standalone functions, as a new ValidatingPolicy evaluation would. The
// attestation argument is the referrer type itself.
func (rt *referrerTest) admitStandalone(t *testing.T, base *IvFuncs) (count ref.Val, payload func() ref.Val) {
	t.Helper()
	imgCtx := NewLazyImageContext(func() (imagedataloader.ImageContext, error) {
		return imagedataloader.NewImageContext(nil, nil, nil)
	})
	f := NewRuntimeForPolicy(context.Background(), base, imgCtx, rt.ivCache, nil, nil, "").functions
	count = f.verify_image_attestations_string_string_stringarray(f.NativeToValue(rt.image), f.NativeToValue(sbomType), f.NativeToValue(rt.attestors))
	return count, func() ref.Val { return f.payload_string_string(f.NativeToValue(rt.image), f.NativeToValue(sbomType)) }
}

func newStandaloneForTest(rt *referrerTest, namespace string) *IvFuncs {
	base := NewStandaloneFuncs(logr.Discard(), namespace, nil, types.DefaultTypeAdapter)
	base.notaryVerifier = rt.notary
	return base
}

func Test_standalone_referrer_attestation_uses_cache_and_restores_payload(t *testing.T) {
	t.Parallel()
	rt := newReferrerTest(t)
	rt.push(t, `{"signed":true}`)
	base := newStandaloneForTest(rt, "")

	count, payload := rt.admitStandalone(t, base)
	require.False(t, types.IsError(count), "%v", count)
	require.Equal(t, int64(1), count.Value())
	assert.Equal(t, map[string]any{"signed": true}, payload().Value())

	count, payload = rt.admitStandalone(t, base)
	require.Equal(t, int64(1), count.Value())
	assert.Equal(t, 1, rt.notary.calls, "the second evaluation must be a cache hit")
	assert.Equal(t, map[string]any{"signed": true}, payload().Value())
}

func Test_standalone_failure_is_not_exposed(t *testing.T) {
	t.Parallel()
	rt := newReferrerTest(t)
	rt.push(t, `{"signed":false}`)
	base := newStandaloneForTest(rt, "")

	count, payload := rt.admitStandalone(t, base)
	require.Equal(t, int64(0), count.Value())
	assert.True(t, types.IsError(payload()), "extractPayload() must not return a referrer nobody verified")
}

func Test_standalone_resolveAttestation(t *testing.T) {
	t.Parallel()
	cosign := v1beta1.Attestor{Name: "cosign", Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{}}}
	notary := v1beta1.Attestor{Name: "notary", Notary: &v1beta1.Notary{}}
	f := NewStandaloneFuncs(logr.Discard(), "", nil, types.DefaultTypeAdapter)
	f.inlineAttestations = map[string]v1beta1.Attestation{}

	attest, err := f.resolveAttestation("img", "https://slsa.dev/provenance/v1", []v1beta1.Attestor{cosign})
	require.NoError(t, err)
	require.NotNil(t, attest.InToto)
	assert.Nil(t, attest.Referrer)
	assert.Equal(t, "https://slsa.dev/provenance/v1", attest.InToto.Type)

	attest, err = f.resolveAttestation("img", sbomType, []v1beta1.Attestor{notary})
	require.NoError(t, err)
	require.NotNil(t, attest.Referrer)
	assert.Nil(t, attest.InToto)
	assert.Equal(t, sbomType, attest.Referrer.Type)

	payloadAttest, err := f.payloadAttestation("img", sbomType)
	require.NoError(t, err)
	assert.Equal(t, attest, payloadAttest, "extractPayload must read the kind verification resolved")

	payloadAttest, err = f.payloadAttestation("other", sbomType)
	require.NoError(t, err)
	assert.NotNil(t, payloadAttest.InToto, "an unverified type defaults to in-toto")

	_, err = f.resolveAttestation("img", sbomType, []v1beta1.Attestor{cosign, notary})
	assert.ErrorContains(t, err, "can't mix cosign and notary")
}

func Test_standalone_scopes_attestor_secrets_to_namespace(t *testing.T) {
	t.Parallel()
	attestors := []v1beta1.Attestor{{
		Name: "cosign",
		Cosign: &v1beta1.Cosign{
			Key:    &v1beta1.Key{Data: "key"},
			Source: &v1beta1.Source{SignaturePullSecrets: []corev1.LocalObjectReference{{Name: "other/creds"}}},
		},
	}}

	namespaced := NewStandaloneFuncs(logr.Discard(), "team-a", nil, types.DefaultTypeAdapter)
	_, err := namespaced.scopeAttestors(attestors)
	assert.Error(t, err, "a namespaced policy must not reference secrets in another namespace")

	cluster := NewStandaloneFuncs(logr.Discard(), "", nil, types.DefaultTypeAdapter)
	scoped, err := cluster.scopeAttestors(attestors)
	require.NoError(t, err)
	assert.Equal(t, attestors, scoped)
	assert.Empty(t, cluster.policyName())
}
