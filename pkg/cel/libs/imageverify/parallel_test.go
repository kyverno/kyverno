package imageverify

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	kconfig "github.com/kyverno/kyverno/pkg/config"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/metrics"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_verifyAttestorsConcurrently_RunsInParallelAndPreservesOrder(t *testing.T) {
	attestors := []v1beta1.Attestor{
		{Name: "att-0"},
		{Name: "att-1"},
		{Name: "att-2"},
	}

	var inFlight atomic.Int32
	bothEntered := make(chan struct{})

	count, diags, extras := verifyAttestorsConcurrently(attestors, func(att v1beta1.Attestor) (bool, string, error) {
		if att.Name == "att-0" || att.Name == "att-2" {
			if inFlight.Add(1) == 2 {
				close(bothEntered)
			}
			select {
			case <-bothEntered:
			case <-time.After(2 * time.Second):
				return false, "", errors.New("timed out waiting for concurrent attestors")
			}
		}
		if att.Name == "att-1" {
			return false, "", errors.New("att-1 failed")
		}
		return true, "ok:" + att.Name, nil
	})

	assert.Equal(t, 2, count)
	assert.Equal(t, []string{"ok:att-0", "ok:att-2"}, extras)
	require.Len(t, diags, 1)
	assert.Equal(t, "att-1", diags[0].attestor)
	assert.EqualError(t, diags[0].err, "att-1 failed")
}

type parallelNotaryVerifier struct {
	mu           sync.Mutex
	calls        int
	inFlight     atomic.Int32
	bothEntered  chan struct{}
	secondDone   chan struct{}
	referrers    map[string]gcrv1.Descriptor
	failCerts    map[string]error
	reverseOrder bool
}

func (v *parallelNotaryVerifier) VerifyImageSignature(_ context.Context, _ *imagedataloader.ImageData, certsData, _ string) error {
	if err, ok := v.failCerts[certsData]; ok {
		return err
	}
	return nil
}

func (v *parallelNotaryVerifier) VerifyAttestationSignature(_ context.Context, img *imagedataloader.ImageData, _ string, certsData, _ string) ([]gcrv1.Descriptor, error) {
	v.mu.Lock()
	v.calls++
	v.mu.Unlock()

	if v.inFlight.Add(1) == 2 {
		close(v.bothEntered)
	}
	select {
	case <-v.bothEntered:
	case <-time.After(2 * time.Second):
		return nil, errors.New("notary attestors did not run concurrently")
	}

	if v.reverseOrder && certsData == "cert-a" {
		select {
		case <-v.secondDone:
		case <-time.After(2 * time.Second):
			return nil, errors.New("timed out waiting for reverse completion")
		}
	}
	if v.reverseOrder && certsData == "cert-b" {
		defer close(v.secondDone)
	}

	if err, ok := v.failCerts[certsData]; ok {
		return nil, err
	}
	desc := v.referrers[certsData]
	v.mu.Lock()
	img.AddVerifiedReferrer(desc)
	v.mu.Unlock()
	return []gcrv1.Descriptor{desc}, nil
}

