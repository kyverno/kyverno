package imageverify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/common/types"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type blockingCosignVerifier struct {
	calls          atomic.Int32
	started        chan struct{}
	release        chan struct{}
	once           sync.Once
	err            error
	attStarted     chan struct{}
	attRelease     chan struct{}
	attOnce        sync.Once
	attCalls       atomic.Int32
	intotoPayload  []byte
	waitFlightDone chan error
}

func (v *blockingCosignVerifier) VerifyImageSignature(ctx context.Context, _ *imagedataloader.ImageData, _ *v1beta1.Attestor) error {
	v.calls.Add(1)
	if v.started != nil {
		v.once.Do(func() { close(v.started) })
	}
	if v.waitFlightDone != nil {
		<-ctx.Done()
		v.waitFlightDone <- ctx.Err()
		return ctx.Err()
	}
	if v.release != nil {
		<-v.release
	}
	return v.err
}

func (v *blockingCosignVerifier) VerifyAttestationSignature(_ context.Context, img *imagedataloader.ImageData, att *v1beta1.Attestation, _ *v1beta1.Attestor) error {
	v.attCalls.Add(1)
	if v.attStarted != nil {
		v.attOnce.Do(func() { close(v.attStarted) })
	}
	if v.attRelease != nil {
		<-v.attRelease
	}
	if att != nil && att.InToto != nil && len(v.intotoPayload) > 0 {
		img.AddVerifiedIntotoPayloads(att.InToto.Type, v.intotoPayload)
		return nil
	}
	return errors.New("not implemented")
}

type blockingNotaryVerifier struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (v *blockingNotaryVerifier) VerifyImageSignature(context.Context, *imagedataloader.ImageData, string, string) error {
	return errors.New("not implemented")
}

func (v *blockingNotaryVerifier) VerifyAttestationSignature(_ context.Context, img *imagedataloader.ImageData, referrerType, _, _ string) ([]gcrv1.Descriptor, error) {
	v.calls.Add(1)
	if v.started != nil {
		v.once.Do(func() { close(v.started) })
	}
	if v.release != nil {
		<-v.release
	}
	referrers, err := img.FetchReferrers(referrerType)
	if err != nil {
		return nil, err
	}
	for _, r := range referrers {
		if data, _, err := img.FetchReferrerData(r); err == nil && string(data) == `{"signed":true}` {
			img.AddVerifiedReferrer(r)
			return []gcrv1.Descriptor{r}, nil
		}
	}
	return nil, errors.New("no signed referrer")
}

func newTestOCIImage(t *testing.T) string {
	t.Helper()
	reg := registry.New(registry.WithReferrersSupport(true))
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)

	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/app")
	require.NoError(t, err)
	img, err := random.Image(64, 1)
	require.NoError(t, err)
	require.NoError(t, remote.Write(repo.Tag("v1"), img))
	d, err := img.Digest()
	require.NoError(t, err)
	return repo.Digest(d.String()).Name()
}

func newTestReferrerOCIImage(t *testing.T) string {
	t.Helper()
	reg := registry.New(registry.WithReferrersSupport(true))
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)

	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/app")
	require.NoError(t, err)
	subject, err := random.Image(64, 1)
	require.NoError(t, err)
	require.NoError(t, remote.Write(repo.Tag("v1"), subject))
	desc, err := partial.Descriptor(subject)
	require.NoError(t, err)

	layer := static.NewLayer([]byte(`{"signed":true}`), ggcrtypes.MediaType("application/json"))
	att, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	att = mutate.ConfigMediaType(mutate.MediaType(att, ggcrtypes.OCIManifestSchema1), sbomType)
	att = mutate.Subject(att, *desc).(gcrv1.Image)
	d, err := att.Digest()
	require.NoError(t, err)
	require.NoError(t, remote.Write(repo.Digest(d.String()), att))
	return repo.Digest(desc.Digest.String()).Name()
}

func newCosignTestPolicy(namespace string, creds *v1beta1.Credentials) *v1beta1.ImageValidatingPolicy {
	return &v1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ivpol",
			Namespace: namespace,
		},
		Spec: v1beta1.ImageValidatingPolicySpec{
			Credentials: creds,
			Attestors: []v1beta1.Attestor{
				{
					Name: "cosign",
					Cosign: &v1beta1.Cosign{
						Key: &v1beta1.Key{Data: "-----BEGIN PUBLIC KEY-----\ntest\n-----END PUBLIC KEY-----"},
					},
				},
			},
			Attestations: []v1beta1.Attestation{
				{
					Name: "sbom",
					Referrer: &v1beta1.Referrer{
						Type: sbomType,
					},
				},
			},
		},
	}
}

