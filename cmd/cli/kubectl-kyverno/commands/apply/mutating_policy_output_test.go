package apply

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fatihcolor "github.com/fatih/color"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/output/color"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const outputTestMutatingPolicy = `
apiVersion: policies.kyverno.io/v1beta1
kind: MutatingPolicy
metadata:
  name: add-team-label
spec:
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [pods]
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: >
        Object{metadata: Object.metadata{labels: {"team": %s}}}
`

const outputTestPod = `
apiVersion: v1
kind: Pod
metadata:
  name: pod
  namespace: default
  annotations: {}
spec:
  containers:
  - name: c
    image: nginx:latest
`

// kyverno apply -o must report, print and write one result for one MutatingPolicy applied to one Pod.
func TestCommandWithMutatingPolicyOutputFile(t *testing.T) {
	tests := []struct {
		name        string
		label       string
		wantSummary string
		wantErr     string
	}{{
		name:        "pass",
		label:       `"a"`,
		wantSummary: "pass: 1, fail: 0, warn: 0, error: 0, skip: 0",
	}, {
		name:        "error",
		label:       `object.metadata.annotations["missing"]`,
		wantSummary: "pass: 0, fail: 0, warn: 0, error: 1, skip: 0",
		wantErr:     "exit as there are policy errors",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			policyPath := filepath.Join(dir, "policy.yaml")
			resourcePath := filepath.Join(dir, "resource.yaml")
			outputPath := filepath.Join(dir, "mutated.yaml")
			require.NoError(t, os.WriteFile(policyPath, []byte(fmt.Sprintf(outputTestMutatingPolicy, tt.label)), 0o600))
			require.NoError(t, os.WriteFile(resourcePath, []byte(outputTestPod), 0o600))

			cmd := Command()
			out := &bytes.Buffer{}
			cmd.SetOut(out)
			cmd.SetErr(out)
			cmd.SetArgs([]string{policyPath, "--resource", resourcePath, "-o", outputPath})
			err := cmd.Execute()
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Contains(t, out.String(), tt.wantSummary)
			assert.Equal(t, 1, strings.Count(out.String(), "Mutation has been applied successfully"))
			written, err := os.ReadFile(outputPath)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(string(written), "kind: Pod"))
		})
	}
}

const outputTestMutatingPolicyWithSkip = `
apiVersion: policies.kyverno.io/v1beta1
kind: MutatingPolicy
metadata:
  name: skip-mutate-policy
spec:
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [pods]
  matchConditions:
  - name: is-dev-namespace
    expression: request.namespace == 'dev'
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: >
        Object{metadata: Object.metadata{labels: {"team": "a"}}}
`

func TestMutatingPolicyColorAndRemoveColor(t *testing.T) {
	origNoColor := fatihcolor.NoColor
	t.Cleanup(func() {
		fatihcolor.NoColor = origNoColor
		color.Init(origNoColor)
	})

	dir := t.TempDir()
	resourcePath := filepath.Join(dir, "resource.yaml")
	require.NoError(t, os.WriteFile(resourcePath, []byte(outputTestPod), 0o600))

	errorPolicyPath := filepath.Join(dir, "error-policy.yaml")
	require.NoError(t, os.WriteFile(errorPolicyPath, []byte(fmt.Sprintf(outputTestMutatingPolicy, `object.metadata.annotations["missing"]`)), 0o600))

	skipPolicyPath := filepath.Join(dir, "skip-policy.yaml")
	require.NoError(t, os.WriteFile(skipPolicyPath, []byte(outputTestMutatingPolicyWithSkip), 0o600))

	t.Run("error with color", func(t *testing.T) {
		fatihcolor.NoColor = false
		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{errorPolicyPath, "--resource", resourcePath})
		err := cmd.Execute()
		require.Error(t, err)

		output := out.String()
		assert.Contains(t, output, "\x1b[31;1merror while applying mutate policy\x1b[0;22m")
		assert.Contains(t, output, "\x1b[36;1madd-team-label\x1b[0;22m")
		assert.Contains(t, output, "\x1b[31;1merror:\x1b[0;22m")
	})

	t.Run("error with remove-color", func(t *testing.T) {
		fatihcolor.NoColor = false
		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{errorPolicyPath, "--resource", resourcePath, "--remove-color"})
		err := cmd.Execute()
		require.Error(t, err)

		output := out.String()
		assert.Contains(t, output, "error while applying mutate policy")
		assert.Contains(t, output, "add-team-label")
		assert.Contains(t, output, "error:")
		assert.NotContains(t, output, "\x1b[")
	})

	t.Run("skip with color", func(t *testing.T) {
		fatihcolor.NoColor = false
		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{skipPolicyPath, "--resource", resourcePath})
		err := cmd.Execute()
		require.NoError(t, err)

		output := out.String()
		assert.Contains(t, output, "\x1b[33;1mskipped mutate policy\x1b[0;22m")
		assert.Contains(t, output, "\x1b[36;1mskip-mutate-policy\x1b[0;22m")
	})

	t.Run("skip with remove-color", func(t *testing.T) {
		fatihcolor.NoColor = false
		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{skipPolicyPath, "--resource", resourcePath, "--remove-color"})
		err := cmd.Execute()
		require.NoError(t, err)

		output := out.String()
		assert.Contains(t, output, "skipped mutate policy")
		assert.Contains(t, output, "skip-mutate-policy")
		assert.NotContains(t, output, "\x1b[")
	})
}

func TestMutatingAdmissionPolicyOutputWithParameter(t *testing.T) {
	const policy = `
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicy
metadata:
  name: keep-replicas
