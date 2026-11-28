package apply

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	authzhttp "github.com/kyverno/kyverno-authz/pkg/cel/libs/authz/http"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/command"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/commands/oci/pull"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/commands/test"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/deprecations"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/exception"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/log"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/payload"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/policy"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/processor"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/resource"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/source"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/store"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/userinfo"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/utils/common"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/variables"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	dpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/dpol/compiler"
	dpolengine "github.com/kyverno/kyverno/pkg/cel/policies/dpol/engine"
	ivpolengine "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/engine"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	"github.com/kyverno/kyverno/pkg/cel/trace"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	pkgdeprecations "github.com/kyverno/kyverno/pkg/deprecations"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/kyverno/kyverno/pkg/engine/jmespath"
	eval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	gitutils "github.com/kyverno/kyverno/pkg/utils/git"
	utils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"github.com/spf13/cobra"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/metadata"
)

type SkippedInvalidPolicies struct {
	skipped []PolicyDiagnostic
	invalid []PolicyDiagnostic
}

type PolicyDiagnostic struct {
	name   string
	reason string
}

type ApplyCommandConfig struct {
	KubeConfig                string
	Context                   string
	Namespace                 string
	MutateLogPath             string
	OutputDir                 string
	OutputFile                string
	Variables                 []string
	ValuesFile                string
	UserInfoPath              string
	ContextPath               string
	Cluster                   bool
	PolicyReport              bool
	OutputFormat              string
	Stdin                     bool
	RegistryAccess            bool
	AuditWarn                 bool
	Explain                   bool
	ResourcePaths             []string
	PolicyPaths               []string
	TargetResourcePaths       []string
	ParamResources            []string
	GitBranch                 string
	GitUsername               string
	GitPassword               string
	warnExitCode              int
	warnNoPassed              bool
	warningsAsErrors          bool
	Exception                 []string
	ContinueOnFail            bool
	inlineExceptions          bool
	exceptionsWithinResources bool
	exceptionsWithinPolicies  bool
	GenerateExceptions        bool
	GeneratedExceptionTTL     time.Duration
	JSONPaths                 []string
	HTTPPayloadPaths          []string
	EnvoyPayloadPaths         []string
	ClusterWideResources      bool
	Concurrent                int
	BatchSize                 int
	ContinueOnError           bool
	ShowPerformance           bool
	CrdPaths                  []string
	deprecationWarnings       []string
	// decisions are the decision traces kept for printDecisions with --explain --output-format json
	decisions []*trace.Decision
	// decisionMap maps policy and resource keys to their trace decision for redaction checking
	decisionMap map[string]*trace.Decision
	// Cloner is an optional function for cloning git repositories.
	// If nil, defaults to gitutils.Clone. Tests can inject a fake
	// to avoid real network calls while still exercising the git-URL
	// policy loading code path.
	Cloner gitutils.CloneFunc
}

// cloneRepo clones a git repository using the configured Cloner function.
// If no Cloner is set, it falls back to the default gitutils.Clone which
// includes a timeout to prevent indefinite hangs.
func (c *ApplyCommandConfig) cloneRepo(repoURL string, fs billy.Filesystem, branch string, auth http.BasicAuth) (*git.Repository, error) {
	cloneFn := gitutils.CloneFunc(gitutils.Clone)
	if c.Cloner != nil {
		cloneFn = c.Cloner
	}
	return cloneFn(repoURL, fs, branch, auth)
}

