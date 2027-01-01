package imageverify

import (
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalCEL(t *testing.T, expr string) ref.Val {
	t.Helper()
	env, err := cel.NewEnv()
	require.NoError(t, err)
	ast, iss := env.Compile(expr)
	require.NoError(t, iss.Err())
	prg, err := env.Program(ast)
	require.NoError(t, err)
	out, _, err := prg.Eval(cel.NoVars())
	require.NoError(t, err)
	return out
}

func Test_convertAttestors_inline_maps_honor_json_tags(t *testing.T) {
	t.Parallel()
	val := evalCEL(t, `[
		{"name": "cosign", "cosign": {
			"key": {"kms": "awskms:///alias/signer"},
			"ctlog": {"url": "https://rekor.example.com", "ctLogPubKey": "ct-key", "tsaCertChain": "tsa-chain"},
			"tuf": {"root": {"path": "/tuf/root.json"}}
		}},
		{"name": "notary", "notary": {"certs": {"value": "cert"}, "tsaCerts": {"value": "tsa"}}}
	]`)

	attestors, err := convertAttestors(val)
	require.NoError(t, err)
	require.Len(t, attestors, 2)
	cosign := attestors[0].Cosign
	require.NotNil(t, cosign)
	assert.Equal(t, "awskms:///alias/signer", cosign.Key.KMS)
	require.NotNil(t, cosign.CTLog)
	assert.Equal(t, "https://rekor.example.com", cosign.CTLog.URL)
	assert.Equal(t, "ct-key", cosign.CTLog.CTLogPubKey)
	assert.Equal(t, "tsa-chain", cosign.CTLog.TSACertChain)
	require.NotNil(t, cosign.TUF)
	notary := attestors[1].Notary
	require.NotNil(t, notary)
	assert.Equal(t, "cert", notary.Certs.Value)
	require.NotNil(t, notary.TSACerts)
	assert.Equal(t, "tsa", notary.TSACerts.Value)
}

func Test_convertAttestors_rejects_unknown_keys(t *testing.T) {
	t.Parallel()
	_, err := convertAttestors(evalCEL(t, `[{"name": "a", "cosign": {"key": {"kmz": "typo"}}}]`))
	assert.ErrorContains(t, err, "kmz")
}

func Test_convertAttestors_native_values(t *testing.T) {
	t.Parallel()
	want := []v1beta1.Attestor{{Name: "a", Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{KMS: "k"}}}}
	got, err := convertAttestors(types.DefaultTypeAdapter.NativeToValue(want))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}
