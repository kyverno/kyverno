package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-git/go-billy/v5"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/command"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/commands/oci/pull"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/deprecations"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/table"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/report"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/source"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/test"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/test/filter"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var ansiRegex = regexp.MustCompile("[\u001B\u009B][[\\]()#;?]*(?:(?:[a-zA-Z0-9]*(?:;[a-zA-Z0-9]*)*)?\u0007|(?:\\d{1,4}(?:;\\d{0,4})*)?[0-mG-Z])")

func Command() *cobra.Command {
	var testCase, outputFormat string
	var fileName, gitBranch string
	var shardIndex, shardCount int
	var registryAccess, failOnly, removeColor, detailedResults, requireTests, warningsAsErrors bool
	cmd := &cobra.Command{
		Use:          "test [local folder or git repository]...",
		Short:        command.FormatDescription(true, websiteUrl, false, description...),
		Long:         command.FormatDescription(false, websiteUrl, false, description...),
		Example:      command.FormatExamples(examples...),
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, dirPath []string) (err error) {
			var includeFile test.FileFilter
			if cmd.Flags().Changed("shard-index") {
				if err := validateShard(dirPath, shardIndex, shardCount); err != nil {
					return err
				}
				includeFile = shardFilter(dirPath[0], shardIndex, shardCount)
			}
			if len(outputFormat) > 0 {
				removeColor = true
			}
			color.Init(removeColor)
			return testCommandExecute(cmd.Context(), cmd.OutOrStdout(), dirPath, fileName, gitBranch, includeFile, testCase, outputFormat, registryAccess, failOnly, detailedResults, requireTests, removeColor, warningsAsErrors)
		},
	}
	cmd.Flags().StringVarP(&fileName, "file-name", "f", "kyverno-test.yaml", "Test filename")
	cmd.Flags().IntVar(&shardIndex, "shard-index", 0, "One-based index of the shard to run (requires --shard-count)")
	cmd.Flags().IntVar(&shardCount, "shard-count", 0, "Number of shards for a single local test directory (requires --shard-index)")
	cmd.MarkFlagsRequiredTogether("shard-index", "shard-count")
	cmd.Flags().StringVarP(&gitBranch, "git-branch", "b", "", "Test github repository branch")
	cmd.Flags().StringVarP(&testCase, "test-case-selector", "t", "policy=*,rule=*,resource=*", "Filter test cases to run")
	cmd.Flags().StringVarP(&outputFormat, "output-format", "o", "", fmt.Sprintf("Specifies the output format (%s)", strings.Join(outputFormats.Names(""), ", ")))
	if err := cmd.RegisterFlagCompletionFunc("output-format", func(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return outputFormats.Names(toComplete), cobra.ShellCompDirectiveNoFileComp
	}); err != nil {
		log.Println("WARNING", err)
	}
	cmd.Flags().BoolVar(&registryAccess, "registry", false, "If set to true, access the image registry using local docker credentials to populate external data")
	cmd.Flags().BoolVar(&failOnly, "fail-only", false, "If set to true, display all the failing test only as output for the test command")
	cmd.Flags().BoolVar(&removeColor, "remove-color", false, "Remove any color from output")
	cmd.Flags().BoolVar(&detailedResults, "detailed-results", false, "If set to true, display detailed results")
	cmd.Flags().BoolVar(&requireTests, "require-tests", false, "If set to true, return an error if no tests are found")
	cmd.Flags().BoolVar(&warningsAsErrors, "warnings-as-errors", false, "Treat deprecation warnings as errors")
	return cmd
}

func validateShard(paths []string, index, count int) error {
	if count < 1 {
		return fmt.Errorf("--shard-count must be at least 1, got %d", count)
	}
	if index < 1 || index > count {
		return fmt.Errorf("--shard-index must be between 1 and --shard-count (%d), got %d", count, index)
	}
	if len(paths) != 1 || source.IsGit(paths[0]) || source.IsOCI(paths[0]) {
		return errors.New("sharding requires a single local test directory")
	}
	return nil
}