func Command() *cobra.Command {
	var removeColor, detailedResults, table bool
	applyCommandConfig := &ApplyCommandConfig{}
	cmd := &cobra.Command{
		Use:          "apply",
		Short:        command.FormatDescription(true, websiteUrl, false, description...),
		Long:         command.FormatDescription(false, websiteUrl, false, description...),
		Example:      command.FormatExamples(examples...),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			out := cmd.OutOrStdout()
			if applyCommandConfig.PolicyReport || applyCommandConfig.GenerateExceptions || applyCommandConfig.Stdin {
				removeColor = true
			}
			color.Init(removeColor)
			applyCommandConfig.PolicyPaths = args
			table, err = applyCommandConfig.resolveOutputFlags(cmd, table, detailedResults)
			if err != nil {
				return err
			}
			if applyCommandConfig.explainJSON() {
				return applyCommandConfig.explainAsJSON(cmd)
			}
			rc, _, skipInvalidPolicies, responses, err := applyCommandConfig.applyCommandHelper(cmd.Context(), out)
			if err != nil {
				return err
			}
			cmd.SilenceErrors = true
			printSkippedAndInvalidPolicies(out, skipInvalidPolicies)
			responses = applyCommandConfig.sanitizeUserFacingResponses(responses)
			if applyCommandConfig.PolicyReport {
				printReports(out, responses, applyCommandConfig.AuditWarn, applyCommandConfig.OutputFormat)
			} else if applyCommandConfig.GenerateExceptions {
				printExceptions(out, responses, applyCommandConfig.AuditWarn, applyCommandConfig.OutputFormat, applyCommandConfig.GeneratedExceptionTTL)
			} else if table {
				printTable(out, detailedResults, applyCommandConfig.AuditWarn, responses...)
			} else {
				for _, response := range responses {
					var failedRules []engineapi.RuleResponse
					resPath := fmt.Sprintf("%s/%s/%s", response.Resource.GetNamespace(), response.Resource.GetKind(), response.Resource.GetName())
					if resPath == "//" {
						resPath = "JSON payload"
					}
					for _, rule := range response.PolicyResponse.Rules {
						if rule.Status() == engineapi.RuleStatusFail {
							failedRules = append(failedRules, rule)
						}
						if rule.RuleType() == engineapi.Mutation {
							if rule.Status() == engineapi.RuleStatusSkip {
								fmt.Fprintln(out, "\n"+color.BoldYellow("skipped mutate policy"), color.Policy("", response.Policy().GetName()), "->", "resource", resPath)
							} else if rule.Status() == engineapi.RuleStatusError {
								fmt.Fprintln(out, "\n"+color.BoldRed("error while applying mutate policy"), color.Policy("", response.Policy().GetName()), "->", "resource", resPath, "\n"+color.BoldRed("error:")+" ", rule.Message())
							}
						}
						if rule.RuleType() == engineapi.Generation {
							if rule.Status() == engineapi.RuleStatusError {
								fmt.Fprintln(out, "\n"+color.BoldRed("error while applying generate policy"), color.Policy("", response.Policy().GetName()), "->", "resource", resPath, "\n"+color.BoldRed("error:"), rule.Message())
							}
						}
					}
					if len(failedRules) > 0 {
						label := color.BoldRed("failed:")
						if applyCommandConfig.AuditWarn && processor.IsAuditOnlyValidatingPolicy(response.Policy()) {
							label = color.BoldYellow("warning:")
						}
						fmt.Fprintln(out, "policy", color.Policy("", response.Policy().GetName()), "->", "resource", resPath, label)
						for i, rule := range failedRules {
							msg := rule.Message()
							if msg == "" {
								msg = "validation failed"
							}
							fmt.Fprintln(out, i+1, "-", color.Rule(rule.Name()), msg)
						}
					}
				}
				printViolations(out, rc)
			}
			return exit(out, rc, applyCommandConfig.warnExitCode, applyCommandConfig.warnNoPassed)
		},
	}

	cmd.Flags().StringSliceVarP(&applyCommandConfig.JSONPaths, "json", "", []string{}, "Path to JSON payload files")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.HTTPPayloadPaths, "http-payload", "", []string{}, "Path to HTTP check request payload files (JSON)")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.EnvoyPayloadPaths, "envoy-payload", "", []string{}, "Path to Envoy check request payload files (JSON)")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.ResourcePaths, "resource", "r", []string{}, "Path to resource files")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.ResourcePaths, "resources", "", []string{}, "Path to resource files")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.TargetResourcePaths, "target-resource", "", []string{}, "Path to individual files containing target resources files for policies that have mutate existing")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.TargetResourcePaths, "target-resources", "", []string{}, "Path to a directory containing target resources files for policies that have mutate existing")
	cmd.Flags().BoolVarP(&applyCommandConfig.Cluster, "cluster", "c", false, "Checks if policies should be applied to cluster in the current context")
	cmd.Flags().StringVarP(&applyCommandConfig.MutateLogPath, "output", "o", "", "Prints the mutated/generated resources in provided file/directory")
	cmd.Flags().StringVar(&applyCommandConfig.OutputDir, "output-dir", "", "Directory for mutated/generated resources")
	cmd.Flags().StringVar(&applyCommandConfig.OutputFile, "output-file", "", "File for mutated/generated resources")
	_ = cmd.Flags().MarkDeprecated("output", "use --output-dir or --output-file instead; -o/--output will select the output format in a future release")
	cmd.MarkFlagsMutuallyExclusive("output", "output-dir", "output-file")
	// currently `set` flag supports variable for single policy applied on single resource
	cmd.Flags().StringVarP(&applyCommandConfig.UserInfoPath, "userinfo", "u", "", "Admission Info including Roles, Cluster Roles and Subjects")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.Variables, "set", "s", nil, "Variables that are required")
	cmd.Flags().StringVarP(&applyCommandConfig.ValuesFile, "values-file", "f", "", "File containing values for policy variables")
	cmd.Flags().StringVarP(&applyCommandConfig.ContextPath, "context-file", "", "", "File containing context data for CEL policies")
	cmd.Flags().BoolVarP(&applyCommandConfig.PolicyReport, "policy-report", "p", false, "Generates policy report when passed (default policyviolation)")
	cmd.Flags().StringVarP(&applyCommandConfig.OutputFormat, "output-format", "", "yaml", "Output format: json or yaml for policy reports/exceptions, json for --explain, or table for evaluation results")
	cmd.Flags().StringVarP(&applyCommandConfig.Namespace, "namespace", "n", "", "Optional Policy parameter passed with cluster flag")
	cmd.Flags().BoolVarP(&applyCommandConfig.Stdin, "stdin", "i", false, "Optional mutate policy parameter to pipe directly through to kubectl")
	cmd.Flags().BoolVar(&applyCommandConfig.RegistryAccess, "registry", false, "If set to true, access the image registry using local docker credentials to populate external data")
	cmd.Flags().StringVar(&applyCommandConfig.KubeConfig, "kubeconfig", "", "path to kubeconfig file with authorization and master location information")
	cmd.Flags().StringVar(&applyCommandConfig.Context, "context", "", "The name of the kubeconfig context to use")
	cmd.Flags().StringVarP(&applyCommandConfig.GitBranch, "git-branch", "b", "", "test git repository branch")
	cmd.Flags().StringVar(&applyCommandConfig.GitUsername, "username", "", "Username for connecting to git repository")
	cmd.Flags().StringVar(&applyCommandConfig.GitPassword, "password", "", "Password for connecting to git repository")
	cmd.Flags().BoolVar(&applyCommandConfig.Explain, "explain", false, "Print how each ValidatingPolicy, MutatingPolicy, GeneratingPolicy, ImageValidatingPolicy and DeletingPolicy reached its result: whether it applied, its match conditions, variables, the images it checked, and its validations, the mutations it ran, the generate entries it ran or its delete conditions. The trace prints the values the expressions read, including resource fields and variables; values that may come from a Secret are shown as (redacted), but treat the output as sensitive. With --output-format json, the traces and the summary are written as one JSON document (a trace.kyverno.io/v1alpha1 DecisionList), and everything else apply prints goes to standard error; if apply stops on an error, the document holds the decisions made before it and the error")
	cmd.Flags().BoolVar(&applyCommandConfig.AuditWarn, "audit-warn", false, "Treat audit-only ValidatingPolicy and ImageValidatingPolicy violations as warnings (counted as warn; by default exit 0)")
	cmd.Flags().IntVar(&applyCommandConfig.warnExitCode, "warn-exit-code", 0, "Set the exit code for warnings; if failures or errors are found, will exit 1")
	cmd.Flags().BoolVar(&applyCommandConfig.warnNoPassed, "warn-no-pass", false, "Specify if warning exit code should be raised if no objects satisfied a policy; can be used together with --warn-exit-code flag")
	cmd.Flags().BoolVar(&applyCommandConfig.warningsAsErrors, "warnings-as-errors", false, "Treat deprecation warnings as errors")
	cmd.Flags().BoolVar(&removeColor, "remove-color", false, "Remove any color from output")
	cmd.Flags().BoolVar(&detailedResults, "detailed-results", false, "If set to true, display detailed results")
	cmd.Flags().BoolVarP(&table, "table", "t", false, "Show results in table format")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.ParamResources, "parameter-resource", "", []string{}, "Path to resource files that act as ValidatingAdmissionPolicy/MutatingAdmissionPolicy parameters")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.Exception, "exception", "e", nil, "Policy exception to be considered when evaluating policies against resources")
	cmd.Flags().StringSliceVarP(&applyCommandConfig.Exception, "exceptions", "", nil, "Policy exception to be considered when evaluating policies against resources")
	cmd.Flags().BoolVar(&applyCommandConfig.ContinueOnFail, "continue-on-fail", false, "If set to true, will continue to apply policies on the next resource upon failure to apply to the current resource instead of exiting out")
	cmd.Flags().BoolVarP(&applyCommandConfig.inlineExceptions, "exceptions-with-resources", "", false, "Evaluate policy exceptions from the resources path")
	cmd.Flags().BoolVarP(&applyCommandConfig.exceptionsWithinResources, "exceptions-within-resources", "", false, "Evaluate policy exceptions from the resources path")
	cmd.Flags().BoolVarP(&applyCommandConfig.exceptionsWithinPolicies, "exceptions-within-policies", "", false, "Evaluate policy exceptions from the policies path")
	cmd.Flags().BoolVarP(&applyCommandConfig.GenerateExceptions, "generate-exceptions", "", false, "Generate policy exceptions for each violation")
	cmd.Flags().DurationVarP(&applyCommandConfig.GeneratedExceptionTTL, "generated-exception-ttl", "", time.Hour*24*30, "Default TTL for generated exceptions")
	cmd.Flags().BoolVarP(&applyCommandConfig.ClusterWideResources, "cluster-wide-resources", "", false, "If set to true, will apply policies to cluster-wide resources")

	cmd.Flags().IntVar(&applyCommandConfig.Concurrent, "concurrent", 1, "Number of concurrent workers for resource loading")
	cmd.Flags().IntVar(&applyCommandConfig.BatchSize, "batch-size", 100, "Number of resources to fetch per API call")
	cmd.Flags().BoolVar(&applyCommandConfig.ContinueOnError, "continue-on-error", true, "Continue processing despite resource loading errors")
	cmd.Flags().BoolVar(&applyCommandConfig.ShowPerformance, "show-performance", false, "Show resource loading performance metrics")
	cmd.Flags().StringSliceVar(&applyCommandConfig.CrdPaths, "crd-paths", []string{}, "List of paths to CRD files to be used for apply command")
	cmd.Flags().StringSliceVar(&applyCommandConfig.CrdPaths, "crd-path", nil, "Deprecated: use --crd-paths instead")
	_ = cmd.Flags().MarkDeprecated("crd-path", "use --crd-paths instead")
	return cmd
}

