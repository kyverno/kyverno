package cosign

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePayload struct {
	data []byte
	err  error
}

func (f fakePayload) Payload() ([]byte, error) { return f.data, f.err }

func envelope(t *testing.T, statement string) fakePayload {
	t.Helper()
	b, err := json.Marshal(map[string]string{
		"payloadType": "application/vnd.in-toto+json",
		"payload":     base64.StdEncoding.EncodeToString([]byte(statement)),
	})
	require.NoError(t, err)
	return fakePayload{data: b}
}

const slsaStatement = `{
  "_type": "https://in-toto.io/Statement/v0.1",
  "predicateType": "https://slsa.dev/provenance/v0.2",
  "subject": [{"name": "img", "digest": {"sha256": "abc"}}],
  "predicate": {"builder": {"id": "https://example.com/builder"}, "buildType": "test"}
}`

func TestAttestationToPayloadJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		predicateType string
		input         payloadProvider
		wantType      string
		wantPayload   bool
		wantErr       bool
	}{
		{name: "missing predicate type", input: envelope(t, slsaStatement), wantErr: true},
		{name: "short name match", predicateType: "slsaprovenance", input: envelope(t, slsaStatement), wantType: "https://slsa.dev/provenance/v0.2", wantPayload: true},
		{name: "uri match", predicateType: "https://slsa.dev/provenance/v0.2", input: envelope(t, slsaStatement), wantType: "https://slsa.dev/provenance/v0.2", wantPayload: true},
		{name: "no match", predicateType: "spdx", input: envelope(t, slsaStatement), wantType: "https://slsa.dev/provenance/v0.2"},
		{name: "payload error", predicateType: "spdx", input: fakePayload{err: errors.New("boom")}, wantErr: true},
		{name: "invalid json", predicateType: "spdx", input: fakePayload{data: []byte("{")}, wantErr: true},
		{name: "missing payload field", predicateType: "spdx", input: fakePayload{data: []byte(`{}`)}, wantErr: true},
		{name: "non-string payload", predicateType: "spdx", input: fakePayload{data: []byte(`{"payload": 1}`)}, wantErr: true},
		{name: "invalid base64", predicateType: "spdx", input: fakePayload{data: []byte(`{"payload": "%%%"}`)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			payload, gotType, err := attestationToPayloadJSON(tt.predicateType, tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantType, gotType)
			if !tt.wantPayload {
				assert.Empty(t, payload)
				return
			}
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(payload, &decoded))
			assert.Equal(t, "https://slsa.dev/provenance/v0.2", decoded["predicateType"])
			assert.NotNil(t, decoded["predicate"])
		})
	}
}