type resultCounts struct {
	Skip int
	Pass int
	Fail int
}

func testCommandExecute(
	ctx context.Context,
	out io.Writer,
	dirPath []string,
	fileName string,
	gitBranch string,
	includeFile test.FileFilter,
	testCase string,
	outputFormat string,
	registryAccess bool,
	failOnly bool,
	detailedResults bool,
	requireTests bool,
	removeColor bool,
	warningsAsErrors bool,
) (err error) {
	resolvedPaths := make([]string, 0, len(dirPath))
	for _, p := range dirPath {
		if source.IsOCI(p) {
			tmpDir, cleanup, ociErr := pull.ToTempDir(ctx, source.StripOCIPrefix(p), pull.NewKeychain())
			if ociErr != nil {
				return fmt.Errorf("failed to pull OCI bundle %s (%w)", p, ociErr)
			}
			defer cleanup()
			resolvedPaths = append(resolvedPaths, tmpDir)
		} else {
			resolvedPaths = append(resolvedPaths, p)
		}
	}
	dirPath = resolvedPaths
	// check input dir
	if len(dirPath) == 0 {
		return fmt.Errorf("a directory is required")
	}
	// check correct format output
	if len(outputFormat) > 0 {
		if _, ok := outputFormats.Lookup(outputFormat); !ok {
			return fmt.Errorf("invalid format, expected (%s)", strings.Join(outputFormats.Names(""), ", "))
		}
	}
	// fetch resource filters
	resourceFilters := filter.ExtractResourceFilters(testCase)
	// parse filter
	filter, filterErrs := filter.ParseFilter(testCase)
	if len(filterErrs) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, color.BoldRed("Filter errors:"))
		for _, e := range filterErrs {
			fmt.Fprintln(out, "  "+color.BoldRed("Error:"), e)
		}
	}
	// load tests
	tests, err := loadTests(dirPath, fileName, gitBranch, includeFile)
	if err != nil {
		fmt.Fprintln(out)
		fmt.Fprintln(out, color.BoldRed("Error loading tests:"), err)
		return err
	}
	if len(tests) == 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "No test yamls available")
	}
	if errs := tests.Errors(); len(errs) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, color.BoldRed("Test errors:"))
		for _, e := range errs {
			fmt.Fprintln(out, "  Path:", e.Path)
			fmt.Fprintln(out, "    "+color.BoldRed("Error:"), e.Err)
		}
		return fmt.Errorf("found %d errors after loading tests", len(errs))
	}
	if len(tests) == 0 {
		if requireTests {
			return fmt.Errorf("no tests found")
		}

		return errors.Join(filterErrs...)
	}
	rc := &resultCounts{}
	var fullTable table.Table
	for _, test := range tests {
		if test.Err == nil {
			if deprecations.CheckTest(out, test.Path, test.Test) {
				return fmt.Errorf("test file %s uses a deprecated schema — please migrate to the latest format", test.Path)
			}

			// filter results
			filteredResults := filterTestResults(test.Test.Results, filter, resourceFilters)
			if len(filteredResults) == 0 && len(test.Test.Checks) == 0 {
				continue
			}
			resourcePath := filepath.Dir(test.Path)
			responses, err := runTest(ctx, out, test, registryAccess, warningsAsErrors)
			if err != nil {
				return fmt.Errorf("failed to run test (%w)", err)
			}
			fmt.Fprintln(out, "  Checking results ...")
			var resultsTable table.Table
			if len(filteredResults) > 0 {
				if err := printTestResult(filteredResults, responses, rc, &resultsTable, test.Fs, resourcePath, removeColor, resourceFilters...); err != nil {
					return fmt.Errorf("failed to print test result (%w)", err)
				}
			}
			if err := printCheckResult(test.Test.Checks, *responses, rc, &resultsTable); err != nil {
				return fmt.Errorf("failed to print test result (%w)", err)
			}
			fullTable.AddFailed(resultsTable.RawRows...)
			if !failOnly {
				if len(outputFormat) > 0 {
					printOutputFormats(out, outputFormat, resultsTable, detailedResults)
				} else {
					printer := table.NewTablePrinter(out)
					fmt.Fprintln(out)
					printer.Print(resultsTable.Rows(detailedResults))
					fmt.Fprintln(out)
				}
			}
		}
	}
	var passCount string
	if rc.Pass+rc.Skip > 0 {
		passCount = color.BoldGreen(rc.Pass + rc.Skip)
	} else {
		passCount = fmt.Sprintf("%d", rc.Pass+rc.Skip)
	}
	var failCount string
	if rc.Fail > 0 {
		failCount = color.BoldRed(rc.Fail)
	} else {
		failCount = color.BoldGreen(rc.Fail)
	}
	if !failOnly {
		fmt.Fprintf(out, "\nTest Summary: %s tests passed and %s tests failed\n", passCount, failCount)
	} else {
		fmt.Fprintf(out, "\nTest Summary: %s out of %d tests failed\n", failCount, rc.Pass+rc.Skip+rc.Fail)
	}
	fmt.Fprintln(out)
	if rc.Fail > 0 {
		if failOnly {
			if len(outputFormat) > 0 {
				printOutputFormats(out, outputFormat, fullTable, detailedResults)
			} else {
				printFailedTestResult(out, fullTable, detailedResults)
			}
		}
		return fmt.Errorf("%d tests failed", rc.Fail)
	}
	return nil
}

