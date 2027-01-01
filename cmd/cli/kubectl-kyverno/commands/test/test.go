package test

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"github.com/go-git/go-billy/v5"
	policieskyvernoio "github.com/kyverno/api/api/policies.kyverno.io"
	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	authzhttp "github.com/kyverno/kyverno-authz/pkg/cel/libs/authz/http"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/commands/oci/pull"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/data"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/deprecations"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/exception"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/log"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/path"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/payload"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/policy"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/processor"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/resource"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/source"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/store"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/test"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/userinfo"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/utils/common"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/variables"
	"github.com/kyverno/kyverno/ext/cluster"
	"github.com/kyverno/kyverno/ext/output/pluralize"
	celengine "github.com/kyverno/kyverno/pkg/cel/engine"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/cel/matching"
	dpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/dpol/compiler"
	dpolengine "github.com/kyverno/kyverno/pkg/cel/policies/dpol/engine"
	gpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/gpol/compiler"
	gpolengine "github.com/kyverno/kyverno/pkg/cel/policies/gpol/engine"
	ivpolengine "github.com/kyverno/kyverno/pkg/cel/policies/ivpol/engine"
	mpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/mpol/compiler"
	mpolengine "github.com/kyverno/kyverno/pkg/cel/policies/mpol/engine"
	vpolcompiler "github.com/kyverno/kyverno/pkg/cel/policies/vpol/compiler"
	vpolengine "github.com/kyverno/kyverno/pkg/cel/policies/vpol/engine"
	"github.com/kyverno/kyverno/pkg/cli/loader"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/kyverno/pkg/config"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	eval "github.com/kyverno/kyverno/pkg/image/verification/evaluator"
	utils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

type TestResponse struct {
	Trigger map[string][]engineapi.EngineResponse
	// TriggerByOperation holds the responses of the additional evaluation runs
	// performed for test results that declare an explicit admission operation.
	// The outer key is the operation (CREATE, UPDATE or DELETE), the inner key
	// is the resource key.
	TriggerByOperation map[string]map[string][]engineapi.EngineResponse
	Target             map[string][]engineapi.EngineResponse
	SkippedPolicies    map[string]string
	DeletingPolicies   map[string]struct{}
}

func policyKey(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "/" + name
}

func deletingPolicyKey(namespace, name string) string {
	return policyKey(namespace, name)
}

func normalizeTestPolicy(policy string) string {
	if ns, name, ok := strings.Cut(policy, "/"); ok {
		return policyKey(ns, name)
	}
	return policy
}

func matchesPolicy(set sets.Set[string], policy string) bool {
	return set.Has(normalizeTestPolicy(policy))
}

var (
	hookVpolProviderCreated    func()
	hookMpolProviderCreated    func()
	hookGpolCompiled           func()
	hookDpolProviderCreated    func()
	hookContextProviderCreated func()
)

// `kyverno test` always hard-blocks legacy kyverno.io policy kinds -- no escape hatch, see #17485.

