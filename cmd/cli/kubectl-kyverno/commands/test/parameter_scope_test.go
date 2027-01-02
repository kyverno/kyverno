package test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/test"
	engineapi "github.com/kyverno/kyverno/pkg/engine/api"
	"github.com/stretchr/testify/require"
)

func TestRunTest_CustomClusterScopedParameter(t *testing.T) {
	const prodDeployment = `apiVersion: apps/v1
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
	const clusterLimitCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: clusterlimits.testwithcrd.example.com
spec:
  group: testwithcrd.example.com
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
	const vapTemplate = `apiVersion: admissionregistration.k8s.io/v1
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
	const paramTemplate = `apiVersion: %s
kind: %s
metadata:
  name: global-limits
spec:
  maxReplicas: 5
`
	const clusterResourcesYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: ClusterResource
spec:
  crds:
  - crd.yaml
`
	const testYAMLWithoutCRD = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: custom-cluster-param
policies:
- policy.yaml
resources:
- deployment.yaml
paramResources:
- param.yaml
results:
- isValidatingAdmissionPolicy: true
  kind: Deployment
  policy: check-custom-limit
  resources:
  - prod/workload
  result: fail
`
	const testYAMLWithCRD = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: custom-cluster-param-crd
policies:
- policy.yaml
resources:
- deployment.yaml
paramResources:
- param.yaml
clusterResources:
- cluster.yaml
results:
- isValidatingAdmissionPolicy: true
  kind: Deployment
  policy: check-custom-limit
  resources:
  - prod/workload
  result: fail
`

	runCase := func(t *testing.T, dir, policyYAML, resourceYAML, paramYAML, crdYAML, testYAML string) *engineapi.EngineResponse {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(policyYAML), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(resourceYAML), 0o600))
		if paramYAML != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "param.yaml"), []byte(paramYAML), 0o600))
		}
		if crdYAML != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "crd.yaml"), []byte(crdYAML), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster.yaml"), []byte(clusterResourcesYAML), 0o600))
		}
		testFile := filepath.Join(dir, "kyverno-test.yaml")
		require.NoError(t, os.WriteFile(testFile, []byte(testYAML), 0o600))

		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1)
		require.NoError(t, testCases[0].Err)

		resp, err := runTest(context.TODO(), io.Discard, testCases[0], false)
		require.NoError(t, err)

		for _, list := range resp.Trigger {
			for i := range list {
				if list[i].Policy().GetName() == "check-custom-limit" {
					return &list[i]
				}
			}
		}
		t.Fatalf("expected engine response for check-custom-limit")
		return nil
	}

	t.Run("without CRD", func(t *testing.T) {
		matched := runCase(
			t,
			t.TempDir(),
			fmt.Sprintf(vapTemplate, "testnocrd.example.com/v1", "ClusterLimit"),
			prodDeployment,
			fmt.Sprintf(paramTemplate, "testnocrd.example.com/v1", "ClusterLimit"),
			"",
			testYAMLWithoutCRD,
		)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusFail, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("with CRD does not require fake Namespace and uses offline evaluator", func(t *testing.T) {
		matched := runCase(
			t,
			t.TempDir(),
			fmt.Sprintf(vapTemplate, "testwithcrd.example.com/v1", "ClusterLimit"),
			prodDeployment,
			fmt.Sprintf(paramTemplate, "testwithcrd.example.com/v1", "ClusterLimit"),
			clusterLimitCRD,
			testYAMLWithCRD,
		)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusFail, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("with clusterResources empty selector Allow does not panic and honors parameterNotFoundAction", func(t *testing.T) {
		const allowSelectorVAP = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-custom-limit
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
  name: check-custom-limit
spec:
  policyName: check-custom-limit
  validationActions: [Deny]
  paramRef:
    namespace: prod
    selector:
      matchLabels:
        purpose: missing
    parameterNotFoundAction: Allow
`
		const cmParam = `apiVersion: v1
kind: ConfigMap
metadata:
  name: other
  namespace: other
data:
  maxReplicas: "5"
`
		matched := runCase(t, t.TempDir(), allowSelectorVAP, prodDeployment, cmParam, clusterLimitCRD, testYAMLWithCRD)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusPass, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("with clusterResources namespaced ConfigMap in another namespace does not match", func(t *testing.T) {
		const denyOmittedNSVAP = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-custom-limit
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
  - expression: "true"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-custom-limit
spec:
  policyName: check-custom-limit
  validationActions: [Deny]
  paramRef:
    name: limits
    parameterNotFoundAction: Deny
`
		const otherNSCM = `apiVersion: v1
kind: ConfigMap
metadata:
  name: limits
  namespace: other
data:
  maxReplicas: "5"
`
		matched := runCase(t, t.TempDir(), denyOmittedNSVAP, prodDeployment, otherNSCM, clusterLimitCRD, testYAMLWithCRD)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusError, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("custom cluster-scoped target resource is parsed after CRD registration", func(t *testing.T) {
		const clusterTargetCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: clustertargets.targetcrd.example.com
spec:
  group: targetcrd.example.com
  names:
    kind: ClusterTarget
    listKind: ClusterTargetList
    plural: clustertargets
    singular: clustertarget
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
		const clusterTargetResource = `apiVersion: targetcrd.example.com/v1
kind: ClusterTarget
metadata:
  name: global-target
`
		const targetPolicy = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-custom-limit
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [targetcrd.example.com]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [clustertargets]
  validations:
  - expression: "true"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: check-custom-limit
spec:
  policyName: check-custom-limit
  validationActions: [Deny]
  paramRef:
    name: limits
    parameterNotFoundAction: Allow
`
		const defaultCM = `apiVersion: v1
kind: ConfigMap
metadata:
  name: limits
  namespace: default
data:
  maxReplicas: "5"
`
		matched := runCase(t, t.TempDir(), targetPolicy, clusterTargetResource, defaultCM, clusterTargetCRD, testYAMLWithCRD)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusError, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("CRD scope does not leak across test cases using the same GVK", func(t *testing.T) {
		const leakCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: limits.testleak.example.com
spec:
  group: testleak.example.com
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
		policyYAML := fmt.Sprintf(vapTemplate, "testleak.example.com/v1", "Limit")
		paramYAML := fmt.Sprintf(paramTemplate, "testleak.example.com/v1", "Limit")

		// Run 1: with Namespaced CRD -> param defaults to default -> does not match prod -> error.
		matched1 := runCase(t, t.TempDir(), policyYAML, prodDeployment, paramYAML, leakCRD, testYAMLWithCRD)
		require.Len(t, matched1.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusError, matched1.PolicyResponse.Rules[0].Status())

		// Run 2: same GVK without CRD -> stale Namespaced CRD must be cleared -> matches prod -> fail.
		matched2 := runCase(t, t.TempDir(), policyYAML, prodDeployment, paramYAML, "", testYAMLWithoutCRD)
		require.Len(t, matched2.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusFail, matched2.PolicyResponse.Rules[0].Status())
	})

	t.Run("multi-document CRD file registers all CRDs in kyverno test", func(t *testing.T) {
		const multiDocCRDs = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: firstwidgets.multidoc1.example.com
spec:
  group: multidoc1.example.com
  names:
    kind: FirstWidget
    listKind: FirstWidgetList
    plural: firstwidgets
    singular: firstwidget
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: secondlimits.multidoc2.example.com
spec:
  group: multidoc2.example.com
  names:
    kind: SecondLimit
    listKind: SecondLimitList
    plural: secondlimits
    singular: secondlimit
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
		matched := runCase(
			t,
			t.TempDir(),
			fmt.Sprintf(vapTemplate, "multidoc2.example.com/v1", "SecondLimit"),
			prodDeployment,
			fmt.Sprintf(paramTemplate, "multidoc2.example.com/v1", "SecondLimit"),
			multiDocCRDs,
			testYAMLWithCRD,
		)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusError, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("unreadable parameter file returns an error instead of Allow pass", func(t *testing.T) {
		const allowVAP = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-custom-limit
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
  name: check-custom-limit
spec:
  policyName: check-custom-limit
  validationActions: [Deny]
  paramRef:
    name: limits
    namespace: prod
    parameterNotFoundAction: Allow
`
		const testYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: missing-param-file
policies:
- policy.yaml
resources:
- deployment.yaml
paramResources:
- other.yaml
- does-not-exist.yaml
results:
- isValidatingAdmissionPolicy: true
  kind: Deployment
  policy: check-custom-limit
  resources:
  - prod/workload
  result: pass
`
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(allowVAP), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: unrelated\n  namespace: default\n"), 0o600))
		testFile := filepath.Join(dir, "kyverno-test.yaml")
		require.NoError(t, os.WriteFile(testFile, []byte(testYAML), 0o600))

		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1)
		require.NoError(t, testCases[0].Err)

		_, err := runTest(context.TODO(), io.Discard, testCases[0], false)
		require.Error(t, err)
	})

	t.Run("clusterResources Namespace annotations are preserved for native admission policies", func(t *testing.T) {
		const annotationVAP = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-ns-annotation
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
  name: check-ns-annotation
spec:
  policyName: check-ns-annotation
  validationActions: [Deny]
`
		const clusterResYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: ClusterResource
metadata:
  name: cluster-ns
spec:
  resources:
  - apiVersion: v1
    kind: Namespace
    metadata:
      name: prod
      annotations:
        environment: prod
`
		const testYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: ns-annotation-test
policies:
- policy.yaml
resources:
- deployment.yaml
clusterResources:
- cluster.yaml
results:
- isValidatingAdmissionPolicy: true
  kind: Deployment
  policy: check-ns-annotation
  resources:
  - prod/workload
  result: pass
`
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(annotationVAP), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster.yaml"), []byte(clusterResYAML), 0o600))
		testFile := filepath.Join(dir, "kyverno-test.yaml")
		require.NoError(t, os.WriteFile(testFile, []byte(testYAML), 0o600))

		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1)
		require.NoError(t, testCases[0].Err)

		res, err := runTest(context.TODO(), io.Discard, testCases[0], false)
		require.NoError(t, err)
		require.NotNil(t, res)

		var matched *engineapi.EngineResponse
		for _, responses := range res.Trigger {
			for i := range responses {
				if responses[i].Policy().GetName() == "check-ns-annotation" {
					matched = &responses[i]
				}
			}
		}
		require.NotNil(t, matched)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusPass, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("inline clusterResources ConfigMap without namespace defaults to default namespace", func(t *testing.T) {
		const defaultCMVAP = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-inline-cm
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
  name: check-inline-cm
spec:
  policyName: check-inline-cm
  validationActions: [Deny]
  paramRef:
    name: limits
    namespace: default
    parameterNotFoundAction: Allow
`
		const clusterResYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: ClusterResource
metadata:
  name: inline-cm
spec:
  resources:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: limits
    data:
      maxReplicas: "5"
`
		const testYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: inline-cm-default-ns
policies:
- policy.yaml
resources:
- deployment.yaml
clusterResources:
- cluster.yaml
results:
- isValidatingAdmissionPolicy: true
  kind: Deployment
  policy: check-inline-cm
  resources:
  - prod/workload
  result: fail
`
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(defaultCMVAP), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster.yaml"), []byte(clusterResYAML), 0o600))
		testFile := filepath.Join(dir, "kyverno-test.yaml")
		require.NoError(t, os.WriteFile(testFile, []byte(testYAML), 0o600))

		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1)
		require.NoError(t, testCases[0].Err)

		res, err := runTest(context.TODO(), io.Discard, testCases[0], false)
		require.NoError(t, err)
		require.NotNil(t, res)

		var matched *engineapi.EngineResponse
		for _, responses := range res.Trigger {
			for i := range responses {
				if responses[i].Policy().GetName() == "check-inline-cm" {
					matched = &responses[i]
				}
			}
		}
		require.NotNil(t, matched)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusFail, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("git-backed nested suite resolves clusterResources and CRD paths relative to testDir", func(t *testing.T) {
		const gitNestedCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: limits.gitnested.example.com
spec:
  group: gitnested.example.com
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
		fs := memfs.New()
		writeMemFile := func(p, content string) {
			t.Helper()
			require.NoError(t, fs.MkdirAll(filepath.Dir(p), 0o750))
			f, err := fs.Create(p)
			require.NoError(t, err)
			_, err = f.Write([]byte(content))
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}

		writeMemFile("nested/policy.yaml", fmt.Sprintf(vapTemplate, "gitnested.example.com/v1", "Limit"))
		writeMemFile("nested/deployment.yaml", prodDeployment)
		writeMemFile("nested/param.yaml", fmt.Sprintf(paramTemplate, "gitnested.example.com/v1", "Limit"))
		writeMemFile("nested/crd.yaml", gitNestedCRD)
		writeMemFile("nested/cluster.yaml", clusterResourcesYAML)
		writeMemFile("nested/kyverno-test.yaml", testYAMLWithCRD)

		testCases := test.LoadTest(fs, "nested/kyverno-test.yaml")
		require.Len(t, testCases, 1)
		require.NoError(t, testCases[0].Err)

		res, err := runTest(context.TODO(), io.Discard, testCases[0], false)
		require.NoError(t, err)
		require.NotNil(t, res)

		var matched *engineapi.EngineResponse
		for _, responses := range res.Trigger {
			for i := range responses {
				if responses[i].Policy().GetName() == "check-custom-limit" {
					matched = &responses[i]
				}
			}
		}
		require.NotNil(t, matched)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusError, matched.PolicyResponse.Rules[0].Status())
	})

	t.Run("duplicate ConfigMap across paramResources and clusterResources does not panic or turn single selector into list", func(t *testing.T) {
		const selectorVAP = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: check-selector-cm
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
  name: check-selector-cm
spec:
  policyName: check-selector-cm
  validationActions: [Deny]
  paramRef:
    namespace: default
    selector:
      matchLabels:
        purpose: limits
    parameterNotFoundAction: Deny
`
		const cmParam = `apiVersion: v1
kind: ConfigMap
metadata:
  name: limits
  namespace: default
  labels:
    purpose: limits
  annotations:
data:
  maxReplicas: "5"
`
		const clusterResYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: ClusterResource
metadata:
  name: dup-cm
spec:
  resources:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: limits
      labels:
        purpose: limits
      annotations:
    data:
      maxReplicas: "5"
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: limits
      namespace: default
      labels:
        purpose: limits
      annotations:
    data:
      maxReplicas: "5"
  - apiVersion: v1
    kind: Pod
    metadata:
      generateName: unrelated-
      namespace: default
`
		const testYAML = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: dup-param-and-cluster
policies:
- policy.yaml
resources:
- deployment.yaml
- param.yaml
paramResources:
- param.yaml
clusterResources:
- cluster.yaml
results:
- isValidatingAdmissionPolicy: true
  kind: Deployment
  policy: check-selector-cm
  resources:
  - prod/workload
  result: fail
`
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(selectorVAP), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "deployment.yaml"), []byte(prodDeployment), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "param.yaml"), []byte(cmParam), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cluster.yaml"), []byte(clusterResYAML), 0o600))
		testFile := filepath.Join(dir, "kyverno-test.yaml")
		require.NoError(t, os.WriteFile(testFile, []byte(testYAML), 0o600))

		testCases := test.LoadTest(nil, testFile)
		require.Len(t, testCases, 1)
		require.NoError(t, testCases[0].Err)

		res, err := runTest(context.TODO(), io.Discard, testCases[0], false)
		require.NoError(t, err)
		require.NotNil(t, res)

		var matched *engineapi.EngineResponse
		for _, responses := range res.Trigger {
			for i := range responses {
				if responses[i].Policy().GetName() == "check-selector-cm" && responses[i].Resource.GetKind() == "Deployment" {
					matched = &responses[i]
				}
			}
		}
		require.NotNil(t, matched)
		require.Len(t, matched.PolicyResponse.Rules, 1)
		require.Equal(t, engineapi.RuleStatusFail, matched.PolicyResponse.Rules[0].Status())
	})
}
