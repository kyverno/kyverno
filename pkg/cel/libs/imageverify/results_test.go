package imageverify

import (
	"sync"
	"testing"

	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestImageVerificationResults_StatusDistinguishesNeverCheckedFromFailed(t *testing.T) {
	t.Parallel()
	l := NewImageVerificationResults()

	// never recorded
	verified, attempted := l.Status("ghcr.io/kyverno/unseen:latest")
	assert.False(t, verified)
	assert.False(t, attempted, "an image no expression checked must not look like a failed check")

	l.Record("ghcr.io/kyverno/failed:latest", false)
	verified, attempted = l.Status("ghcr.io/kyverno/failed:latest")
	assert.False(t, verified)
	assert.True(t, attempted, "a failed check must be distinguishable from no check at all")

	l.Record("ghcr.io/kyverno/ok:latest", true)
	verified, attempted = l.Status("ghcr.io/kyverno/ok:latest")
	assert.True(t, verified)
	assert.True(t, attempted)
}

// A policy's expressions all share one set of results, so an image verified by one
// expression must stay verified when a later expression checks it against a
// different attestor and fails. Without this the verdict would depend on the
// order the expressions happen to be written in.
func TestImageVerificationResults_RecordIsMonotonic(t *testing.T) {
	t.Parallel()
	const image = "ghcr.io/kyverno/test-verify-image:signed"

	t.Run("success then failure", func(t *testing.T) {
		t.Parallel()
		l := NewImageVerificationResults()
		l.Record(image, true)
		l.Record(image, false)
		verified, _ := l.Status(image)
		assert.True(t, verified, "a later failed check must not clear an earlier genuine verification")
	})

	t.Run("failure then success", func(t *testing.T) {
		t.Parallel()
		l := NewImageVerificationResults()
		l.Record(image, false)
		l.Record(image, true)
		verified, _ := l.Status(image)
		assert.True(t, verified)
	})
}

// The results are shared by every policy in an admission request, so they must be
// safe to write from more than one goroutine even though policies are evaluated
// sequentially today.
func TestImageVerificationResults_ConcurrentRecordAndStatus(t *testing.T) {
	t.Parallel()
	const image = "ghcr.io/kyverno/test-verify-image:signed"
	l := NewImageVerificationResults()

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			l.Record(image, i%2 == 0)
		}()
		go func() {
			defer wg.Done()
			l.Status(image)
		}()
	}
	wg.Wait()

	verified, attempted := l.Status(image)
	assert.True(t, verified)
	assert.True(t, attempted)
}

// The results are optional at the API boundary, so every method has to tolerate a
// nil receiver rather than panicking inside a CEL function.
func TestImageVerificationResults_NilReceiverIsSafe(t *testing.T) {
	t.Parallel()
	var l *ImageVerificationResults
	assert.NotPanics(t, func() {
		l.Record("ghcr.io/kyverno/test-verify-image:signed", true)
		l.Merge(NewImageVerificationResults())
		verified, attempted := l.Status("ghcr.io/kyverno/test-verify-image:signed")
		assert.False(t, verified)
		assert.False(t, attempted)
	})
}

func TestImageVerificationResults_Merge(t *testing.T) {
	t.Parallel()
	const imgOK = "ghcr.io/kyverno/ok:latest"
	const imgFail = "ghcr.io/kyverno/fail:latest"

	dst := NewImageVerificationResults()
	dst.Record(imgOK, false)

	src := NewImageVerificationResults()
	src.Record(imgOK, true)
	src.Record(imgFail, false)

	dst.Merge(nil)
	dst.Merge(dst)
	dst.Merge(src)

	verified, attempted := dst.Status(imgOK)
	assert.True(t, verified)
	assert.True(t, attempted)

	verified, attempted = dst.Status(imgFail)
	assert.False(t, verified)
	assert.True(t, attempted)
}

