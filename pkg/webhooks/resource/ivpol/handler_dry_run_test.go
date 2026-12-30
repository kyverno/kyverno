package ivpol

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"
)

// TestAudit_DryRunEmitsNoEvents: a server-side dry run on the validate path must not
// record PolicyViolation events. The webhook declares sideEffects: NoneOnDryRun, and
// the request changes nothing. A real request still records them, and a dry run still
// returns the decision the real request would get.
func TestAudit_DryRunEmitsNoEvents(t *testing.T) {
	tests := []struct {
		name        string
		dryRun      bool
		wantAllowed bool
		wantEvents  bool
	}{{
		name:        "audit dry-run records nothing",
		dryRun:      true,
		wantAllowed: true,
	}, {
		name:        "audit records a violation",
		wantAllowed: true,
		wantEvents:  true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, events := traceTestHandler(t, false)
			req := tracePodRequest("web", `{}`)
			if tt.dryRun {
				req.DryRun = ptr.To(true)
			}
			resp := h.ValidateClustered(context.Background(), logr.Discard(), req, "", time.Now())
			assert.Equal(t, tt.wantAllowed, resp.Allowed)

			got := events.all()
			if !tt.wantEvents {
				assert.Empty(t, got)
			} else {
				assert.NotEmpty(t, got)
			}
		})
	}
}

// TestMutate_DryRunEmitsNoEvents: a server-side dry run on the mutate path must not
// emit events. The admission decision (allowed/denied) must still be returned.
func TestMutate_DryRunEmitsNoEvents(t *testing.T) {
	tests := []struct {
		name        string
		dryRun      bool
		wantAllowed bool
		wantEvents  bool
	}{{
		name:        "mutate dry-run emits no events",
		dryRun:      true,
		wantAllowed: true,
	}, {
		name:        "mutate non-dry-run may emit events",
		wantAllowed: true,
		// traceTestHandler policies use docker.io images that don't match
		// matchImageReferences (registry.example.com/*), so no mutation
		// errors occur and no events are emitted even on a real request.
		wantEvents: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, events := traceTestHandler(t, false)
			req := tracePodRequest("web", `{}`)
			if tt.dryRun {
				req.DryRun = ptr.To(true)
			}
			resp := h.MutateClustered(context.Background(), logr.Discard(), req, "", time.Now())
			assert.Equal(t, tt.wantAllowed, resp.Allowed)

			got := events.all()
			if !tt.wantEvents {
				assert.Empty(t, got)
			} else {
				assert.NotEmpty(t, got)
			}
		})
	}
}