// applyCommandHelper coordinates loading, validating, and applying policies and resources,
// returning aggregated result counts, parsed resources, skipped policies, and engine responses.
func (c *ApplyCommandConfig) applyCommandHelper(ctx context.Context, out io.Writer) (*processor.ResultCounts, []*unstructured.Unstructured, SkippedInvalidPolicies, []engineapi.EngineResponse, error) {
	var skippedInvalidPolicies SkippedInvalidPolicies
	c.deprecationWarnings = nil
	c.decisions = nil
	c.decisionMap = nil
	err := c.checkArguments()
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}
	crdProcessor := data.NewCRDProcessor(nil)
	data.InjectProcessor(crdProcessor)

	var userInfo *kyvernov2.RequestInfo
	if c.UserInfoPath != "" {
		info, err := userinfo.Load(nil, c.UserInfoPath, "")
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("failed to load request info (%w)", err)
		}
		deprecations.CheckUserInfo(out, c.UserInfoPath, info)
		userInfo = &info.RequestInfo
	}
	variables, err := variables.New(out, nil, "", c.ValuesFile, nil, c.Variables...)
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("failed to decode yaml (%w)", err)
	}
	if _, err := processor.NormalizeValuesOperation(variables.GlobalOperation()); err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}
	var store store.Store

	celpolexs, vaps, vapBindings, maps, mapBindings, vps, ivps, gps, dps, mps, envoyPols, httpPols, err := c.loadPolicies(ctx, out)
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}
	if err := c.failOnDeprecationWarnings(); err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}
	genericPolicies := make([]engineapi.GenericPolicy, 0, len(vaps)+len(vps)+len(ivps)+len(gps)+len(dps))
	for _, pol := range vaps {
		genericPolicies = append(genericPolicies, engineapi.NewValidatingAdmissionPolicy(&pol))
	}
	for _, pol := range maps {
		genericPolicies = append(genericPolicies, engineapi.NewMutatingAdmissionPolicy(&pol))
	}
	for _, pol := range vps {
		genericPolicies = append(genericPolicies, engineapi.NewValidatingPolicyFromLike(pol))
	}
	for _, pol := range ivps {
		genericPolicies = append(genericPolicies, engineapi.NewImageValidatingPolicyFromLike(pol))
	}
	for _, pol := range gps {
		genericPolicies = append(genericPolicies, engineapi.NewGeneratingPolicyFromLike(pol))
	}
	for i := range dps {
		genericPolicies = append(genericPolicies, engineapi.NewDeletingPolicyFromLike(dps[i]))
	}
	for i := range mps {
		genericPolicies = append(genericPolicies, engineapi.NewMutatingPolicyFromLike(mps[i]))
	}
	var targetResources []*unstructured.Unstructured
	if len(c.TargetResourcePaths) > 0 {
		targetResources, _, err = c.loadResources(out, c.TargetResourcePaths, genericPolicies, nil)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, err
		}
	}
	var parameterResources []*unstructured.Unstructured
	if len(c.ParamResources) > 0 {
		parameterResources, _, err = c.loadResources(out, c.ParamResources, genericPolicies, nil)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, err
		}
	}

	dClient, err := c.initStoreAndClusterClient(&store, append(targetResources, parameterResources...)...)
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}

	resources, jsonPayloads, err := c.loadResources(out, c.ResourcePaths, genericPolicies, dClient)
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}

	// Separate GlobalContextEntry resources from regular resources
	var gctxEntries []*kyvernov2.GlobalContextEntry
	resources, gctxEntries, err = extractGlobalContextEntries(resources)
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}
	c.recordGlobalContextEntryDeprecationWarnings(out, gctxEntries)

	if !c.Cluster && (len(resources)+len(targetResources)+len(parameterResources)) > 0 {
		dClient, err = createFakeClientFromResources(resources, targetResources, parameterResources)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("failed to create local resource client: %w", err)
		}
		store.AllowApiCall(true)

		if len(gctxEntries) > 0 && dClient != nil {
			gctxStore, err := buildGlobalContextStore(context.Background(), gctxEntries, dClient, jmespath.New(config.NewDefaultConfiguration(false)))
			if err != nil {
				return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("failed to build global context store: %w", err)
			}
			store.SetGlobalContextStore(gctxStore)
		}
	}

	var celExceptions []*policiesv1beta1.PolicyException
	// `kyverno apply` always hard-blocks legacy kyverno.io policy kinds -- no escape hatch, see #17485.
	if c.exceptionsWithinResources || c.inlineExceptions {
		results, err := exception.SelectFrom(resources)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("Error: failed to load exceptions (%s)", err)
		}
		celExceptions = results.CELExceptions
	} else {
		results, err := exception.Load(c.Exception...)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("Error: failed to load exceptions (%s)", err)
		}
		if results != nil {
			for _, warning := range results.Warnings {
				msg := fmt.Sprintf("Warning: %s", warning)
				fmt.Fprintln(out, msg)
				c.deprecationWarnings = append(c.deprecationWarnings, msg)
			}
			celExceptions = results.CELExceptions
		}
	}
	if err := c.failOnDeprecationWarnings(); err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}

	if c.exceptionsWithinPolicies {
		celExceptions = append(celExceptions, celpolexs...)
	}

	if !c.Stdin && !c.PolicyReport && !c.GenerateExceptions {
		var policyRulesCount int
		policyRulesCount += len(vaps)
		policyRulesCount += len(vps)
		policyRulesCount += len(ivps)
		policyRulesCount += len(maps)
		policyRulesCount += len(gps)
		policyRulesCount += len(dps)
		policyRulesCount += len(mps)
		policyRulesCount += len(envoyPols)
		policyRulesCount += len(httpPols)
		exceptionsCount := len(celExceptions)
		resourceCount := len(resources) + len(jsonPayloads)
		if exceptionsCount > 0 {
			fmt.Fprintf(out, "\nApplying %d policy rule(s) to %d resource(s) with %d exception(s)...\n", policyRulesCount, resourceCount, exceptionsCount)
		} else {
			fmt.Fprintf(out, "\nApplying %d policy rule(s) to %d resource(s)...\n", policyRulesCount, resourceCount)
		}
	}
	envoyRequests := make([]*authv3.CheckRequest, 0, len(c.EnvoyPayloadPaths))
	for _, path := range c.EnvoyPayloadPaths {
		request, err := processor.LoadEnvoyRequests(path)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("failed to parse envoy payload from %s: %w", path, err)
		}
		envoyRequests = append(envoyRequests, request)
	}
	httpRequests := make([]*authzhttp.CheckRequest, 0, len(c.HTTPPayloadPaths))
	for _, path := range c.HTTPPayloadPaths {
		request, err := processor.LoadHTTPRequests(path)
		if err != nil {
			return nil, nil, skippedInvalidPolicies, nil, fmt.Errorf("failed to parse HTTP payload from %s: %w", path, err)
		}
		httpRequests = append(httpRequests, request)
	}

	// Create output files only after loading inputs to avoid truncating existing files on load errors.
	mutateLogPathIsDir, err := c.getMutateLogPathIsDir()
	if err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}
	if err := c.cleanPreviousContent(mutateLogPathIsDir); err != nil {
		return nil, nil, skippedInvalidPolicies, nil, err
	}

	nsResolver := processor.GetNamespaceResolver(variables, dClient, c.Cluster)
	rc, resources1, responses1, err := c.applyPolicies(
		out,
		&store,
		variables,
		vaps,
		vapBindings,
		vps,
		gps,
		mps,
		maps,
		mapBindings,
		resources,
		parameterResources,
		jsonPayloads,
		celExceptions,
		&skippedInvalidPolicies,
		dClient,
		userInfo,
		mutateLogPathIsDir,
		nsResolver,
	)
	if err != nil {
		return rc, resources1, skippedInvalidPolicies, responses1, err
	}
	responses4, err := c.applyImageValidatingPolicies(out, ivps, jsonPayloads, resources1, celExceptions, nsResolver, userInfo, rc, dClient, variables.GlobalOperation())
	if err != nil {
		return rc, resources1, skippedInvalidPolicies, responses4, err
	}

	responses5, err := c.applyDeletingPolicies(out, dps, resources1, celExceptions, nsResolver, rc, dClient, "resource")
	if err != nil {
		return rc, resources1, skippedInvalidPolicies, responses4, err
	}

	responses6, err := c.applyDeletingPolicies(out, dps, jsonPayloads, celExceptions, nsResolver, rc, dClient, "json")
	if err != nil {
		return rc, resources1, skippedInvalidPolicies, responses4, err
	}

	authzProcessor := processor.NewAuthzProcessor(rc, dClient, httpPols, envoyPols, c.AuditWarn)

	httpResponses, err := authzProcessor.ApplyHTTPPolicies(httpRequests)
	if err != nil {
		return rc, resources1, skippedInvalidPolicies, responses4, err
	}

	envoyResponses, err := authzProcessor.ApplyEnvoyPolicies(envoyRequests)
	if err != nil {
		return rc, resources1, skippedInvalidPolicies, responses4, err
	}

	responses := make([]engineapi.EngineResponse, 0, len(responses1)+len(responses4)+len(responses5)+len(responses6)+len(httpResponses)+len(envoyResponses))
	responses = append(responses, responses1...)
	responses = append(responses, responses4...)
	responses = append(responses, responses5...)
	responses = append(responses, responses6...)
	responses = append(responses, httpResponses...)
	responses = append(responses, envoyResponses...)
	return rc, resources1, skippedInvalidPolicies, responses, nil
}

func (c *ApplyCommandConfig) getMutateLogPathIsDir() (bool, error) {
	if c.OutputDir != "" || c.OutputFile != "" {
		isDir := c.OutputDir != ""
		c.MutateLogPath = c.OutputFile
		if isDir {
			c.MutateLogPath = c.OutputDir
		}
		if info, err := os.Stat(c.MutateLogPath); err == nil && info.IsDir() != isDir {
			return false, fmt.Errorf("output destination %q has the wrong type", c.MutateLogPath)
		}
		return isDir, createFileOrFolder(c.MutateLogPath, isDir)
	}
	mutateLogPathIsDir, err := checkMutateLogPath(c.MutateLogPath)
	if err != nil {
		return false, fmt.Errorf("failed to create file/folder (%w)", err)
	}
	return mutateLogPathIsDir, nil
}

