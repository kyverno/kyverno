package evaluator

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	remote "github.com/google/go-containerregistry/pkg/v1/remote"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1alpha1 "github.com/kyverno/api/api/policies.kyverno.io/v1alpha1"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/libs/imageverify"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// slowImageContext waits on every fetch and records how many fetches ran at
// once. Image fetches only overlap when the prefetch runs: CEL fetches one image
// at a time. Fetches fail, so no real signature verification is attempted.
type slowImageContext struct {
	mu       sync.Mutex
	gets     int
	inflight int
	peak     int
}

func (c *slowImageContext) AddImages(context.Context, []string, []remote.Option, []name.Option) error {
	return nil
}

func (c *slowImageContext) Get(_ context.Context, image string, _ []remote.Option, _ []name.Option) (*imagedataloader.ImageData, error) {
	c.mu.Lock()
	c.gets++
	c.inflight++
	c.peak = max(c.peak, c.inflight)
	c.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	c.mu.Lock()
	c.inflight--
	c.mu.Unlock()
	return nil, fmt.Errorf("registry unreachable: %s", image)
}

func prefetchPolicy(validation string, certs policiesv1beta1.StringOrExpression) *policiesv1beta1.ImageValidatingPolicy {
	return &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prefetch", UID: "prefetch"},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			EvaluationConfiguration: &policiesv1beta1.EvaluationConfiguration{Mode: policieskyvernoio.EvaluationModeJSON},
			ValidationConfigurations: policiesv1alpha1.ValidationConfiguration{
				VerifyDigest: ptr.To(false),
				Required:     ptr.To(false),
			},
			MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "registry.example.com/*"}},
			ImageExtractors:      []policiesv1beta1.ImageExtractor{{Name: "all", Expression: "object.images"}},
			Attestors: []policiesv1beta1.Attestor{{
				Name:   "notary",
				Notary: &policiesv1beta1.Notary{Certs: &certs},
			}},
			Validations: []admissionregistrationv1.Validation{{Expression: validation, Message: "failed"}},
		},
	}
}

// TestEvaluatePrefetchActivation drives the compiled evaluator: the prefetch must
// run only when the concurrency is above 1 and a validation calls
// verifyImageSignatures, and must not change the evaluation's outcome.
// Not parallel: the concurrency is process-wide.
func TestEvaluatePrefetchActivation(t *testing.T) {
	const (
		verifies  = "images.all.map(image, verifyImageSignatures(image, [attestors.notary])).all(e, e > 0)"
		noVerify  = "images.all.size() > 0"
		mentions  = `images.all.all(image, image != "verifyImageSignatures")`
		numImages = 5
	)
	images := make([]any, 0, numImages)
	for i := range numImages {
		images = append(images, fmt.Sprintf("registry.example.com/app-%d:1.0", i))
	}
	object := map[string]any{"images": images}
	literal := policiesv1beta1.StringOrExpression{Value: "notary-cert"}
	failing := policiesv1beta1.StringOrExpression{Expression: "object.missing.field"}

	tests := []struct {
		name        string
		validation  string
		certs       policiesv1beta1.StringOrExpression
		concurrency int
		prefetch    bool
		wantErr     bool
		wantResult  bool
	}{
		{name: "concurrency 1", validation: verifies, certs: literal, concurrency: 1, wantErr: true},
		{name: "concurrency 10", validation: verifies, certs: literal, concurrency: 10, prefetch: true, wantErr: true},
		{name: "concurrency 10, no signature validation", validation: noVerify, certs: literal, concurrency: 10, wantResult: true},
		{name: "concurrency 10, name only in a string literal", validation: mentions, certs: literal, concurrency: 10, wantResult: true},
		// the attestor cannot be resolved, so nothing is prefetched and CEL reports it as before
		{name: "concurrency 10, attestor fails to resolve", validation: verifies, certs: failing, concurrency: 10, wantErr: true},
	}
	defer imageverify.SetPrefetchConcurrency(1)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imageverify.SetPrefetchConcurrency(tt.concurrency)
			compiled, errs := NewCompiler(nil).Compile(prefetchPolicy(tt.validation, tt.certs), nil)
			require.Empty(t, errs)
			imgCtx := &slowImageContext{}
			result, err := compiled.Evaluate(context.Background(), imgCtx, nil, imageverify.NewImageVerificationResults(), nil, object, nil, false, nil, nil)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, tt.wantResult, result.Result)
			}
			if tt.prefetch {
				require.Greater(t, imgCtx.peak, 1, "images must be fetched in parallel")
				require.LessOrEqual(t, imgCtx.peak, tt.concurrency)
				// every image is prefetched; the first CEL call then fails on its own fetch
				require.Equal(t, numImages+1, imgCtx.gets)
			} else {
				require.LessOrEqual(t, imgCtx.peak, 1, "images must be fetched one at a time")
			}
		})
	}
}

