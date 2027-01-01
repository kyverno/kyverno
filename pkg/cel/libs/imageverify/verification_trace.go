package imageverify

import (
	"slices"
	"strings"
	"unicode/utf8"

	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/trace"
)

const (
	// maxTracedCalls and maxTracedSteps bound a trace, which is logged by the admission controller.
	maxTracedCalls = 64
	maxTracedSteps = 64
	// maxStepDetail bounds the error text of one step, in bytes, including the ellipsis that marks
	// a cut.
	maxStepDetail = 1024
	ellipsis      = "..."
)

// verificationTracer records the verification calls of one bound runtime for a decision trace.
// Like verificationDiagnostics, it is only used from the goroutine evaluating the policy.
type verificationTracer struct {
	calls   []trace.VerificationTrace
	omitted int
	// open is the index in calls of the call that steps are added to, or -1.
	open int
}

// EnableVerificationTrace makes the runtime record each verification call and the path it took,
// for VerificationTrace. Only a policy compiled for decision tracing turns it on.
func (r Runtime) EnableVerificationTrace() {
	if r.functions != nil {
		r.functions.tracer = &verificationTracer{open: -1}
	}
}

// VerificationTrace returns the verification calls recorded so far, and how many were left out.
func (r Runtime) VerificationTrace() ([]trace.VerificationTrace, int) {
	if r.functions == nil || r.functions.tracer == nil {
		return nil, 0
	}
	t := r.functions.tracer
	return slices.Clone(t.calls), t.omitted
}

// traceCall opens a traced call. Steps recorded until done is called are added to it, including
// those of the verifications it makes for each platform image. done records the result.
func (f *IvFuncs) traceCall(function, image, attestation, arch string, attestors []v1beta1.Attestor) (done func(verified int, err error)) {
	t := f.tracer
	if t == nil || t.open >= 0 {
		return func(int, error) {}
	}
	if len(t.calls) >= maxTracedCalls {
		t.omitted++
		return func(int, error) {}
	}
	call := trace.VerificationTrace{Function: function, Image: image, Attestation: attestation, Arch: arch}
	for _, a := range attestors {
		call.Attestors = append(call.Attestors, a.Name)
	}
	t.calls = append(t.calls, call)
	t.open = len(t.calls) - 1
	return func(verified int, err error) {
		c := &t.calls[t.open]
		c.Verified = verified
		if err != nil {
			c.Error = boundDetail(err.Error())
		}
		t.open = -1
	}
}

// traceStep adds step to the open call. image is left out of the step when it is the call's image.
func (f *IvFuncs) traceStep(step trace.VerificationStep) {
	t := f.tracer
	if t == nil || t.open < 0 {
		return
	}
	c := &t.calls[t.open]
	if len(c.Steps) >= maxTracedSteps {
		c.StepsOmitted++
		return
	}
	if step.Image == c.Image {
		step.Image = ""
	}
	step.Detail = boundDetail(step.Detail)
	c.Steps = append(c.Steps, step)
}

// tracing reports whether steps are recorded, so callers can skip building them.
func (f *IvFuncs) tracing() bool {
	return f.tracer != nil && f.tracer.open >= 0
}

func stepResult(err error) (string, string) {
	if err != nil {
		return trace.StepFail, err.Error()
	}
	return trace.StepPass, ""
}

func platformString(p *gcrv1.Platform) string {
	if p == nil {
		return ""
	}
	return p.String()
}

func boundDetail(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= maxStepDetail {
		return s
	}
	s = s[:maxStepDetail-len(ellipsis)]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.Clone(s) + ellipsis
}