func runTest(ctx context.Context, out io.Writer, testCase test.TestCase, registryAccess bool, warningsAsErrors ...bool) (*TestResponse, error) {
	failOnWarnings := len(warningsAsErrors) > 0 && warningsAsErrors[0]
	crdProcessor := data.NewCRDProcessor(nil)
	data.InjectProcessor(crdProcessor)

	if testCase.Err != nil {
		return nil, testCase.Err
	}
	testName := testCase.Test.GetName()
	if testName == "" {
		testName = testCase.Test.Name
	}
	if testName != "" {
		testName = color.BoldCyan(testName)
	}
	fmt.Fprintln(out, "Loading test", testName, "(", testCase.Path, ")", "...")
	isGit := testCase.Fs != nil
	testDir := testCase.Dir()
	var dClient dclient.Interface
	contextPath := ""
	if testCase.Test.Context != "" {
		contextPath = filepath.Join(testDir, testCase.Test.Context)
	}

	fmt.Fprintln(out, "  Loading values/variables", "...")
	vars, err := variables.New(out, testCase.Fs, testDir, testCase.Test.Variables, testCase.Test.Values)
	if err != nil {
		err = fmt.Errorf("failed to decode yaml (%w)", err)
		return nil, err
	}

	var userInfo *kyvernov2.RequestInfo
	if testCase.Test.UserInfo != "" {
		fmt.Fprintln(out, "  Loading user infos", "...")
		info, err := userinfo.Load(testCase.Fs, testCase.Test.UserInfo, testDir)
		if err != nil {
			return nil, fmt.Errorf("error: failed to load request info (%s)", err)
		}
		if deprecations.CheckUserInfo(out, testCase.Test.UserInfo, info) {
			return nil, fmt.Errorf("userInfo file %s uses a deprecated schema — please migrate to the latest format", testCase.Test.UserInfo)
		}
		userInfo = &info.RequestInfo
	}

	fmt.Fprintln(out, "  Loading policies", "...")
	var ociPolicies []string
	var regularPolicies []string
	for _, p := range testCase.Test.Policies {
		if source.IsOCI(p) {
			tmpDir, cleanup, err := pull.ToTempDir(ctx, source.StripOCIPrefix(p), pull.NewKeychain())
			if err != nil {
				return nil, fmt.Errorf("failed to pull OCI policy %s (%w)", p, err)
			}
			defer cleanup()
			ociPolicies = append(ociPolicies, tmpDir)
		} else {
			regularPolicies = append(regularPolicies, p)
		}
	}
	policyFullPath := path.GetFullPaths(regularPolicies, testDir, isGit)
	results, err := policy.Load(testCase.Fs, testDir, policyFullPath...)
	if err != nil {
		return nil, fmt.Errorf("error: failed to load policies (%s)", err)
	}
	if len(ociPolicies) > 0 {
		ociResults, err := policy.Load(nil, "", ociPolicies...)
		if err != nil {
			return nil, fmt.Errorf("error: failed to load OCI policies (%s)", err)
		}
		if results == nil {
			results = ociResults
		} else {
			results.Merge(ociResults)
		}
	}
	if results != nil && results.NonFatalErrors != nil {
		for _, e := range results.NonFatalErrors {
			fmt.Fprintf(out, "  %s %s: %s\n", color.BoldRed("ERROR:"), e.Path, e.Error)
		}
	}
	if results != nil && results.Warnings != nil {
		for _, warning := range results.Warnings {
			fmt.Fprintf(out, "  %s %s: %s\n", color.BoldYellow("Warning:"), warning.Path, warning.Warning)
		}
		if failOnWarnings && len(results.Warnings) > 0 {
			return nil, fmt.Errorf("found %d deprecation warning(s) and --warnings-as-errors is set", len(results.Warnings))
		}
	}
	genericPolicies := make([]engineapi.GenericPolicy, 0, len(results.VAPs))
	for _, pol := range results.VAPs {
		genericPolicies = append(genericPolicies, engineapi.NewValidatingAdmissionPolicy(&pol))
	}
	for _, pol := range results.MAPs {
		genericPolicies = append(genericPolicies, engineapi.NewMutatingAdmissionPolicy(&pol))
	}

	fmt.Fprintln(out, "  Loading resources", "...")
	resourceFullPath := path.GetFullPaths(testCase.Test.Resources, testDir, isGit)
	resources, err := common.GetResourceAccordingToResourcePath(out, testCase.Fs, resourceFullPath, false, genericPolicies, dClient, "", false, false, testDir, loader.ResourceOptions{}, false)
	if err != nil {
		return nil, fmt.Errorf("error: failed to load resources (%s)", err)
	}
	resources = ProcessResources(resources)
	uniques, duplicates := resource.RemoveDuplicates(resources)
	if len(duplicates) > 0 {
		for dup := range duplicates {
			fmt.Fprintln(out, "  "+color.BoldYellow("warning:")+" found duplicated resource", dup.Kind, dup.Name, dup.Namespace)
		}
	}
	uniquesObjectArr := []runtime.Object{}
	for _, t := range uniques {
		uniquesObjectArr = append(uniquesObjectArr, t)
	}

	type jsonPayloadEntry struct {
		name string
		data map[string]any
	}
	var jsonPayloads []jsonPayloadEntry
	if len(testCase.Test.JSONPayloads) > 0 {
		fmt.Fprintln(out, "  Loading JSON payloads", "...")
		jsonFullPaths := path.GetFullPaths(testCase.Test.JSONPayloads, testDir, isGit)
		for i, jp := range jsonFullPaths {
			var data any
			var loadErr error

			if isGit {
				var fileBytes []byte
				fileBytes, loadErr = common.ReadFile(testCase.Fs, filepath.Join(testDir, jp))
				if loadErr == nil {
					data, loadErr = payload.Parse(jp, fileBytes)
				}
			} else {
				data, loadErr = payload.Load(jp)
			}

			if loadErr != nil {
				return nil, fmt.Errorf("error: failed to load JSON payload %s (%s)", testCase.Test.JSONPayloads[i], loadErr)
			}
			if data == nil {
				return nil, fmt.Errorf("error: JSON payload %s is empty or nil", testCase.Test.JSONPayloads[i])
			}
			dataMap, ok := data.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("error: JSON payload %s must be a top-level object (map)", testCase.Test.JSONPayloads[i])
			}
			jsonPayloads = append(jsonPayloads, jsonPayloadEntry{name: testCase.Test.JSONPayloads[i], data: dataMap})
		}
	}
	httpPayloads := make(map[string]*authzhttp.CheckRequest, 0)
	if len(testCase.Test.HTTPPayloads) > 0 {
		fmt.Fprintln(out, "  Loading HTTP payloads", "...")
		httpFullPaths := path.GetFullPaths(testCase.Test.HTTPPayloads, testDir, isGit)
		for _, p := range httpFullPaths {
			reqs, err := processor.LoadHTTPRequests(p)
			if err != nil {
				return nil, fmt.Errorf("error: failed to load HTTP payloads from path %s (%s)", p, err)
			}
			httpPayloads[p] = reqs
		}
	}

	envoyPayloads := make(map[string]*authv3.CheckRequest, 0)
	if len(testCase.Test.EnvoyPayloads) > 0 {
		fmt.Fprintln(out, "  Loading Envoy payloads", "...")
		envoyFullPaths := path.GetFullPaths(testCase.Test.EnvoyPayloads, testDir, isGit)
		for _, p := range envoyFullPaths {
			reqs, err := processor.LoadEnvoyRequests(p)
			if err != nil {
				return nil, fmt.Errorf("error: failed to load Envoy payloads from path %s (%s)", p, err)
			}
			envoyPayloads[p] = reqs
		}
	}

	targetResourcesPath := path.GetFullPaths(testCase.Test.TargetResources, testDir, isGit)
	targetResources, err := common.GetResourceAccordingToResourcePath(out, testCase.Fs, targetResourcesPath, false, genericPolicies, dClient, "", false, false, testDir, loader.ResourceOptions{}, false)
	if err != nil {
		return nil, fmt.Errorf("error: failed to load target resources (%s)", err)
	}
	targetsObjectArr := []runtime.Object{}
	for _, t := range targetResources {
		targetsObjectArr = append(targetsObjectArr, t)
	}

	parameterResourcesPath := path.GetFullPaths(testCase.Test.ParamResources, testDir, isGit)
	paramResources, err := common.GetResourceAccordingToResourcePath(out, testCase.Fs, parameterResourcesPath, false, genericPolicies, dClient, "", false, false, testDir, loader.ResourceOptions{}, false)
	if err != nil {
		return nil, fmt.Errorf("error: failed to load parameter resources (%s)", err)
	}
	paramObjectsArr := []runtime.Object{}
	for _, p := range paramResources {
		paramObjectsArr = append(paramObjectsArr, p)
	}

	allObjects := append(uniquesObjectArr, targetsObjectArr...)
	allObjects = append(allObjects, paramObjectsArr...)

	cl := cluster.NewFake()
	dClient, err = cl.DClient(allObjects)
	if err != nil {
		dClient, err = dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{}, targetsObjectArr...)
		if err != nil {
			return nil, err
		}
		dClient.SetDiscovery(dclient.NewFakeDiscoveryClient(nil))
	}

	var cmResolver engineapi.ConfigmapResolver
	var restMapper meta.RESTMapper
	var crdPaths []string
	if len(testCase.Test.ClusterResources) > 0 {
		fmt.Fprintln(out, "Loading Kubernetes resources", "...")

		allCRDs := []*apiextensionsv1.CustomResourceDefinition{}
		for _, p := range path.GetFullPaths(testCase.Test.ClusterResources, testDir, isGit) {
			src, err := common.LoadYAML(testCase.Fs, p, func() *v1alpha1.ClusterResource {
				return &v1alpha1.ClusterResource{}
			})
			if err != nil {
				return nil, fmt.Errorf("error: failed to load Kubernetes resources: %s", err)
			}
			if len(src.Spec.CRDs) > 0 {
				crdFullPaths := path.GetFullPaths(src.Spec.CRDs, testDir, isGit)
				crdPaths = append(crdPaths, crdFullPaths...)

				for _, crdFullPath := range crdFullPaths {
					crd, err := common.LoadYAML(testCase.Fs, crdFullPath, func() *apiextensionsv1.CustomResourceDefinition {
						return &apiextensionsv1.CustomResourceDefinition{}
					})
					if err != nil {
						return nil, fmt.Errorf("error: failed to load CRDs from path %s: %s", crdFullPath, err)
					}
					allCRDs = append(allCRDs, crd)
				}
			}
			if len(src.Spec.Resources) > 0 {
				for _, resource := range src.Spec.Resources {
					allObjects = append(allObjects, resource)
				}
			}
		}
		restMapper = cl.RESTMapper(allCRDs)
		for _, crd := range allCRDs {
			allObjects = append(allObjects, crd)
		}

		dClient, err = cl.DClient(allObjects)
		if err != nil {
			return nil, err
		}

		cmResolver, err = cluster.NewConfigMapResolver(dClient)
		if err != nil {
			return nil, err
		}
	}

	// exceptions
	fmt.Fprintln(out, "  Loading exceptions", "...")
	exceptionFullPath := path.GetFullPaths(testCase.Test.PolicyExceptions, testDir, isGit)
	polexLoader, err := exception.Load(exceptionFullPath...)
	if err != nil {
		return nil, fmt.Errorf("error: failed to load exceptions (%s)", err)
	}
	if polexLoader != nil && polexLoader.Warnings != nil {
		for _, warning := range polexLoader.Warnings {
			fmt.Fprintf(out, "  %s %s\n", color.BoldYellow("Warning:"), warning)
		}
		if failOnWarnings && len(polexLoader.Warnings) > 0 {
			return nil, fmt.Errorf("found %d deprecation warning(s) and --warnings-as-errors is set", len(polexLoader.Warnings))
		}
	}
	if len(results.VAPs) > 0 && len(polexLoader.CELExceptions) > 0 {
		return nil, fmt.Errorf("error: use of exceptions with ValidatingAdmissionPolicies is not supported")
	}
	if err := v1alpha1.ValidateAPICallResponses(testCase.Test.APICallResponses); err != nil {
		return nil, err
	}
	// Validate the original entries first so mutual-exclusivity checks
	// (data vs resources vs resourceFiles) run against the user's input.
	if err := v1alpha1.ValidateGlobalContextEntries(testCase.Test.GlobalContextEntries); err != nil {
		return nil, err
	}
	// Resolve resourceFiles → Resources so downstream only sees inline resources.
	if len(testCase.Test.GlobalContextEntries) > 0 {
		resolved, err := store.ResolveGCEResourceFiles(testCase.Fs, testDir, testCase.Test.GlobalContextEntries)
		if err != nil {
			return nil, fmt.Errorf("error: failed to load globalContextEntries resource files: %w", err)
		}
		testCase.Test.GlobalContextEntries = resolved
	}
	resolveGlobalContextMock := store.ResolveGlobalContextMockData
	var store store.Store
	store.SetLocal(true)
	store.SetRegistryAccess(registryAccess)
	store.AllowApiCall(len(testCase.Test.ClusterResources) > 0)
	store.SetAPICallResponses(testCase.Test.APICallResponses)
	store.SetGlobalContextEntries(testCase.Test.GlobalContextEntries)
	if vars != nil {
		vars.SetInStore(&store)
	}

	httpMockIndex, err := buildHTTPMockIndex(testCase.Test.APICallResponses)
	if err != nil {
		return nil, err
	}
	store.SetHTTPMockIndex(httpMockIndex)

	// Build an in-memory map of global context entry mock data so the engine
	// can resolve GlobalContext references without a live cluster. Each entry
	// is keyed by its name and contains the data returned by
	// resolveGlobalContextMock (which honours the inline data / resourceFiles
	// already normalised above).
	var gceMap map[string]interface{}
	if len(testCase.Test.GlobalContextEntries) > 0 {
		gceMap = make(map[string]interface{}, len(testCase.Test.GlobalContextEntries))
		for _, entry := range testCase.Test.GlobalContextEntries {
			data, err := resolveGlobalContextMock(entry)
			if err != nil {
				return nil, err
			}
			gceMap[entry.Name] = data
		}
	}

	policyCount := len(results.VAPs) + len(results.MAPs) + len(results.ValidatingPolicies) + len(results.ImageValidatingPolicies) + len(results.DeletingPolicies) + len(results.GeneratingPolicies) + len(results.MutatingPolicies)
	policyPlural := pluralize.Pluralize(policyCount, "policy", "policies")
	resourceCount := len(uniques)
	resourcePlural := pluralize.Pluralize(len(uniques), "resource", "resources")
	if polexLoader != nil {
		exceptionCount := len(polexLoader.CELExceptions)
		exceptionsPlural := pluralize.Pluralize(exceptionCount, "exception", "exceptions")
		fmt.Fprintln(out, "  Applying", policyCount, policyPlural, "to", resourceCount, resourcePlural, "with", exceptionCount, exceptionsPlural, "...")
	} else {
		fmt.Fprintln(out, "  Applying", policyCount, policyPlural, "to", resourceCount, resourcePlural, "...")
	}

	skippedPolicyNames := map[string]string{}
	// execute engine
	var engineResponses []engineapi.EngineResponse
	var resultCounts processor.ResultCounts
	testResponse := TestResponse{
		Trigger:            map[string][]engineapi.EngineResponse{},
		TriggerByOperation: map[string]map[string][]engineapi.EngineResponse{},
		Target:             map[string][]engineapi.EngineResponse{},
		SkippedPolicies:    skippedPolicyNames,
		DeletingPolicies:   map[string]struct{}{},
	}
	for _, policy := range results.DeletingPolicies {
		testResponse.DeletingPolicies[deletingPolicyKey(policy.GetNamespace(), policy.GetName())] = struct{}{}
	}
	// Validate the admission operation declared on each test result and collect
	// the distinct explicit operations. Each explicit operation triggers an
	// additional evaluation run (see the evalResource loop below) so that
	// admission-operation-specific rule branches are exercised correctly.
	// Deleting policies are cluster-driven (not admission-driven) and therefore
	// do not support an explicit operation override.
	if _, err := processor.NormalizeValuesOperation(vars.GlobalOperation()); err != nil {
		return nil, err
	}
	explicitOperations := sets.New[string]()
	mutatingPolicyNames := sets.New[string]()
	for _, p := range results.MutatingPolicies {
		mutatingPolicyNames.Insert(policyKey(p.GetNamespace(), p.GetName()))
	}
	deletingPolicyNames := sets.New[string]()
	for _, p := range results.DeletingPolicies {
		deletingPolicyNames.Insert(policyKey(p.GetNamespace(), p.GetName()))
	}
	imageValidatingPolicyNames := sets.New[string]()
	for _, p := range results.ImageValidatingPolicies {
		imageValidatingPolicyNames.Insert(policyKey(p.GetNamespace(), p.GetName()))
	}
	jsonPolicyNames := sets.New[string]()
	for _, p := range results.ValidatingPolicies {
		if p.GetValidatingPolicySpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
			jsonPolicyNames.Insert(policyKey(p.GetNamespace(), p.GetName()))
		}
	}
	for _, p := range results.MutatingPolicies {
		if p.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
			jsonPolicyNames.Insert(policyKey(p.GetNamespace(), p.GetName()))
		}
	}
	for _, p := range results.ImageValidatingPolicies {
		if p.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
			jsonPolicyNames.Insert(policyKey(p.GetNamespace(), p.GetName()))
		}
	}
	hasJSONIvpol := slices.ContainsFunc(results.ImageValidatingPolicies, func(p policiesv1beta1.ImageValidatingPolicyLike) bool {
		return p.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON
	})
	jsonPayloadFiles := sets.New[string]()
	for _, jp := range testCase.Test.JSONPayloads {
		jsonPayloadFiles.Insert(jp)
		jsonPayloadFiles.Insert(filepath.Base(jp))
	}
	for _, res := range testCase.Test.Results {
		if _, err := processor.NormalizeOperation(res.Operation); err != nil {
			return nil, fmt.Errorf("invalid test result for policy %s: %w", res.Policy, err)
		}
		effectiveOp := res.Operation
		if effectiveOp == "" {
			effectiveOp = vars.GlobalOperation()
		}
		if effectiveOp == "CONNECT" {
			if res.IsDeletingPolicy || matchesPolicy(deletingPolicyNames, res.Policy) {
				return nil, fmt.Errorf("invalid test result for policy %s: CONNECT operation is not supported for deleting policies", res.Policy)
			}
			if res.IsImageValidatingPolicy || matchesPolicy(imageValidatingPolicyNames, res.Policy) {
				if matchesPolicy(jsonPolicyNames, res.Policy) || (res.IsImageValidatingPolicy && hasJSONIvpol) {
					return nil, fmt.Errorf("invalid test result for policy %s: CONNECT operation is not supported for JSON-mode policies", res.Policy)
				}
				return nil, fmt.Errorf("invalid test result for policy %s: CONNECT operation is not supported for image validating policies", res.Policy)
			}
			if res.IsValidatingAdmissionPolicy || res.IsMutatingAdmissionPolicy || res.IsMutatingPolicy || matchesPolicy(mutatingPolicyNames, res.Policy) {
				return nil, fmt.Errorf("invalid test result for policy %s: CONNECT operation is not supported for mutating policies, native ValidatingAdmissionPolicy or MutatingAdmissionPolicy", res.Policy)
			}
			if isJSONPayloadResult(res, jsonPayloadFiles, len(uniques)) {
				return nil, fmt.Errorf("invalid test result for policy %s: CONNECT operation is not supported for JSON payloads", res.Policy)
			}
			if matchesPolicy(jsonPolicyNames, res.Policy) {
				return nil, fmt.Errorf("invalid test result for policy %s: CONNECT operation is not supported for JSON-mode policies", res.Policy)
			}
		}
		if res.Operation == "" {
			continue
		}
		if res.IsDeletingPolicy || matchesPolicy(deletingPolicyNames, res.Policy) {
			return nil, fmt.Errorf("invalid test result for policy %s: operation is not supported for deleting policies", res.Policy)
		}
		explicitOperations.Insert(res.Operation)
	}
	if vars != nil && vars.GlobalOperation() == "CONNECT" {
		if len(results.DeletingPolicies) > 0 {
			return nil, fmt.Errorf("CONNECT operation is not supported for deleting policies")
		}
		if hasJSONIvpol {
			return nil, fmt.Errorf("CONNECT operation is not supported for JSON-mode policies")
		}
		if len(results.ImageValidatingPolicies) > 0 {
			return nil, fmt.Errorf("CONNECT operation is not supported for image validating policies")
		}
	}
	nsResolver := processor.GetNamespaceResolver(vars, dClient, len(testCase.Test.ClusterResources) > 0)

	var contextProvider libs.Context
	var vpolProvider vpolengine.Provider
	var vpolProviderErr error
	var vpolJSONProvider vpolengine.Provider
	var vpolJSONProviderErr error
	var mpolProvider mpolengine.Provider
	var mpolProviderErr error
	var gpolCompiledPolicies []gpolengine.Policy
	var gpolCompiledPoliciesErr error
	var gpolCompiledJSONPolicies []gpolengine.Policy
	var gpolCompiledJSONPoliciesErr error
	var dpolProvider dpolengine.ProviderFunc
	var dpolProviderErr error
	var jsonContextProvider libs.Context
	var dpolJSONProvider dpolengine.ProviderFunc

	if (len(uniques) > 0 || len(jsonPayloads) > 0) && (len(results.ValidatingPolicies) != 0 || len(results.MutatingPolicies) != 0 || len(results.GeneratingPolicies) != 0 || len(results.DeletingPolicies) != 0) {
		if restMapper == nil {
			var err error
			restMapper, err = utils.GetRESTMapper(dClient)
			if err != nil {
				return nil, err
			}
		}
		var err error
		contextProvider, err = processor.NewContextProvider(dClient, restMapper, testCase.Fs, contextPath, registryAccess, !(len(testCase.Test.ClusterResources) > 0), gceMap, store.GetHTTPMockIndex())
		if err != nil {
			return nil, err
		}
		if hookContextProviderCreated != nil {
			hookContextProviderCreated()
		}
		var celExceptions []*policiesv1beta1.PolicyException
		if polexLoader != nil {
			celExceptions = polexLoader.CELExceptions
		}
		if len(results.ValidatingPolicies) != 0 {
			compiler := vpolcompiler.NewCompiler()
			var jsonPolicies []policiesv1beta1.ValidatingPolicyLike
			var k8sPolicies []policiesv1beta1.ValidatingPolicyLike
			for i := range results.ValidatingPolicies {
				pol := results.ValidatingPolicies[i]
				if pol.GetValidatingPolicySpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
					jsonPolicies = append(jsonPolicies, pol)
				} else {
					k8sPolicies = append(k8sPolicies, pol)
				}
			}
			if len(k8sPolicies) > 0 && len(uniques) > 0 {
				vpolProvider, vpolProviderErr = vpolengine.NewProvider(compiler, k8sPolicies, celExceptions, celengine.ExceptionScopeAll)
				if hookVpolProviderCreated != nil {
					hookVpolProviderCreated()
				}
			}
			if len(jsonPolicies) > 0 {
				vpolJSONProvider, vpolJSONProviderErr = vpolengine.NewProvider(compiler, jsonPolicies, celExceptions, celengine.ExceptionScopeAll)
				if hookVpolProviderCreated != nil {
					hookVpolProviderCreated()
				}
			}
		}
		if len(results.MutatingPolicies) != 0 {
			var policies []policiesv1beta1.MutatingPolicyLike
			for _, policy := range results.MutatingPolicies {
				if policy.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON {
					if len(jsonPayloads) > 0 {
						policies = append(policies, policy)
					}
				} else if len(uniques) > 0 {
					policies = append(policies, policy)
				}
			}
			compiler := mpolcompiler.NewCompiler()
			mpolProvider, mpolProviderErr = mpolengine.NewProvider(compiler, policies, celExceptions, contextProvider, celengine.ExceptionScopeAll)
			if hookMpolProviderCreated != nil {
				hookMpolProviderCreated()
			}
		}
		if len(results.GeneratingPolicies) != 0 {
			gpolCompiledPolicies, gpolCompiledPoliciesErr = compileGeneratingPolicies(results.GeneratingPolicies, celExceptions)
			if hookGpolCompiled != nil {
				hookGpolCompiled()
			}
		}
		if len(results.DeletingPolicies) != 0 {
			dpolProvider, dpolProviderErr = dpolengine.NewProvider(dpolcompiler.NewCompiler(), results.DeletingPolicies, celExceptions, celengine.ExceptionScopeAll)
			if dpolProviderErr != nil {
				return nil, dpolProviderErr
			}
			if hookDpolProviderCreated != nil {
				hookDpolProviderCreated()
			}
		}
		if len(jsonPayloads) > 0 {
			if len(testCase.Test.ClusterResources) == 0 {
				jsonContextProvider = contextProvider
				dpolJSONProvider = dpolProvider
				gpolCompiledJSONPolicies = gpolCompiledPolicies
				gpolCompiledJSONPoliciesErr = gpolCompiledPoliciesErr
			} else {
				var err error
				jsonContextProvider, err = processor.NewContextProvider(dClient, restMapper, testCase.Fs, contextPath, registryAccess, true, gceMap, store.GetHTTPMockIndex())
				if err != nil {
					return nil, err
				}
				if hookContextProviderCreated != nil {
					hookContextProviderCreated()
				}
				if len(results.GeneratingPolicies) != 0 {
					gpolCompiledJSONPolicies, gpolCompiledJSONPoliciesErr = compileGeneratingPolicies(results.GeneratingPolicies, celExceptions)
					if hookGpolCompiled != nil {
						hookGpolCompiled()
					}
				}
				if len(results.DeletingPolicies) != 0 {
					var dpolErr error
					dpolJSONProvider, dpolErr = dpolengine.NewProvider(dpolcompiler.NewCompiler(), results.DeletingPolicies, celExceptions, celengine.ExceptionScopeAll)
					if dpolErr != nil {
						return nil, dpolErr
					}
					if hookDpolProviderCreated != nil {
						hookDpolProviderCreated()
					}
				}
				// Restore LibraryContext to cluster contextProvider for resource evaluation
				libs.LibraryContext = contextProvider
			}
		}
	}

	// evalResource is a closure that applies all loaded policies to a single
	// resource under the given admission operation. The defaultRun flag controls
	// whether DeletingPolicies are evaluated (they run only once, in the default
	// pass, because they are not tied to an admission operation).
	//
	// The closure captures all shared state (store, policies, exceptions,
	// variables, context, …) from the enclosing runTest scope so each call
	// site only needs to supply the resource and operation.
	evalResource := func(resource *unstructured.Unstructured, operation string, defaultRun bool) ([]engineapi.EngineResponse, error) {
		effectiveOp := operation
		if effectiveOp == "" && vars != nil {
			effectiveOp = vars.GlobalOperation()
		}
		// the policy processor is for multiple policies at once
		pp := processor.PolicyProcessor{
			NamespaceResolver:                 nsResolver,
			Store:                             &store,
			ValidatingAdmissionPolicies:       results.VAPs,
			ValidatingAdmissionPolicyBindings: results.VAPBindings,
			ValidatingPolicies:                results.ValidatingPolicies,
			GeneratingPolicies:                results.GeneratingPolicies,
			MutatingPolicies:                  results.MutatingPolicies,
			MutatingAdmissionPolicies:         results.MAPs,
			MutatingAdmissionPolicyBindings:   results.MAPBindings,
			TargetResources:                   targetResources,
			Resource:                          *resource,
			Operation:                         operation,
			CELExceptions:                     polexLoader.CELExceptions,
			ParameterResources:                paramObjectsArr,
			MutateLogPath:                     "",
			Variables:                         vars,
			ContextFs:                         testCase.Fs,
			ContextPath:                       contextPath,
			GlobalContextEntries:              gceMap,
			UserInfo:                          userInfo,
			PolicyReport:                      true,
			NamespaceSelectorMap:              vars.NamespaceSelectors(),
			Rc:                                &resultCounts,
			Cluster:                           len(testCase.Test.ClusterResources) > 0,
			Client:                            dClient,
			Subresources:                      vars.Subresources(),
			Out:                               io.Discard,
			ConfigMapResolver:                 cmResolver,
			RESTMapper:                        restMapper,
			CrdPaths:                          crdPaths,
			ContextProvider:                   contextProvider,
			VpolProvider:                      vpolProvider,
			VpolProviderErr:                   vpolProviderErr,
			VpolJSONProvider:                  vpolJSONProvider,
			VpolJSONProviderErr:               vpolJSONProviderErr,
			MpolProvider:                      mpolProvider,
			MpolProviderErr:                   mpolProviderErr,
			GpolCompiledPolicies:              gpolCompiledPolicies,
			GpolCompiledPoliciesErr:           gpolCompiledPoliciesErr,
		}
		ers, err := pp.ApplyPoliciesOnResource()
		if err != nil {
			return nil, fmt.Errorf("failed to apply policies on resource %v (%w)", resource.GetName(), err)
		}
		if len(results.ImageValidatingPolicies) != 0 {
			if effectiveOp == "CONNECT" {
				return nil, fmt.Errorf("CONNECT operation is not supported for image validating policies")
			}
			ivpols, err := applyImageValidatingPolicies(
				results.ImageValidatingPolicies,
				nil,
				[]*unstructured.Unstructured{resource},
				polexLoader.CELExceptions,
				nsResolver,
				userInfo,
				&resultCounts,
				dClient,
				true,
				testCase.Fs,
				contextPath,
				false,
				!(len(testCase.Test.ClusterResources) > 0),
				restMapper,
				gceMap,
				effectiveOp,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to apply policies on resource %v (%w)", resource.GetName(), err)
			}
			ers = append(ers, ivpols...)
		}
		// Deleting policies are cluster-driven rather than admission-driven,
		// so they are evaluated only in the default run when operation is not CONNECT.
		if defaultRun && len(results.DeletingPolicies) != 0 {
			if effectiveOp == "CONNECT" {
				return nil, fmt.Errorf("CONNECT operation is not supported for deleting policies")
			}
			dpols, err := applyDeletingPolicies(
				results.DeletingPolicies,
				[]*unstructured.Unstructured{resource},
				polexLoader.CELExceptions,
				nsResolver,
				&resultCounts,
				dClient,
				true,
				testCase.Fs,
				contextPath,
				!(len(testCase.Test.ClusterResources) > 0),
				restMapper,
				gceMap,
				contextProvider,
				dpolProvider,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to apply policies on resource %v (%w)", resource.GetName(), err)
			}
			ers = append(ers, dpols...)
		}
		return ers, nil
	}
	// Evaluate resource-oriented policies against each unique Kubernetes resource.
	// In the default pass, the standard PolicyProcessor and ImageValidatingPolicies
	// resolve the operation from the values file (or use CREATE), while DeletingPolicies
	// have no admission operation. A separate run is executed for each distinct
	// is executed for each distinct operation explicitly declared on test
	// results, populating TriggerByOperation so that the result-matching phase
	// can look up responses for each operation-scoped test result.
	for _, resource := range uniques {
		resourceKey := generateResourceKey(resource)
		// default run, honoring the values file operation when set
		ers, err := evalResource(resource, "", true)
		if err != nil {
			return nil, err
		}
		engineResponses = append(engineResponses, ers...)
		testResponse.Trigger[resourceKey] = ers
		// one additional run per distinct operation explicitly declared on results
		for _, operation := range sets.List(explicitOperations) {
			ers, err := evalResource(resource, operation, false)
			if err != nil {
				return nil, err
			}
			engineResponses = append(engineResponses, ers...)
			if testResponse.TriggerByOperation[operation] == nil {
				testResponse.TriggerByOperation[operation] = map[string][]engineapi.EngineResponse{}
			}
			testResponse.TriggerByOperation[operation][resourceKey] = ers
		}
	}

	// Evaluate all policies against each JSON payload. JSON payloads are
	// arbitrary JSON objects (not full Kubernetes resources) and are evaluated
	// without an explicit operation. Results are stored under the payload's
	// file name in testResponse.Trigger.
	for _, jp := range jsonPayloads {
		processor := processor.PolicyProcessor{
			NamespaceResolver:                 nsResolver,
			Store:                             &store,
			ValidatingAdmissionPolicies:       results.VAPs,
			ValidatingAdmissionPolicyBindings: results.VAPBindings,
			MutatingAdmissionPolicies:         results.MAPs,
			MutatingAdmissionPolicyBindings:   results.MAPBindings,
			MutatingPolicies:                  results.MutatingPolicies,
			GeneratingPolicies:                results.GeneratingPolicies,
			ValidatingPolicies:                results.ValidatingPolicies,
			TargetResources:                   targetResources,
			JsonPayload:                       unstructured.Unstructured{Object: jp.data},
			CELExceptions:                     polexLoader.CELExceptions,
			MutateLogPath:                     "",
			Variables:                         vars,
			ContextFs:                         testCase.Fs,
			ContextPath:                       contextPath,
			GlobalContextEntries:              gceMap,
			UserInfo:                          userInfo,
			PolicyReport:                      true,
			NamespaceSelectorMap:              vars.NamespaceSelectors(),
			Rc:                                &resultCounts,
			Cluster:                           len(testCase.Test.ClusterResources) > 0,
			Client:                            dClient,
			Subresources:                      vars.Subresources(),
			Out:                               io.Discard,
			CrdPaths:                          crdPaths,
			RESTMapper:                        restMapper,
			ContextProvider:                   jsonContextProvider,
			VpolProvider:                      vpolProvider,
			VpolProviderErr:                   vpolProviderErr,
			VpolJSONProvider:                  vpolJSONProvider,
			VpolJSONProviderErr:               vpolJSONProviderErr,
			MpolProvider:                      mpolProvider,
			MpolProviderErr:                   mpolProviderErr,
			GpolCompiledPolicies:              gpolCompiledJSONPolicies,
			GpolCompiledPoliciesErr:           gpolCompiledJSONPoliciesErr,
		}
		ers, err := processor.ApplyPoliciesOnResource()
		if err != nil {
			hasError := false
			for _, response := range ers {
				hasError = hasError || response.IsError()
			}
			if !hasError {
				return nil, fmt.Errorf("failed to apply policies on JSON payload %s (%w)", jp.name, err)
			}
		}
		if processor.JsonPayload.Object != nil {
			jp.data = processor.JsonPayload.Object
		}
		if len(results.ImageValidatingPolicies) != 0 {
			ivpols, err := applyImageValidatingPolicies(
				results.ImageValidatingPolicies,
				[]*unstructured.Unstructured{{Object: jp.data}},
				nil,
				polexLoader.CELExceptions,
				nsResolver,
				userInfo,
				&resultCounts,
				dClient,
				true,
				testCase.Fs,
				contextPath,
				false,
				true,
				restMapper,
				gceMap,
				"",
			)
			if err != nil {
				return nil, fmt.Errorf("failed to apply validating policies on JSON payload %s (%w)", jp.name, err)
			}
			ers = append(ers, ivpols...)
		}

		if len(results.DeletingPolicies) != 0 {
			dpols, err := applyDeletingPolicies(
				results.DeletingPolicies,
				[]*unstructured.Unstructured{{Object: jp.data}},
				polexLoader.CELExceptions,
				nsResolver,
				&resultCounts,
				dClient,
				true,
				testCase.Fs,
				contextPath,
				true,
				restMapper,
				gceMap,
				jsonContextProvider,
				dpolJSONProvider,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to apply policies on JSON payload %v (%w)", jp.name, err)
			}
			ers = append(ers, dpols...)
		}

		testResponse.Trigger[jp.name] = append(testResponse.Trigger[jp.name], ers...)
		engineResponses = append(engineResponses, ers...)
	}

	authProzessor := processor.NewAuthzProcessor(&resultCounts, dClient, results.HTTPPolicies, results.EnvoyPolicies, false)
	// Evaluate HTTP-authorization policies against each HTTP check payload.
	// Results are keyed by the payload file path in testResponse.Trigger.
	if len(httpPayloads) > 0 {
		for file, payload := range httpPayloads {
			ers, err := authProzessor.ApplyHTTPPolicies([]*authzhttp.CheckRequest{payload})
			if err != nil {
				return nil, fmt.Errorf("failed to apply policies on HTTP payload (%w)", err)
			}
			testResponse.Trigger[file] = append(testResponse.Trigger[file], ers...)
			engineResponses = append(engineResponses, ers...)
		}
	}
	// Evaluate Envoy-authorization policies against each Envoy check payload.
	// Results are keyed by the payload file path in testResponse.Trigger.
	if len(envoyPayloads) > 0 {
		for file, payload := range envoyPayloads {
			ers, err := authProzessor.ApplyEnvoyPolicies([]*authv3.CheckRequest{payload})
			if err != nil {
				return nil, fmt.Errorf("failed to apply policies on Envoy payload (%w)", err)
			}
			testResponse.Trigger[file] = append(testResponse.Trigger[file], ers...)
			engineResponses = append(engineResponses, ers...)
		}
	}

	// Correlate engine responses to declared target resources using
	// responseTargetsResource. A response can match through a patched target,
	// or through a MutatingPolicy response with target provenance (or an
	// empty-rule response with target or match constraints) for the same resource.
	// Store matches in testResponse.Target for target-result assertions.
	for _, targetResource := range targetResources {
		for _, engineResponse := range engineResponses {
			if responseTargetsResource(targetResource, engineResponse) {
				resourceKey := generateResourceKey(targetResource)
				testResponse.Target[resourceKey] = append(testResponse.Target[resourceKey], engineResponse)
			}
		}
	}
	// this is an array of responses of all policies, generated by all of their rules
	return &testResponse, nil
}