func setupCosignFlightHarness(t *testing.T, verifyErr error) (string, imagedataloader.ImageContext, *v1beta1.ImageValidatingPolicy, *IvFuncs, *blockingCosignVerifier) {
	t.Helper()
	imageRef := newTestOCIImage(t)
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)

	pol := newCosignTestPolicy("", nil)
	base := mustNewIvFuncs(t, logr.Discard(), pol, nil, types.DefaultTypeAdapter, nil)
	base.flights = &flightGroup{}
	verifier := &blockingCosignVerifier{
		started: make(chan struct{}),
		release: make(chan struct{}),
		err:     verifyErr,
	}
	base.cosignVerifier = verifier
	return imageRef, imgCtx, pol, base, verifier
}

func waitForWaiters(t *testing.T, fg *flightGroup, minWaiters int) {
	t.Helper()
	require.Eventually(t, func() bool {
		fg.mu.Lock()
		defer fg.mu.Unlock()
		total := 0
		for _, entry := range fg.active {
			total += entry.waiters
		}
		return total >= minWaiters
	}, 5*time.Second, time.Millisecond, "timed out waiting for %d registered waiters", minWaiters)
}

func runConcurrentFlightCalls(t *testing.T, fg *flightGroup, workers int, started <-chan struct{}, release chan struct{}, call func(idx int)) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(workers)
	go func() {
		defer wg.Done()
		call(0)
	}()
	<-started
	for i := 1; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			call(i)
		}()
	}
	waitForWaiters(t, fg, workers)
	close(release)
	wg.Wait()
}

func TestSingleflight_VerifyImageSignatures_CoalescesConcurrentRequests(t *testing.T) {
	tests := []struct {
		name      string
		workers   int
		verifyErr error
		wantCount int64
		wantVer   bool
		wantDiag  string
	}{
		{
			name:      "success coalesces and records verified",
			workers:   16,
			wantCount: 1,
			wantVer:   true,
		},
		{
			name:      "failure coalesces and replays diagnostics",
			workers:   5,
			verifyErr: errors.New("signature mismatch"),
			wantCount: 0,
			wantVer:   false,
			wantDiag:  "signature mismatch",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			imageRef, imgCtx, pol, base, verifier := setupCosignFlightHarness(t, tc.verifyErr)
			runtimes := make([]Runtime, tc.workers)
			results := make([]*ImageVerificationResults, tc.workers)
			counts := make([]int64, tc.workers)
			countOKs := make([]bool, tc.workers)

			runConcurrentFlightCalls(t, base.flights, tc.workers, verifier.started, verifier.release, func(idx int) {
				results[idx] = NewImageVerificationResults()
				runtimes[idx] = NewRuntimeForPolicy(context.Background(), base, imgCtx, nil, results[idx])
				out := runtimes[idx].functions.verify_image_signature_string_stringarray(types.String(imageRef), base.NativeToValue(pol.Spec.Attestors))
				counts[idx], countOKs[idx] = out.Value().(int64)
			})

			assert.Equal(t, int32(1), verifier.calls.Load(), "expected concurrent verifications to coalesce into 1 call")
			for i := 0; i < tc.workers; i++ {
				require.True(t, countOKs[i], "worker %d did not return int64", i)
				assert.Equal(t, tc.wantCount, counts[i])
				verified, attempted := results[i].Status(imageRef)
				assert.True(t, attempted)
				assert.Equal(t, tc.wantVer, verified)
				if tc.wantDiag != "" {
					assert.Contains(t, runtimes[i].VerificationDiagnostics(), tc.wantDiag)
				}
			}
		})
	}
}

func TestSingleflight_VerifyImageSignatures_LeaderCancellationDoesNotAbortPeers(t *testing.T) {
	imageRef, imgCtx, pol, base, verifier := setupCosignFlightHarness(t, nil)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		rt := NewRuntimeForPolicy(leaderCtx, base, imgCtx, nil, NewImageVerificationResults())
		out := rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), base.NativeToValue(pol.Spec.Attestors))
		if errVal, ok := out.(*types.Err); ok {
			leaderDone <- errVal.Unwrap()
			return
		}
		leaderDone <- nil
	}()

	<-verifier.started

	peerRes := NewImageVerificationResults()
	peerDone := make(chan int64, 1)
	go func() {
		rt := NewRuntimeForPolicy(context.Background(), base, imgCtx, nil, peerRes)
		out := rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), base.NativeToValue(pol.Spec.Attestors))
		peerDone <- out.Value().(int64)
	}()

	waitForWaiters(t, base.flights, 2)
	cancelLeader()
	require.ErrorContains(t, <-leaderDone, context.Canceled.Error())

	close(verifier.release)
	assert.Equal(t, int64(1), <-peerDone)
	verified, attempted := peerRes.Status(imageRef)
	assert.True(t, attempted)
	assert.True(t, verified)
	assert.Equal(t, int32(1), verifier.calls.Load())
}

