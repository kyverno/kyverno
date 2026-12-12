package cosign

import (
	"crypto/x509"
	"fmt"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// certChainConstrainedMaterial narrows a trusted root to signing certificates
// that also chain to a certificate attestor's certChain.
//
// cosign treats CheckOpts.TrustedMaterial as exclusive with RootCerts: when
// TrustedMaterial is set, a signing certificate is verified only against the
// trusted root's certificate authorities and RootCerts is ignored. A
// certificate attestor that sets both certChain and an inline trustedRoot
// would therefore stop enforcing certChain. Wrapping the certificate
// authorities keeps both constraints: a certificate is accepted only if it
// chains to the trusted root and to certChain.
type certChainConstrainedMaterial struct {
	root.TrustedMaterial
	chainRoots *x509.CertPool
}

func (m certChainConstrainedMaterial) FulcioCertificateAuthorities() []root.CertificateAuthority {
	inner := m.TrustedMaterial.FulcioCertificateAuthorities()
	out := make([]root.CertificateAuthority, 0, len(inner))
	for _, ca := range inner {
		out = append(out, certChainConstrainedCA{inner: ca, chainRoots: m.chainRoots})
	}
	return out
}

type certChainConstrainedCA struct {
	inner      root.CertificateAuthority
	chainRoots *x509.CertPool
}

func (c certChainConstrainedCA) Verify(cert *x509.Certificate, observerTimestamp time.Time) ([][]*x509.Certificate, error) {
	chains, err := c.inner.Verify(cert, observerTimestamp)
	if err != nil {
		return nil, err
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		CurrentTime: observerTimestamp,
		Roots:       c.chainRoots,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}); err != nil {
		return nil, fmt.Errorf("certificate does not chain to the attestor's certChain: %w", err)
	}
	return chains, nil
}