func Test_VerifyAttestationSignatures_ParallelNotaryReferrers(t *testing.T) {
	tests := []struct {
		name              string
		failCertB         bool
		wantCount         int64
		wantCachedCalls   int
		wantDiagSubstring string
	}{
		{
			name:            "both succeed with reverse completion order",
			wantCount:       2,
			wantCachedCalls: 2,
		},
		{
			name:              "one attestor fails",
			failCertB:         true,
			wantCount:         1,
			wantCachedCalls:   4, // cache not populated on partial failure, so fresh runtime re-verifies
			wantDiagSubstring: "cert-b failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := newReferrerTest(t)
			d1 := rt.push(t, `{"signed":true,"id":"a"}`)
			d2 := rt.push(t, `{"signed":true,"id":"b"}`)

			attest := v1beta1.Attestation{
				Name:     "sbom",
				Referrer: &v1beta1.Referrer{Type: sbomType},
			}
			attestors := []v1beta1.Attestor{
				{Name: "notary-a", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert-a"}}},
				{Name: "notary-b", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert-b"}}},
			}

			failCerts := map[string]error{}
			if tc.failCertB {
				failCerts["cert-b"] = errors.New("cert-b failed")
			}
			nv := &parallelNotaryVerifier{
				bothEntered:  make(chan struct{}),
				secondDone:   make(chan struct{}),
				reverseOrder: true,
				failCerts:    failCerts,
				referrers: map[string]gcrv1.Descriptor{
					"cert-a": {Digest: d1, ArtifactType: sbomType},
					"cert-b": {Digest: d2, ArtifactType: sbomType},
				},
			}

			ivCache, err := imageverifycache.New(imageverifycache.WithMaxSize(0), imageverifycache.WithTTLDuration(0))
			require.NoError(t, err)

			pol := &v1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "test-ivpol", UID: "test-ivpol", ResourceVersion: "1"},
				Spec: v1beta1.ImageValidatingPolicySpec{
					Attestors:    attestors,
					Attestations: []v1beta1.Attestation{attest},
				},
			}
			f := &IvFuncs{
				Adapter:         types.DefaultTypeAdapter,
				logger:          logr.Discard(),
				policy:          pol,
				attestationList: map[string]v1beta1.Attestation{"sbom": attest},
				cosignVerifier:  &parallelCosignVerifier{},
				notaryVerifier:  nv,
			}

			imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
			require.NoError(t, err)

			liveRT := NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, NewImageVerificationResults())
			out := liveRT.functions.verify_image_attestations_string_string_stringarray(
				types.String(rt.image),
				types.String("sbom"),
				liveRT.functions.NativeToValue(attestors),
			)
			require.Equal(t, tc.wantCount, out.Value())

			if tc.wantDiagSubstring != "" {
				assert.Contains(t, liveRT.VerificationDiagnostics(), tc.wantDiagSubstring)
			} else {
				assert.Empty(t, liveRT.VerificationDiagnostics())
			}

			livePayload := liveRT.functions.payload_string_string(types.String(rt.image), types.String("sbom"))
			require.NotNil(t, livePayload)
			assert.Equal(t, true, livePayload.Value().(map[string]any)["signed"])

			// Fresh runtime should hit cache when all attestors succeeded, and preserve payload extraction.
			nv.bothEntered = make(chan struct{})
			nv.secondDone = make(chan struct{})
			nv.inFlight.Store(0)
			freshRT := NewRuntimeForPolicy(context.Background(), f, imgCtx, ivCache, NewImageVerificationResults())
			cachedOut := freshRT.functions.verify_image_attestations_string_string_stringarray(
				types.String(rt.image),
				types.String("sbom"),
				freshRT.functions.NativeToValue(attestors),
			)
			require.Equal(t, tc.wantCount, cachedOut.Value())
			assert.Equal(t, tc.wantCachedCalls, nv.calls)

			cachedPayload := freshRT.functions.payload_string_string(types.String(rt.image), types.String("sbom"))
			require.NotNil(t, cachedPayload)
			assert.Equal(t, livePayload.Value(), cachedPayload.Value())
		})
	}
}

func Test_verifyAttestorsConcurrently_RecoversPanic(t *testing.T) {
	t.Run("multiple attestors", func(t *testing.T) {
		attestors := []v1beta1.Attestor{
			{Name: "panics"},
			{Name: "succeeds"},
		}

		count, diags, extras := verifyAttestorsConcurrently(attestors, func(att v1beta1.Attestor) (bool, string, error) {
			if att.Name == "panics" {
				panic("boom")
			}
			return true, "ok", nil
		})

		assert.Equal(t, 1, count)
		assert.Equal(t, []string{"ok"}, extras)
		require.Len(t, diags, 1)
		assert.Equal(t, "panics", diags[0].attestor)
		assert.Contains(t, diags[0].err.Error(), "panicked")
	})

	t.Run("single attestor", func(t *testing.T) {
		count, diags, extras := verifyAttestorsConcurrently([]v1beta1.Attestor{{Name: "panics"}}, func(v1beta1.Attestor) (bool, string, error) {
			panic("boom")
		})

		assert.Zero(t, count)
		assert.Empty(t, extras)
		require.Len(t, diags, 1)
		assert.Equal(t, "panics", diags[0].attestor)
		assert.Contains(t, diags[0].err.Error(), "panicked")
		assert.True(t, hasTransientDiag([]negDiag{{attestor: diags[0].attestor, err: diags[0].err}}))
	})
}

