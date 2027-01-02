package test

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/assert"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/command"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/table"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/test/filter"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/openreports"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func printCheckResult(
	checks []v1alpha1.CheckResult,
	responses TestResponse,
	rc *resultCounts,
	resultsTable *table.Table,
) error {
	ctx := context.Background()
	testCount := 1
	for _, check := range checks {
		// filter engine responses
		var matchingEngineResponses []engineapi.EngineResponse
		for _, engineresponses := range responses.Trigger {
			matchingEngineResponses = append(matchingEngineResponses, engineresponses...)
		}
		// 1. by resource
		if check.Match.Resource != nil {
			var filtered []engineapi.EngineResponse
			for _, response := range matchingEngineResponses {
				errs, err := assert.Assert(ctx, nil, assert.Parse(ctx, check.Match.Resource.Value), response.Resource.UnstructuredContent(), nil)
				if err != nil {
					return err
				}
				if len(errs) == 0 {
					filtered = append(filtered, response)
				}
			}
			matchingEngineResponses = filtered
		}
		// 2. by policy
		if check.Match.Policy != nil {
			var filtered []engineapi.EngineResponse
			for _, response := range matchingEngineResponses {
				data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(response.Policy().AsObject())
				if err != nil {
					return err
				}
				errs, err := assert.Assert(ctx, nil, assert.Parse(ctx, check.Match.Policy.Value), data, nil)
				if err != nil {
					return err
				}
				if len(errs) == 0 {
					filtered = append(filtered, response)
				}
			}
			matchingEngineResponses = filtered
		}
		for _, response := range matchingEngineResponses {
			// filter rule responses
			matchingRuleResponses := response.PolicyResponse.Rules
			if check.Match.Rule != nil {
				var filtered []engineapi.RuleResponse
				for _, response := range matchingRuleResponses {
					data := map[string]any{
						"name": response.Name(),
					}
					errs, err := assert.Assert(ctx, nil, assert.Parse(ctx, check.Match.Rule.Value), data, nil)
					if err != nil {
						return err
					}
					if len(errs) == 0 {
						filtered = append(filtered, response)
					}
				}
				matchingRuleResponses = filtered
			}
			for _, rule := range matchingRuleResponses {
				// perform check
				data := map[string]any{
					"name":     rule.Name(),
					"ruleType": rule.RuleType(),
					"message":  rule.Message(),
					"status":   string(rule.Status()),
					// generatedResource unstructured.Unstructured
					// patchedTarget *unstructured.Unstructured
					// patchedTargetParentResourceGVR metav1.GroupVersionResource
					// patchedTargetSubresourceName string
					// podSecurityChecks contains pod security checks (only if this is a pod security rule)
					"podSecurityChecks": rule.PodSecurityChecks(),
					"exceptions":        rule.Exceptions(),
				}
				if check.Assert.Value != nil {
					errs, err := assert.Assert(ctx, nil, assert.Parse(ctx, check.Assert.Value), data, nil)
					if err != nil {
						return err
					}
					row := table.Row{
						RowCompact: table.RowCompact{
							ID:        testCount,
							Policy:    color.Policy("", response.Policy().GetName()),
							Rule:      color.Rule(rule.Name()),
							Resource:  color.Resource(response.Resource.GetKind(), response.Resource.GetNamespace(), response.Resource.GetName()),
							IsFailure: len(errs) != 0,
						},
						Message: rule.Message(),
					}
					if len(errs) == 0 {
						row.Result = color.ResultPass()
						row.Reason = "Ok"
						if rule.Status() == engineapi.RuleStatusSkip {
							rc.Skip++
						} else {
							rc.Pass++
						}
					} else {
						row.Result = color.ResultFail()
						row.Reason = errs.ToAggregate().Error()
						rc.Fail++
					}
					resultsTable.Add(row)
					testCount++
				}
				if check.Error.Value != nil {
					errs, err := assert.Assert(ctx, nil, assert.Parse(ctx, check.Error.Value), data, nil)
					if err != nil {
						return err
					}
					row := table.Row{
						RowCompact: table.RowCompact{
							ID:        testCount,
							Policy:    color.Policy("", response.Policy().GetName()),
							Rule:      color.Rule(rule.Name()),
							Resource:  color.Resource(response.Resource.GetKind(), response.Resource.GetNamespace(), response.Resource.GetName()),
							IsFailure: len(errs) != 0,
						},
						Message: rule.Message(),
					}
					if len(errs) != 0 {
						row.Result = color.ResultPass()
						row.Reason = errs.ToAggregate().Error()
						if rule.Status() == engineapi.RuleStatusSkip {
							rc.Skip++
						} else {
							rc.Pass++
						}
					} else {
						row.Result = color.ResultFail()
						row.Reason = "The assertion succeeded but was expected to fail"
						rc.Fail++
					}
					resultsTable.Add(row)
					testCount++
				}
			}
		}
	}
	return nil
}

