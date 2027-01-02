package test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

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
    kind: ClusterLimit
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
kind: ClusterLimit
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
  resources:
  - apiVersion: v1
    kind: Namespace
    metadata:
      name: prod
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

	for _, tc := range []struct {
		name       string
		apiVersion string
		withCRD    bool
		testYAML   string
	}{
		{
			name:       "without CRD",
			apiVersion: "testnocrd.example.com/v1",
			withCRD:    false,
			testYAML:   testYAMLWithoutCRD,
		},
		{
			name:       "with CRD",
			apiVersion: "testwithcrd.example.com/v1",
			withCRD:    true,
			testYAML:   testYAMLWithCRD,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "policy.yaml"), []byte(fmt.Sprintf(vapTemplate, tc.apiVersion)), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "deployment.yaml"), []byte(prodDeployment), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "param.yaml"), []byte(fmt.Sprintf(paramTemplate, tc.apiVersion)), 0o600))
			if tc.withCRD {
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "crd.yaml"), []byte(clusterLimitCRD), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "cluster.yaml"), []byte(clusterResourcesYAML), 0o600))
			}
			testFile := filepath.Join(tmpDir, "kyverno-test.yaml")
			require.NoError(t, os.WriteFile(testFile, []byte(tc.testYAML), 0o600))

			testCases := test.LoadTest(nil, testFile)
			require.Len(t, testCases, 1)
			require.NoError(t, testCases[0].Err)

			resp, err := runTest(context.TODO(), io.Discard, testCases[0], false)
			require.NoError(t, err)

			var matched *engineapi.EngineResponse
			for _, list := range resp.Trigger {
				for i := range list {
					if list[i].Policy().GetName() == "check-custom-limit" {
						matched = &list[i]
					}
				}
			}
			require.NotNil(t, matched, "expected engine response for check-custom-limit")
			require.Len(t, matched.PolicyResponse.Rules, 1)
			require.Equal(t, engineapi.RuleStatusFail, matched.PolicyResponse.Rules[0].Status())
		})
	}
}
