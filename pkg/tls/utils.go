package tls

import (
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"time"

	"github.com/kyverno/kyverno/api/kyverno"
	corev1 "k8s.io/api/core/v1"
)

func privateKeyToPem(key crypto.PrivateKey) ([]byte, error) {
	// Use PKCS#8 format which supports all key types (RSA, ECDSA, Ed25519)
	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	privateKey := &pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: keyBytes,
	}
	return pem.EncodeToMemory(privateKey), nil
}

func certificateToPem(certs ...*x509.Certificate) []byte {
	raw := make([]byte, 0, len(certs)*2048) // estimated PEM size per certificate
	for _, cert := range certs {
		certificate := &pem.Block{
			Type:  "CERTIFICATE",
			Bytes: cert.Raw,
		}
		raw = append(raw, pem.EncodeToMemory(certificate)...)
	}
	return raw
}

func pemToPrivateKey(raw []byte) (crypto.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("failed to decode PEM block")
	}

	// Try PKCS#8 first (works for all key types including Ed25519, ECDSA, and RSA)
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		return key, nil
	}

	// Try EC private key (SEC1 format)
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return key, nil
	}

	// Try RSA private key (PKCS#1 format, legacy)
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}

	return nil, errors.New("failed to parse private key: unsupported format")
}

func pemToCertificates(raw []byte) []*x509.Certificate {
	var certs []*x509.Certificate
	for {
		certPemBlock, next := pem.Decode(raw)
		if certPemBlock == nil {
			return certs
		}
		raw = next
		cert, err := x509.ParseCertificate(certPemBlock.Bytes)
		if err == nil {
			certs = append(certs, cert)
		}
	}
}

func removeExpiredCertificates(now time.Time, certs ...*x509.Certificate) []*x509.Certificate {
	var result []*x509.Certificate
	for _, cert := range certs {
		if !now.After(cert.NotAfter) {
			result = append(result, cert)
		}
	}
	return result
}

func allCertificatesExpired(now time.Time, certs ...*x509.Certificate) bool {
	for _, cert := range certs {
		if !now.After(cert.NotAfter) {
			return false
		}
	}
	return true
}

func validateCert(now time.Time, cert *x509.Certificate, caCerts ...*x509.Certificate) bool {
	if cert == nil || len(cert.Raw) == 0 {
		return false
	}
	added := false
	pool := x509.NewCertPool()
	for _, c := range caCerts {
		if c != nil && len(c.Raw) != 0 {
			pool.AddCert(c)
			added = true
		}
	}
	if !added {
		return false
	}
	_, err := cert.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now})
	return err == nil
}

func hasKeyAlgorithm(certs []*x509.Certificate, algorithm KeyAlgorithm) bool {
	want := map[KeyAlgorithm]x509.PublicKeyAlgorithm{RSA: x509.RSA, ECDSA: x509.ECDSA, Ed25519: x509.Ed25519}[algorithm]
	return slices.ContainsFunc(certs, func(cert *x509.Certificate) bool {
		return cert.PublicKeyAlgorithm == want
	})
}

func isSecretManagedByKyverno(secret *corev1.Secret) bool {
	if secret != nil {
		labels := secret.GetLabels()
		if labels == nil {
			return false
		}
		if labels[kyverno.LabelCertManagedBy] != kyverno.ValueKyvernoApp {
			return false
		}
	}
	return true
}