// hasUniqueMissingResource reports whether a legacy selector is proven to
// identify the same missing resource as an entry in missingKeys.
func hasUniqueMissingResource(selector, testKind string, missingKeys map[string]struct{}) bool {
	if testKind == "" {
		return false
	}
	matched := false
	for key := range missingKeys {
		parts := strings.SplitN(key, ",", 4)
		if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
			continue
		}
		if parts[1] != testKind {
			continue
		}
		if selector != parts[3] && selector != parts[2]+"/"+parts[3] {
			continue
		}
		if matched {
			return false
		}
		matched = true
	}
	return matched
}

// a test that contains a policy that may contain several rules
func printTestResult(
	tests []v1alpha1.TestResult,
	responses *TestResponse,
	rc *resultCounts,
	resultsTable *table.Table,
	fs billy.Filesystem,
	resourcePath string,
	removeColor bool,
	resourceFilters ...string,
) error {
	testCount := 1
	for _, test := range tests {
		// results declaring an explicit operation are checked against the
		// responses of the dedicated evaluation run for that operation
		trigger := responses.Trigger
		if test.Operation != "" {
			trigger = responses.TriggerByOperation[test.Operation]
		}
		var resources []string
		seen := make(map[string]struct{})
		missingLegacy := make(map[string]struct{})
		missingKeys := make(map[string]struct{})
		appendResource := func(key string) {
			if _, ok := seen[key]; ok {
				return
			}
			seen[key] = struct{}{}
			resources = append(resources, key)
		}
		// The test specifies certain resources to check, results will be checked for those resources only
		if len(test.Resources) > 0 || len(test.ResourceSpecs) > 0 {
			for _, r := range test.Resources {
				matched := false
				for _, m := range []map[string][]engineapi.EngineResponse{responses.Target, trigger} {
					for resourceGVKAndName := range m {
						if r == resourceGVKAndName {
							appendResource(resourceGVKAndName)
							matched = true
							continue
						}
						nameParts := strings.SplitN(resourceGVKAndName, ",", 4)
						nsAndName := strings.Split(r, "/")
						if len(nsAndName) == 1 {
							if r == nameParts[len(nameParts)-1] {
								appendResource(resourceGVKAndName)
								matched = true
							}
						}
						if len(nsAndName) == 2 && len(nameParts) >= 2 {
							if nsAndName[0] == nameParts[len(nameParts)-2] && nsAndName[1] == nameParts[len(nameParts)-1] {
								appendResource(resourceGVKAndName)
								matched = true
							}
						}
					}
				}
				if !matched {
					// Preserve unmatched declared resources so they reach the Not found failure row
					// instead of silently passing with 0 rows.
					if len(strings.SplitN(r, ",", 4)) == 4 {
						missingKeys[r] = struct{}{}
					} else {
						missingLegacy[r] = struct{}{}
					}
					appendResource(r)
				}
			}
			for _, resourceSpec := range test.ResourceSpecs {
				apiVersion := resourceSpec.Version
				if resourceSpec.Group != "" {
					apiVersion = resourceSpec.Group + "/" + resourceSpec.Version
				}
				matched := false
				for _, m := range []map[string][]engineapi.EngineResponse{responses.Target, trigger} {
					for resourceGVKAndName := range m {
						nameParts := strings.SplitN(resourceGVKAndName, ",", 4)
						if len(nameParts) < 4 {
							continue
						}
						if apiVersion != nameParts[0] {
							continue
						}
						if resourceSpec.Kind != "" && resourceSpec.Kind != nameParts[1] {
							continue
						}
						if resourceSpec.Namespace != nameParts[2] {
							continue
						}
						if resourceSpec.Name == nameParts[3] {
							appendResource(resourceGVKAndName)
							matched = true
						}
					}
				}
				if !matched {
					kind := resourceSpec.Kind
					if kind == "" {
						kind = test.Kind
					}
					key := strings.Join([]string{apiVersion, kind, resourceSpec.Namespace, resourceSpec.Name}, ",")
					missingKeys[key] = struct{}{}
					appendResource(key)
				}
			}
		} else {
			// The test specifies no resources, check all matching results
			for r := range responses.Target {
				if matchesResourceKeyFilters(resourceFilters, r) {
					appendResource(r)
				}
			}
			for r := range trigger {
				if matchesResourceKeyFilters(resourceFilters, r) {
					appendResource(r)
				}
			}
		}

		for _, resource := range resources {
			if _, missing := missingLegacy[resource]; missing && hasUniqueMissingResource(resource, test.Kind, missingKeys) {
				continue
			}
			var rows []table.Row
			var resourceSkipped bool
			if _, ok := trigger[resource]; ok {
				var policyResponseFound bool
				policyNamespace, policyName := "", test.Policy
				if ns, name, ok := strings.Cut(test.Policy, "/"); ok {
					policyNamespace = ns
					policyName = name
				}

				for _, response := range trigger[resource] {
					if response.Policy().GetName() != policyName {
						continue
					}
					if response.Policy().GetNamespace() != policyNamespace {
						continue
					}

					policyResponseFound = true

					var (
						rulesToCheck []engineapi.RuleResponse
						ruleName     string
					)
					if test.Rule == "" || isRulelessPolicyKind(response.Policy().GetKind()) {
						rulesToCheck = append(rulesToCheck, response.PolicyResponse.Rules...)
					} else {
						rulesToCheck = append(rulesToCheck, lookupRuleResponses(test, response.PolicyResponse.Rules...)...)
					}

					for _, rule := range rulesToCheck {
						r := response.Resource
						ruleName = rule.Name()

						if rule.RuleType() != "Generation" {
							if rule.RuleType() == "Mutation" {
								r = response.PatchedResource
							}

							ok, message, reason := checkResult(test, fs, resourcePath, response, rule, r, removeColor)
							if !test.FailOnMissingResources && strings.Contains(message, "not found in manifest") {
								resourceSkipped = true
								continue
							}

							resourceRows := createRowsAccordingToResults(test, rc, &testCount, ruleName, ok, message, reason, resourceDisplayPath(resource))
							rows = append(rows, resourceRows...)
						} else {
							generatedResources := rule.GeneratedResources()
							if len(generatedResources) == 0 {
								ok, message, reason := checkRuleResultOnly(test, response, rule)
								resourceRows := createRowsAccordingToResults(test, rc, &testCount, ruleName, ok, message, reason, resourceDisplayPath(resource))
								rows = append(rows, resourceRows...)
							}
							for _, r := range generatedResources {
								ok, message, reason := checkResult(test, fs, resourcePath, response, rule, *r, removeColor)

								resourceRows := createRowsAccordingToResults(test, rc, &testCount, ruleName, ok, message, reason, r.GetName())
								rows = append(rows, resourceRows...)
							}
						}
					}

					// A matching policy response with no rule responses means
					// the resource was excluded by the policy.
					if len(rows) == 0 && !resourceSkipped {
						row := createExcludedRow(test, testCount, resource, false)
						rc.Skip++
						testCount++
						rows = append(rows, row)
					}
				}

				// A DeletingPolicy that was loaded but produced no EngineResponse
				// means the resource was excluded by its match constraints.
				if !policyResponseFound &&
					test.IsDeletingPolicy &&
					test.Result == openreports.StatusSkip {
					if _, ok := responses.DeletingPolicies[deletingPolicyKey(policyNamespace, policyName)]; ok {
						row := createExcludedRow(test, testCount, resource, true)
						rc.Skip++
						testCount++
						rows = append(rows, row)
					}
				}
			}

			// Check if the resource specified exists in the targets
			if _, ok := responses.Target[resource]; ok {
				policyNamespace, policyName := "", test.Policy
				if ns, name, ok := strings.Cut(test.Policy, "/"); ok {
					policyNamespace = ns
					policyName = name
				}

				for _, response := range responses.Target[resource] {
					if test.Policy != "" {
						if response.Policy() == nil {
							continue
						}
						if response.Policy().GetName() != policyName {
							continue
						}
						if response.Policy().GetNamespace() != policyNamespace {
							continue
						}
					}

					// we are doing this twice which is kinda not nice
					nameParts := strings.SplitN(resource, ",", 4)
					if len(nameParts) < 4 {
						continue
					}
					apiVersion, kind, ns, name := nameParts[0], nameParts[1], nameParts[2], nameParts[3]

					displayResource := resourceDisplayPath(resource)
					r, rule := extractPatchedTargetFromEngineResponse(apiVersion, kind, name, ns, response)
					if r != nil && rule != nil && (test.Rule == "" || (response.Policy() != nil && isRulelessPolicyKind(response.Policy().GetKind())) || len(lookupRuleResponses(test, *rule)) > 0) {
						ok, message, reason := checkResult(test, fs, resourcePath, response, *rule, *r, removeColor)

						resourceRows := createRowsAccordingToResults(test, rc, &testCount, rule.Name(), ok, message, reason, displayResource)
						rows = append(rows, resourceRows...)
						continue
					}

					var rulesToCheck []engineapi.RuleResponse
					if test.Rule == "" || (response.Policy() != nil && isRulelessPolicyKind(response.Policy().GetKind())) {
						rulesToCheck = append(rulesToCheck, response.PolicyResponse.Rules...)
					} else {
						rulesToCheck = append(rulesToCheck, lookupRuleResponses(test, response.PolicyResponse.Rules...)...)
					}

					for _, rResp := range rulesToCheck {
						ok, message, reason := checkRuleResultOnly(test, response, rResp)
						resourceRows := createRowsAccordingToResults(test, rc, &testCount, rResp.Name(), ok, message, reason, displayResource)
						rows = append(rows, resourceRows...)
					}
				}
			}

			if len(rows) == 0 && !resourceSkipped {
				policyName := strings.Split(test.Policy, "/")[len(strings.Split(test.Policy, "/"))-1]

				resourcePath, resourceName := formatResourceDisplay(resource)

				var row table.Row
				if _, wasSkippedDuringValidation := responses.SkippedPolicies[policyName]; wasSkippedDuringValidation {
					row = table.Row{
						RowCompact: table.RowCompact{
							ID:        testCount,
							Policy:    color.Policy("", test.Policy),
							Rule:      color.Rule(test.Rule),
							Resource:  color.Resource(resourcePath, "", resourceName),
							Result:    color.ResultSkip(),
							Reason:    color.InvalidPolicy(),
							IsFailure: false,
						},
						Message: responses.SkippedPolicies[policyName],
					}
					rc.Skip++
				} else {
					row = table.Row{
						RowCompact: table.RowCompact{
							ID:        testCount,
							Policy:    color.Policy("", test.Policy),
							Rule:      color.Rule(test.Rule),
							Resource:  color.Resource(resourcePath, "", resourceName),
							IsFailure: true,
							Result:    color.ResultFail(),
							Reason:    color.NotFound(),
						},
						Message: color.NotFound(),
					}
					rc.Fail++
				}
				testCount++
				resultsTable.Add(row)
			} else {
				resultsTable.Add(rows...)
			}
		}
	}
	return nil
}