func responseTargetsResource(targetResource *unstructured.Unstructured, response engineapi.EngineResponse) bool {
	if r, _ := extractPatchedTargetFromEngineResponse(targetResource.GetAPIVersion(), targetResource.GetKind(), targetResource.GetName(), targetResource.GetNamespace(), response); r != nil {
		return true
	}
	pol := response.Policy()
	if pol == nil {
		return false
	}
	if mpol := pol.AsMutatingPolicyLike(); mpol != nil {
		if response.Resource.GetAPIVersion() == targetResource.GetAPIVersion() &&
			response.Resource.GetKind() == targetResource.GetKind() &&
			response.Resource.GetName() == targetResource.GetName() &&
			response.Resource.GetNamespace() == targetResource.GetNamespace() {
			hasTargetProvenance := false
			for _, rr := range response.PolicyResponse.Rules {
				if rr.Properties() != nil && rr.Properties()["kyverno.io/target"] == "true" {
					hasTargetProvenance = true
					break
				}
			}
			if hasTargetProvenance {
				return true
			}
			if len(response.PolicyResponse.Rules) == 0 {
				tc := mpol.GetTargetMatchConstraints()
				mc := mpol.GetMatchConstraints()
				if tc.Expression != "" || len(tc.ResourceRules) != 0 || len(mc.ResourceRules) != 0 {
					return true
				}
			}
		}
	}
	return false
}

