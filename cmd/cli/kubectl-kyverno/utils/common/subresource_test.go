package common

import (
	"strings"
	"testing"
)

func TestParseSubresourceName(t *testing.T) {
	tests := []struct {
		raw             string
		wantParent      string
		wantSubresource string
		wantErr         bool
	}{
		{raw: "deployments/scale", wantParent: "deployments", wantSubresource: "scale"},
		{raw: "pods/status", wantParent: "pods", wantSubresource: "status"},
		{raw: "scale", wantErr: true},
		{raw: "", wantErr: true},
		{raw: "/", wantErr: true},
		{raw: "deployments/", wantErr: true},
		{raw: "/scale", wantErr: true},
		{raw: "deployments/scale/extra", wantErr: true},
		{raw: "deployments//scale", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			parent, subresource, err := ParseSubresourceName(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got parent=%q subresource=%q", parent, subresource)
				}
				if !strings.Contains(err.Error(), "<parent>/<subresource>") {
					t.Errorf("error %q does not describe the expected format", err)
				}
				if parent != "" || subresource != "" {
					t.Errorf("expected empty parts on error, got parent=%q subresource=%q", parent, subresource)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if parent != tt.wantParent || subresource != tt.wantSubresource {
				t.Errorf("got (%q, %q), want (%q, %q)", parent, subresource, tt.wantParent, tt.wantSubresource)
			}
		})
	}
}