func formatResourceDisplay(resource string) (string, string) {
	nameParts := strings.SplitN(resource, ",", 4)
	if len(nameParts) == 4 {
		if nameParts[2] != "" {
			return nameParts[0] + "/" + nameParts[1] + "/" + nameParts[2], nameParts[3]
		}
		return nameParts[0] + "/" + nameParts[1], nameParts[3]
	}
	resourceGVKAndName := strings.Replace(resource, ",", "/", -1)
	resourceParts := strings.Split(resourceGVKAndName, "/")
	return strings.Join(resourceParts[:len(resourceParts)-1], "/"), resourceParts[len(resourceParts)-1]
}

func resourceDisplayPath(resource string) string {
	path, name := formatResourceDisplay(resource)
	if path == "" {
		return name
	}
	return path + "/" + name
}

func createExcludedRow(test v1alpha1.TestResult, testCount int, resource string, skipped bool) table.Row {
	resourcePath, resourceName := formatResourceDisplay(resource)

	result := color.ResultPass()
	if skipped {
		result = color.ResultSkip()
	}

	return table.Row{
		RowCompact: table.RowCompact{
			ID:     testCount,
			Policy: color.Policy("", test.Policy),
			Rule:   color.Rule(test.Rule),
			Resource: color.Resource(
				resourcePath,
				"",
				resourceName,
			),
			Result:    result,
			Reason:    color.Excluded(),
			IsFailure: false,
		},
		Message: color.Excluded(),
	}
}