// applyImageValidatingPolicies evaluates ImageValidatingPolicies against the
// given Kubernetes resources and JSON payloads. For resources it uses the
// CEL-based ivpol engine (HandleValidating); for JSON payloads it uses the
// lower-level eval.Evaluate API. Results are accumulated into a flat slice
// of EngineResponse values and counted via rc.
func applyImageValidatingPolicies(
	ivps []policiesv1beta1.ImageValidatingPolicyLike,
	jsonPayloads []*unstructured.Unstructured,
	resources []*unstructured.Unstructured,
	celExceptions []*policiesv1beta1.PolicyException,
	namespaceProvider func(string) *corev1.Namespace,
	userInfo *kyvernov2.RequestInfo,
	rc *processor.ResultCounts,
	dclient dclient.Interface,
	registryAccess bool,
	f billy.Filesystem,
	contextPath string,
	continueOnFail bool,
	isFake bool,
	restMapper meta.RESTMapper,
	gceMap map[string]interface{},
	operation string,
) ([]engineapi.EngineResponse, error) {
	hasJSONPolicy := slices.ContainsFunc(ivps, func(p policiesv1beta1.ImageValidatingPolicyLike) bool {
		return p.GetSpec().EvaluationMode() == policieskyvernoio.EvaluationModeJSON
	})
	if operation == "CONNECT" {
		if hasJSONPolicy {
			return nil, fmt.Errorf("CONNECT operation is not supported for JSON-mode policies")
		}
		return nil, fmt.Errorf("CONNECT operation is not supported for image validating policies")
	}
	var lister corev1listers.SecretLister
	if dclient != nil {
		// this informer technically lives for the duration of the cli command..
		// maybe we can tolerate the fact that we don't have proper closure of it ?
		kubeClient := dclient.GetKubeClient()
		informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)

		stopCh := make(chan struct{})
		defer close(stopCh)
		informerFactory.Start(stopCh)
		informerFactory.WaitForCacheSync(stopCh)

		lister = informerFactory.Core().V1().Secrets().Lister()
	}

	if restMapper == nil {
		var mapErr error
		restMapper, mapErr = utils.GetRESTMapper(dclient)
		if mapErr != nil {
			return nil, mapErr
		}
	}
	contextProvider, err := processor.NewContextProvider(dclient, restMapper, f, contextPath, registryAccess, isFake, gceMap, nil)
	if err != nil {
		return nil, err
	}

	// Compilation captures the CLI library defaults, so initialize them first.
	provider, err := ivpolengine.NewProvider(eval.NewCompiler(lister), ivps, celExceptions, celengine.ExceptionScopeAll)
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
			if continueOnFail {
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
			if continueOnFail {
				fmt.Printf("failed to apply image validating policies on resource %s (%v)\n", resource.GetName(), err)
				continue
			}
			return responses, fmt.Errorf("failed to apply image validating policies on resource %s (%w)", resource.GetName(), err)
		}
		resp := engineapi.EngineResponse{
			Resource:       *resource,
			PolicyResponse: engineapi.PolicyResponse{},
		}

		for _, r := range engineResponse.Policies {
			if reflect.DeepEqual(r.Result, engineapi.RuleResponse{}) {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{}
			} else {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{r.Result}
			}
			resp = resp.WithPolicy(engineapi.NewImageValidatingPolicyFromLike(r.Policy))
			rc.AddValidatingPolicyResponse(false, resp)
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
		result, err := eval.Evaluate(context.TODO(), ivpols, json.Object, nil, nil, lister)
		if err != nil {
			if continueOnFail {
				fmt.Printf("failed to apply image validating policies on JSON payload: %v\n", err)
				continue
			}
			return responses, fmt.Errorf("failed to apply image validating policies on JSON payload: %w", err)
		}
		resp := engineapi.EngineResponse{
			Resource:       *json,
			PolicyResponse: engineapi.PolicyResponse{},
		}
		for p, rslt := range result {
			if rslt == nil || rslt.Skipped {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RuleSkip(p, engineapi.ImageVerify, "skip", nil).WithSkipReason(engineapi.SkipReasonMatchConditions),
				}
			} else if rslt.Error != nil {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RuleError("evaluation", engineapi.ImageVerify, "failed to evaluate policy for JSON", rslt.Error, nil),
				}
			} else if rslt.Result {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RulePass(p, engineapi.ImageVerify, "success", nil),
				}
			} else {
				resp.PolicyResponse.Rules = []engineapi.RuleResponse{
					*engineapi.RuleFail(p, engineapi.ImageVerify, rslt.Message, nil),
				}
			}
			resp = resp.WithPolicy(engineapi.NewImageValidatingPolicyFromLike(pMap[p]))
			rc.AddValidatingPolicyResponse(false, resp)
			responses = append(responses, resp)
		}
	}
	return responses, nil
}