func (c *ApplyCommandConfig) applyPolicies(
	out io.Writer,
	store *store.Store,
	vars *variables.Variables,
	vaps []admissionregistrationv1.ValidatingAdmissionPolicy,
	vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	vpols []policiesv1beta1.ValidatingPolicyLike,
	gpols []policiesv1beta1.GeneratingPolicyLike,
	mpols []policiesv1beta1.MutatingPolicyLike,
	maps []admissionregistrationv1beta1.MutatingAdmissionPolicy,
	mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	resources []*unstructured.Unstructured,
	parameterResources []*unstructured.Unstructured,
	jsonPayloads []*unstructured.Unstructured,
	celExceptions []*policiesv1beta1.PolicyException,
	skipInvalidPolicies *SkippedInvalidPolicies,
	dClient dclient.Interface,
	userInfo *kyvernov2.RequestInfo,
	mutateLogPathIsDir bool,
	nsResolver celengine.NamespaceResolver,
) (*processor.ResultCounts, []*unstructured.Unstructured, []engineapi.EngineResponse, error) {
	if vars != nil {
		vars.SetInStore(store)
	}
	var rc processor.ResultCounts
	var responses []engineapi.EngineResponse

	params := make([]runtime.Object, len(parameterResources))
	for i, p := range parameterResources {
		params[i] = p
	}

	crdPreloaded := false
	crdPreloadFailed := false
	if len(c.CrdPaths) > 0 {
		crdPreloaded = true
		for _, crdPath := range c.CrdPaths {
			if strings.TrimSpace(crdPath) == "" {
				continue
			}
			if err := common.LoadCrdsFromPath(crdPath); err != nil {
				if !c.ContinueOnFail {
					return &rc, resources, responses, err
				}
				log.Log.V(2).Info(fmt.Sprintf("failed to load CRDs from %s: %v", crdPath, err))
				rc.IncrementError(1)
				crdPreloaded = false
				crdPreloadFailed = true
				break
			}
		}
	}

	var restMapper meta.RESTMapper
	var contextProvider libs.Context
	var vpolProvider vpolengine.Provider
	var vpolProviderErr error
	var vpolJSONProvider vpolengine.Provider
	var vpolJSONProviderErr error
	var mpolProvider mpolengine.Provider
	var mpolProviderErr error

	if !crdPreloadFailed && (len(resources) > 0 || len(jsonPayloads) > 0) && (len(vpols) != 0 || len(gpols) != 0 || len(mpols) != 0) {
		var err error
		restMapper, err = utils.GetRESTMapper(dClient)
		if err != nil {
			if !c.ContinueOnFail {
				return &rc, resources, responses, err
			}
			rc.IncrementError(1)
		} else {
			contextProvider, err = processor.NewContextProvider(dClient, restMapper, nil, c.ContextPath, true, !c.Cluster, nil, store.GetHTTPMockIndex())
			if err != nil {
				if !c.ContinueOnFail {
					return &rc, resources, responses, err
				}
				rc.IncrementError(1)
				contextProvider = nil
			} else {
				if len(vpols) != 0 {
					compiler := vpolcompiler.NewCompilerWithTrace(c.Explain)
					var jsonPolicies []policiesv1beta1.ValidatingPolicyLike
					var k8sPolicies []policiesv1beta1.ValidatingPolicyLike
					for i := range vpols {
						pol := vpols[i]
						if pol.GetValidatingPolicySpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
							jsonPolicies = append(jsonPolicies, pol)
						} else {
							k8sPolicies = append(k8sPolicies, pol)
						}
					}
					if len(k8sPolicies) > 0 && len(resources) > 0 {
						vpolProvider, err = vpolengine.NewProvider(compiler, k8sPolicies, celExceptions, celengine.ExceptionScopeAll)
						if err != nil {
							if !c.ContinueOnFail {
								return &rc, resources, responses, err
							}
							vpolProvider = nil
							vpolProviderErr = err
						}
					}
					if len(jsonPolicies) > 0 {
						vpolJSONProvider, err = vpolengine.NewProvider(compiler, jsonPolicies, celExceptions, celengine.ExceptionScopeAll)
						if err != nil {
							if !c.ContinueOnFail {
								return &rc, resources, responses, err
							}
							vpolJSONProvider = nil
							vpolJSONProviderErr = err
						}
					}
				}

				if len(mpols) != 0 {
					compiler := mpolcompiler.NewCompilerWithTrace(c.Explain)
					toCompile := slices.DeleteFunc(slices.Clone(mpols), func(policy policiesv1beta1.MutatingPolicyLike) bool {
						if policy.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
							return len(jsonPayloads) == 0
						}
						return len(resources) == 0
					})
					mpolProvider, err = mpolengine.NewProvider(compiler, toCompile, celExceptions, contextProvider, celengine.ExceptionScopeAll)
					if err != nil {
						if !c.ContinueOnFail {
							return &rc, resources, responses, err
						}
						mpolProvider = nil
						mpolProviderErr = err
					}
				}
			}
		}
	}

	if nsResolver == nil {
		nsResolver = processor.GetNamespaceResolver(vars, dClient, c.Cluster)
	}

	for _, resource := range resources {
		processor := processor.PolicyProcessor{
			NamespaceResolver:                 nsResolver,
			Store:                             store,
			ValidatingAdmissionPolicies:       vaps,
			ValidatingAdmissionPolicyBindings: vapBindings,
			ValidatingPolicies:                vpols,
			GeneratingPolicies:                gpols,
			MutatingPolicies:                  mpols,
			MutatingAdmissionPolicies:         maps,
			MutatingAdmissionPolicyBindings:   mapBindings,
			Resource:                          *resource,
			CELExceptions:                     celExceptions,
			MutateLogPath:                     c.MutateLogPath,
			MutateLogPathIsDir:                mutateLogPathIsDir,
			ParameterResources:                params,
			Variables:                         vars,
			ContextPath:                       c.ContextPath,
			UserInfo:                          userInfo,
			PolicyReport:                      c.PolicyReport,
			NamespaceSelectorMap:              vars.NamespaceSelectors(),
			Stdin:                             c.Stdin,
			Rc:                                &rc,
			PrintPatchResource:                true,
			Cluster:                           c.Cluster,
			Client:                            dClient,
			AuditWarn:                         c.AuditWarn,
			Explain:                           c.Explain,
			TraceSink:                         c.traceSink(out),
			Subresources:                      vars.Subresources(),
			Out:                               out,
			CrdPaths:                          c.CrdPaths,
			CrdPreloaded:                      crdPreloaded,
			RESTMapper:                        restMapper,
			ContextProvider:                   contextProvider,
			VpolProvider:                      vpolProvider,
			VpolProviderErr:                   vpolProviderErr,
			VpolJSONProvider:                  vpolJSONProvider,
			VpolJSONProviderErr:               vpolJSONProviderErr,
			MpolProvider:                      mpolProvider,
			MpolProviderErr:                   mpolProviderErr,
		}
		ers, err := processor.ApplyPoliciesOnResource()
		if err != nil {
			errOut := err
			if resource.GetKind() == "Secret" {
				errOut = errors.New("(redacted)")
			}
			if c.ContinueOnFail {
				log.Log.V(2).Info(fmt.Sprintf("failed to apply policies on resource %s (%s)\n", resource.GetName(), errOut.Error()))
				continue
			}
			if resource.GetKind() == "Secret" {
				return &rc, resources, responses, fmt.Errorf("failed to apply policies on resource %s (%w)", resource.GetName(), errOut)
			}
			return &rc, resources, responses, fmt.Errorf("failed to apply policies on resource %s (%w)", resource.GetName(), err)
		}
		responses = append(responses, ers...)
	}
	for _, resource := range jsonPayloads {
		processor := processor.PolicyProcessor{
			NamespaceResolver:                 nsResolver,
			Store:                             store,
			ValidatingAdmissionPolicies:       vaps,
			ValidatingAdmissionPolicyBindings: vapBindings,
			ValidatingPolicies:                vpols,
			MutatingPolicies:                  mpols,
			MutatingAdmissionPolicies:         maps,
			MutatingAdmissionPolicyBindings:   mapBindings,
			JsonPayload:                       *resource,
			CELExceptions:                     celExceptions,
			MutateLogPath:                     c.MutateLogPath,
			MutateLogPathIsDir:                mutateLogPathIsDir,
			Variables:                         vars,
			ContextPath:                       c.ContextPath,
			UserInfo:                          userInfo,
			PolicyReport:                      c.PolicyReport,
			NamespaceSelectorMap:              vars.NamespaceSelectors(),
			Stdin:                             c.Stdin,
			Rc:                                &rc,
			PrintPatchResource:                true,
			Cluster:                           c.Cluster,
			Client:                            dClient,
			AuditWarn:                         c.AuditWarn,
			Explain:                           c.Explain,
			TraceSink:                         c.traceSink(out),
			Subresources:                      vars.Subresources(),
			Out:                               out,
			CrdPaths:                          c.CrdPaths,
			CrdPreloaded:                      crdPreloaded,
			RESTMapper:                        restMapper,
			ContextProvider:                   contextProvider,
			VpolProvider:                      vpolProvider,
			VpolProviderErr:                   vpolProviderErr,
			VpolJSONProvider:                  vpolJSONProvider,
			VpolJSONProviderErr:               vpolJSONProviderErr,
			MpolProvider:                      mpolProvider,
			MpolProviderErr:                   mpolProviderErr,
		}
		ers, err := processor.ApplyPoliciesOnResource()
		if err != nil {
			errOut := err
			if resource.GetKind() == "Secret" {
				errOut = errors.New("(redacted)")
			}
			if c.ContinueOnFail {
				log.Log.V(2).Info(fmt.Sprintf("failed to apply policies on resource %s (%s)\n", resource.GetName(), errOut.Error()))
				continue
			}
			if resource.GetKind() == "Secret" {
				return &rc, resources, responses, fmt.Errorf("failed to apply policies on resource %s (%w)", resource.GetName(), errOut)
			}
			return &rc, resources, responses, fmt.Errorf("failed to apply policies on resource %s (%w)", resource.GetName(), err)
		}
		responses = append(responses, ers...)
		*resource = processor.JsonPayload
	}
	return &rc, resources, responses, nil
}