func TestSingleflight_VerifyImageSignatures_AllWaitersCancelAbortsFlight(t *testing.T) {
	imageRef, imgCtx, pol, base, verifier := setupCosignFlightHarness(t, nil)
	verifier.waitFlightDone = make(chan error, 1)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		rt := NewRuntimeForPolicy(ctx, base, imgCtx, nil, NewImageVerificationResults())
		out := rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), base.NativeToValue(pol.Spec.Attestors))
		if errVal, ok := out.(*types.Err); ok {
			done <- errVal.Unwrap()
			return
		}
		done <- nil
	}()

	<-verifier.started
	cancel()
	require.ErrorContains(t, <-done, context.Canceled.Error())
	require.ErrorIs(t, <-verifier.waitFlightDone, context.Canceled)

	// Next call on the same key must start a fresh flight and succeed.
	verifier.waitFlightDone = nil
	close(verifier.release)
	res := NewImageVerificationResults()
	rt := NewRuntimeForPolicy(context.Background(), base, imgCtx, nil, res)
	out := rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), base.NativeToValue(pol.Spec.Attestors))
	assert.Equal(t, int64(1), out.Value())
	assert.Equal(t, int32(2), verifier.calls.Load())
}

func TestSingleflight_VerifyImageSignatures_IsolatesCredentialScope(t *testing.T) {
	tests := []struct {
		name   string
		nsA    string
		nsB    string
		credsA *v1beta1.Credentials
		credsB *v1beta1.Credentials
	}{
		{
			name:   "same credentials, different namespaces",
			nsA:    "ns-a",
			nsB:    "ns-b",
			credsA: &v1beta1.Credentials{AllowInsecureRegistry: false},
			credsB: &v1beta1.Credentials{AllowInsecureRegistry: false},
		},
		{
			name:   "same namespace, different credentials",
			nsA:    "ns-a",
			nsB:    "ns-a",
			credsA: &v1beta1.Credentials{AllowInsecureRegistry: false},
			credsB: &v1beta1.Credentials{AllowInsecureRegistry: true},
		},
		{
			name:   "nil credentials, different namespaces",
			nsA:    "ns-a",
			nsB:    "ns-b",
			credsA: nil,
			credsB: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			imageRef := newTestOCIImage(t)
			imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
			require.NoError(t, err)

			sharedFlights := &flightGroup{}
			polA := newCosignTestPolicy(tc.nsA, tc.credsA)
			polB := newCosignTestPolicy(tc.nsB, tc.credsB)

			baseA := mustNewIvFuncs(t, logr.Discard(), polA, nil, types.DefaultTypeAdapter, nil)
			baseB := mustNewIvFuncs(t, logr.Discard(), polB, nil, types.DefaultTypeAdapter, nil)
			baseA.flights = sharedFlights
			baseB.flights = sharedFlights

			verifier := &blockingCosignVerifier{
				started: make(chan struct{}),
				release: make(chan struct{}),
			}
			baseA.cosignVerifier = verifier
			baseB.cosignVerifier = verifier

			runConcurrentFlightCalls(t, sharedFlights, 2, verifier.started, verifier.release, func(idx int) {
				if idx == 0 {
					rt := NewRuntimeForPolicy(context.Background(), baseA, imgCtx, nil, NewImageVerificationResults())
					rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), baseA.NativeToValue(polA.Spec.Attestors))
					return
				}
				rt := NewRuntimeForPolicy(context.Background(), baseB, imgCtx, nil, NewImageVerificationResults())
				rt.functions.verify_image_signature_string_stringarray(types.String(imageRef), baseB.NativeToValue(polB.Spec.Attestors))
			})

			assert.Equal(t, int32(2), verifier.calls.Load(), "different credential scopes must not coalesce")
		})
	}
}