func createRowsAccordingToResults(test v1alpha1.TestResult, rc *resultCounts, globalTestCounter *int, ruleName string, success bool, message string, reason string, resourceGVKAndName string) []table.Row {
	resourceParts := strings.Split(resourceGVKAndName, "/")
	rows := []table.Row{}
	row := table.Row{
		RowCompact: table.RowCompact{
			ID:        *globalTestCounter,
			Policy:    color.Policy("", test.Policy),
			Rule:      color.Rule(ruleName),
			Resource:  color.Resource(strings.Join(resourceParts[:len(resourceParts)-1], "/"), "", resourceParts[len(resourceParts)-1]),
			Reason:    reason,
			IsFailure: !success,
		},
		Message: message,
	}
	if success {
		row.Result = color.ResultPass()
		if test.Result == openreports.StatusSkip {
			rc.Skip++
		} else {
			rc.Pass++
		}
	} else {
		row.Result = color.ResultFail()
		rc.Fail++
	}
	*globalTestCounter++
	rows = append(rows, row)

	// if there are no RuleResponse, the resource has been excluded. This is a pass.
	if len(rows) == 0 {
		row := table.Row{
			RowCompact: table.RowCompact{
				ID:        *globalTestCounter,
				Policy:    color.Policy("", test.Policy),
				Rule:      color.Rule(test.Rule),
				Resource:  color.Resource(strings.Join(resourceParts[:len(resourceParts)-1], "/"), "", resourceParts[len(resourceParts)-1]), // todo: handle namespace
				Result:    color.ResultPass(),
				Reason:    color.Excluded(),
				IsFailure: false,
			},
			Message: color.Excluded(),
		}
		rc.Skip++
		*globalTestCounter++
		rows = append(rows, row)
	}
	return rows
}