// applyImageValidatingPolicies evaluates image validating policies against target resources,
// updating result counts and returning engine responses.
func (c *ApplyCommandConfig) applyImageValidatingPolicies(
	out io.Writer,
	ivps []policiesv1beta1.ImageValidatingPolicyLike,
	jsonPayloads []*unstructured.Unstructured,
	resources []*unstructured.Unstructured,
	celExceptions []*policiesv1beta1.PolicyException,
	namespaceProvider func(string) *corev1.Namespace,
	userInfo *kyvernov2.RequestInfo,
	rc *processor.ResultCounts,
	dclient dclient.Interface,
	operation string,
) ([]engineapi.EngineResponse, error) {
	if len(ivps) == 0 {
		return nil, nil
	}

	var lister corev1listers.SecretLister
	if dclient != nil {
		kubeClient := dclient.GetKubeClient()
		informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)

		stopCh := make(chan struct{})
		// This informer will automatically die at the end of this function and that's ok,
		// we don't care about it past applying image validating policies anyways
		defer close(stopCh)
		secretsInformer := informerFactory.Core().V1().Secrets()
		informerFactory.Start(stopCh)
		informerFactory.WaitForCacheSync(stopCh)

		lister = secretsInformer.Lister()
	}

	restMapper, err := utils.GetRESTMapper(dclient)
	if err != nil {
		return nil, err
	}
	contextProvider, err := processor.NewContextProvider(dclient, restMapper, nil, c.ContextPath, c.RegistryAccess, !c.Cluster, nil, nil)
	if err != nil {
		if !c.ContinueOnFail {
			return nil, err
		}
		log.Log.V(2).Info(fmt.Sprintf("failed to initialize context for image validating policies: %v", err))
		if rc != nil {
			rc.IncrementError(1)
		}
		return nil, nil
	}

	// Compilation captures the CLI library defaults, so initialize them first.
	provider, err := ivpolengine.NewProvider(eval.NewCompilerWithTrace(lister, c.Explain), ivps, celExceptions, celengine.ExceptionScopeAll)
	if err != nil {
		return nil, err
	}

	engine := ivpolengine.NewEngine(
		provider,
		namespaceProvider,
		matching.NewMatcher(),
		lister,
		nil,
		config.NewDefaultConfiguration(false),
	)

	responses := make([]engineapi.EngineResponse, 0)
	for _, resource := range resources {
		gvk := resource.GroupVersionKind()
		mapping, err := restMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			log.Log.Error(err, "failed to map gvk to gvr", "gkv", gvk)
			if c.ContinueOnFail {
				continue
			}
			return responses, fmt.Errorf("failed to map gvk to gvr %s (%v)\n", gvk, err)
		}
		gvr := mapping.Resource
		var user authenticationv1.UserInfo
		if userInfo != nil {
			user = userInfo.AdmissionUserInfo
		}
		op, object, oldObject := processor.AdmissionRequestShape(operation, resource)
		request := celengine.Request(
			contextProvider,
			resource.GroupVersionKind(),
			gvr,
			"",
			resource.GetName(),
			resource.GetNamespace(),
			op,
			user,
			object,
			oldObject,
			false,
			nil,
		)
		engineResponse, err := engine.HandleValidating(context.TODO(), request, nil)
		if err != nil {
			errOut := err
			hasSecret := resource.GetKind() == "Secret"
			if !hasSecret {
				for _, p := range engineResponse.Policies {
					if trace.HasSecret(p.Trace) {
						hasSecret = true
						break
					}
				}
			}
			if hasSecret {
				errOut = errors.New("(redacted)")
			}
			if c.ContinueOnFail {
				fmt.Fprintf(out, "failed to apply image validating policies on resource %s (%v)\n", resource.GetName(), errOut)
				continue
			}
			if hasSecret {
				return responses, fmt.Errorf("failed to apply image validating policies on resource %s: %w", resource.GetName(), errOut)
			}
			return responses, fmt.Errorf("failed to apply image validating policies on resource %s (%w)", resource.GetName(), err)
		}
		resp := engineapi.EngineResponse{
			Resource:       *resource,
			PolicyResponse: engineapi.PolicyResponse{},
		}

		for _, r := range engineResponse.Policies {
			c.printTrace(out, r.Trace)
			if r.Result.Name() == "" {
				// a traced policy that did not apply, or that a match condition skipped: it is only
				// returned for its trace and has no result, like the untraced run, which omits it
				continue
			}
			resp.PolicyResponse.Rules = []engineapi.RuleResponse{r.Result}
			resp = resp.WithPolicy(engineapi.NewImageValidatingPolicyFromLike(r.Policy))
			rc.AddValidatingPolicyResponse(c.AuditWarn, resp)
			responses = append(responses, resp)
		}
	}

	ivpols := make([]*eval.CompiledImageValidatingPolicy, 0)
	pMap := make(map[string]policiesv1beta1.ImageValidatingPolicyLike)

	for i := range ivps {
		p := ivps[i]
		pMap[p.GetName()] = p
		ivpols = append(ivpols, &eval.CompiledImageValidatingPolicy{Policy: p})
	}

	for _, json := range jsonPayloads {
		result, err := eval.EvaluateWithTrace(context.TODO(), ivpols, json.Object, nil, nil, lister, c.Explain)
		hasSecret := json.GetKind() == "Secret"
		// before the error is handled, so a policy that errored still shows how far it got
		for _, name := range slices.Sorted(maps.Keys(result)) {
			if rslt := result[name]; rslt != nil {
				if rslt.Trace != nil {
					if rslt.Trace.ResourceKind == "" {
						rslt.Trace.ResourceKind = json.GetKind()
					}
					if rslt.Trace.ResourceName == "" {
						rslt.Trace.ResourceName = json.GetName()
					}
					if rslt.Trace.ResourceNamespace == "" {
						rslt.Trace.ResourceNamespace = json.GetNamespace()
					}
					if rslt.Trace.ResourceKind == "Secret" || trace.HasSecret(rslt.Trace) {
						hasSecret = true
					}
				}
				c.printTrace(out, rslt.Trace)
			}
		}
		if err != nil {
			errOut := err
			if hasSecret {
				errOut = errors.New("(redacted)")
			}
			if c.ContinueOnFail {
				fmt.Fprintf(out, "failed to apply image validating policies on JSON payload: %v\n", errOut)
				continue
			}
			if hasSecret {
				return responses, fmt.Errorf("failed to apply image validating policies on JSON payload: %w", errOut)
			}
			return responses, fmt.Errorf("failed to apply image validating policies on JSON payload: %w", err)
		}
		resp := engineapi.EngineResponse{
			Resource:       *json,
			PolicyResponse: engineapi.PolicyResponse{},
		}
		for p, rslt := range result {
			if rslt == nil || rslt.Skipped {
				// a match condition excluded the payload, so there is nothing to report
				continue
			}
			if rslt.Error != nil {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RuleError("evaluation", engineapi.ImageVerify, "failed to evaluate policy for JSON", rslt.Error, nil),
				}
			} else if rslt.Result {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RulePass(p, engineapi.ImageVerify, "success", nil),
				}
			} else {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RuleFail(p, engineapi.ImageVerify, rslt.Message, rslt.AuditAnnotations),
				}
			}
			resp = resp.WithPolicy(engineapi.NewImageValidatingPolicyFromLike(pMap[p]))
			rc.AddValidatingPolicyResponse(c.AuditWarn, resp)
			responses = append(responses, resp)
		}
	}
	return responses, nil
}

// explainJSON reports whether the traces are written as one JSON document, with --explain
// --output-format json.
func (c *ApplyCommandConfig) explainJSON() bool {
	return c.Explain && c.OutputFormat == "json"
}

// traceSink returns what the policy processor hands each decision trace to instead of printing
// it: printTrace with --explain --output-format json, or recorded trace printing with --explain,
// nil otherwise.
func (c *ApplyCommandConfig) traceSink(out io.Writer) func(*trace.Decision) {
	if !c.Explain {
		return nil
	}
	if c.explainJSON() {
		return func(d *trace.Decision) { c.printTrace(nil, d) }
	}
	return func(d *trace.Decision) {
		c.recordDecision(d)
		fmt.Fprintln(out)
		trace.Render(out, d)
		fmt.Fprintln(out)
	}
}