// compileGeneratingPolicies compiles GeneratingPolicies with the given CEL exceptions.
// It returns the slice of compiled gpolengine.Policy objects, or an error if any policy fails compilation.
func compileGeneratingPolicies(
	policies []policiesv1beta1.GeneratingPolicyLike,
	celExceptions []*policiesv1beta1.PolicyException,
) ([]gpolengine.Policy, error) {
	compiler := gpolcompiler.NewCompiler()
	out := make([]gpolengine.Policy, 0, len(policies))
	for _, pol := range policies {
		scopedExceptions := celengine.ExceptionScopeAll.Select(celExceptions, pol.GetKind(), pol.GetName(), pol.GetNamespace())
		compiled, errs := compiler.Compile(pol, scopedExceptions)
		if len(errs) > 0 {
			return nil, fmt.Errorf("failed to compile policy %s (%w)", pol.GetName(), errs.ToAggregate())
		}
		out = append(out, gpolengine.Policy{
			Policy:         pol,
			CompiledPolicy: compiled,
		})
	}
	return out, nil
}

// applyDeletingPolicies evaluates DeletingPolicies against the given
// resources. DeletingPolicies may be cluster-scoped or namespaced; they are
// not admission-driven. The caller invokes this helper in the default
// resource pass or in the separate JSON-payload pass.
// Results are accumulated into a flat slice of EngineResponse values.
func applyDeletingPolicies(
	dps []policiesv1beta1.DeletingPolicyLike,
	resources []*unstructured.Unstructured,
	celExceptions []*policiesv1beta1.PolicyException,
	namespaceProvider func(string) *corev1.Namespace,
	rc *processor.ResultCounts,
	dclient dclient.Interface,
	registryAccess bool,
	f billy.Filesystem,
	contextPath string,
	isFake bool,
	restMapper meta.RESTMapper,
	gceMap map[string]interface{},
	cachedContext libs.Context,
	cachedDpolProvider dpolengine.ProviderFunc,
) ([]engineapi.EngineResponse, error) {
	if restMapper == nil {
		var mapErr error
		restMapper, mapErr = utils.GetRESTMapper(dclient)
		if mapErr != nil {
			return nil, mapErr
		}
	}
	contextProvider := cachedContext
	if contextProvider == nil {
		var err error
		contextProvider, err = processor.NewContextProvider(dclient, restMapper, f, contextPath, registryAccess, isFake, gceMap, nil)
		if err != nil {
			return nil, err
		}
		if hookContextProviderCreated != nil {
			hookContextProviderCreated()
		}
	}
	var provider dpolengine.ProviderFunc
	if cachedDpolProvider != nil {
		provider = cachedDpolProvider
	} else {
		var err error
		provider, err = dpolengine.NewProvider(dpolcompiler.NewCompiler(), dps, celExceptions, celengine.ExceptionScopeAll)
		if err != nil {
			return nil, err
		}
		if hookDpolProviderCreated != nil {
			hookDpolProviderCreated()
		}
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
			if err != nil {
				fmt.Printf("failed to apply policy %s on resource: %v\n", resource.GetName(), err)

				response := engineapi.NewEngineResponse(*resource, genericPolicy, nil)
				response = response.WithPolicyResponse(engineapi.PolicyResponse{Rules: []engineapi.RuleResponse{
					*engineapi.NewRuleResponse(policyName, engineapi.Deletion, err.Error(), engineapi.RuleStatusError, nil),
				}})

				responses = append(responses, response)
				rc.AddValidatingPolicyResponse(false, response)

				continue
			}

			status := engineapi.RuleStatusPass
			message := "resource matched"
			if !resp.Match {
				if !resp.PolicyMatched {
					// The resource is not selected by the policy's matchConstraints
					// (resourceRules, objectSelector, namespaceSelector). Align with
					// the other CEL policy types (vpol/mpol), which emit no result
					// row for constraint-excluded resources.
					continue
				}
				status = engineapi.RuleStatusFail
				message = "resource did not match"
			}

			response := engineapi.NewEngineResponse(*resource, genericPolicy, nil)
			response = response.WithPolicyResponse(engineapi.PolicyResponse{Rules: []engineapi.RuleResponse{
				*engineapi.NewRuleResponse(policyName, engineapi.Deletion, message, status, nil),
			}})

			responses = append(responses, response)

			rc.AddValidatingPolicyResponse(false, response)
		}
	}

	return responses, nil
}