spec:
  failurePolicy: %s
  reinvocationPolicy: Never
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: 'Object{spec: Object.spec{replicas: object.spec.replicas}}'
---
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: keep-replicas
spec:
  policyName: keep-replicas
  paramRef:
    name: %s
    namespace: trusted
    parameterNotFoundAction: %s
`
	const fixtures = "../../../../../test/cli/test-mutating-admission-policy/parameter-namespace"
	const successMessage = "Mutation has been applied successfully"

	for _, tc := range []struct {
		name          string
		failurePolicy string
		parameter     string
		action        string
		extraBinding  string
		wantSummary   string
		wantSuccess   bool
		wantError     bool
	}{
		{"matched parameter, no change", "Fail", "replica-limits", "Allow", "", "pass: 1, fail: 0, warn: 0, error: 0, skip: 0", true, false},
		{"missing parameter with Allow", "Fail", "missing", "Allow", "", "pass: 1, fail: 0, warn: 0, error: 0, skip: 0", false, false},
		{"missing parameter with Deny", "Fail", "missing", "Deny", "", "pass: 0, fail: 0, warn: 0, error: 1, skip: 0", false, true},
		{"missing parameter with Deny and Ignore", "Ignore", "missing", "Deny", "", "pass: 0, fail: 0, warn: 0, error: 0, skip: 1", false, false},
		{
			name:          "two missing-parameter bindings with Allow",
			failurePolicy: "Fail",
			parameter:     "missing",
			action:        "Allow",
			extraBinding: `---
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: keep-replicas-missing-2
spec:
  policyName: keep-replicas
  paramRef:
    name: missing-2
    namespace: trusted
    parameterNotFoundAction: Allow
`,
			wantSummary: "pass: 2, fail: 0, warn: 0, error: 0, skip: 0",
			wantSuccess: false,
			wantError:   false,
		},
		{
			name:          "matched parameter followed by missing parameter with Allow",
			failurePolicy: "Fail",
			parameter:     "replica-limits",
			action:        "Allow",
			extraBinding: `---
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: keep-replicas-missing
spec:
  policyName: keep-replicas
  paramRef:
    name: missing
    namespace: trusted
    parameterNotFoundAction: Allow
`,
			wantSummary: "pass: 2, fail: 0, warn: 0, error: 0, skip: 0",
			wantSuccess: true,
			wantError:   false,
		},
		{
			name:          "matched parameter followed by missing parameter with Deny",
			failurePolicy: "Fail",
			parameter:     "replica-limits",
			action:        "Allow",
			extraBinding: `---
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: keep-replicas-missing
spec:
  policyName: keep-replicas
  paramRef:
    name: missing
    namespace: trusted
    parameterNotFoundAction: Deny