func checkResult(
	test v1alpha1.TestResult,
	fs billy.Filesystem,
	resourcePath string,
	response engineapi.EngineResponse,
	rule engineapi.RuleResponse,
	actualResource unstructured.Unstructured,
	removeColor bool,
) (bool, string, string) {
	expected := test.Result
	expectedPatchResources := test.PatchedResources
	if expectedPatchResources != "" {
		jsonMode := false
		if policy := response.Policy().AsMutatingPolicyLike(); policy != nil {
			jsonMode = policy.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON
		}
		equals, diff, err := getAndCompareResource(actualResource, fs, filepath.Join(resourcePath, expectedPatchResources), "PatchedResources", jsonMode)
		if err != nil {
			return false, err.Error(), "Resource error"
		}
		if !equals {
			dmp := diffmatchpatch.New()
			legend := dmp.DiffPrettyText(dmp.DiffMain("only in expected", "only in actual", false))
			if removeColor {
				legend = StripANSI(legend)
				diff = StripANSI(diff)
			}
			return false, fmt.Sprintf("Patched resource didn't match the patched resource in the test result\n(%s)\n\n%s", legend, diff), "Resource diff"
		}
	}
	if test.GeneratedResource != "" && len(test.GeneratedResources) == 0 {
		equals, diff, err := getAndCompareResource(actualResource, fs, filepath.Join(resourcePath, test.GeneratedResource), "GeneratedResource", false)
		if err != nil {
			return false, err.Error(), "Resource error"
		}
		if !equals {
			dmp := diffmatchpatch.New()
			legend := dmp.DiffPrettyText(dmp.DiffMain("only in expected", "only in actual", false))
			if removeColor {
				legend = StripANSI(legend)
				diff = StripANSI(diff)
			}
			return false, fmt.Sprintf("Patched resource didn't match the generated resource in the test result\n(%s)\n\n%s", legend, diff), "Resource diff"
		}
	} else if len(test.GeneratedResources) > 0 {
		matched := false
		var lastDiff string
		var lastErr error
		for _, expectedRes := range test.GeneratedResources {
			equals, diff, err := getAndCompareResource(actualResource, fs, filepath.Join(resourcePath, expectedRes), "GeneratedResources", false)
			if err != nil {
				lastErr = err
				continue
			}
			if equals {
				matched = true
				break
			}
			lastDiff = diff
		}
		if !matched {
			if lastDiff == "" && lastErr != nil {
				return false, lastErr.Error(), "Resource error"
			}
			dmp := diffmatchpatch.New()
			legend := dmp.DiffPrettyText(dmp.DiffMain("only in expected", "only in actual", false))
			if removeColor {
				legend = StripANSI(legend)
				lastDiff = StripANSI(lastDiff)
			}
			return false, fmt.Sprintf("Generated resource didn't match any of the expected generated resources in the test result\n(%s)\n\n%s", legend, lastDiff), "Resource diff"
		}
	}
	return compareExpectedRuleResult(expected, response, rule)
}

