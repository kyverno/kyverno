package trace

import (
	"bytes"
	"encoding/json"
	"fmt"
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

// A verification call's arguments can come from a Secret, and a trace doesn't say which
// expression made the call, so its values are hidden whenever the decision may read one.
func Test_verifications_redacted_for_secrets(t *testing.T) {
	t.Parallel()
	d := verificationDecision()
	d.ResourceKind = "Secret"

	var out bytes.Buffer
	Render(&out, d)
	text := out.String()
	assert.NotContains(t, text, "ghcr.io/nvidia/aicr")
	assert.NotContains(t, text, "no signed referrer")
	assert.Contains(t, text, `verifyAttestationSignatures("(redacted)", "(redacted)", [(redacted)])`)
	assert.Contains(t, text, "platformImage linux/amd64 (redacted), attestor (redacted): pass")

	entry, ok := LogValues(d)[7].(LogEntry)
	require.True(t, ok)
	assert.Equal(t, redacted, entry.Verifications[0].Image)
	assert.Equal(t, redacted, entry.Verifications[0].Attestation)
	assert.Equal(t, []string{redacted}, entry.Verifications[0].Attestors, "an attestor name can be a CEL argument")
	assert.Equal(t, redacted, entry.Verifications[0].Steps[0].Attestor)
	assert.Equal(t, redacted, entry.Verifications[1].Arch)
	assert.Equal(t, redacted, entry.Verifications[1].Steps[0].Detail)
	assert.Equal(t, "ghcr.io/nvidia/aicr:v1", d.Verifications[0].Image, "the decision itself is unchanged")

	data, err := json.Marshal(d)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "ghcr.io/nvidia/aicr")
}

// An attestor's key or certificates can come from an expression that reads a Secret, which a
// verification error can quote. That expression isn't traced, so only the verification calls are
// hidden.
func Test_verifications_redacted_for_attestor_expressions(t *testing.T) {
	t.Parallel()
	d := verificationDecision()
	d.AttestorExpressions = true
	d.Verifications[0].Error = "failed to parse certificate: secret-value"

	var out bytes.Buffer
	Render(&out, d)
	text := out.String()
	assert.NotContains(t, text, "secret-value")
	assert.NotContains(t, text, "ghcr.io/nvidia/aicr")

	data, err := json.Marshal(d)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "secret-value")
	assert.NotContains(t, string(data), "attestorExpressions", "the flag isn't part of the trace")
}

// A call that returns an error renders as ERROR with the error, and doesn't affect the next call.
func Test_Render_verification_error(t *testing.T) {
	t.Parallel()
	d := &Decision{
		PolicyName: "aicr",
		PolicyKind: "ImageValidatingPolicy",
		Verifications: []VerificationTrace{
			{Function: "verifyImageSignatures", Image: "img", Attestors: []string{"a"}, Error: "failed to get imagedata: boom"},
			{Function: "verifyImageSignatures", Image: "img", Attestors: []string{"a"}, Verified: 1},
		},
		Verdict: VerdictTrace{Status: VerdictPass},
	}
	var out bytes.Buffer
	Render(&out, d)
	text := out.String()
	assert.Contains(t, text, `VERIFY     ERROR    verifyImageSignatures("img", [a])  ->  failed to get imagedata: boom`)
	assert.Contains(t, text, `VERIFY     PASS     verifyImageSignatures("img", [a])  ->  1 of 1 attestors verified`)
}

func Test_VerificationTrace_Status(t *testing.T) {
	t.Parallel()
	assert.Equal(t, VerdictError, VerificationTrace{Error: "x"}.Status())
	assert.Empty(t, VerificationTrace{Function: "extractPayload"}.Status())
	assert.Equal(t, VerdictFail, VerificationTrace{Attestors: []string{"a", "b"}, Verified: 1}.Status())
	assert.Equal(t, VerdictFail, VerificationTrace{}.Status(), "no attestors verifies nothing")
}