// explainAsJSON runs apply with --explain --output-format json. Standard output then carries only
// the decisions and the summary, as one trace.DecisionList, so that it can be parsed; everything
// apply prints otherwise, its warnings, the mutated and generated resources and why it exits,
// goes to standard error instead. When apply stops on an error, the list still holds the
// decisions made before it, and the error, rather than standard output being left empty; the
// command fails with the error as it does without --output-format json. Arguments that cannot
// be used together are rejected before anything is written, as they are without it.
func (c *ApplyCommandConfig) explainAsJSON(cmd *cobra.Command) error {
	if err := c.checkArguments(); err != nil {
		return err
	}
	// the decisions of an earlier run of the same command are not this run's
	c.decisions = nil
	c.decisionMap = nil
	stderr := cmd.ErrOrStderr()
	rc, _, skipInvalidPolicies, _, err := c.applyCommandHelper(cmd.Context(), stderr)
	if err != nil {
		if printErr := printDecisions(cmd.OutOrStdout(), c.decisions, rc, err); printErr != nil {
			return printErr
		}
		return err
	}
	cmd.SilenceErrors = true
	printSkippedAndInvalidPolicies(stderr, skipInvalidPolicies)
	if err := printDecisions(cmd.OutOrStdout(), c.decisions, rc, nil); err != nil {
		return err
	}
	return exit(stderr, rc, c.warnExitCode, c.warnNoPassed)
}

// printTrace prints one decision trace, or with --output-format json keeps it for printDecisions.
// It does nothing unless --explain is set and the policy was traced, so it is safe to call for
// every response.
func (c *ApplyCommandConfig) printTrace(out io.Writer, d *trace.Decision) {
	if !c.Explain || d == nil {
		return
	}
	c.recordDecision(d)
	if c.explainJSON() {
		return
	}
	trace.Render(out, d)
	fmt.Fprintln(out)
}

func (c *ApplyCommandConfig) recordDecision(d *trace.Decision) {
	if d == nil {
		return
	}
	c.decisions = append(c.decisions, d)
	if c.decisionMap == nil {
		c.decisionMap = make(map[string]*trace.Decision)
	}
	key := decisionKey(d.PolicyKind, d.PolicyName, d.ResourceKind, d.ResourceNamespace, d.ResourceName)
	c.decisionMap[key] = d
}

func decisionKey(policyKind, policyName, resourceKind, resourceNamespace, resourceName string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", policyKind, policyName, resourceKind, resourceNamespace, resourceName)
}

func hasCustomExtractors(policy engineapi.GenericPolicy) bool {
	if policy == nil {
		return false
	}
	ivp := policy.AsImageValidatingPolicyLike()
	if ivp == nil {
		return false
	}
	spec := ivp.GetSpec()
	if spec == nil {
		return false
	}
	return len(spec.ImageExtractors) > 0 || spec.EvaluationMode() == policieskyvernoio.EvaluationModeJSON
}

func hasDynamicMessageExpression(policy engineapi.GenericPolicy) bool {
	if policy == nil {
		return false
	}
	if vp := policy.AsValidatingPolicyLike(); vp != nil {
		spec := vp.GetSpec()
		if spec != nil {
			for _, v := range spec.Validations {
				if v.MessageExpression != "" {
					return true
				}
			}
		}
	}
	if ivp := policy.AsImageValidatingPolicyLike(); ivp != nil {
		spec := ivp.GetSpec()
		if spec != nil {
			for _, v := range spec.Validations {
				if v.MessageExpression != "" {
					return true
				}
			}
		}
	}
	return false
}

func (c *ApplyCommandConfig) shouldRedactRuleMessage(resp engineapi.EngineResponse, rule engineapi.RuleResponse) bool {
	if resp.Resource.GetKind() == "Secret" {
		return true
	}
	if hasCustomExtractors(resp.Policy()) {
		return true
	}
	if hasDynamicMessageExpression(resp.Policy()) {
		return true
	}
	if !c.Explain || len(c.decisionMap) == 0 {
		return false
	}
	var policyKind, policyName string
	if resp.Policy() != nil {
		policyKind = resp.Policy().GetKind()
		policyName = resp.Policy().GetName()
	}
	key := decisionKey(policyKind, policyName, resp.Resource.GetKind(), resp.Resource.GetNamespace(), resp.Resource.GetName())
	d := c.decisionMap[key]
	if d == nil {
		return false
	}
	if trace.ShouldRedactMessage(d) {
		return true
	}
	if rule.Status() == engineapi.RuleStatusError && trace.HasSecret(d) {
		return true
	}
	return false
}

func (c *ApplyCommandConfig) sanitizeUserFacingResponses(responses []engineapi.EngineResponse) []engineapi.EngineResponse {
	sanitized := make([]engineapi.EngineResponse, len(responses))
	for i, resp := range responses {
		rules := make([]engineapi.RuleResponse, len(resp.PolicyResponse.Rules))
		hasChange := false
		for j, rule := range resp.PolicyResponse.Rules {
			status := rule.Status()
			if (status == engineapi.RuleStatusFail || status == engineapi.RuleStatusError || status == engineapi.RuleStatusWarn) && c.shouldRedactRuleMessage(resp, rule) {
				rules[j] = rule.WithMessage("(redacted)")
				hasChange = true
			} else {
				rules[j] = rule
			}
		}
		if hasChange {
			resp.PolicyResponse.Rules = rules
		}
		sanitized[i] = resp
	}
	return sanitized
}

// applyDeletingPolicies evaluates deleting policies against target resources,
// updating result counts and returning engine responses.
func (c *ApplyCommandConfig) applyDeletingPolicies(
	out io.Writer,
	dps []policiesv1beta1.DeletingPolicyLike,
	resources []*unstructured.Unstructured,
	celExceptions []*policiesv1beta1.PolicyException,
	namespaceProvider func(string) *corev1.Namespace,
	rc *processor.ResultCounts,
	dclient dclient.Interface,
	payloadType string,
) ([]engineapi.EngineResponse, error) {
	if len(dps) == 0 || len(resources) == 0 {
		return nil, nil
	}

	restMapper, err := utils.GetRESTMapper(dclient)
	if err != nil {
		return nil, err
	}

	contextProvider, err := processor.NewContextProvider(dclient, restMapper, nil, c.ContextPath, c.RegistryAccess, !c.Cluster, nil, nil)
	if err != nil {
		if !c.ContinueOnFail {
			return nil, err
		}
		log.Log.V(2).Info(fmt.Sprintf("failed to initialize context for deleting policies: %v", err))
		if rc != nil {
			rc.IncrementError(1)
		}
		return nil, nil
	}

	// Compilation captures the CLI library defaults, so initialize them first.
	provider, err := dpolengine.NewProvider(dpolcompiler.NewCompilerWithTrace(c.Explain), dps, celExceptions, celengine.ExceptionScopeAll)
	if err != nil {
		return nil, err
	}

	engine := dpolengine.NewEngine(namespaceProvider, restMapper, contextProvider, matching.NewMatcher())

	policies, err := provider.Fetch(context.Background())
	if err != nil {
		return nil, err
	}

	responses := make([]engineapi.EngineResponse, 0)
	for _, resource := range resources {
		for _, dpol := range policies {
			genericPolicy := engineapi.NewDeletingPolicyFromLike(dpol.Policy)
			if genericPolicy == nil {
				return nil, fmt.Errorf("unsupported deleting policy type %T", dpol.Policy)
			}
			policyName := dpol.Policy.GetName()
			resp, err := engine.Handle(context.TODO(), dpol, *resource)
			// before the error and not-matched branches below, so their traces are printed too;
			// Trace is only ever set when the policy was compiled with --explain
			c.printTrace(out, resp.Trace)
			if err != nil {
				errOut := err
				if resource.GetKind() == "Secret" || trace.HasSecret(resp.Trace) {
					errOut = errors.New("(redacted)")
				}
				response := engineapi.NewEngineResponse(*resource, genericPolicy, nil)
				response = response.WithPolicyResponse(engineapi.PolicyResponse{Rules: []engineapi.RuleResponse{
					*engineapi.NewRuleResponse(policyName, engineapi.Deletion, errOut.Error(), engineapi.RuleStatusError, nil),
				}})

				responses = append(responses, response)
				rc.AddValidatingPolicyResponse(c.AuditWarn, response)

				if c.ContinueOnFail {
					fmt.Fprintf(out, "failed to apply deleting policies on %s: %v\n", payloadType, errOut)
					continue
				}
				if resource.GetKind() == "Secret" || trace.HasSecret(resp.Trace) {
					return responses, fmt.Errorf("failed to apply deleting policies on %s: %w", payloadType, errOut)
				}
				return responses, fmt.Errorf("failed to apply deleting policies on %s: %w", payloadType, err)
			}

			status := engineapi.RuleStatusPass
			message := fmt.Sprintf("%s matched", payloadType)
			if !resp.Match {
				if !resp.PolicyMatched {
					// The resource is not selected by the policy's matchConstraints
					// (resourceRules, objectSelector, namespaceSelector). Align with
					// the other CEL policy types (vpol/mpol), which emit no result
					// row for constraint-excluded resources.
					continue
				}
				status = engineapi.RuleStatusFail
				message = fmt.Sprintf("%s did not match", payloadType)
			}

			response := engineapi.NewEngineResponse(*resource, genericPolicy, nil)
			response = response.WithPolicyResponse(engineapi.PolicyResponse{Rules: []engineapi.RuleResponse{
				*engineapi.NewRuleResponse(policyName, engineapi.Deletion, message, status, nil),
			}})

			responses = append(responses, response)

			rc.AddValidatingPolicyResponse(c.AuditWarn, response)
		}
	}

	return responses, nil
}

