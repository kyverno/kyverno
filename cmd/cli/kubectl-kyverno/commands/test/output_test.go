package test

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/table"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestPrintOutputFormats(t *testing.T) {
	t.Parallel()
	passing := table.Row{
		RowCompact: table.RowCompact{ID: 1, Policy: "require-labels", Rule: "check-app", Resource: "default/web", Result: "Pass", Reason: "Ok"},
		Message:    "label found",
	}
	failing := table.Row{
		RowCompact: table.RowCompact{ID: 2, Policy: "require-labels", Rule: "check-app", Resource: "default/nginx", Result: "Fail", Reason: "Unexpected result", IsFailure: true},
		Message:    "label is missing",
	}

	for _, format := range []string{"json", "yaml", "markdown"} {
		for _, mode := range []struct {
			name     string
			detailed bool
		}{
			{name: "compact"},
			{name: "detailed", detailed: true},
		} {
			for _, result := range []struct {
				name string
				rows []table.Row
			}{
				{name: "empty"},
				{name: "with results", rows: []table.Row{passing, failing}},
			} {
				t.Run(format+"/"+mode.name+"/"+result.name, func(t *testing.T) {
					t.Parallel()
					var out bytes.Buffer
					printOutputFormats(&out, format, table.Table{RawRows: result.rows}, mode.detailed)
					if format == "markdown" {
						assertMarkdownOutput(t, out.String(), mode.detailed, len(result.rows) > 0)
						return
					}

					data := out.Bytes()
					if format == "yaml" {
						if len(result.rows) > 0 {
							require.False(t, json.Valid(data), "YAML output should use YAML syntax")
						}
						var err error
						data, err = yaml.YAMLToJSON(data)
						require.NoError(t, err)
					}
					var got []map[string]any
					require.NoError(t, json.Unmarshal(data, &got))
					require.NotNil(t, got)
					require.Len(t, got, len(result.rows))
					for i, row := range result.rows {
						want := map[string]any{
							"ID": float64(row.ID), "POLICY": row.Policy, "RULE": row.Rule,
							"RESOURCE": row.Resource, "RESULT": row.Result, "REASON": row.Reason,
						}
						if mode.detailed {
							want["Message"] = row.Message
						}
						assert.Equal(t, want, got[i])
					}
				})
			}
		}
	}
}

func assertMarkdownOutput(t *testing.T, out string, detailed, hasRows bool) {
	t.Helper()
	header := "| ID | POLICY | RULE | RESOURCE | RESULT | REASON |"
	divider := "|----|----|----|----|----|----|"
	pass := "| 1 | require-labels | check-app | default/web | Pass | Ok |"
	fail := "| 2 | require-labels | check-app | default/nginx | Fail | Unexpected result |"
	if detailed {
		header += " MESSAGE |"
		divider += "----|"
		pass += " label found |"
		fail += " label is missing |"
	}
	want := header + " \n" + divider
	if hasRows {
		want += "\n" + pass + "\n" + fail
	}
	assert.Equal(t, want, strings.TrimSpace(out))
}

func TestRenderMarkdownKeepsDiagnosticsInOneRow(t *testing.T) {
	t.Parallel()
	row := table.Row{
		RowCompact: table.RowCompact{
			ID: 1, Policy: "require-team", Rule: "validation", Resource: "default/web",
			Result: "Fail", Reason: "expected a|b\r\ngot c", IsFailure: true,
		},
		Message: "Choose platform | payments.\nSee team\\|name.\rTry again.",
	}
	results := table.Table{RawRows: []table.Row{row}}
	const compact = `| 1 | require-team | validation | default/web | Fail | expected a\|b<br>got c |`
	const detailed = compact + ` Choose platform \| payments.<br>See team\\\|name.<br>Try again. |`
	for _, tc := range []struct {
		detailed bool
		want     string
	}{{false, compact}, {true, detailed}} {
		lines := strings.Split(strings.TrimSpace(renderMarkdown(results, tc.detailed)), "\n")
		require.Len(t, lines, 3)
		assert.Equal(t, tc.want, lines[2])
	}
}

func TestPrintOutputFormatsJunitFailureIsValidXML(t *testing.T) {
	for _, detailedResults := range []bool{false, true} {
		var resultTable table.Table
		row := table.Row{Message: `validation error: label "app" must be <a & b>`}
		row.Policy = `require-"labels"`
		row.Rule = "check-labels<&>"
		row.Resource = "v1/Pod/default/nginx"
		row.Result = "Fail"
		row.Reason = `Want "pass", got <fail> & more`
		row.IsFailure = true
		resultTable.Add(row)
		passRow := table.Row{Message: "data ]]> end"}
		passRow.Policy = "require-labels"
		passRow.Rule = "check-labels"
		passRow.Resource = "v1/Pod/default/web"
		passRow.Result = "Pass"
		passRow.Reason = "Ok ]]> done"
		resultTable.Add(passRow)

		var out bytes.Buffer
		printOutputFormats(&out, "junit", resultTable, detailedResults)

		decoder := xml.NewDecoder(strings.NewReader(strings.TrimSpace(out.String())))
		var err error
		for err == nil {
			_, err = decoder.Token()
		}
		assert.True(t, errors.Is(err, io.EOF), "detailedResults=%v: %v", detailedResults, err)
	}
}
