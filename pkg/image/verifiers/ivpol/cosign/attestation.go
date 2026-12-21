package cosign

// This file is adapted from github.com/sigstore/cosign/v3/pkg/policy/attestation.go
// (Copyright 2022 The Sigstore Authors, Apache License 2.0). It is kept local so
// that Kyverno does not import github.com/sigstore/cosign/v3/cmd/cosign/cli/options,
// which pulls the cosign CLI and its registry credential helpers into Kyverno binaries.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/in-toto/in-toto-golang/in_toto"
	slsa02 "github.com/in-toto/in-toto-golang/in_toto/slsa_provenance/v0.2"
	slsa1 "github.com/in-toto/in-toto-golang/in_toto/slsa_provenance/v1"
	"github.com/sigstore/cosign/v3/pkg/cosign/attestation"
)

// Predicate type short names accepted by cosign.
const (
	predicateCustom    = "custom"
	predicateSLSA      = "slsaprovenance"
	predicateSLSA02    = "slsaprovenance02"
	predicateSLSA1     = "slsaprovenance1"
	predicateSPDX      = "spdx"
	predicateSPDXJSON  = "spdxjson"
	predicateCycloneDX = "cyclonedx"
	predicateLink      = "link"
	predicateVuln      = "vuln"
	predicateOpenVEX   = "openvex"
)

// predicateTypeMap maps cosign predicate type short names to predicate URIs.
var predicateTypeMap = map[string]string{
	predicateCustom:    attestation.CosignCustomProvenanceV01,
	predicateSLSA:      slsa02.PredicateSLSAProvenance,
	predicateSLSA02:    slsa02.PredicateSLSAProvenance,
	predicateSLSA1:     slsa1.PredicateSLSAProvenance,
	predicateSPDX:      in_toto.PredicateSPDX,
	predicateSPDXJSON:  in_toto.PredicateSPDX,
	predicateCycloneDX: in_toto.PredicateCycloneDX,
	predicateLink:      in_toto.PredicateLinkV1,
	predicateVuln:      attestation.CosignVulnProvenanceV01,
	predicateOpenVEX:   attestation.OpenVexNamespace,
}

// payloadProvider is the subset of oci.Signature that provides the payload.
type payloadProvider interface {
	Payload() ([]byte, error)
}

// attestationToPayloadJSON decodes a verified DSSE attestation and returns the
// in-toto statement as JSON when its predicate type matches predicateType.
// An empty payload with a nil error means the predicate type did not match.
// The second return value is the statement's predicate type, when decoded.
func attestationToPayloadJSON(predicateType string, verifiedAttestation payloadProvider) ([]byte, string, error) {
	if predicateType == "" {
		return nil, "", errors.New("missing predicate type")
	}
	predicateURI, ok := predicateTypeMap[predicateType]
	if !ok {
		predicateURI = predicateType
	}

	p, err := verifiedAttestation.Payload()
	if err != nil {
		return nil, "", fmt.Errorf("getting payload: %w", err)
	}
	var payloadData map[string]any
	if err := json.Unmarshal(p, &payloadData); err != nil {
		return nil, "", fmt.Errorf("unmarshaling payload data: %w", err)
	}
	val, ok := payloadData["payload"]
	if !ok {
		return nil, "", fmt.Errorf("could not find payload in payload data")
	}
	payloadStr, ok := val.(string)
	if !ok {
		return nil, "", fmt.Errorf("invalid payload: payload field is not a string (got %T)", val)
	}
	decodedPayload, err := base64.StdEncoding.DecodeString(payloadStr)
	if err != nil {
		return nil, "", fmt.Errorf("decoding payload: %w", err)
	}

	statement := &attestation.Statement{}
	if err := statement.UnmarshalJSON(decodedPayload); err != nil {
		return nil, "", fmt.Errorf("unmarshal in-toto statement: %w", err)
	}
	if statement.PredicateType != predicateURI {
		return nil, statement.PredicateType, nil
	}

	var typed any
	switch predicateType {
	case predicateLink:
		typed = &in_toto.LinkStatement{}
	case predicateSLSA:
		typed = &in_toto.ProvenanceStatementSLSA02{}
	case predicateSPDX, predicateSPDXJSON:
		typed = &in_toto.SPDXStatement{}
	case predicateCycloneDX:
		typed = &in_toto.CycloneDXStatement{}
	case predicateVuln:
		typed = &attestation.CosignVulnStatement{}
	default:
		payload, err := statement.MarshalJSON()
		if err != nil {
			return nil, statement.PredicateType, fmt.Errorf("generating statement: %w", err)
		}
		return payload, statement.PredicateType, nil
	}
	if err := json.Unmarshal(decodedPayload, typed); err != nil {
		return nil, statement.PredicateType, fmt.Errorf("unmarshaling %T: %w", typed, err)
	}
	payload, err := json.Marshal(typed)
	if err != nil {
		return nil, statement.PredicateType, fmt.Errorf("marshaling %T: %w", typed, err)
	}
	return payload, statement.PredicateType, nil
}
