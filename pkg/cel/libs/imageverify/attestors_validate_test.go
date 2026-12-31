package imageverify

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
)

func Test_validateInlineAttestors(t *testing.T) {
	t.Parallel()
	identity := v1beta1.Identity{Issuer: "https://issuer.example", SubjectRegExp: "^https://github.com/org/.+$"}
	tests := []struct {
		name     string
		attestor v1beta1.Attestor
		wantErr  string
	}{
		{"keyless", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{identity}}}}, ""},
		{"key data", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "pem"}}}, ""},
		{"key kms", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{KMS: "k8s://ns/key"}}}, ""},
		{"certificate", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Certificate: &v1beta1.Certificate{Certificate: &v1beta1.StringOrExpression{Value: "pem"}}}}, ""},
		{"notary", v1beta1.Attestor{Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "pem"}}}, ""},
		{"empty", v1beta1.Attestor{}, "set cosign or notary"},
		{"both", v1beta1.Attestor{Cosign: &v1beta1.Cosign{}, Notary: &v1beta1.Notary{}}, "not both"},
		{"cosign without method", v1beta1.Attestor{Cosign: &v1beta1.Cosign{}}, "exactly one of key, keyless, or certificate"},
		{"cosign with two methods", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "pem"}, Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{identity}}}}, "exactly one of key, keyless, or certificate"},
		{"empty key", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{}}}, "exactly one of data or kms"},
		{"blank key", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: " "}}}, "must not be blank"},
		{"blank data and kms", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: " ", KMS: "k8s://ns/key"}}}, "exactly one of data or kms"},
		{"key data and kms", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "pem", KMS: "k8s://ns/key"}}}, "exactly one of data or kms"},
		{"key expression", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Expression: "x"}}}, "not supported in inline attestors"},
		{"no identities", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{}}}, "one or more identities"},
		{"no issuer", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Subject: "s"}}}}}, "must set issuer or issuerRegExp"},
		{"blank issuer", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: " ", Subject: "s"}}}}}, "issuer must not be blank"},
		{"blank issuerRegExp", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{IssuerRegExp: " ", Subject: "s"}}}}}, "issuerRegExp must not be blank"},
		{"blank subject", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i", Subject: " "}}}}}, "subject must not be blank"},
		{"blank subjectRegExp", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i", SubjectRegExp: "\t"}}}}}, "subjectRegExp must not be blank"},
		{"blank subjectRegExp beside subject", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i", Subject: "s", SubjectRegExp: " "}}}}}, "subjectRegExp must not be blank"},
		{"issuer and issuerRegExp", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i", IssuerRegExp: ".*", Subject: "s"}}}}}, "only one of issuer or issuerRegExp"},
		{"subject and subjectRegExp", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i", Subject: "s", SubjectRegExp: ".*"}}}}}, "only one of subject or subjectRegExp"},
		{"no subject", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i"}}}}}, "must set subject or subjectRegExp"},
		{"subject expression", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{Issuer: "i", SubjectExpression: "x"}}}}}, "not supported in inline attestors"},
		{"empty certificate", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Certificate: &v1beta1.Certificate{}}}, "cosign.certificate.cert.value must be set"},
		{"empty notary", v1beta1.Attestor{Notary: &v1beta1.Notary{}}, "notary.certs.value must be set"},
		{"notary tsaCerts value", v1beta1.Attestor{Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "pem"}, TSACerts: &v1beta1.StringOrExpression{Value: "pem"}}}, ""},
		{"notary tsaCerts expression", v1beta1.Attestor{Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "pem"}, TSACerts: &v1beta1.StringOrExpression{Expression: "x"}}}, "notary.tsaCerts.expression is not supported"},
		{"certChain expression", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Certificate: &v1beta1.Certificate{Certificate: &v1beta1.StringOrExpression{Value: "pem"}, CertificateChain: &v1beta1.StringOrExpression{Expression: "x"}}}}, "cosign.certificate.certChain.expression is not supported"},
		{"trustedRoot expression", v1beta1.Attestor{Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "pem"}, TrustedRoot: &v1beta1.StringOrExpression{Expression: "x"}}}, "cosign.trustedRoot.expression is not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateInlineAttestors([]v1beta1.Attestor{tt.attestor})
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func Test_inline_mode_rejects_incomplete_attestors(t *testing.T) {
	t.Parallel()
	incomplete := []v1beta1.Attestor{{Cosign: &v1beta1.Cosign{Keyless: &v1beta1.Keyless{Identities: []v1beta1.Identity{{}}}}}}
	_, err := NewStandaloneFuncs(logr.Discard(), "", nil, types.DefaultTypeAdapter).scopeAttestors(incomplete)
	assert.ErrorContains(t, err, "attestors[0]")
}

func Test_imageReference_rejects_scheme(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"oci://registry.example/model:v1", "oci+native://registry.example/model:v1", "oci+fetch://registry.example/model:v1"} {
		_, err := imageReference(types.String(ref))
		assert.ErrorContains(t, err, "must not contain a scheme", ref)
	}
	image, err := imageReference(types.String("registry.example/model:v1"))
	assert.NoError(t, err)
	assert.Equal(t, "registry.example/model:v1", image)
}