`,
			wantSummary: "pass: 0, fail: 0, warn: 0, error: 1, skip: 0",
			wantSuccess: false,
			wantError:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policyPath := filepath.Join(t.TempDir(), "policy.yaml")
			require.NoError(t, os.WriteFile(policyPath, []byte(fmt.Sprintf(policy, tc.failurePolicy, tc.parameter, tc.action)+tc.extraBinding), 0o600))

			cmd := Command()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{policyPath, "--resource", filepath.Join(fixtures, "resource.yaml"), "--parameter-resource", filepath.Join(fixtures, "params.yaml"), "--remove-color"})
			err := cmd.Execute()
			if tc.wantError {
				require.EqualError(t, err, "exit as there are policy errors")
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, out.String(), tc.wantSummary)
			assert.Equal(t, tc.wantSuccess, strings.Contains(out.String(), successMessage), out.String())
		})
	}

	t.Run("skipped via matchConditions", func(t *testing.T) {
		const skipPolicy = `
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicy
metadata:
  name: skip-via-match-conditions
spec:
  failurePolicy: Fail
  reinvocationPolicy: Never
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  matchConditions:
  - name: never-match
    expression: 'false'
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: 'Object{spec: Object.spec{replicas: 99}}'
`
		policyPath := filepath.Join(t.TempDir(), "policy.yaml")
		require.NoError(t, os.WriteFile(policyPath, []byte(skipPolicy), 0o600))

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{policyPath, "--resource", filepath.Join(fixtures, "resource.yaml"), "--remove-color"})
		require.NoError(t, cmd.Execute())
		assert.Contains(t, out.String(), "pass: 0, fail: 0, warn: 0, error: 0, skip: 1")
		assert.NotContains(t, out.String(), successMessage)
	})
}

func TestValidatingAdmissionPolicyOutputWithParameter(t *testing.T) {
	const policy = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-replicas
spec:
  failurePolicy: %s
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: object.spec.replicas <= int(params.data.maxReplicas)
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-replicas
spec:
  policyName: check-replicas
  validationActions: [Deny]
  paramRef:
    name: %s
    namespace: trusted
    parameterNotFoundAction: %s
`
	const fixtures = "../../../../../test/cli/test-validating-admission-policy/parameter-namespace"

	for _, tc := range []struct {
		name          string
		failurePolicy string
		parameter     string
		action        string
		wantSummary   string
		wantError     bool
	}{
		{"missing parameter with Allow", "Fail", "missing", "Allow", "pass: 1, fail: 0, warn: 0, error: 0, skip: 0", false},
		{"missing parameter with Deny", "Fail", "missing", "Deny", "pass: 0, fail: 0, warn: 0, error: 1, skip: 0", true},
		{"missing parameter with Deny and Ignore", "Ignore", "missing", "Deny", "pass: 0, fail: 0, warn: 0, error: 0, skip: 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policyPath := filepath.Join(t.TempDir(), "policy.yaml")
			require.NoError(t, os.WriteFile(policyPath, []byte(fmt.Sprintf(policy, tc.failurePolicy, tc.parameter, tc.action)), 0o600))

			cmd := Command()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{policyPath, "--resource", filepath.Join(fixtures, "resource.yaml"), "--parameter-resource", filepath.Join(fixtures, "params.yaml"), "--remove-color"})
			err := cmd.Execute()
			if tc.wantError {
				require.EqualError(t, err, "exit as there are policy errors")
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, out.String(), tc.wantSummary)
		})
	}
}