func (c *ApplyCommandConfig) loadResources(out io.Writer, paths []string, policies []engineapi.GenericPolicy, dClient dclient.Interface) ([]*unstructured.Unstructured, []*unstructured.Unstructured, error) {
	resourceOptions := loader.ResourceOptions{
		Namespace:       c.Namespace,
		Concurrency:     c.Concurrent,
		BatchSize:       c.BatchSize,
		ContinueOnError: c.ContinueOnError,
		Timeout:         5 * time.Minute,
	}
	resources, err := common.GetResourceAccordingToResourcePath(out, nil, paths, c.Cluster, policies, dClient, c.Namespace, c.PolicyReport, c.ClusterWideResources, "", resourceOptions, c.ShowPerformance)
	if err != nil {
		return resources, nil, fmt.Errorf("failed to load resources (%w)", err)
	}
	resources = test.ProcessResources(resources)
	var jsonPayloads []*unstructured.Unstructured
	if len(c.JSONPaths) > 0 {
		for _, path := range c.JSONPaths {
			payload, err := payload.Load(path)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to load JSON payload (%w)", err)
			}

			object, ok := payload.(map[string]interface{})
			if !ok {
				return nil, nil, fmt.Errorf("JSON payload %s must be a top-level object", path)
			}
			jsonPayloads = append(jsonPayloads, &unstructured.Unstructured{Object: object})
		}
	}
	return resources, jsonPayloads, nil
}

func (c *ApplyCommandConfig) loadPolicies(ctx context.Context, out io.Writer) (
	[]*policiesv1beta1.PolicyException,
	[]admissionregistrationv1.ValidatingAdmissionPolicy,
	[]admissionregistrationv1.ValidatingAdmissionPolicyBinding,
	[]admissionregistrationv1beta1.MutatingAdmissionPolicy,
	[]admissionregistrationv1beta1.MutatingAdmissionPolicyBinding,
	[]policiesv1beta1.ValidatingPolicyLike,
	[]policiesv1beta1.ImageValidatingPolicyLike,
	[]policiesv1beta1.GeneratingPolicyLike,
	[]policiesv1beta1.DeletingPolicyLike,
	[]policiesv1beta1.MutatingPolicyLike,
	[]*policiesv1beta1.ValidatingPolicy, // Envoy policies
	[]*policiesv1beta1.ValidatingPolicy, // HTTP policies
	error,
) {
	// load policies
	var celExceptions []*policiesv1beta1.PolicyException
	var vaps []admissionregistrationv1.ValidatingAdmissionPolicy
	var vapBindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding
	var vps []policiesv1beta1.ValidatingPolicyLike
	var maps []admissionregistrationv1beta1.MutatingAdmissionPolicy
	var mapBindings []admissionregistrationv1beta1.MutatingAdmissionPolicyBinding
	var ivps []policiesv1beta1.ImageValidatingPolicyLike
	var gps []policiesv1beta1.GeneratingPolicyLike
	var dps []policiesv1beta1.DeletingPolicyLike
	var mps []policiesv1beta1.MutatingPolicyLike
	var envoyPols []*policiesv1beta1.ValidatingPolicy
	var httpPols []*policiesv1beta1.ValidatingPolicy
	for _, path := range c.PolicyPaths {
		if source.IsOCI(path) {
			tmpDir, cleanup, err := pull.ToTempDir(ctx, source.StripOCIPrefix(path), pull.NewKeychain())
			if err != nil {
				return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("failed to pull OCI bundle (%w)", err)
			}
			defer cleanup()
			path = tmpDir
		}
		isGit := source.IsGit(path)
		if isGit {
			gitSourceURL, err := url.Parse(path)
			if err != nil {
				return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("failed to load policies (%w)", err)
			}
			pathElems := strings.Split(gitSourceURL.Path[1:], "/")
			if len(pathElems) <= 1 {
				err := fmt.Errorf("invalid URL path %s - expected https://<any_git_source_domain>/:owner/:repository/:branch (without --git-branch flag) OR https://<any_git_source_domain>/:owner/:repository/:directory (with --git-branch flag)", gitSourceURL.Path)
				return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("failed to parse URL (%w)", err)
			}
			gitSourceURL.Path = strings.Join([]string{pathElems[0], pathElems[1]}, "/")
			repoURL := gitSourceURL.String()
			var gitPathToYamls string
			c.GitBranch, gitPathToYamls = common.GetGitBranchOrPolicyPaths(c.GitBranch, repoURL, path)
			fs := memfs.New()
			auth := &http.BasicAuth{
				Username: c.GitUsername,
				Password: c.GitPassword,
			}
			if _, err := c.cloneRepo(repoURL, fs, c.GitBranch, *auth); err != nil {
				log.Log.V(3).Info(fmt.Sprintf("failed to clone repository  %v as it is not valid", repoURL), "error", err)
				return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("failed to clone repository (%w)", err)
			}
			policyYamls, err := gitutils.ListYamls(fs, gitPathToYamls)
			if err != nil {
				return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("failed to list YAMLs in repository (%w)", err)
			}
			for _, policyYaml := range policyYamls {
				loaderResults, err := policy.Load(fs, "", policyYaml)
				if loaderResults != nil && loaderResults.NonFatalErrors != nil {
					for _, err := range loaderResults.NonFatalErrors {
						log.Log.Error(err.Error, "Non-fatal parsing error for single document")
					}
				}
				if err != nil {
					if pkgdeprecations.IsLegacyPolicyBlockError(err) {
						return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, err
					}
					continue
				}
				c.recordPolicyWarnings(out, loaderResults.Warnings)
				vaps = append(vaps, loaderResults.VAPs...)
				vapBindings = append(vapBindings, loaderResults.VAPBindings...)
				vps = append(vps, loaderResults.ValidatingPolicies...)
				maps = append(maps, loaderResults.MAPs...)
				mapBindings = append(mapBindings, loaderResults.MAPBindings...)
				ivps = append(ivps, loaderResults.ImageValidatingPolicies...)
				celExceptions = append(celExceptions, loaderResults.PolicyCelExceptions...)
				gps = append(gps, loaderResults.GeneratingPolicies...)
				dps = append(dps, loaderResults.DeletingPolicies...)
				mps = append(mps, loaderResults.MutatingPolicies...)
				envoyPols = append(envoyPols, loaderResults.EnvoyPolicies...)
				httpPols = append(httpPols, loaderResults.HTTPPolicies...)
			}
		} else {
			loaderResults, err := policy.Load(nil, "", path)
			if loaderResults != nil && loaderResults.NonFatalErrors != nil {
				for _, err := range loaderResults.NonFatalErrors {
					log.Log.Error(err.Error, "Non-fatal parsing error for single document")
				}
			}
			if err != nil && pkgdeprecations.IsLegacyPolicyBlockError(err) {
				return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, err
			}
			if err != nil {
				log.Log.V(3).Info("skipping invalid YAML file", "path", path, "error", err)
			} else {
				c.recordPolicyWarnings(out, loaderResults.Warnings)
				vaps = append(vaps, loaderResults.VAPs...)
				vapBindings = append(vapBindings, loaderResults.VAPBindings...)
				vps = append(vps, loaderResults.ValidatingPolicies...)
				maps = append(maps, loaderResults.MAPs...)
				mapBindings = append(mapBindings, loaderResults.MAPBindings...)
				ivps = append(ivps, loaderResults.ImageValidatingPolicies...)
				celExceptions = append(celExceptions, loaderResults.PolicyCelExceptions...)
				gps = append(gps, loaderResults.GeneratingPolicies...)
				dps = append(dps, loaderResults.DeletingPolicies...)
				mps = append(mps, loaderResults.MutatingPolicies...)
				envoyPols = append(envoyPols, loaderResults.EnvoyPolicies...)
				httpPols = append(httpPols, loaderResults.HTTPPolicies...)
			}
		}
	}
	return celExceptions, vaps, vapBindings, maps, mapBindings, vps, ivps, gps, dps, mps, envoyPols, httpPols, nil
}

func (c *ApplyCommandConfig) recordPolicyWarnings(out io.Writer, warnings []policy.LoaderWarning) {
	for _, warning := range warnings {
		msg := fmt.Sprintf("Warning: %s: %s", warning.Path, warning.Warning)
		fmt.Fprintln(out, msg)
		c.deprecationWarnings = append(c.deprecationWarnings, msg)
	}
}