func extractPatchedTargetFromEngineResponse(apiVersion, kind, resourceName, resourceNamespace string, response engineapi.EngineResponse) (*unstructured.Unstructured, *engineapi.RuleResponse) {
	for i := range response.PolicyResponse.Rules {
		rule := &response.PolicyResponse.Rules[i]
		r, _, _ := rule.PatchedTarget()
		if r != nil {
			targetNs := resourceNamespace
			if targetNs == "" {
				targetNs = r.GetNamespace()
			}
			if r.GetAPIVersion() == apiVersion && r.GetKind() == kind && r.GetName() == resourceName && r.GetNamespace() == targetNs {
				return r, rule
			}
		}
	}
	return nil, nil
}

func printFailedTestResult(out io.Writer, resultsTable table.Table, detailedResults bool) {
	printer := table.NewTablePrinter(out)
	for i := range resultsTable.RawRows {
		resultsTable.RawRows[i].ID = i + 1
	}
	fmt.Fprintf(out, "Aggregated Failed Test Cases : ")
	fmt.Fprintln(out)
	printer.Print(resultsTable.Rows(detailedResults))
}

var outputFormats = command.OutputFormats[func(table.Table, bool) string]{
	{Name: "json", Render: func(results table.Table, detailed bool) string {
		data, _ := json.MarshalIndent(outputRows(results, detailed), "", "  ")
		return string(data)
	}},
	{Name: "yaml", Render: func(results table.Table, detailed bool) string {
		data, _ := yaml.Marshal(outputRows(results, detailed))
		return string(data)
	}},
	{Name: "markdown", Render: renderMarkdown},
	{Name: "junit", Render: renderJUnit},
}

func printOutputFormats(out io.Writer, outputFormat string, resultTable table.Table, detailedResults bool) {
	render, ok := outputFormats.Lookup(outputFormat)
	if ok {
		fmt.Fprintln(out)
		fmt.Fprintln(out, render(resultTable, detailedResults))
		fmt.Fprintln(out)
	}
}

func outputRows(resultTable table.Table, detailedResults bool) []interface{} {
	output := make([]interface{}, 0, len(resultTable.RawRows))
	for _, row := range resultTable.RawRows {
		rowMap := map[string]interface{}{
			"ID":       row.ID,
			"POLICY":   row.Policy,
			"RULE":     row.Rule,
			"RESOURCE": row.Resource,
			"RESULT":   row.Result,
			"REASON":   row.Reason,
		}
		if detailedResults {
			rowMap["Message"] = row.Message
		}
		output = append(output, rowMap)
	}
	return output
}

