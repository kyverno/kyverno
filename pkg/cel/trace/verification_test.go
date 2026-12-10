package trace

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func verificationDecision() *Decision {
	return &Decision{
		PolicyName: "aicr",
		PolicyKind: "ImageValidatingPolicy",
		Verifications: []VerificationTrace{{
			Function:    "verifyAttestationSignatures",
			Image:       "ghcr.io/nvidia/aicr:v1",
			Attestation: "sbom",
			Attestors:   []string{"aicr"},
			Verified:    1,
			Steps: []VerificationStep{
				{Path: VerifyPathIndex, Attestor: "aicr", Result: StepFail, Detail: "no matching attestation"},
				{Path: VerifyPathPlatformImage, Platform: "linux/amd64", Image: "sha256:12", Attestor: "aicr", Result: StepPass},
			},
		}, {
			Function:    "verifyAttestationSignatures",
			Image:       "ghcr.io/nvidia/aicr:v1",
			Attestation: "vex",
			Attestors:   []string{"aicr"},
			Arch:        "arm64",
			Steps:       []VerificationStep{{Path: VerifyPathFailureCache, Result: StepFail, Detail: "platform image sha256:34: no signed referrer"}},
		}},
		VerificationsOmitted: 2,
		Verdict:              VerdictTrace{Status: VerdictFail},
	}
}

func Test_Render_verifications(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	Render(&out, verificationDecision())
	text := out.String()
	assert.Contains(t, text, `VERIFY     PASS     verifyAttestationSignatures("ghcr.io/nvidia/aicr:v1", "sbom", [aicr])  ->  1 of 1 attestors verified`)
	assert.Contains(t, text, "  index, attestor aicr: fail, no matching attestation\n")
	assert.Contains(t, text, "  platformImage linux/amd64 sha256:12, attestor aicr: pass\n")
	assert.Contains(t, text, `VERIFY     FAIL     verifyAttestationSignatures("ghcr.io/nvidia/aicr:v1", "vex", [aicr], "arm64")  ->  0 of 1 attestors verified`)
	assert.Contains(t, text, "  failureCache: fail, platform image sha256:34: no signed referrer\n")
	assert.Contains(t, text, "(2 more verification calls not shown)")
}

func Test_verifications_json_round_trip_and_log(t *testing.T) {
	t.Parallel()
	d := verificationDecision()
	data, err := json.Marshal(d)
	require.NoError(t, err)
	var back Decision
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, d.Verifications, back.Verifications)
	assert.Equal(t, 2, back.VerificationsOmitted)

	values := LogValues(d)
	entry, ok := values[len(values)-1].(LogEntry)
	require.True(t, ok)
	assert.Equal(t, d.Verifications, entry.Verifications)
}

func Test_VerificationTrace_Status(t *testing.T) {
	t.Parallel()
	assert.Equal(t, VerdictError, VerificationTrace{Error: "x"}.Status())
	assert.Empty(t, VerificationTrace{Function: "extractPayload"}.Status())
	assert.Equal(t, VerdictFail, VerificationTrace{Attestors: []string{"a", "b"}, Verified: 1}.Status())
	assert.Equal(t, VerdictFail, VerificationTrace{}.Status(), "no attestors verifies nothing")
}