type errorImageVerifyCache struct {
	imageverifycache.Client
	getErr         error
	getNegativeErr error
}

func (c *errorImageVerifyCache) Get(imageRef string, attestors []v1beta1.Attestor, attestation *v1beta1.Attestation) (bool, map[string][]byte, error) {
	if c.getErr != nil {
		return false, nil, c.getErr
	}
	return c.Client.Get(imageRef, attestors, attestation)
}

func (c *errorImageVerifyCache) GetNegative(imageRef string, attestors []v1beta1.Attestor, attestation *v1beta1.Attestation, scope string) (bool, int, []imageverifycache.NegativeDiagnostic, error) {
	if c.getNegativeErr != nil {
		return false, 0, nil, c.getNegativeErr
	}
	return c.Client.GetNegative(imageRef, attestors, attestation, scope)
}

func Test_VerifyCacheMetrics_CELEntrypoints(t *testing.T) {
	prevMgr := metrics.GetManager()
	prevProvider := otel.GetMeterProvider()
	t.Cleanup(func() {
		otel.SetMeterProvider(prevProvider)
		metrics.SetManager(prevMgr)
	})

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(provider)
	_, _, _, _, err := metrics.InitMetrics(
		context.Background(),
		true,
		"",
		0,
		"",
		kconfig.NewDefaultMetricsConfiguration(),
		"",
		nil,
		nil,
		nil,
		"",
		"",
		"",
		logr.Discard(),
	)
	require.NoError(t, err)

	rt := newReferrerTest(t)
	d1 := rt.push(t, `{"signed":true}`)

	attest := v1beta1.Attestation{
		Name:     "sbom",
		Referrer: &v1beta1.Referrer{Type: sbomType},
	}
	goodAttestors := []v1beta1.Attestor{
		{Name: "notary-ok", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert-ok"}}},
	}
	badAttestors := []v1beta1.Attestor{
		{Name: "notary-fail", Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: "cert-fail"}}},
	}

	nv := &parallelNotaryVerifier{
		bothEntered: make(chan struct{}),
		secondDone:  make(chan struct{}),
		failCerts:   map[string]error{"cert-fail": errors.New("bad signature")},
		referrers:   map[string]gcrv1.Descriptor{"cert-ok": {Digest: d1, ArtifactType: sbomType}},
	}
	// Disable the 2-attestor barrier since this test uses 1 attestor per call.
	nv.inFlight.Store(2)
	close(nv.bothEntered)

	ivCache, err := imageverifycache.New(
		imageverifycache.WithMaxSize(0),
		imageverifycache.WithTTLDuration(0),
		imageverifycache.WithNegativeTTLDuration(time.Minute),
	)
	require.NoError(t, err)

	pol := &v1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "metrics-ivpol", UID: "metrics-ivpol", ResourceVersion: "1"},
		Spec: v1beta1.ImageValidatingPolicySpec{
			Attestations: []v1beta1.Attestation{attest},
		},
	}
	f := &IvFuncs{
		Adapter:         types.DefaultTypeAdapter,
		logger:          logr.Discard(),
		policy:          pol,
		attestationList: map[string]v1beta1.Attestation{"sbom": attest},
		cosignVerifier:  &parallelCosignVerifier{},
		notaryVerifier:  nv,
	}
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)

	runSig := func(cache imageverifycache.Client, atts []v1beta1.Attestor) (any, string) {
		r := NewRuntimeForPolicy(context.Background(), f, imgCtx, cache, NewImageVerificationResults())
		out := r.functions.verify_image_signature_string_stringarray(types.String(rt.image), r.functions.NativeToValue(atts))
		return out.Value(), r.VerificationDiagnostics()
	}
	runAtt := func(cache imageverifycache.Client, atts []v1beta1.Attestor) (any, string) {
		r := NewRuntimeForPolicy(context.Background(), f, imgCtx, cache, NewImageVerificationResults())
		out := r.functions.verify_image_attestations_string_string_stringarray(types.String(rt.image), types.String("sbom"), r.functions.NativeToValue(atts))
		return out.Value(), r.VerificationDiagnostics()
	}

	// Signature: miss -> hit; fail -> negative_hit; GetNegative error -> error only (continues to verification)
	sigCount, sigDiag := runSig(ivCache, goodAttestors)
	assert.Equal(t, int64(1), sigCount)
	assert.Empty(t, sigDiag)
	sigCount, sigDiag = runSig(ivCache, goodAttestors)
	assert.Equal(t, int64(1), sigCount)
	assert.Empty(t, sigDiag)
	sigCount, sigDiag = runSig(ivCache, badAttestors)
	assert.Equal(t, int64(0), sigCount)
	assert.Contains(t, sigDiag, "notary-fail")
	sigCount, sigDiag = runSig(ivCache, badAttestors)
	assert.Equal(t, int64(0), sigCount)
	assert.Contains(t, sigDiag, "notary-fail")
	sigCount, sigDiag = runSig(&errorImageVerifyCache{Client: ivCache, getNegativeErr: errors.New("neg boom")}, badAttestors)
	assert.Equal(t, int64(0), sigCount)
	assert.Contains(t, sigDiag, "notary-fail")

	// Attestation: miss -> hit; fail -> negative_hit; Get error -> error only (continues to verification)
	attCount, attDiag := runAtt(ivCache, goodAttestors)
	assert.Equal(t, int64(1), attCount)
	assert.Empty(t, attDiag)
	attCount, attDiag = runAtt(ivCache, goodAttestors)
	assert.Equal(t, int64(1), attCount)
	assert.Empty(t, attDiag)
	attCount, attDiag = runAtt(ivCache, badAttestors)
	assert.Equal(t, int64(0), attCount)
	assert.Contains(t, attDiag, "notary-fail")
	attCount, attDiag = runAtt(ivCache, badAttestors)
	assert.Equal(t, int64(0), attCount)
	assert.Contains(t, attDiag, "notary-fail")
	attCount, attDiag = runAtt(&errorImageVerifyCache{Client: ivCache, getErr: errors.New("get boom")}, goodAttestors)
	assert.Equal(t, int64(1), attCount)
	assert.Empty(t, attDiag)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	counts := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, inst := range sm.Metrics {
			if inst.Name != "kyverno_image_verify_cache_requests" {
				continue
			}
			sum, ok := inst.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				op, _ := dp.Attributes.Value("operation")
				res, _ := dp.Attributes.Value("result")
				counts[op.AsString()+":"+res.AsString()] = dp.Value
			}
		}
	}

	assert.Equal(t, map[string]int64{
		"signature:miss":           2, // goodAttestors first call + badAttestors first call
		"signature:hit":            1,
		"signature:negative_hit":   1,
		"signature:error":          1, // GetNegative error must not emit miss
		"attestation:miss":         2,
		"attestation:hit":          1,
		"attestation:negative_hit": 1,
		"attestation:error":        1,
	}, counts)
}

type parallelCosignVerifier struct{}

func (v *parallelCosignVerifier) VerifyImageSignature(context.Context, *imagedataloader.ImageData, *v1beta1.Attestor) error {
	return nil
}

func (v *parallelCosignVerifier) VerifyAttestationSignature(context.Context, *imagedataloader.ImageData, *v1beta1.Attestation, *v1beta1.Attestor) error {
	return nil
}