func TestSingleflight_VerifyAttestationSignatures_CoalescesAndRestoresPayload(t *testing.T) {
	tests := []struct {
		name        string
		useNotary   bool
		attestation v1beta1.Attestation
		wantKey     string
		wantVal     any
	}{
		{
			name:        "notary referrer attestation",
			useNotary:   true,
			attestation: v1beta1.Attestation{Name: "sbom", Referrer: &v1beta1.Referrer{Type: sbomType}},
			wantKey:     "signed",
			wantVal:     true,
		},
		{
			name:        "cosign intoto attestation",
			useNotary:   false,
			attestation: v1beta1.Attestation{Name: "slsa", InToto: &v1beta1.InToto{Type: "https://slsa.dev/provenance/v1"}},
			wantKey:     "predicate",
			wantVal:     "slsa",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var imageRef string
			var pol *v1beta1.ImageValidatingPolicy
			if tc.useNotary {
				imageRef = newTestReferrerOCIImage(t)
				pol = &v1beta1.ImageValidatingPolicy{
					Spec: v1beta1.ImageValidatingPolicySpec{
						Attestors: []v1beta1.Attestor{{
							Name:   "notary",
							Notary: &v1beta1.Notary{Certs: &v1beta1.StringOrExpression{Value: cert}},
						}},
						Attestations: []v1beta1.Attestation{tc.attestation},
					},
				}
			} else {
				imageRef = newTestOCIImage(t)
				pol = newCosignTestPolicy("", nil)
				pol.Spec.Attestations = []v1beta1.Attestation{tc.attestation}
			}

			base := mustNewIvFuncs(t, logr.Discard(), pol, nil, types.DefaultTypeAdapter, nil)
			base.flights = &flightGroup{}

			var started <-chan struct{}
			var release chan struct{}
			var calls func() int32
			if tc.useNotary {
				nv := &blockingNotaryVerifier{started: make(chan struct{}), release: make(chan struct{})}
				base.notaryVerifier = nv
				started, release = nv.started, nv.release
				calls = nv.calls.Load
			} else {
				cv := &blockingCosignVerifier{
					attStarted:    make(chan struct{}),
					attRelease:    make(chan struct{}),
					intotoPayload: []byte(`{"predicate":"slsa"}`),
				}
				base.cosignVerifier = cv
				started, release = cv.attStarted, cv.attRelease
				calls = cv.attCalls.Load
			}

			const workers = 4
			workerImgCtxs := make([]imagedataloader.ImageContext, workers)
			for i := range workerImgCtxs {
				var imgErr error
				workerImgCtxs[i], imgErr = imagedataloader.NewImageContext(nil, nil, nil)
				require.NoError(t, imgErr)
			}
			runtimes := make([]Runtime, workers)
			results := make([]*ImageVerificationResults, workers)
			counts := make([]int64, workers)
			countOKs := make([]bool, workers)

			runConcurrentFlightCalls(t, base.flights, workers, started, release, func(idx int) {
				results[idx] = NewImageVerificationResults()
				runtimes[idx] = NewRuntimeForPolicy(context.Background(), base, workerImgCtxs[idx], nil, results[idx])
				out := runtimes[idx].functions.verify_image_attestations_string_string_stringarray(
					types.String(imageRef),
					types.String(tc.attestation.Name),
					base.NativeToValue(pol.Spec.Attestors),
				)
				counts[idx], countOKs[idx] = out.Value().(int64)
			})

			assert.Equal(t, int32(1), calls())
			for i := 0; i < workers; i++ {
				require.True(t, countOKs[i], "worker %d did not return int64", i)
				assert.Equal(t, int64(1), counts[i])
				verified, attempted := results[i].Status(imageRef)
				assert.True(t, attempted)
				assert.True(t, verified)
				payload := runtimes[i].functions.payload_string_string(types.String(imageRef), types.String(tc.attestation.Name))
				_, isErr := payload.(*types.Err)
				require.False(t, isErr, "expected extractPayload to succeed for coalesced caller %d, got %v", i, payload)
				m, ok := payload.Value().(map[string]any)
				require.True(t, ok, "expected map payload for caller %d, got %T", i, payload.Value())
				assert.Equal(t, tc.wantVal, m[tc.wantKey])
			}
		})
	}
}