func TestVisibleVerifications_Scoping(t *testing.T) {
	t.Parallel()
	const (
		clusterDenyImg  = "ghcr.io/kyverno/cluster-deny:v1"
		clusterAuditImg = "ghcr.io/kyverno/cluster-audit:v1"
		nsADenyImg      = "ghcr.io/kyverno/ns-a-deny:v1"
		nsAAuditImg     = "ghcr.io/kyverno/ns-a-audit:v1"
		ownFailedImg    = "ghcr.io/kyverno/own-failed:v1"
	)

	makeResults := func(img string, ok bool) *ImageVerificationResults {
		r := NewImageVerificationResults()
		r.Record(img, ok)
		return r
	}

	contributions := []VerificationContribution{
		{Namespace: "", Enforcing: true, Results: makeResults(clusterDenyImg, true)},
		{Namespace: "", Enforcing: false, Results: makeResults(clusterAuditImg, true)},
		{Namespace: "tenant-a", Enforcing: true, Results: makeResults(nsADenyImg, true)},
		{Namespace: "tenant-a", Enforcing: false, Results: makeResults(nsAAuditImg, true)},
	}

	t.Run("cluster enforcing only sees cluster enforcing", func(t *testing.T) {
		t.Parallel()
		got := VisibleVerifications(makeResults(ownFailedImg, false), contributions, "", true)
		assert.True(t, func() bool { v, _ := got.Status(clusterDenyImg); return v }())
		assert.False(t, func() bool { _, a := got.Status(clusterAuditImg); return a }())
		assert.False(t, func() bool { _, a := got.Status(nsADenyImg); return a }())
		assert.False(t, func() bool { _, a := got.Status(nsAAuditImg); return a }())
		v, a := got.Status(ownFailedImg)
		assert.False(t, v)
		assert.True(t, a)
	})

	t.Run("cluster non-enforcing sees cluster enforcing and non-enforcing, not namespaced", func(t *testing.T) {
		t.Parallel()
		got := VisibleVerifications(nil, contributions, "", false)
		assert.True(t, func() bool { v, _ := got.Status(clusterDenyImg); return v }())
		assert.True(t, func() bool { v, _ := got.Status(clusterAuditImg); return v }())
		assert.False(t, func() bool { _, a := got.Status(nsADenyImg); return a }())
		assert.False(t, func() bool { _, a := got.Status(nsAAuditImg); return a }())
	})

	t.Run("namespaced enforcing sees cluster enforcing and same-namespace enforcing", func(t *testing.T) {
		t.Parallel()
		got := VisibleVerifications(nil, contributions, "tenant-a", true)
		assert.True(t, func() bool { v, _ := got.Status(clusterDenyImg); return v }())
		assert.True(t, func() bool { v, _ := got.Status(nsADenyImg); return v }())
		assert.False(t, func() bool { _, a := got.Status(clusterAuditImg); return a }())
		assert.False(t, func() bool { _, a := got.Status(nsAAuditImg); return a }())
	})

	t.Run("other namespace enforcing only sees cluster enforcing", func(t *testing.T) {
		t.Parallel()
		got := VisibleVerifications(nil, contributions, "tenant-b", true)
		assert.True(t, func() bool { v, _ := got.Status(clusterDenyImg); return v }())
		assert.False(t, func() bool { _, a := got.Status(nsADenyImg); return a }())
	})

	t.Run("namespaced non-enforcing sees cluster and same-namespace contributions", func(t *testing.T) {
		t.Parallel()
		got := VisibleVerifications(nil, contributions, "tenant-a", false)
		assert.True(t, func() bool { v, _ := got.Status(clusterDenyImg); return v }())
		assert.True(t, func() bool { v, _ := got.Status(clusterAuditImg); return v }())
		assert.True(t, func() bool { v, _ := got.Status(nsADenyImg); return v }())
		assert.True(t, func() bool { v, _ := got.Status(nsAAuditImg); return v }())
	})
}

func TestIsEnforcingPolicy(t *testing.T) {
	t.Parallel()
	auditPol := &v1beta1.ImageValidatingPolicy{
		Spec: v1beta1.ImageValidatingPolicySpec{
			ValidationAction: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit},
		},
	}
	defaultPol := &v1beta1.ImageValidatingPolicy{}

	assert.True(t, IsEnforcingPolicy(sets.New(admissionregistrationv1.Deny), auditPol))
	assert.True(t, IsEnforcingPolicy(sets.New(admissionregistrationv1.Audit, admissionregistrationv1.Deny), auditPol))
	assert.False(t, IsEnforcingPolicy(sets.New(admissionregistrationv1.Audit), defaultPol))
	assert.False(t, IsEnforcingPolicy(sets.New(admissionregistrationv1.Warn), defaultPol))
	assert.True(t, IsEnforcingPolicy(nil, defaultPol))
	assert.False(t, IsEnforcingPolicy(nil, auditPol))
	assert.False(t, IsEnforcingPolicy(nil, nil))
}