// generateResourceKey returns a stable string key for an unstructured
// resource composed of APIVersion, Kind, Namespace, and Name. This key is
// used to index engine responses in TestResponse.Trigger and
// TestResponse.Target.
func generateResourceKey(resource *unstructured.Unstructured) string {
	return resource.GetAPIVersion() + "," + resource.GetKind() + "," + resource.GetNamespace() + "," + resource.GetName()
}

// convertNumericValuesToFloat64 recursively converts all numeric values in the object to float64.
func convertNumericValuesToFloat64(obj interface{}) interface{} {
	switch v := obj.(type) {
	case map[string]interface{}:
		for key, val := range v {
			v[key] = convertNumericValuesToFloat64(val)
		}
		return v
	case []interface{}:
		newSlice := make([]interface{}, len(v))
		for i, val := range v {
			newSlice[i] = convertNumericValuesToFloat64(val)
		}
		return newSlice
	case int:
		return float64(v)
	case int32:
		return float64(v)
	case int64:
		return float64(v)
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && !rv.IsNil() {
			elem := rv.Elem().Interface()
			return convertNumericValuesToFloat64(elem)
		}
		return v
	}
}

// ProcessResources processes each resource to convert numeric values to float64.
func ProcessResources(resources []*unstructured.Unstructured) []*unstructured.Unstructured {
	for _, res := range resources {
		res.Object = convertNumericValuesToFloat64(res.Object).(map[string]interface{})
	}
	return resources
}

