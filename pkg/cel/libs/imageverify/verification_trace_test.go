package imageverify

import (
	"strings"
	"testing"
	"time"

	"github.com/kyverno/kyverno/pkg/cel/trace"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func traced(f *IvFuncs) Runtime {
	r := Runtime{functions: f}
	r.EnableVerificationTrace()
	return r
}

func paths(steps []trace.VerificationStep) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Path+"="+s.Result)
	}
	return out
}

func Test_trace_off_records_nothing(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	f := it.runtime(t, true)
	it.verifyAttestations(f)
	calls, omitted := Runtime{functions: f}.VerificationTrace()
	assert.Nil(t, calls)
	assert.Zero(t, omitted)
}

func Test_trace_platform_images(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, true)
	it.attach(t, it.children[0], amd64Payload)
	it.attach(t, it.children[1], arm64Payload)
	r := traced(it.runtime(t, true))
	require.Equal(t, int64(1), it.verifyAttestations(r.functions))

	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 1)
	c := calls[0]
	assert.Equal(t, "verifyAttestationSignatures", c.Function)
	assert.Equal(t, "sbom", c.Attestation)
	assert.Equal(t, []string{"notary"}, c.Attestors)
	assert.Equal(t, 1, c.Verified)
	assert.Equal(t, trace.VerdictPass, c.Status())
	assert.Equal(t, []string{"index=fail", "platformImage=pass", "platformImage=pass"}, paths(c.Steps),
		"the BuildKit attestation manifest is not a platform image")
	assert.Equal(t, "linux/amd64", c.Steps[1].Platform)
	assert.Equal(t, it.children[1].Digest.String(), c.Steps[2].Image)
}

func Test_trace_missing_platform(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[0], amd64Payload)
	r := traced(it.runtime(t, true))
	require.Equal(t, int64(0), it.verifyAttestations(r.functions))

	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 1)
	assert.Equal(t, trace.VerdictFail, calls[0].Status())
	last := calls[0].Steps[len(calls[0].Steps)-1]
	assert.Equal(t, "linux/arm64", last.Platform)
	assert.Contains(t, []string{trace.StepFail, trace.StepNotChecked}, last.Result)
}

func Test_trace_fallback_disabled(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	r := traced(it.runtime(t, false))
	require.Equal(t, int64(0), it.verifySignatures(r.functions))

	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 1)
	assert.Equal(t, []string{"index=fail", "fallbackDisabled="}, paths(calls[0].Steps))
	assert.Contains(t, calls[0].Steps[1].Detail, "enableMultiArchImageVerification=false")
}

func Test_trace_arch(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.attach(t, it.children[1], arm64Payload)
	r := traced(it.runtime(t, true))
	f := r.functions
	require.Equal(t, int64(1), it.verifyAttestationsForArch(f, "arm64"))
	require.Equal(t, int64(0), it.verifyAttestationsForArch(f, "s390x"))
	require.Equal(t, map[string]any{"signed": true, "arch": "arm64"}, it.payloadForArch(f, "arm64"))

	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 3)
	arm := calls[0]
	assert.Equal(t, "arm64", arm.Arch)
	assert.Equal(t, []string{"arch=", "index=fail", "image=pass"}, paths(arm.Steps),
		"the index first, then the arm64 platform image by its digest")
	assert.Contains(t, arm.Steps[0].Detail, "linux/arm64 "+it.children[1].Digest.String())
	assert.Contains(t, arm.Steps[2].Image, it.children[1].Digest.String())

	assert.Equal(t, []string{"noPlatform="}, paths(calls[1].Steps))
	assert.Contains(t, calls[1].Steps[0].Detail, "linux/amd64, linux/arm64")

	payload := calls[2]
	assert.Equal(t, "extractPayload", payload.Function)
	assert.Empty(t, payload.Status())
	assert.Equal(t, trace.VerifyPathPayload, payload.Steps[len(payload.Steps)-1].Path)
}

func Test_trace_cache_paths(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.image = it.repo.Digest(it.index.String()).String()
	cache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0), imageverifycache.WithNegativeTTLDuration(time.Minute))
	require.NoError(t, err)

	// the signature fails and is cached as a failure
	require.Equal(t, int64(0), it.verifySignatures(it.runtimeWithCache(t, cache)))
	r := traced(it.runtimeWithCache(t, cache))
	require.Equal(t, int64(0), it.verifySignatures(r.functions))
	calls, _ := r.VerificationTrace()
	require.Len(t, calls, 1)
	require.Equal(t, []string{"failureCache=fail"}, paths(calls[0].Steps))
	assert.Contains(t, calls[0].Steps[0].Detail, "platform image")

	// the attestation verifies on the platform images and is cached
	for _, child := range it.children {
		it.attach(t, child, `{"signed":true}`)
	}
	require.Equal(t, int64(1), it.verifyAttestations(it.runtimeWithCache(t, cache)))
	r = traced(it.runtimeWithCache(t, cache))
	require.Equal(t, int64(1), it.verifyAttestations(r.functions))
	calls, _ = r.VerificationTrace()
	require.Equal(t, []string{"cache=pass"}, paths(calls[0].Steps))
}

func Test_trace_bounds_calls(t *testing.T) {
	t.Parallel()
	it := newIndexTest(t, false)
	it.notary.digest[it.index.String()] = true
	r := traced(it.runtime(t, true))
	for range maxTracedCalls + 3 {
		it.verifySignatures(r.functions)
	}
	calls, omitted := r.VerificationTrace()
	assert.Len(t, calls, maxTracedCalls)
	assert.Equal(t, 3, omitted)
}

func Test_boundDetail(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "short", boundDetail("short"))
	long := boundDetail(strings.Repeat("é", maxStepDetail))
	assert.LessOrEqual(t, len(long), maxStepDetail, "the ellipsis counts toward the bound")
	assert.True(t, strings.HasSuffix(long, "..."))
	assert.Len(t, boundDetail(strings.Repeat("a", maxStepDetail+10)), maxStepDetail)
}

func Test_trace_counts_omitted_steps(t *testing.T) {
	t.Parallel()
	f := &IvFuncs{tracer: &verificationTracer{open: -1}}
	done := f.traceCall("verifyImageSignatures", "img", "", "", nil)
	for range maxTracedSteps + 2 {
		f.traceStep(trace.VerificationStep{Path: trace.VerifyPathPlatformImage})
	}
	done(0, nil)
	require.Len(t, f.tracer.calls, 1)
	assert.Len(t, f.tracer.calls[0].Steps, maxTracedSteps)
	assert.Equal(t, 2, f.tracer.calls[0].StepsOmitted)
}