func Test_VerificationTrace_Call_keeps_empty_attestor_list(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `verifyImageSignatures("img", [])`, VerificationTrace{Function: "verifyImageSignatures", Image: "img"}.Call())
	assert.Equal(t, `verifyAttestationSignatures("img", "sbom", [], "arm64")`, VerificationTrace{Function: "verifyAttestationSignatures", Image: "img", Attestation: "sbom", Arch: "arm64"}.Call())
	assert.Equal(t, `extractPayload("img", "sbom")`, VerificationTrace{Function: "extractPayload", Image: "img", Attestation: "sbom"}.Call())
}

func Test_verifications_render_omitted_steps(t *testing.T) {
	t.Parallel()
	d := verificationDecision()
	d.Verifications[0].StepsOmitted = 3
	var out bytes.Buffer
	Render(&out, d)
	assert.Contains(t, out.String(), "(3 more steps not shown)")
}

// The verification diagnostics of a failed verdict quote the calls' arguments, such as an
// unmatched arch, so they are hidden with the calls. The policy's own message is kept.
func Test_verdict_diagnostics_redacted_with_verifications(t *testing.T) {
	t.Parallel()
	diagnostics := `; verification details: image "img": image has no platform matching "secret-arch"`
	for _, tc := range []struct {
		name   string
		decide func(d *Decision)
		hidden bool
	}{
		{name: "no Secret", decide: func(*Decision) {}},
		{name: "Secret resource", decide: func(d *Decision) { d.ResourceKind = "Secret" }, hidden: true},
		{name: "attestor expressions", decide: func(d *Decision) { d.AttestorExpressions = true }, hidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := verificationDecision()
			d.Verdict = VerdictTrace{Status: VerdictFail, Message: "arch check failed" + diagnostics, Diagnostics: diagnostics}
			tc.decide(d)
			var out bytes.Buffer
			Render(&out, d)
			data, err := json.Marshal(d)
			require.NoError(t, err)
			for name, text := range map[string]string{"rendered": out.String(), "json": string(data)} {
				assert.Contains(t, text, "arch check failed", name)
				if tc.hidden {
					assert.NotContains(t, text, "secret-arch", name)
					assert.Contains(t, text, "verification details: (redacted)", name)
				} else {
					assert.Contains(t, text, "secret-arch", name)
				}
			}
		})
	}
}

// Extraction mode appends the pod template path after the diagnostics. They are
// still hidden, and the path is kept.
func Test_verdict_diagnostics_redacted_before_template_path(t *testing.T) {
	t.Parallel()
	diagnostics := `; verification details: image "img": image has no platform matching "secret-arch"`
	d := verificationDecision()
	d.AttestorExpressions = true
	d.Verdict = VerdictTrace{Status: VerdictFail, Message: "arch check failed" + diagnostics + " (pod template at spec.template)", Diagnostics: diagnostics}
	var out bytes.Buffer
	Render(&out, d)
	data, err := json.Marshal(d)
	require.NoError(t, err)
	for name, text := range map[string]string{"rendered": out.String(), "json": string(data)} {
		assert.NotContains(t, text, "secret-arch", name)
		assert.Contains(t, text, "arch check failed; verification details: (redacted) (pod template at spec.template)", name)
	}
}

// The required check's error names images and platform digests, so it is hidden with the
// verification calls. The message that says required failed is kept.
func Test_required_error_redacted_with_verifications(t *testing.T) {
	t.Parallel()
	err := "image ghcr.io/example/app:v1 is not verified: checks with an arch argument didn't cover platform images sha256:34"
	d := verificationDecision()
	d.AttestorExpressions = true
	d.Verdict = VerdictTrace{Status: VerdictFail, Message: "every validation passed, but validationConfigurations.required failed: " + err, Diagnostics: err}
	var out bytes.Buffer
	Render(&out, d)
	data, jerr := json.Marshal(d)
	require.NoError(t, jerr)
	for name, text := range map[string]string{"rendered": out.String(), "json": string(data)} {
		assert.NotContains(t, text, "sha256:34", name)
		assert.Contains(t, text, "validationConfigurations.required failed: (redacted)", name)
	}
}

