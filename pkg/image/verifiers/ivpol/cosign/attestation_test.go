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

func TestAttestationToPayloadJSONPredicateTypes(t *testing.T) {
	t.Parallel()
	statementFor := func(predicateType, predicate string) string {
		return `{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"` + predicateType +
			`","subject":[{"name":"img","digest":{"sha256":"abc"}}],"predicate":` + predicate + `}`
	}
	tests := []struct {
		shortName string
		uri       string
		predicate string
		// field that must survive the typed decode/encode round trip
		key string
	}{
		{shortName: "custom", uri: "https://cosign.sigstore.dev/attestation/v1", predicate: `{"data":"x","timestamp":"t"}`, key: "data"},
		{shortName: "slsaprovenance", uri: "https://slsa.dev/provenance/v0.2", predicate: `{"buildType":"b","builder":{"id":"i"}}`, key: "buildType"},
		{shortName: "slsaprovenance02", uri: "https://slsa.dev/provenance/v0.2", predicate: `{"buildType":"b","builder":{"id":"i"}}`, key: "buildType"},
		{shortName: "slsaprovenance1", uri: "https://slsa.dev/provenance/v1", predicate: `{"buildDefinition":{"buildType":"b"}}`, key: "buildDefinition"},
		{shortName: "spdx", uri: "https://spdx.dev/Document", predicate: `{"spdxVersion":"SPDX-2.3"}`, key: "spdxVersion"},
		{shortName: "spdxjson", uri: "https://spdx.dev/Document", predicate: `{"spdxVersion":"SPDX-2.3"}`, key: "spdxVersion"},
		{shortName: "cyclonedx", uri: "https://cyclonedx.org/bom", predicate: `{"bomFormat":"CycloneDX"}`, key: "bomFormat"},
		{shortName: "link", uri: "https://in-toto.io/Link/v1", predicate: `{"name":"step","command":["make"]}`, key: "name"},
		{shortName: "vuln", uri: "https://cosign.sigstore.dev/attestation/vuln/v1", predicate: `{"invocation":{"uri":"u"},"scanner":{"uri":"s"}}`, key: "scanner"},
		{shortName: "openvex", uri: "https://openvex.dev/ns", predicate: `{"@id":"vex-1"}`, key: "@id"},
	}
	for _, tt := range tests {
		t.Run(tt.shortName, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.uri, predicateTypeMap[tt.shortName])
			payload, gotType, err := attestationToPayloadJSON(tt.shortName, envelope(t, statementFor(tt.uri, tt.predicate)))
			require.NoError(t, err)
			assert.Equal(t, tt.uri, gotType)
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(payload, &decoded))
			assert.Equal(t, tt.uri, decoded["predicateType"])
			predicate, ok := decoded["predicate"].(map[string]any)
			require.True(t, ok, "predicate missing from payload: %s", payload)
			assert.Contains(t, predicate, tt.key)
		})
	}
	assert.Len(t, predicateTypeMap, len(tests), "every predicate short name must have a test case")
}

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
		{
			name:          "typed decode rejects invalid link predicate",
			predicateType: "link",
			input: envelope(t, `{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://in-toto.io/Link/v1",`+
				`"subject":[{"name":"img","digest":{"sha256":"abc"}}],"predicate":{"name":"step","command":1}}`),
			wantErr: true,
		},
	}
	t.Run("invalid json keeps decoder error", func(t *testing.T) {
		t.Parallel()
		_, _, err := attestationToPayloadJSON("spdx", fakePayload{data: []byte("{")})
		var syntaxErr *json.SyntaxError
		require.ErrorAs(t, err, &syntaxErr)
	})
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