func TestCustomClusterScopedParameterInApply(t *testing.T) {
	const prodDeployment = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: workload
  namespace: prod
spec:
  replicas: 10
  selector:
    matchLabels:
      app: workload
  template:
    metadata:
      labels:
        app: workload
    spec:
      containers:
      - name: app
        image: nginx:latest
`
	const clusterLimitCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: clusterlimits.withcrd.example.com
spec:
  group: withcrd.example.com
  names:
    kind: ClusterLimit
    listKind: ClusterLimitList
    plural: clusterlimits
    singular: clusterlimit
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`
	const namespacedLimitCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: namespacedlimits.namespacedcrd.example.com
spec:
  group: namespacedcrd.example.com
  names:
    kind: NamespacedLimit
    listKind: NamespacedLimitList
    plural: namespacedlimits
    singular: namespacedlimit
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`
	const vapTemplate = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-custom-limit
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: %s
    kind: %s
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: object.spec.replicas <= params.spec.maxReplicas
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-custom-limit
spec:
  policyName: check-custom-limit
  validationActions: [Deny]
  paramRef:
    name: global-limits
    parameterNotFoundAction: Deny
`
	const mapTemplate = `
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicy
metadata:
  name: apply-custom-limit
spec:
  failurePolicy: Fail
  reinvocationPolicy: Never
  paramKind:
    apiVersion: %s
    kind: %s
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: 'Object{spec: Object.spec{replicas: params.spec.maxReplicas}}'
---
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: apply-custom-limit
spec:
  policyName: apply-custom-limit
  paramRef:
    name: global-limits
    parameterNotFoundAction: Deny
`
	const paramTemplate = `
apiVersion: %s
kind: %s
metadata:
  name: global-limits
spec:
  maxReplicas: 5
`

	for _, tc := range []struct {
		name        string
		apiVersion  string
		kind        string
		crdYAML     string
		wantVAPSum  string
		wantVAPErr  string
		wantMAPSum  string
		wantMAPErr  string
		wantMutated bool
	}{
		{
			name:        "custom cluster-scoped parameter without CRD matches target outside default",
			apiVersion:  "nocrd.example.com/v1",
			kind:        "ClusterLimit",
			wantVAPSum:  "pass: 0, fail: 1, warn: 0, error: 0, skip: 0",
			wantVAPErr:  "exit as there are policy violations",
			wantMAPSum:  "pass: 1, fail: 0, warn: 0, error: 0, skip: 0",
			wantMutated: true,
		},
		{
			name:        "custom cluster-scoped parameter with CRD matches target outside default",
			apiVersion:  "withcrd.example.com/v1",
			kind:        "ClusterLimit",
			crdYAML:     clusterLimitCRD,
			wantVAPSum:  "pass: 0, fail: 1, warn: 0, error: 0, skip: 0",
			wantVAPErr:  "exit as there are policy violations",
			wantMAPSum:  "pass: 1, fail: 0, warn: 0, error: 0, skip: 0",
			wantMutated: true,
		},
		{
			name:        "custom namespaced parameter with CRD defaults to default and does not match prod target",
			apiVersion:  "namespacedcrd.example.com/v1",
			kind:        "NamespacedLimit",
			crdYAML:     namespacedLimitCRD,
			wantVAPSum:  "pass: 0, fail: 0, warn: 0, error: 1, skip: 0",
			wantVAPErr:  "exit as there are policy errors",
			wantMAPSum:  "pass: 0, fail: 0, warn: 0, error: 1, skip: 0",
			wantMAPErr:  "exit as there are policy errors",
			wantMutated: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			resourcePath := filepath.Join(dir, "deployment.yaml")
			paramPath := filepath.Join(dir, "param.yaml")
			vapPath := filepath.Join(dir, "vap.yaml")
			mapPath := filepath.Join(dir, "map.yaml")
			require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
			require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, tc.apiVersion, tc.kind)), 0o600))
			require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, tc.apiVersion, tc.kind)), 0o600))
			require.NoError(t, os.WriteFile(mapPath, []byte(fmt.Sprintf(mapTemplate, tc.apiVersion, tc.kind)), 0o600))

			extraArgs := []string{}
			if tc.crdYAML != "" {
				crdPath := filepath.Join(dir, "crd.yaml")
				require.NoError(t, os.WriteFile(crdPath, []byte(tc.crdYAML), 0o600))
				extraArgs = append(extraArgs, "--crd-paths", crdPath)
			}

			t.Run("validation", func(t *testing.T) {
				cmd := Command()
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				args := append([]string{vapPath, "--resource", resourcePath, "--parameter-resource", paramPath, "--remove-color"}, extraArgs...)
				cmd.SetArgs(args)
				err := cmd.Execute()
				if tc.wantVAPErr != "" {
					require.EqualError(t, err, tc.wantVAPErr)
				} else {
					require.NoError(t, err)
				}
				assert.Contains(t, out.String(), tc.wantVAPSum)
			})

			t.Run("mutation", func(t *testing.T) {
				cmd := Command()
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				args := append([]string{mapPath, "--resource", resourcePath, "--parameter-resource", paramPath, "--remove-color"}, extraArgs...)
				cmd.SetArgs(args)
				err := cmd.Execute()
				if tc.wantMAPErr != "" {
					require.EqualError(t, err, tc.wantMAPErr)
				} else {
					require.NoError(t, err)
				}
				assert.Contains(t, out.String(), tc.wantMAPSum)
				assert.Equal(t, tc.wantMutated, strings.Contains(out.String(), "Mutation has been applied successfully"), out.String())
			})
		})
	}

	t.Run("multiple --crd-paths keep earlier CRD scopes for parameter loading", func(t *testing.T) {
		const otherCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: otherwidgets.othercrd.example.com
spec:
  group: othercrd.example.com
  names:
    kind: OtherWidget
    listKind: OtherWidgetList
    plural: otherwidgets
    singular: otherwidget
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`
		const multiNamespacedCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: namespacedlimits.multicrd.example.com
spec:
  group: multicrd.example.com
  names:
    kind: NamespacedLimit
    listKind: NamespacedLimitList
    plural: namespacedlimits
    singular: namespacedlimit
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		crd1Path := filepath.Join(dir, "crd1.yaml")
		crd2Path := filepath.Join(dir, "crd2.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "multicrd.example.com/v1", "NamespacedLimit")), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, "multicrd.example.com/v1", "NamespacedLimit")), 0o600))
		require.NoError(t, os.WriteFile(crd1Path, []byte(multiNamespacedCRD), 0o600))
		require.NoError(t, os.WriteFile(crd2Path, []byte(otherCRD), 0o600))

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{
			vapPath,
			"--resource", resourcePath,
			"--parameter-resource", paramPath,
			"--crd-paths", crd1Path,
			"--crd-paths", crd2Path,
			"--remove-color",
		})
		err := cmd.Execute()
		require.EqualError(t, err, "exit as there are policy errors")
		assert.Contains(t, out.String(), "pass: 0, fail: 0, warn: 0, error: 1, skip: 0")
	})

	t.Run("missing CRD path with continue-on-fail prevents VAP and MAP evaluation", func(t *testing.T) {
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		mapPath := filepath.Join(dir, "map.yaml")
		missingCRDPath := filepath.Join(dir, "missing-crd.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "failcrd.example.com/v1", "NamespacedLimit")), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, "failcrd.example.com/v1", "NamespacedLimit")), 0o600))
		require.NoError(t, os.WriteFile(mapPath, []byte(fmt.Sprintf(mapTemplate, "failcrd.example.com/v1", "NamespacedLimit")), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath, mapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramPath},
			CrdPaths:       []string{missingCRDPath},
			ContinueOnFail: true,
		}
		rc, _, _, responses, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.NoError(t, err)
		assert.Empty(t, responses)
		require.NotNil(t, rc)
		assert.Equal(t, 1, rc.Error)
		assert.Equal(t, 0, rc.Pass)
		assert.Equal(t, 0, rc.Fail)
	})

	t.Run("missing CRD path with continue-on-fail does not truncate output file", func(t *testing.T) {
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		mapPath := filepath.Join(dir, "map.yaml")
		outputPath := filepath.Join(dir, "existing-output.yaml")
		missingCRDPath := filepath.Join(dir, "missing-crd.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "failcrd.example.com/v1", "NamespacedLimit")), 0o600))
		require.NoError(t, os.WriteFile(mapPath, []byte(fmt.Sprintf(mapTemplate, "failcrd.example.com/v1", "NamespacedLimit")), 0o600))
		require.NoError(t, os.WriteFile(outputPath, []byte("keep-existing-content\n"), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{mapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramPath},
			CrdPaths:       []string{missingCRDPath},
			OutputFile:     outputPath,
			ContinueOnFail: true,
		}
		rc, _, _, responses, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.NoError(t, err)
		assert.Empty(t, responses)
		require.NotNil(t, rc)
		assert.Equal(t, 1, rc.Error)

		got, err := os.ReadFile(outputPath)
		require.NoError(t, err)
		assert.Equal(t, "keep-existing-content\n", string(got))
	})

	t.Run("malformed CRD YAML fails preload", func(t *testing.T) {
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		badCRDPath := filepath.Join(dir, "bad-crd.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "badcrd.example.com/v1", "ClusterLimit")), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, "badcrd.example.com/v1", "ClusterLimit")), 0o600))
		require.NoError(t, os.WriteFile(badCRDPath, []byte("apiVersion: [unclosed"), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramPath},
			CrdPaths:       []string{badCRDPath},
			ContinueOnFail: false,
		}
		_, _, _, _, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)
	})

	t.Run("malformed CRD fields fail preload", func(t *testing.T) {
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		badCRDPath := filepath.Join(dir, "bad-crd-fields.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "badfields.example.com/v1", "ClusterLimit")), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, "badfields.example.com/v1", "ClusterLimit")), 0o600))
		require.NoError(t, os.WriteFile(badCRDPath, []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: broken\nspec: not-an-object\n"), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramPath},
			CrdPaths:       []string{badCRDPath},
			ContinueOnFail: false,
		}
		_, _, _, _, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)
	})

	t.Run("unreadable second parameter file returns an error instead of Allow pass", func(t *testing.T) {
		const allowVAP = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-allow
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: "false"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-allow
spec:
  policyName: check-allow
  validationActions: [Deny]
  paramRef:
    name: limits
    namespace: prod
    parameterNotFoundAction: Allow
`
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		existingParamPath := filepath.Join(dir, "other.yaml")
		missingParamPath := filepath.Join(dir, "missing.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(existingParamPath, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: unrelated\n  namespace: default\n"), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(allowVAP), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{existingParamPath, missingParamPath},
		}
		_, _, _, _, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)

		paramDir := filepath.Join(dir, "params-dir")
		require.NoError(t, os.MkdirAll(paramDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(paramDir, "other.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: unrelated\n  namespace: default\n"), 0o600))
		cfgDir := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramDir, missingParamPath},
		}
		_, _, _, _, err = cfgDir.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)
	})

	t.Run("unknown CRD field fails strict preload", func(t *testing.T) {
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		badCRDPath := filepath.Join(dir, "typo-crd.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "typo.example.com/v1", "Limit")), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, "typo.example.com/v1", "Limit")), 0o600))
		require.NoError(t, os.WriteFile(badCRDPath, []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: limits.typo.example.com
spec:
  group: typo.example.com
  names:
    kind: Limit
    listKind: LimitList
    plural: limits
    singular: limit
  scoep: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
`), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramPath},
			CrdPaths:       []string{badCRDPath},
			ContinueOnFail: false,
		}
		_, _, _, _, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)
	})

	t.Run("CRD scope does not leak across repeated apply invocations with the same GVK", func(t *testing.T) {
		const leakCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: limits.leakcheck.example.com
spec:
  group: leakcheck.example.com
  names:
    kind: Limit
    listKind: LimitList
    plural: limits
    singular: limit
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		paramPath := filepath.Join(dir, "param.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		crdPath := filepath.Join(dir, "crd.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(paramPath, []byte(fmt.Sprintf(paramTemplate, "leakcheck.example.com/v1", "Limit")), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(fmt.Sprintf(vapTemplate, "leakcheck.example.com/v1", "Limit")), 0o600))
		require.NoError(t, os.WriteFile(crdPath, []byte(leakCRD), 0o600))

		// First run: with Namespaced CRD -> param defaults to default, does not match prod -> error: 1.
		cmd1 := Command()
		var out1 bytes.Buffer
		cmd1.SetOut(&out1)
		cmd1.SetErr(&out1)
		cmd1.SetArgs([]string{vapPath, "--resource", resourcePath, "--parameter-resource", paramPath, "--crd-paths", crdPath, "--remove-color"})
		require.EqualError(t, cmd1.Execute(), "exit as there are policy errors")
		assert.Contains(t, out1.String(), "pass: 0, fail: 0, warn: 0, error: 1, skip: 0")

		// Second run: same GVK without CRD -> stale Namespaced CRD must be cleared so unnamespaced param matches prod -> fail: 1.
		cmd2 := Command()
		var out2 bytes.Buffer
		cmd2.SetOut(&out2)
		cmd2.SetErr(&out2)
		cmd2.SetArgs([]string{vapPath, "--resource", resourcePath, "--parameter-resource", paramPath, "--remove-color"})
		require.EqualError(t, cmd2.Execute(), "exit as there are policy violations")
		assert.Contains(t, out2.String(), "pass: 0, fail: 1, warn: 0, error: 0, skip: 0")
	})

	t.Run("overlapping directory and file parameter paths do not panic", func(t *testing.T) {
		const cmVAP = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-cm-limit
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: "object.spec.replicas <= int(params.data.maxReplicas)"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-cm-limit
spec:
  policyName: check-cm-limit
  validationActions: [Deny]
  paramRef:
    name: limits
    namespace: prod
    parameterNotFoundAction: Deny
`
		const cmParam = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: limits
  namespace: prod
data:
  maxReplicas: "5"
`
		dir := t.TempDir()
		paramsDir := filepath.Join(dir, "params")
		require.NoError(t, os.MkdirAll(paramsDir, 0o750))
		resourcePath := filepath.Join(dir, "deployment.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		limitsPath := filepath.Join(paramsDir, "limits.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(cmVAP), 0o600))
		require.NoError(t, os.WriteFile(limitsPath, []byte(cmParam), 0o600))

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{
			vapPath,
			"--resource", resourcePath,
			"--parameter-resource", paramsDir,
			"--parameter-resource", limitsPath,
			"--remove-color",
		})
		require.EqualError(t, cmd.Execute(), "exit as there are policy violations")
		assert.Contains(t, out.String(), "pass: 0, fail: 1, warn: 0, error: 0, skip: 0")
	})

	t.Run("conflicting duplicate parameter resources return actionable error without panicking", func(t *testing.T) {
		const cmVAP = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-cm-limit
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: "object.spec.replicas <= int(params.data.maxReplicas)"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-cm-limit
spec:
  policyName: check-cm-limit
  validationActions: [Deny]
  paramRef:
    name: limits
    namespace: prod
    parameterNotFoundAction: Deny
`
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		paramA := filepath.Join(dir, "limits-a.yaml")
		paramB := filepath.Join(dir, "limits-b.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(cmVAP), 0o600))
		require.NoError(t, os.WriteFile(paramA, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: limits\n  namespace: prod\ndata:\n  maxReplicas: \"5\"\n"), 0o600))
		require.NoError(t, os.WriteFile(paramB, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: limits\n  namespace: prod\ndata:\n  maxReplicas: \"20\"\n"), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramA, paramB},
		}
		_, _, _, _, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting duplicate parameter resource")
	})

	t.Run("namespace resource in apply preserves annotations for VAP evaluation", func(t *testing.T) {
		const nsVAP = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: require-prod-annotation
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: "namespaceObject.metadata.annotations['environment'] == 'prod'"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: require-prod-annotation
spec:
  policyName: require-prod-annotation
  validationActions: [Deny]
`
		const prodNS = `
apiVersion: v1
kind: Namespace
metadata:
  name: prod
  annotations:
    environment: prod
`
		dir := t.TempDir()
		nsPath := filepath.Join(dir, "ns.yaml")
		deployPath := filepath.Join(dir, "deployment.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		require.NoError(t, os.WriteFile(nsPath, []byte(prodNS), 0o600))
		require.NoError(t, os.WriteFile(deployPath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(nsVAP), 0o600))

		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{
			vapPath,
			"--resource", nsPath,
			"--resource", deployPath,
			"--remove-color",
		})
		require.NoError(t, cmd.Execute())
		assert.Contains(t, out.String(), "pass: 1, fail: 0, warn: 0, error: 0, skip: 0")
	})

	t.Run("unnamed parameter objects return actionable error instead of panicking", func(t *testing.T) {
		const cmVAP = `
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-cm-limit
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  validations:
  - expression: "object.spec.replicas <= int(params.data.maxReplicas)"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-cm-limit
spec:
  policyName: check-cm-limit
  validationActions: [Deny]
  paramRef:
    namespace: prod
    selector: {}
    parameterNotFoundAction: Deny
`
		const unnamedParams = `
apiVersion: v1
kind: ConfigMap
metadata:
  generateName: limit-
  namespace: prod
data:
  maxReplicas: "5"
---
apiVersion: v1
kind: ConfigMap
metadata:
  generateName: limit-
  namespace: prod
data:
  maxReplicas: "10"
`
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		vapPath := filepath.Join(dir, "vap.yaml")
		paramsPath := filepath.Join(dir, "params.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(vapPath, []byte(cmVAP), 0o600))
		require.NoError(t, os.WriteFile(paramsPath, []byte(unnamedParams), 0o600))

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{vapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{paramsPath},
		}
		_, _, _, _, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing metadata.name")
	})

	t.Run("mixed file and stdin parameter paths preserve argument order", func(t *testing.T) {
		const orderedMAP = `
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicy
metadata:
  name: ordered-params
spec:
  failurePolicy: Fail
  reinvocationPolicy: Never
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [apps]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [deployments]
  mutations:
  - patchType: ApplyConfiguration
    applyConfiguration:
      expression: >
        Object{
          spec: Object.spec{
            replicas: int(params.items[0].data.replicas)
          },
          metadata: Object.metadata{
            labels: {"second": params.items[1].data.tag}
          }
        }
---
apiVersion: admissionregistration.k8s.io/v1alpha1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: ordered-params
spec:
  policyName: ordered-params
  paramRef:
    namespace: prod
    selector:
      matchLabels:
        role: ordered
    parameterNotFoundAction: Deny
`
		const param1YAML = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: first
  namespace: prod
  labels:
    role: ordered
data:
  replicas: "7"
`
		const param2YAML = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: second
  namespace: prod
  labels:
    role: ordered
data:
  tag: from-stdin
`
		dir := t.TempDir()
		resourcePath := filepath.Join(dir, "deployment.yaml")
		mapPath := filepath.Join(dir, "map.yaml")
		param1Path := filepath.Join(dir, "param1.yaml")
		require.NoError(t, os.WriteFile(resourcePath, []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(mapPath, []byte(orderedMAP), 0o600))
		require.NoError(t, os.WriteFile(param1Path, []byte(param1YAML), 0o600))

		r, w, err := os.Pipe()
		require.NoError(t, err)
		_, err = w.WriteString(param2YAML)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		origStdin := os.Stdin
		os.Stdin = r
		defer func() {
			os.Stdin = origStdin
			_ = r.Close()
		}()

		cfg := ApplyCommandConfig{
			PolicyPaths:    []string{mapPath},
			ResourcePaths:  []string{resourcePath},
			ParamResources: []string{param1Path, "-"},
		}
		_, _, _, responses, err := cfg.applyCommandHelper(context.TODO(), io.Discard)
		require.NoError(t, err)
		require.Len(t, responses, 1)
		require.Len(t, responses[0].PolicyResponse.Rules, 1)
		assert.Equal(t, engineapi.RuleStatusPass, responses[0].PolicyResponse.Rules[0].Status())
		assert.Equal(t, "from-stdin", responses[0].PatchedResource.GetLabels()["second"])
		replicas, found, err := unstructured.NestedInt64(responses[0].PatchedResource.Object, "spec", "replicas")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, int64(7), replicas)
	})

	t.Run("multiple stdin consumers are rejected in checkArguments", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  ApplyCommandConfig
		}{
			{
				name: "resource and parameter-resource both use stdin",
				cfg: ApplyCommandConfig{
					PolicyPaths:    []string{"policy.yaml"},
					ResourcePaths:  []string{"-"},
					ParamResources: []string{"-"},
				},
			},
			{
				name: "policy and parameter-resource both use stdin",
				cfg: ApplyCommandConfig{
					PolicyPaths:    []string{"-"},
					ResourcePaths:  []string{"resource.yaml"},
					ParamResources: []string{"-"},
				},
			},
			{
				name: "target-resource and parameter-resource both use stdin",
				cfg: ApplyCommandConfig{
					PolicyPaths:         []string{"policy.yaml"},
					ResourcePaths:       []string{"resource.yaml"},
					TargetResourcePaths: []string{"-"},
					ParamResources:      []string{"-"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.cfg.checkArguments()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "stdin pipe")
			})
		}
	})
}
