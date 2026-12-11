//go:build integration

package ivpol_test

import (
	"fmt"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/test/integration/framework/imagetest"
	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
)

const (
	expectedBuildType        = "https://kyverno.io/test-build"
	attestationSigDenial     = "attestation signature verification failed"
	attestationPayloadDenial = "attestation predicate buildType mismatch"
)

func attestationValidations() []admissionregistrationv1.Validation {
	return []admissionregistrationv1.Validation{
		{
			Expression: "images.containers.map(image, verifyAttestationSignatures(image, attestations.slsa, [attestors.cosign])).all(e, e > 0)",
			Message:    attestationSigDenial,
		},
		{
			Expression: fmt.Sprintf("images.containers.map(image, extractPayload(image, attestations.slsa).predicate.buildDefinition.buildType == '%s').all(e, e)", expectedBuildType),
			Message:    attestationPayloadDenial,
		},
	}
}

func hermeticAttestationPolicy(name, issuer, subject, trustedRootJSON, predicateType string) *policiesv1beta1.ImageValidatingPolicy {
	policy := hermeticKeylessPolicy(name, issuer, subject, trustedRootJSON)
	policy.Spec.Attestations = []policiesv1beta1.Attestation{{
		Name: "slsa",
		InToto: &policiesv1beta1.InToto{
			Type: predicateType,
		},
	}}
	policy.Spec.Validations = attestationValidations()
	return policy
}

// TestValidate_HermeticCosignAttestation exercises full-pipeline Cosign keyless attestation
// verification and CEL payload extraction (verifyAttestationSignatures + extractPayload) against
// an in-process OCI 1.1 registry and virtual Sigstore instance with no external network access.
func TestValidate_HermeticCosignAttestation(t *testing.T) {
	tests := []struct {
		name              string
		signerSubject     string
		signerIssuer      string
		predicateType     string
		buildType         string
		attachAttestation bool
		untrustedRootMode string
		wantAllowed       bool
		wantDenial        string
		wantDiagnostic    string
	}{
		{
			name:              "admits-valid-predicate",
			signerSubject:     imagetest.DefaultSubject,
			signerIssuer:      imagetest.DefaultIssuer,
			predicateType:     imagetest.DefaultPredicateType,
			buildType:         expectedBuildType,
			attachAttestation: true,
			wantAllowed:       true,
		},
		{
			name:              "denies-invalid-predicate",
			signerSubject:     imagetest.DefaultSubject,
			signerIssuer:      imagetest.DefaultIssuer,
			predicateType:     imagetest.DefaultPredicateType,
			buildType:         "https://kyverno.io/untrusted-build",
			attachAttestation: true,
			wantAllowed:       false,
			wantDenial:        attestationPayloadDenial,
		},
		{
			name:              "denies-wrong-subject",
			signerSubject:     "other-builder@example.com",
			signerIssuer:      imagetest.DefaultIssuer,
			predicateType:     imagetest.DefaultPredicateType,
			buildType:         expectedBuildType,
			attachAttestation: true,
			wantAllowed:       false,
			wantDenial:        attestationSigDenial,
			wantDiagnostic:    "expected SAN value",
		},
		{
			name:              "denies-wrong-issuer",
			signerSubject:     imagetest.DefaultSubject,
			signerIssuer:      "https://other-issuer.example.com",
			predicateType:     imagetest.DefaultPredicateType,
			buildType:         expectedBuildType,
			attachAttestation: true,
			wantAllowed:       false,
			wantDenial:        attestationSigDenial,
			wantDiagnostic:    "expected issuer value",
		},
		{
			name:              "denies-wrong-predicate-type",
			signerSubject:     imagetest.DefaultSubject,
			signerIssuer:      imagetest.DefaultIssuer,
			predicateType:     "https://example.com/other-predicate/v1",
			buildType:         expectedBuildType,
			attachAttestation: true,
			wantAllowed:       false,
			wantDenial:        attestationSigDenial,
			wantDiagnostic:    "required predicate type " + imagetest.DefaultPredicateType + " not found",
		},
		{
			name:              "denies-untrusted-root",
			signerSubject:     imagetest.DefaultSubject,
			signerIssuer:      imagetest.DefaultIssuer,
			predicateType:     imagetest.DefaultPredicateType,
			buildType:         expectedBuildType,
			attachAttestation: true,
			untrustedRootMode: "different-root",
			wantAllowed:       false,
			wantDenial:        attestationSigDenial,
			wantDiagnostic:    "threshold not met for verified signed timestamps",
		},
		{
			name:              "denies-untrusted-fulcio-ca",
			signerSubject:     imagetest.DefaultSubject,
			signerIssuer:      imagetest.DefaultIssuer,
			predicateType:     imagetest.DefaultPredicateType,
			buildType:         expectedBuildType,
			attachAttestation: true,
			untrustedRootMode: "different-fulcio-ca",
			wantAllowed:       false,
			wantDenial:        attestationSigDenial,
			wantDiagnostic:    "leaf certificate verification failed",
		},
		{
			name:              "denies-missing-attestation",
			attachAttestation: false,
			wantAllowed:       false,
			wantDenial:        attestationSigDenial,
			wantDiagnostic:    "no matching attestations",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := imagetest.NewRegistry(t)
			signerVS := imagetest.NewVirtualSigstore(t)

			var trustedRoot string
			switch tt.untrustedRootMode {
			case "":
				trustedRoot = signerVS.TrustedRootJSON(t)
			case "different-root":
				trustedRoot = imagetest.NewVirtualSigstore(t).TrustedRootJSON(t)
			case "different-fulcio-ca":
				trustedRoot = imagetest.ComposeTrustedRootJSON(t, imagetest.NewVirtualSigstore(t), signerVS)
			default:
				t.Fatalf("unexpected untrustedRootMode %q", tt.untrustedRootMode)
			}

			subject := reg.PushSubject(t, tt.name)
			if tt.attachAttestation {
				predicate := map[string]any{
					"buildDefinition": map[string]any{
						"buildType": tt.buildType,
					},
				}
				bundle := signerVS.SignKeylessAttestationBundle(t, subject.Digest.Hex, tt.signerSubject, tt.signerIssuer, tt.predicateType, predicate)
				reg.PushReferrer(t, subject, bundle, imagetest.BundleMediaType, imagetest.BundleMediaType)
			}

			policyName := "hermetic-attestation-" + tt.name
			policy := hermeticAttestationPolicy(
				policyName,
				imagetest.DefaultIssuer,
				imagetest.DefaultSubject,
				trustedRoot,
				imagetest.DefaultPredicateType,
			)
			createIvpolWithCleanup(t, policy)
			waitForPolicyReady(t, policy.Name, "")

			allowed, warnings, message := validatePod(t, policy.Name, tt.name+"-pod", "default", reg.PinnedRef(tt.name, subject))

			if tt.wantAllowed {
				assert.True(t, allowed, "an image with a valid signed attestation and matching CEL predicate must be admitted, got denial: %s", message)
				assert.Empty(t, warnings, "a passing attestation verification must not warn")
			} else {
				assert.False(t, allowed, "expected denial for case %s", tt.name)
				assert.Contains(t, message, tt.wantDenial, "denial must come from expected validation rule")
				if tt.wantDiagnostic != "" {
					assert.Contains(t, message, tt.wantDiagnostic, "denial diagnostic must match expected failure reason for case %s", tt.name)
				}
			}
		})
	}
}
