package cosign

import (
	"bytes"
	"crypto/x509"
	"fmt"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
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
	chainRoots         *x509.CertPool
	chainIntermediates []*x509.Certificate
}

// newCertChainConstrainedMaterial wraps tm so that signing certificates must
// also chain to certChainPEM. The self-signed certificates in certChainPEM are
// the trust anchors and the others are intermediates, so the whole path up to
// the listed root is checked. A certChain with no self-signed certificate pins
// its certificates directly, as cosign does with RootCerts.
func newCertChainConstrainedMaterial(tm root.TrustedMaterial, certChainPEM []byte) (root.TrustedMaterial, error) {
	if n := countPEMCertBlocks(certChainPEM); n > maxIntermediateCerts+1 {
		return nil, fmt.Errorf("certificate chain too long (%d), maximum allowed is %d", n, maxIntermediateCerts+1)
	}
	certs, err := cryptoutils.UnmarshalCertificatesFromPEM(certChainPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to load certificate chain: %w", err)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("failed to load certificate chain: no certificates found")
	}
	var anchors, intermediates []*x509.Certificate
	for _, c := range certs {
		if bytes.Equal(c.RawSubject, c.RawIssuer) {
			anchors = append(anchors, c)
		} else {
			intermediates = append(intermediates, c)
		}
	}
	if len(anchors) == 0 {
		anchors, intermediates = certs, nil
	}
	pool := x509.NewCertPool()
	for _, c := range anchors {
		pool.AddCert(c)
	}
	return certChainConstrainedMaterial{TrustedMaterial: tm, chainRoots: pool, chainIntermediates: intermediates}, nil
}

func (m certChainConstrainedMaterial) FulcioCertificateAuthorities() []root.CertificateAuthority {
	inner := m.TrustedMaterial.FulcioCertificateAuthorities()
	out := make([]root.CertificateAuthority, 0, len(inner))
	for _, ca := range inner {
		out = append(out, certChainConstrainedCA{inner: ca, chainRoots: m.chainRoots, chainIntermediates: m.chainIntermediates})
	}
	return out
}

type certChainConstrainedCA struct {
	inner              root.CertificateAuthority
	chainRoots         *x509.CertPool
	chainIntermediates []*x509.Certificate
}

func (c certChainConstrainedCA) Verify(cert *x509.Certificate, observerTimestamp time.Time) ([][]*x509.Certificate, error) {
	chains, err := c.inner.Verify(cert, observerTimestamp)
	if err != nil {
		return nil, err
	}
	// Intermediates are never trust anchors, so the ones the trusted root used
	// can help build the path to certChain's root without widening it.
	intermediates := x509.NewCertPool()
	for _, ic := range c.chainIntermediates {
		intermediates.AddCert(ic)
	}
	for _, chain := range chains {
		if len(chain) > 2 {
			for _, ic := range chain[1 : len(chain)-1] {
				intermediates.AddCert(ic)
			}
		}
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		CurrentTime:   observerTimestamp,
		Roots:         c.chainRoots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}); err != nil {
		return nil, fmt.Errorf("certificate does not chain to the attestor's certChain: %w", err)
	}
	return chains, nil
}
