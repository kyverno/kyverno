package imageverify

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
)

// validateInlineAttestors rejects inline attestors that would verify less than
// they appear to. A ValidatingPolicy computes its attestors in CEL, so a field
// can be empty for some requests, and Cosign reads an empty issuer, subject,
// identity list, or key as no constraint for signatures in the legacy format.
// Expression fields are rejected because only ImageValidatingPolicy evaluates
// them: in CEL, compute the value instead.
func validateInlineAttestors(attestors []v1beta1.Attestor) error {
	var errs []error
	for i, attestor := range attestors {
		if err := validateInlineAttestor(attestor); err != nil {
			errs = append(errs, fmt.Errorf("attestors[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

func validateInlineAttestor(attestor v1beta1.Attestor) error {
	switch {
	case attestor.Cosign != nil && attestor.Notary != nil:
		return errors.New("set either cosign or notary, not both")
	case attestor.Cosign != nil:
		return validateInlineCosign(attestor.Cosign)
	case attestor.Notary != nil:
		if err := rejectExpression("notary.tsaCerts", attestor.Notary.TSACerts); err != nil {
			return err
		}
		return requireValue("notary.certs", attestor.Notary.Certs)
	default:
		return errors.New("set cosign or notary")
	}
}

func validateInlineCosign(cosign *v1beta1.Cosign) error {
	set := 0
	for _, ok := range []bool{cosign.Key != nil, cosign.Keyless != nil, cosign.Certificate != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return errors.New("cosign must set exactly one of key, keyless, or certificate")
	}
	if err := rejectExpression("cosign.trustedRoot", cosign.TrustedRoot); err != nil {
		return err
	}
	switch {
	case cosign.Key != nil:
		if cosign.Key.Expression != "" {
			return errors.New("cosign.key.expression is not supported in inline attestors: compute the key in CEL and set data")
		}
		// Match the verifier, which selects data whenever it is non-empty.
		hasData, hasKMS := cosign.Key.Data != "", cosign.Key.KMS != ""
		if hasData == hasKMS {
			return errors.New("cosign.key must set exactly one of data or kms")
		}
		if strings.TrimSpace(cosign.Key.Data+cosign.Key.KMS) == "" {
			return errors.New("cosign.key data or kms must not be blank")
		}
	case cosign.Keyless != nil:
		if len(cosign.Keyless.Identities) == 0 {
			return errors.New("cosign.keyless must set one or more identities")
		}
		for j, id := range cosign.Keyless.Identities {
			if id.SubjectExpression != "" {
				return fmt.Errorf("cosign.keyless.identities[%d].subjectExpression is not supported in inline attestors: compute the subject in CEL", j)
			}
			for _, f := range [...]struct{ name, value string }{
				{"issuer", id.Issuer}, {"issuerRegExp", id.IssuerRegExp}, {"subject", id.Subject}, {"subjectRegExp", id.SubjectRegExp},
			} {
				if f.value != "" && blank(f.value) {
					return fmt.Errorf("cosign.keyless.identities[%d].%s must not be blank", j, f.name)
				}
			}
			// For signatures in the legacy format, Cosign checks a regex instead of
			// the exact value when both are set, so the exact value would be ignored.
			if id.Issuer != "" && id.IssuerRegExp != "" {
				return fmt.Errorf("cosign.keyless.identities[%d] must set only one of issuer or issuerRegExp", j)
			}
			if id.Subject != "" && id.SubjectRegExp != "" {
				return fmt.Errorf("cosign.keyless.identities[%d] must set only one of subject or subjectRegExp", j)
			}
			if blank(id.Issuer) && blank(id.IssuerRegExp) {
				return fmt.Errorf("cosign.keyless.identities[%d] must set issuer or issuerRegExp", j)
			}
			if blank(id.Subject) && blank(id.SubjectRegExp) {
				return fmt.Errorf("cosign.keyless.identities[%d] must set subject or subjectRegExp", j)
			}
		}
	case cosign.Certificate != nil:
		if err := rejectExpression("cosign.certificate.certChain", cosign.Certificate.CertificateChain); err != nil {
			return err
		}
		return requireValue("cosign.certificate.cert", cosign.Certificate.Certificate)
	}
	return nil
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

// rejectExpression rejects an expression in an optional field.
func rejectExpression(field string, value *v1beta1.StringOrExpression) error {
	if value != nil && value.Expression != "" {
		return fmt.Errorf("%s.expression is not supported in inline attestors: compute the value in CEL", field)
	}
	return nil
}

// requireValue rejects an expression in a required field, or a missing value.
func requireValue(field string, value *v1beta1.StringOrExpression) error {
	if err := rejectExpression(field, value); err != nil {
		return err
	}
	if value == nil || strings.TrimSpace(value.Value) == "" {
		return fmt.Errorf("%s.value must be set", field)
	}
	return nil
}