func renderMarkdown(resultTable table.Table, detailedResults bool) string {
	var b strings.Builder
	headers := []string{"ID", "POLICY", "RULE", "RESOURCE", "RESULT", "REASON"}
	if detailedResults {
		headers = append(headers, "MESSAGE")
	}
	b.WriteString("| " + strings.Join(headers, " | ") + " | \n")
	b.WriteString("|" + strings.Repeat("----|", len(headers)) + "\n")
	for _, row := range resultTable.RawRows {
		b.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %s | %s |",
			row.ID, row.Policy, row.Rule, row.Resource, row.Result, row.Reason))
		if detailedResults {
			b.WriteString(fmt.Sprintf(" %s |\n", row.Message))
		} else {
			b.WriteString("\n")
		}
	}
	return b.String()
}

func renderJUnit(resultTable table.Table, detailedResults bool) string {
	failedTests := 0
	for _, row := range resultTable.RawRows {
		if row.IsFailure {
			failedTests++
		}
	}
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString(fmt.Sprintf("<testsuites tests=\"%d\" failures=\"%d\">\n", len(resultTable.RawRows), failedTests))
	suites := make(map[string][]table.Row)
	for _, row := range resultTable.RawRows {
		suites[row.Policy] = append(suites[row.Policy], row)
	}
	for policyName, rows := range suites {
		failures := 0
		for _, row := range rows {
			if row.IsFailure {
				failures++
			}
		}
		b.WriteString(fmt.Sprintf(" <testsuite name=\"%s\" tests=\"%d\" failures=\"%d\">\n", escapeXML(policyName), len(rows), failures))
		for _, policyRow := range rows {
			b.WriteString(fmt.Sprintf("  <testcase classname=\"%s\" name=\"%s\">\n", escapeXML(policyRow.Rule), escapeXML(policyRow.Resource)))
			if policyRow.IsFailure {
				b.WriteString(fmt.Sprintf("   <failure message=\"%s\">\n    Policy: %s\n    Rule: %s\n    Resource: %s\n    Result: %s\n", escapeXML(policyRow.Reason), escapeXML(policyRow.Policy), escapeXML(policyRow.Rule), escapeXML(policyRow.Resource), escapeXML(policyRow.Result)))
				if detailedResults {
					b.WriteString(fmt.Sprintf("    Message: %s\n", escapeXML(policyRow.Message)))
				}
				b.WriteString("   </failure>\n")
			} else {
				b.WriteString(fmt.Sprintf("   <system-out><![CDATA[\n    Reason: %s\n    Policy: %s\n    Rule: %s\n    Resource: %s\n", escapeCDATA(policyRow.Reason), escapeCDATA(policyRow.Policy), escapeCDATA(policyRow.Rule), escapeCDATA(policyRow.Resource)))
				if detailedResults {
					b.WriteString(fmt.Sprintf("    Message: %s\n", escapeCDATA(policyRow.Message)))
				}
				b.WriteString("   ]]></system-out>\n")
			}
			b.WriteString("  </testcase>\n")
		}
		b.WriteString(" </testsuite>\n")
	}
	b.WriteString("</testsuites>")
	return b.String()
}

func escapeXML(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func escapeCDATA(s string) string {
	return strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>")
}

// matchesResourceKeyFilters reports whether a serialized resource key
// (e.g. "apiVersion,kind,namespace,name") matches any pattern in
// resourceFilters when a test result does not declare explicit resources.
func matchesResourceKeyFilters(resourceFilters []string, resourceGVKAndName string) bool {
	if len(resourceFilters) == 0 {
		return true
	}
	nameParts := strings.SplitN(resourceGVKAndName, ",", 4)
	name := nameParts[len(nameParts)-1]
	ns := ""
	if len(nameParts) >= 2 {
		ns = nameParts[len(nameParts)-2]
	}
	return filter.MatchesAnyWildcard(resourceFilters, resourceGVKAndName) ||
		filter.MatchesAnyWildcard(resourceFilters, name) ||
		(ns != "" && filter.MatchesAnyWildcard(resourceFilters, ns+"/"+name))
}
