package trace

import (
	"fmt"
	"io"
	"strings"
)

// The paths a verification step takes. Each step says which one decided its result.
const (
	// VerifyPathCache is a success read from the image verification cache.
	VerifyPathCache = "cache"
	// VerifyPathFailureCache is a failure read from the image verification negative cache: the same check
	// failed within --imageVerifyNegativeCacheTTL, so it is not retried yet. Detail holds the original failures.
	VerifyPathFailureCache = "failureCache"
	// VerifyPathImage is a check of a single image, by its digest.
	VerifyPathImage = "image"
	// VerifyPathIndex is a check of an image index, by the index digest.
	VerifyPathIndex = "index"
	// VerifyPathPlatformImage is a check of one platform image of an index, made because the
	// index digest did not verify. Every platform image must verify.
	VerifyPathPlatformImage = "platformImage"
	// VerifyPathFallbackDisabled means the index digest did not verify and the platform images
	// were not checked, because enableMultiArchImageVerification is off.
	VerifyPathFallbackDisabled = "fallbackDisabled"
	// VerifyPathArch lists the platforms that match the arch argument.
	VerifyPathArch = "arch"
	// VerifyPathNoPlatform means no platform of the image matches the arch argument.
	VerifyPathNoPlatform = "noPlatform"
	// VerifyPathPayload says which image extractPayload read the payload from.
	VerifyPathPayload = "payload"
)

// The results of a verification step.
const (
	StepPass       = "pass"
	StepFail       = "fail"
	StepNotChecked = "notChecked"
)

// VerificationTrace is one image verification function call an ImageValidatingPolicy made, and
// the steps that decided its result. Calls are listed in the order they ran.
type VerificationTrace struct {
	// Function is the CEL function, for example verifyAttestationSignatures.
	Function    string   `json:"function"`
	Image       string   `json:"image"`
	Attestation string   `json:"attestation,omitempty"`
	Attestors   []string `json:"attestors,omitempty"`
	Arch        string   `json:"arch,omitempty"`
	// Verified is how many of Attestors verified. It is not set for extractPayload.
	Verified int `json:"verified"`
	// Error is set when the call returned an error instead of a result.
	Error string             `json:"error,omitempty"`
	Steps []VerificationStep `json:"steps,omitempty"`
	// StepsOmitted is how many steps were left out of Steps to bound the trace.
	StepsOmitted int `json:"stepsOmitted,omitempty"`
}

// VerificationStep is one check a verification call made.
type VerificationStep struct {
	Path string `json:"path"`
	// Image is the image this step checked, when it differs from the call's image: a platform
	// image of an index, by digest.
	Image    string `json:"image,omitempty"`
	Platform string `json:"platform,omitempty"`
	Attestor string `json:"attestor,omitempty"`
	Result   string `json:"result,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Status returns the call's result as a verdict: PASS when every attestor verified.
func (v VerificationTrace) Status() string {
	switch {
	case v.Error != "":
		return VerdictError
	case v.Function == "extractPayload":
		return ""
	case len(v.Attestors) > 0 && v.Verified == len(v.Attestors):
		return VerdictPass
	default:
		return VerdictFail
	}
}

// Call returns the call as it would be written in CEL, without the attestor objects.
func (v VerificationTrace) Call() string {
	args := []string{fmt.Sprintf("%q", v.Image)}
	if v.Attestation != "" {
		args = append(args, fmt.Sprintf("%q", v.Attestation))
	}
	// The verification functions always take an attestor list, even an empty one.
	if v.Function != "extractPayload" {
		args = append(args, "["+strings.Join(v.Attestors, ", ")+"]")
	}
	if v.Arch != "" {
		args = append(args, fmt.Sprintf("%q", v.Arch))
	}
	return v.Function + "(" + strings.Join(args, ", ") + ")"
}

// String writes the step on one line.
func (s VerificationStep) String() string {
	var sb strings.Builder
	sb.WriteString(s.Path)
	if s.Platform != "" {
		sb.WriteString(" ")
		sb.WriteString(s.Platform)
	}
	if s.Image != "" {
		sb.WriteString(" ")
		sb.WriteString(s.Image)
	}
	if s.Attestor != "" {
		sb.WriteString(", attestor ")
		sb.WriteString(s.Attestor)
	}
	if s.Result != "" {
		sb.WriteString(": ")
		sb.WriteString(s.Result)
	}
	if s.Detail != "" {
		if s.Result != "" {
			sb.WriteString(", ")
		} else {
			sb.WriteString(": ")
		}
		sb.WriteString(strings.ReplaceAll(s.Detail, "\n", " "))
	}
	return sb.String()
}

func renderVerifications(w io.Writer, d *Decision, r redaction) {
	for _, v := range r.verifications(d.Verifications) {
		line := v.Call()
		if v.Status() != "" && v.Status() != VerdictError {
			line += fmt.Sprintf("  ->  %d of %d attestors verified", v.Verified, len(v.Attestors))
		}
		if v.Error != "" {
			line += "  ->  " + v.Error
		}
		row(w, "VERIFY", v.Status(), line)
		for _, s := range v.Steps {
			fmt.Fprintf(w, "%-10s %-8s   %s\n", "", "", s.String())
		}
		if v.StepsOmitted > 0 {
			fmt.Fprintf(w, "%-10s %-8s   (%d more steps not shown)\n", "", "", v.StepsOmitted)
		}
	}
	if d.VerificationsOmitted > 0 {
		fmt.Fprintf(w, "%-10s %-8s (%d more verification calls not shown)\n", "", "", d.VerificationsOmitted)
	}
}