func compareExpectedRuleResult(
	expected openreportsv1alpha1.Result,
	response engineapi.EngineResponse,
	rule engineapi.RuleResponse,
) (bool, string, string) {
	result := report.ComputePolicyReportResult(false, response, rule)
	// A messageExpression evaluation error is a policy authoring bug that must be
	// surfaced even when the validation result (e.g. fail) matches the expectation.
	// Without this check, a broken messageExpression silently passes the test.
	if errMsg := rule.MessageExpressionError(); errMsg != "" {
		return false, result.Description, fmt.Sprintf("messageExpression evaluation error: %s", errMsg)
	}
	if result.Result != expected {
		return false, result.Description, fmt.Sprintf("Want %s, got %s", expected, result.Result)
	}
	return true, result.Description, "Ok"
}

// checkRuleResultOnly validates the expected test result against the computed policy
// report result without comparing resource manifests. Use this for Generation rules
// that produced no generated resources (for example a CEL evaluation error, or a
// pass due to policy exceptions with nothing generated): passing the trigger resource
// into checkResult would compare it against generatedResource and fail with a
// misleading resource diff instead of the status mismatch.
func checkRuleResultOnly(test v1alpha1.TestResult, response engineapi.EngineResponse, rule engineapi.RuleResponse) (bool, string, string) {
	return compareExpectedRuleResult(test.Result, response, rule)
}

func isRulelessPolicyKind(kind string) bool {
	switch kind {
	case "ValidatingPolicy", "NamespacedValidatingPolicy",
		"ValidatingAdmissionPolicy",
		"MutatingPolicy", "NamespacedMutatingPolicy",
		"MutatingAdmissionPolicy",
		"ImageValidatingPolicy", "NamespacedImageValidatingPolicy",
		"GeneratingPolicy", "NamespacedGeneratingPolicy",
		"DeletingPolicy", "NamespacedDeletingPolicy":
		return true
	}
	return false
}

func lookupRuleResponses(test v1alpha1.TestResult, responses ...engineapi.RuleResponse) []engineapi.RuleResponse {
	matches := make([]engineapi.RuleResponse, 0, len(responses))
	for _, response := range responses {
		rule := response.Name()
		if rule != test.Rule && rule != "autogen-"+test.Rule && rule != "autogen-cronjob-"+test.Rule {
			continue
		}
		matches = append(matches, response)
	}
	return matches
}

func filterTestResults(results []v1alpha1.TestResult, f filter.Filter, resourceFilters []string) []v1alpha1.TestResult {
	var filteredResults []v1alpha1.TestResult
	for _, res := range results {
		if !f.Apply(res) {
			continue
		}
		if len(resourceFilters) > 0 && (len(res.Resources) > 0 || len(res.ResourceSpecs) > 0) {
			var narrowedResources []string
			for _, r := range res.Resources {
				if filter.MatchesAny(resourceFilters, r) {
					narrowedResources = append(narrowedResources, r)
				}
			}
			var narrowedSpecs []v1alpha1.TestResourceSpec
			for _, spec := range res.ResourceSpecs {
				if filter.MatchesAnySpec(resourceFilters, spec) {
					narrowedSpecs = append(narrowedSpecs, spec)
				}
			}
			if len(narrowedResources) == 0 && len(narrowedSpecs) == 0 {
				continue
			}
			res.Resources = narrowedResources
			res.ResourceSpecs = narrowedSpecs
		}
		filteredResults = append(filteredResults, res)
	}
	return filteredResults
}

func StripANSI(text string) string {
	// Replace all matches of the ANSI escape code pattern with an empty string
	return ansiRegex.ReplaceAllString(text, "")
}