// When an attestor's key comes from an expression, the error of a verification call can quote
// what that expression read, and it ends the expression that made the call. Every error surface
// of the trace hides it, while the status still shows the validation ended in an error.
func Test_errors_redacted_for_attestor_expressions(t *testing.T) {
	t.Parallel()
	const leak = "failed to load key: secret-value"
	for _, attestorExpressions := range []bool{false, true} {
		d := &Decision{
			PolicyName:          "ivpol",
			PolicyKind:          "ImageValidatingPolicy",
			AttestorExpressions: attestorExpressions,
			Validations: []ValidationTrace{
				{Index: 0, Status: VerdictPass, ExpressionTrace: ExpressionTrace{Source: "true", Result: "true"}},
				{Index: 1, Status: VerdictError, ExpressionTrace: ExpressionTrace{
					Source: "verifyImageSignatures(image, [attestors.a]) > 0",
					Result: leak,
					Nodes:  []NodeTrace{{Expression: "verifyImageSignatures(image, [attestors.a])", Error: leak}},
				}},
			},
			Verdict: VerdictTrace{Status: VerdictError, Message: leak, ExpressionTrace: ExpressionTrace{
				Source: "verifyImageSignatures(image, [attestors.a]) > 0",
				Result: leak,
				Nodes:  []NodeTrace{{Expression: "verifyImageSignatures(image, [attestors.a])", Error: leak}},
			}},
		}
		var out bytes.Buffer
		Render(&out, d)
		data, err := json.Marshal(d)
		require.NoError(t, err)
		logged := fmt.Sprint(LogValues(d))
		for name, text := range map[string]string{"rendered": out.String(), "json": string(data), "logged": logged} {
			if attestorExpressions {
				assert.NotContains(t, text, "secret-value", name)
				assert.Contains(t, text, VerdictError, name)
			} else {
				assert.Contains(t, text, "secret-value", name)
			}
		}
		assert.Equal(t, leak, d.Verdict.Message, "the decision itself is unchanged")
	}
}

// A verification call can also run in a match condition or a variable, which have no status, so
// their results are hidden when they ended in an error. Values that didn't error are kept.
func Test_match_and_variable_errors_redacted_for_attestor_expressions(t *testing.T) {
	t.Parallel()
	const leak = "failed to load key: secret-value"
	for _, attestorExpressions := range []bool{false, true} {
		d := &Decision{
			PolicyName:          "ivpol",
			PolicyKind:          "ImageValidatingPolicy",
			AttestorExpressions: attestorExpressions,
			Match: []NamedExpressionTrace{{Name: "signed", ExpressionTrace: ExpressionTrace{
				Source: "verifyImageSignatures(image, [attestors.a]) > 0", Result: leak, Errored: true,
			}}},
			Variables: []NamedExpressionTrace{
				{Name: "count", ExpressionTrace: ExpressionTrace{Source: "verifyImageSignatures(image, [attestors.a])", Result: leak, Errored: true,
					Nodes: []NodeTrace{{Expression: "verifyImageSignatures(image, [attestors.a])", Error: leak}}}},
				{Name: "plain", ExpressionTrace: ExpressionTrace{Source: "'visible-value'", Result: "visible-value"}},
			},
			Verdict: VerdictTrace{Status: VerdictError, Message: leak},
		}
		var out bytes.Buffer
		Render(&out, d)
		data, err := json.Marshal(d)
		require.NoError(t, err)
		logged := fmt.Sprint(LogValues(d))
		for name, text := range map[string]string{"rendered": out.String(), "json": string(data), "logged": logged} {
			if attestorExpressions {
				assert.NotContains(t, text, "secret-value", name)
			} else {
				assert.Contains(t, text, "secret-value", name)
			}
		}
		data, err = json.Marshal(d)
		require.NoError(t, err)
		assert.Contains(t, string(data), "visible-value", "a value that didn't error is kept")
		assert.Equal(t, leak, d.Variables[0].Result, "the decision itself is unchanged")
	}
}