// buildHTTPMockIndex constructs an in-memory lookup table for HTTP API-call
// mock responses. Keys use "[METHOD:]URL"; omitting METHOD creates a URL-only
// fallback for both GET and POST after the method-specific lookup. Values
// contain the response body and status code for the engine context.
func buildHTTPMockIndex(mocks []v1alpha1.APICallResponseEntry) (map[string]interface{}, error) {
	if len(mocks) == 0 {
		return nil, nil
	}
	index := make(map[string]interface{}, len(mocks))
	for _, m := range mocks {
		body, err := v1alpha1.RawExtensionToObject(m.Response.Body)
		if err != nil {
			return nil, fmt.Errorf("apiCallResponses %q: invalid body: %w", m.ResolvedURL(), err)
		}
		wrapped := wrapHTTPResponse(body, m.Response.StatusCode)
		url := m.ResolvedURL()
		method := strings.ToUpper(strings.TrimSpace(m.Method))
		key := url
		if method != "" {
			key = method + ":" + url
		}
		index[key] = wrapped
	}
	return index, nil
}

// wrapHTTPResponse wraps a raw response body with its HTTP status code into
// the standard shape expected by the CEL http() context function. A missing
// status code is defaulted to 200.
func wrapHTTPResponse(body interface{}, statusCode int) interface{} {
	if statusCode == 0 {
		statusCode = 200
	}
	return map[string]interface{}{
		"body":       body,
		"statusCode": statusCode,
	}
}

func isJSONPayloadResult(res v1alpha1.TestResult, jsonPayloadFiles sets.Set[string], k8sResourceCount int) bool {
	if len(jsonPayloadFiles) == 0 {
		return false
	}
	if k8sResourceCount == 0 {
		return true
	}
	if res.Kind == "" {
		return true
	}
	for _, r := range res.Resources {
		if jsonPayloadFiles.Has(r) || jsonPayloadFiles.Has(filepath.Base(r)) {
			return true
		}
	}
	return false
}