// TestCompilePrefetchSignatures checks which policies turn the prefetch on: only
// those whose validations or variables call verifyImageSignatures, as parsed CEL,
// not as text.
func TestCompilePrefetchSignatures(t *testing.T) {
	t.Parallel()
	const verifies = "images.containers.map(image, verifyImageSignatures(image, [attestors.notary])).all(e, e > 0)"
	tests := []struct {
		name       string
		variables  []admissionregistrationv1.Variable
		validation string
		want       bool
	}{
		{name: "validation calls verifyImageSignatures", validation: verifies, want: true},
		{
			name:       "variable calls verifyImageSignatures",
			variables:  []admissionregistrationv1.Variable{{Name: "verified", Expression: verifies}},
			validation: "variables.verified",
			want:       true,
		},
		{name: "no verification", validation: "images.containers.size() > 0"},
		{name: "name only in a string literal", validation: `images.containers.all(image, image != "verifyImageSignatures")`},
		{name: "other verification function", validation: "images.containers.map(image, getImageData(image)).size() > 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "compile", UID: "compile"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "registry.example.com/*"}},
					Attestors: []policiesv1beta1.Attestor{{
						Name:   "notary",
						Notary: &policiesv1beta1.Notary{Certs: &policiesv1beta1.StringOrExpression{Value: "notary-cert"}},
					}},
					Variables:   tt.variables,
					Validations: []admissionregistrationv1.Validation{{Expression: tt.validation, Message: "failed"}},
				},
			}
			compiled, errs := NewCompiler(nil).Compile(p, nil)
			require.Empty(t, errs)
			policy, ok := compiled.(*compiledPolicy)
			require.True(t, ok)
			require.Equal(t, tt.want, policy.prefetchSignatures)
		})
	}
}

// countingImageContext wraps the real image context and records how many image
// fetches ran at once, which only exceeds 1 when the prefetch runs.
type countingImageContext struct {
	imagedataloader.ImageContext
	mu       sync.Mutex
	inflight int
	peak     int
}

func (c *countingImageContext) Get(ctx context.Context, image string, authOpts []remote.Option, nameOpts []name.Option) (*imagedataloader.ImageData, error) {
	c.mu.Lock()
	c.inflight++
	c.peak = max(c.peak, c.inflight)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.inflight--
		c.mu.Unlock()
	}()
	return c.ImageContext.Get(ctx, image, authOpts, nameOpts)
}

// TestEvaluatePrefetchSameOutcome runs real signature verification through the
// compiled evaluator, against the same signed and unsigned test images as the
// other evaluator tests, and checks that prefetching in parallel gives the same
// result, message and request-wide verification results as verifying one image
// at a time. That each prefetched outcome is consumed without a second
// verification is asserted with counting verifiers in pkg/cel/libs/imageverify,
// where the verifiers can be replaced.
// Not parallel: the concurrency is process-wide.
func TestEvaluatePrefetchSameOutcome(t *testing.T) {
	notary := ivpol.Spec.Attestors[0]
	tests := []struct {
		name       string
		images     []string
		wantResult bool
	}{
		{name: "all signed", images: []string{signedImage, signedImageDigest}, wantResult: true},
		{name: "signed and unsigned", images: []string{signedImage, unsignedImage, signedImageDigest}},
	}
	type outcome struct {
		result   bool
		message  string
		verified []bool
		peak     int
	}
	evaluate := func(t *testing.T, images []string, concurrency int) outcome {
		t.Helper()
		imageverify.SetPrefetchConcurrency(concurrency)
		p := prefetchPolicy("images.all.map(image, verifyImageSignatures(image, [attestors.notary])).all(e, e > 0)", *notary.Notary.Certs)
		p.Spec.MatchImageReferences = []policiesv1beta1.MatchImageReference{{Glob: "ghcr.io/*"}}
		compiled, errs := NewCompiler(nil).Compile(p, nil)
		require.Empty(t, errs)
		loader, err := imagedataloader.NewImageContext(nil, nil, nil)
		require.NoError(t, err)
		imgCtx := &countingImageContext{ImageContext: loader}
		object := map[string]any{"images": images}
		results := imageverify.NewImageVerificationResults()
		result, err := compiled.Evaluate(context.Background(), imgCtx, nil, results, nil, object, nil, false, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, result)
		out := outcome{result: result.Result, message: result.Message, peak: imgCtx.peak}
		for _, image := range images {
			verified, _ := results.Status(image)
			out.verified = append(out.verified, verified)
		}
		return out
	}
	defer imageverify.SetPrefetchConcurrency(1)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sequential := evaluate(t, tt.images, 1)
			parallel := evaluate(t, tt.images, 10)
			require.Equal(t, tt.wantResult, sequential.result)
			require.Equal(t, sequential.result, parallel.result, "the policy result must not change")
			require.Equal(t, sequential.message, parallel.message, "the message and its verification details must not change")
			require.Equal(t, sequential.verified, parallel.verified, "request-wide verification results must not change")
			require.LessOrEqual(t, sequential.peak, 1, "images must be fetched one at a time")
			require.Greater(t, parallel.peak, 1, "images must be fetched in parallel")
		})
	}
}
