package processor

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func Test_processGenerateResponse_SkipsErrorRuleGeneratedResources(t *testing.T) {
	generated := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "partial", "namespace": "tenant-ns"},
	}}
	rule := engineapi.RuleError("gen", engineapi.Generation, "failed to evaluate policy", errors.New("boom"), nil).
		WithGeneratedResources([]*unstructured.Unstructured{generated})
	response := engineapi.EngineResponse{
		PolicyResponse: engineapi.PolicyResponse{Rules: []engineapi.RuleResponse{*rule}},
	}

	outputFile := filepath.Join(t.TempDir(), "out.yaml")
	var out bytes.Buffer
	p := &PolicyProcessor{Out: &out, MutateLogPath: outputFile}

	require.NoError(t, p.processGenerateResponse(response, "tenant-ns/ConfigMap/trigger-cm"))
	assert.Empty(t, out.String(), "partial generated resources must not be printed for an errored rule")
	_, err := os.Stat(outputFile)
	assert.True(t, os.IsNotExist(err), "partial generated resources must not be written to the output file")
}
