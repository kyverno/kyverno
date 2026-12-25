package webhook

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestBuildRecorderKey_NamespacedMutatingPolicy(t *testing.T) {
	t.Parallel()
	key := BuildRecorderKey(NamespacedMutatingPolicyType, "my-policy", "my-namespace")
	assert.Equal(t, "NamespacedMutatingPolicy/my-policy+my-namespace", key)
}

func TestBuildRecorderKey_ParseRoundTrip(t *testing.T) {
	t.Parallel()
	key := BuildRecorderKey(NamespacedMutatingPolicyType, "my-policy", "my-namespace")
	polType, name, namespace := ParseRecorderKey(key)
	assert.Equal(t, NamespacedMutatingPolicyType, polType)
	assert.Equal(t, "my-policy", name)
	assert.Equal(t, "my-namespace", namespace)
}

// TestRecordDoesNotBlockOtherMethods verifies that Ready and Reset do not
// deadlock when Record is blocking on channel send. This is a regression test
// for a bug where Record held the mutex while doing a blocking channel send.
func TestRecordDoesNotBlockOtherMethods(t *testing.T) {
	notifyChan := make(chan string)
	recorder := NewStateRecorder(notifyChan).(*Recorder)

	// Start Record in goroutine - it will block on channel send
	go recorder.Record("test-key")

	// Give Record time to acquire lock and block on channel send
	time.Sleep(50 * time.Millisecond)

	// Ready should not deadlock even though Record is blocking on send
	done := make(chan struct{})
	go func() {
		recorder.Ready("test-key")
		close(done)
	}()

	select {
	case <-done:
		// Ready returned without deadlocking
	case <-time.After(1 * time.Second):
		t.Fatal("Ready deadlocked while Record was blocking on channel send")
	}

	// Drain channel to unblock Record
	<-recorder.NotifyChannel()

	// Verify data was recorded
	ready, ok := recorder.Ready("test-key")
	assert.True(t, ok, "key should exist in data map")
	assert.True(t, ready, "key should be marked as ready")
}
func TestRecordNotifiesOnlyOnStateChange(t *testing.T) {
	t.Parallel()

	notifyChan := make(chan string, 2)
	recorder := NewStateRecorder(notifyChan)

	recorder.Record("test-key")

	select {
	case key := <-notifyChan:
		assert.Equal(t, "test-key", key)
	case <-time.After(time.Second):
		t.Fatal("expected notification for first Record")
	}

	recorder.Record("test-key")

	select {
	case key := <-notifyChan:
		t.Fatalf("unexpected notification for unchanged state: %s", key)
	case <-time.After(100 * time.Millisecond):
		// Expected: no notification.
	}
}

func TestRecordNotifiesAfterReset(t *testing.T) {
	t.Parallel()

	notifyChan := make(chan string, 2)
	recorder := NewStateRecorder(notifyChan)

	recorder.Record("test-key")

	select {
	case <-notifyChan:
	case <-time.After(time.Second):
		t.Fatal("expected notification for first Record")
	}

	recorder.Reset()
	recorder.Record("test-key")

	select {
	case key := <-notifyChan:
		assert.Equal(t, "test-key", key)
	case <-time.After(time.Second):
		t.Fatal("expected notification after Reset")
	}
}

func TestUnrecordAndResetScope(t *testing.T) {
	t.Parallel()

	notifyChan := make(chan string, 4)
	recorder := NewStateRecorder(notifyChan)

	vpolA := BuildRecorderKey(ValidatingPolicyType, "pol-a", "")
	vpolB := BuildRecorderKey(ValidatingPolicyType, "pol-b", "")
	mpolA := BuildRecorderKey(MutatingPolicyType, "mpol-a", "")
	neverRecorded := BuildRecorderKey(MutatingPolicyType, "mpol-generated", "")

	// Unrecord on a never-recorded key must keep Ready returning (false, false) ("unknown").
	recorder.Unrecord(neverRecorded)
	readyNever, okNever := recorder.Ready(neverRecorded)
	assert.False(t, okNever)
	assert.False(t, readyNever)

	recorder.Record(vpolA)
	recorder.Record(vpolB)
	recorder.Record(mpolA)
	for range 3 {
		<-notifyChan
	}

	// Unrecord deletes a recorded key (ok=false, ready=false) and notifies on the transition out of ready.
	recorder.Unrecord(vpolA)
	ready, ok := recorder.Ready(vpolA)
	assert.False(t, ok)
	assert.False(t, ready)
	select {
	case got := <-notifyChan:
		assert.Equal(t, vpolA, got)
	case <-time.After(time.Second):
		t.Fatal("expected notification when Unrecord removes a ready key")
	}

	recorder.Record(vpolA)
	select {
	case got := <-notifyChan:
		assert.Equal(t, vpolA, got)
	case <-time.After(time.Second):
		t.Fatal("expected notification when re-recording after Unrecord")
	}

	// ResetScope deletes removed validating policies, notifies transitioned keys, and leaves active/other-scope keys intact.
	recorder.ResetScope(isValidatingWebhookPolicyType, vpolB)
	select {
	case got := <-notifyChan:
		assert.Equal(t, vpolA, got)
	case <-time.After(time.Second):
		t.Fatal("expected notification when ResetScope removes a ready key")
	}

	// Calling ResetScope again with the same active set does not re-notify deleted keys.
	recorder.ResetScope(isValidatingWebhookPolicyType, vpolB)
	select {
	case got := <-notifyChan:
		t.Fatalf("unexpected notification on idempotent ResetScope: %s", got)
	case <-time.After(50 * time.Millisecond):
	}

	readyA, okA := recorder.Ready(vpolA)
	assert.False(t, okA)
	assert.False(t, readyA)

	readyB, okB := recorder.Ready(vpolB)
	assert.True(t, okB)
	assert.True(t, readyB)

	readyM, okM := recorder.Ready(mpolA)
	assert.True(t, okM)
	assert.True(t, readyM)

	// Unrecord and ResetScope must not block when notifyChan is unbuffered and has no reader.
	unbuffered := make(chan string)
	nonBlockingRec := &Recorder{
		data: map[string]bool{
			vpolA: true,
			vpolB: true,
		},
		notifyChan: unbuffered,
	}
	done := make(chan struct{})
	go func() {
		nonBlockingRec.Unrecord(vpolA)
		nonBlockingRec.ResetScope(isValidatingWebhookPolicyType)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Unrecord or ResetScope blocked on unbuffered notifyChan without a reader")
	}
	// Overflowed transitions are retained losslessly in DrainPending().
	overflowed := nonBlockingRec.DrainPending()
	assert.ElementsMatch(t, []string{vpolA, vpolB}, overflowed)
	assert.Empty(t, nonBlockingRec.DrainPending())
}