func TestSingleflight_GetImageData_CoalescesConcurrentRequests(t *testing.T) {
	reg := registry.New(registry.WithReferrersSupport(true))
	var manifestGets atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var gateActive atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gateActive.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
			manifestGets.Add(1)
			startOnce.Do(func() { close(started) })
			<-release
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/app")
	require.NoError(t, err)
	img, err := random.Image(64, 1)
	require.NoError(t, err)
	require.NoError(t, remote.Write(repo.Tag("v1"), img))
	d, err := img.Digest()
	require.NoError(t, err)
	imageRef := repo.Digest(d.String()).Name()

	gateActive.Store(true)

	pol := newCosignTestPolicy("", nil)
	base := mustNewIvFuncs(t, logr.Discard(), pol, nil, types.DefaultTypeAdapter, nil)
	base.flights = &flightGroup{}

	const workers = 8
	workerImgCtxs := make([]imagedataloader.ImageContext, workers)
	for i := range workerImgCtxs {
		workerImgCtxs[i], err = imagedataloader.NewImageContext(nil, nil, nil)
		require.NoError(t, err)
	}
	errs := make([]error, workers)
	vals := make([]any, workers)

	runConcurrentFlightCalls(t, base.flights, workers, started, release, func(idx int) {
		rt := NewRuntimeForPolicy(context.Background(), base, workerImgCtxs[idx], nil, NewImageVerificationResults())
		out := rt.functions.get_image_data_string(types.String(imageRef))
		if errVal, ok := out.(*types.Err); ok {
			errs[idx] = errVal.Unwrap()
			return
		}
		vals[idx] = out.Value()
	})

	assert.Equal(t, int32(1), manifestGets.Load(), "expected concurrent getImageData calls to coalesce into 1 registry manifest fetch")
	for i := 0; i < workers; i++ {
		assert.NoError(t, errs[i])
		m, ok := vals[i].(map[string]any)
		require.True(t, ok, "expected map image data for caller %d, got %T", i, vals[i])
		assert.NotEmpty(t, m["digest"])
	}
}

func TestSingleflight_JoiningCallerGetsNonNilContext(t *testing.T) {
	fg := &flightGroup{
		active: map[string]*flightEntry{
			"orphan-key": {
				waiters: 1,
				ctx:     context.Background(),
				cancel:  func() {},
			},
		},
	}
	got, _, err := doSingleflight(context.Background(), fg, "orphan-key", func(ctx context.Context) (bool, error) {
		return ctx != nil, nil
	})
	require.NoError(t, err)
	assert.True(t, got)
}

func TestSingleflight_RecoversPanicAsError(t *testing.T) {
	fg := &flightGroup{}
	_, _, err := doSingleflight(context.Background(), fg, "panic-key", func(context.Context) (int, error) {
		panic("boom")
	})
	require.ErrorContains(t, err, "singleflight function panicked: boom")
}

func TestSingleflight_FlightKeyInvariants(t *testing.T) {
	imgCtx, err := imagedataloader.NewImageContext(nil, nil, nil)
	require.NoError(t, err)
	digestImg := "ghcr.io/example/app@sha256:b31bfb4d0213f254d361e0079deaaebefa4f82ba7aa76ef82e90b4935ad5b105"
	attA := v1beta1.Attestor{Name: "a", Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "key-a"}}}
	attB := v1beta1.Attestor{Name: "b", Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "key-b"}}}
	attA2 := v1beta1.Attestor{Name: "other-name", Cosign: &v1beta1.Cosign{Key: &v1beta1.Key{Data: "key-a"}}}
	attest := v1beta1.Attestation{Name: "sbom", Referrer: &v1beta1.Referrer{Type: sbomType}}

	// Mutable tags must not produce a shared flight key.
	assert.Empty(t, signatureFlightKey("ghcr.io/example/app:latest", []v1beta1.Attestor{attA}, nil, nil, imgCtx))
	// Different attestor names must produce distinct keys.
	assert.NotEqual(t,
		signatureFlightKey(digestImg, []v1beta1.Attestor{attA}, nil, nil, imgCtx),
		signatureFlightKey(digestImg, []v1beta1.Attestor{attA2}, nil, nil, imgCtx),
	)
	// Attestation flights must preserve attestor ordering.
	assert.NotEqual(t,
		attestationFlightKey(digestImg, []v1beta1.Attestor{attA, attB}, attest, nil, nil, imgCtx),
		attestationFlightKey(digestImg, []v1beta1.Attestor{attB, attA}, attest, nil, nil, imgCtx),
	)
	// getImageData must require exact image string match so tag+digest vs digest-only
	// preserve the caller's own metadata.image string.
	tagDigestImg := "ghcr.io/example/app:v1@sha256:b31bfb4d0213f254d361e0079deaaebefa4f82ba7aa76ef82e90b4935ad5b105"
	assert.NotEqual(t,
		imageDataFlightKey(digestImg, nil, nil, imgCtx),
		imageDataFlightKey(tagDigestImg, nil, nil, imgCtx),
	)
	assert.Empty(t, imageDataFlightKey("ghcr.io/example/app:latest", nil, nil, imgCtx))
}