// recordGlobalContextEntryDeprecationWarnings warns, once per GlobalContextEntry, about any
// projection still using jmesPath, routed through the same deprecationWarnings accumulator as
// every other CLI deprecation warning so --warnings-as-errors picks it up for free.
func (c *ApplyCommandConfig) recordGlobalContextEntryDeprecationWarnings(out io.Writer, gctxEntries []*kyvernov2.GlobalContextEntry) {
	for _, gce := range gctxEntries {
		var jmesPathFields []string
		path := field.NewPath("spec", "projections")
		for i, p := range gce.Spec.Projections {
			if p.JMESPath != "" {
				jmesPathFields = append(jmesPathFields, path.Index(i).Child("jmesPath").String())
			}
		}
		if len(jmesPathFields) == 0 {
			continue
		}
		msg := fmt.Sprintf("GlobalContextEntry %q: %s", gce.Name, pkgdeprecations.BuildProjectionWarning(jmesPathFields).Message)
		fmt.Fprintln(out, "Warning: "+msg)
		c.deprecationWarnings = append(c.deprecationWarnings, msg)
	}
}

func (c *ApplyCommandConfig) failOnDeprecationWarnings() error {
	if c.warningsAsErrors && len(c.deprecationWarnings) > 0 {
		return fmt.Errorf("found %d deprecation warning(s) and --warnings-as-errors is set", len(c.deprecationWarnings))
	}
	return nil
}

func (c *ApplyCommandConfig) initStoreAndClusterClient(store *store.Store, targetResources ...*unstructured.Unstructured) (dclient.Interface, error) {
	store.SetLocal(true)
	store.SetRegistryAccess(c.RegistryAccess)
	if c.Cluster {
		store.AllowApiCall(true)
	}
	var err error
	var dClient dclient.Interface

	if c.Cluster {
		restConfig, err := config.CreateClientConfigWithContext(c.KubeConfig, c.Context)
		if err != nil {
			return nil, err
		}
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create discovery client: %w", err)
		}
		if _, err := discoveryClient.ServerGroups(); err != nil {
			return nil, fmt.Errorf("failed to connect to cluster: %w", err)
		}
		kubeClient, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			return nil, err
		}
		dynamicClient, err := dynamic.NewForConfig(restConfig)
		if err != nil {
			return nil, err
		}
		metadataClient, err := metadata.NewForConfig(restConfig)
		if err != nil {
			return nil, err
		}
		dClient, err = dclient.NewClient(context.Background(), dynamicClient, kubeClient, 15*time.Minute, false, metadataClient)
		if err != nil {
			return nil, err
		}
	}
	if len(targetResources) > 0 && !c.Cluster {
		var targets []runtime.Object
		for _, t := range targetResources {
			targets = append(targets, t)
		}
		dClient, err = dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{}, targets...)
		if err != nil {
			return nil, err
		}
		dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	}
	return dClient, err
}

func (c *ApplyCommandConfig) cleanPreviousContent(mutateLogPathIsDir bool) error {
	// empty the previous contents of the file just in case if the file already existed before with some content(so as to perform overwrites)
	// the truncation of files for the case when mutateLogPath is dir, is handled under pkg/kyverno/apply/common.go
	if !mutateLogPathIsDir && c.MutateLogPath != "" {
		c.MutateLogPath = filepath.Clean(c.MutateLogPath)
		// Necessary for us to include the file via variable as it is part of the CLI.
		f, err := os.OpenFile(c.MutateLogPath, os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304
		if err != nil {
			return fmt.Errorf("failed to truncate the existing file at %s (%w)", c.MutateLogPath, err)
		}
		f.Close()
	}
	return nil
}

func hasStdinPath(paths []string) bool {
	for _, path := range paths {
		if path == "-" {
			return true
		}
	}
	return false
}

// checkExplainCompatible rejects --explain alongside the flags whose stdout is meant for another
// program (a policy report or generated exceptions to parse, or a mutated resource to pipe into
// kubectl). The trace is human-readable text written to the same stdout, so mixing the two would
// leave that output unparseable. These are the same modes that already suppress the
// "Applying N policy rule(s)" banner.
func (c *ApplyCommandConfig) checkExplainCompatible() error {
	if !c.Explain {
		return nil
	}
	for _, f := range []struct {
		set  bool
		name string
	}{
		{c.PolicyReport, "--policy-report"},
		{c.GenerateExceptions, "--generate-exceptions"},
		{c.Stdin, "--stdin"},
	} {
		if f.set {
			return fmt.Errorf("--explain cannot be used with %s: %s output must stay machine-readable, and the trace would be mixed into it", f.name, f.name)
		}
	}
	return nil
}

func (c *ApplyCommandConfig) checkArguments() error {
	if c.ValuesFile != "" && c.Variables != nil {
		return fmt.Errorf("pass the values either using set flag or values_file flag")
	}
	if len(c.PolicyPaths) == 0 {
		return fmt.Errorf("require policy")
	}
	if hasStdinPath(c.PolicyPaths) && hasStdinPath(c.ResourcePaths) {
		return fmt.Errorf("a stdin pipe can be used for either policies or resources, not both")
	}
	if err := c.checkExplainCompatible(); err != nil {
		return err
	}
	if len(c.ResourcePaths) != 0 && len(c.JSONPaths) != 0 {
		return fmt.Errorf("both resource and json files can not be used together, use one or the other")
	}
	if len(c.ResourcePaths) == 0 && len(c.JSONPaths) == 0 && len(c.HTTPPayloadPaths) == 0 && len(c.EnvoyPayloadPaths) == 0 && !c.Cluster {
		return fmt.Errorf("resource file(s) or cluster required")
	}
	normalized := make([]string, 0, len(c.CrdPaths))
	for _, p := range c.CrdPaths {
		if strings.TrimSpace(p) != "" {
			normalized = append(normalized, p)
		}
	}
	c.CrdPaths = normalized
	if len(c.CrdPaths) != 0 && strings.TrimSpace(c.KubeConfig) != "" {
		return fmt.Errorf("crd-paths and kubeconfig flags are mutually exclusive, please use only one of them")
	}
	return nil
}

type WarnExitCodeError struct {
	ExitCode int
}

func (w WarnExitCodeError) Error() string {
	return fmt.Sprintf("exit as warnExitCode is %d", w.ExitCode)
}

func flattenResources(resources []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	return resource.FlattenResources(resources)
}

func createFakeClientFromResources(resources, targetResources, parameterResources []*unstructured.Unstructured) (dclient.Interface, error) {
	allResources := make([]*unstructured.Unstructured, 0, len(resources)+len(targetResources)+len(parameterResources))
	allResources = append(allResources, resources...)
	allResources = append(allResources, targetResources...)
	allResources = append(allResources, parameterResources...)

	flatResources, err := flattenResources(allResources)
	if err != nil {
		return nil, err
	}
	allResources = flatResources

	gvrToListKind := make(map[schema.GroupVersionResource]string)
	// gvrToGVK holds the authoritative GVR→GVK mapping derived directly from
	// each resource's TypeMeta. This avoids relying on inferKindFromResourceName,
	// which mishandles multi-word kinds such as ClusterRole ("clusterroles" → "Clusterrol").
	gvrToGVK := make(map[schema.GroupVersionResource]schema.GroupVersionKind)
	var discoveryGVRs []schema.GroupVersionResource
	seen := make(map[schema.GroupVersionResource]bool)

	objects := make([]runtime.Object, 0, len(allResources))
	for _, r := range allResources {
		objects = append(objects, r.DeepCopy())
		gvk := r.GroupVersionKind()
		if gvk.Kind == "" || gvk.Version == "" {
			return nil, fmt.Errorf("resource %s/%s is missing TypeMeta (apiVersion=%q kind=%q)", r.GetNamespace(), r.GetName(), r.GetAPIVersion(), gvk.Kind)
		}
		gvr, _ := meta.UnsafeGuessKindToResource(gvk)
		if !seen[gvr] {
			seen[gvr] = true
			gvrToListKind[gvr] = gvk.Kind + "List"
			gvrToGVK[gvr] = gvk
			discoveryGVRs = append(discoveryGVRs, gvr)
		}
	}

	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), gvrToListKind, objects...)
	if err != nil {
		return nil, err
	}
	disco := dclient.NewFakeDiscoveryClient(discoveryGVRs)
	for gvr, gvk := range gvrToGVK {
		disco.AddGVRToGVKMapping(gvr, gvk)
	}
	fakeClient.SetDiscovery(disco)
	return fakeClient, nil
}

func exit(out io.Writer, rc *processor.ResultCounts, warnExitCode int, warnNoPassed bool) error {
	if rc.Fail > 0 {
		return fmt.Errorf("exit as there are policy violations")
	} else if rc.Error > 0 {
		return fmt.Errorf("exit as there are policy errors")
	} else if rc.Warn > 0 && warnExitCode != 0 {
		fmt.Fprintf(out, "exit as warnExitCode is %d", warnExitCode)
		return WarnExitCodeError{
			ExitCode: warnExitCode,
		}
	} else if rc.Pass == 0 && warnNoPassed {
		fmt.Fprintln(out, "exit as no objects satisfied policy")
		return WarnExitCodeError{
			ExitCode: warnExitCode,
		}
	}
	return nil
}
