package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestApplyClusterResourceCollisions runs the built CLI against discovery and resource fixtures, including its process exit status.
func TestApplyClusterResourceCollisions(t *testing.T) {
	binary := os.Getenv("KYVERNO_CLI_BIN")
	if binary == "" {
		t.Skip("run make test-cli-local-cluster to build and exercise the CLI")
	}
	fixtureDir := "cluster-resource-collision"
	fixture, err := os.ReadFile(filepath.Join(fixtureDir, "resources.json"))
	if err != nil {
		t.Fatal(err)
	}
	var resources struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(fixture, &resources); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		write := func(value any) {
			if err := json.NewEncoder(w).Encode(value); err != nil {
				t.Errorf("mock API response: %v", err)
			}
		}
		switch r.URL.Path {
		case "/api":
			write(map[string]any{"kind": "APIVersions", "apiVersion": "v1", "versions": []string{"v1"}})
			return
		case "/apis":
			groups := []metav1.APIGroup{}
			for _, group := range []string{"alpha.example.com", "beta.example.com"} {
				version := metav1.GroupVersionForDiscovery{GroupVersion: group + "/v1", Version: "v1"}
				groups = append(groups, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version})
			}
			write(metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}, Groups: groups})
			return
		case "/api/v1":
			write(metav1.APIResourceList{
				GroupVersion: "v1", APIResources: []metav1.APIResource{
					{Name: "namespaces", Kind: "Namespace", Verbs: []string{"get", "list", "watch"}},
					{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: []string{"get", "list"}},
				},
			})
			return
		case "/api/v1/namespaces":
			if r.URL.Query().Get("watch") == "true" {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			write(map[string]any{"apiVersion": "v1", "kind": "NamespaceList", "metadata": map[string]any{"resourceVersion": "1"}, "items": []any{
				map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "default", "resourceVersion": "1"}},
			}})
			return
		case "/api/v1/namespaces/default/configmaps/params":
			write(map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "params", "namespace": "default"}, "data": map[string]any{"allowed": "yes"}})
			return
		case "/api/v1/namespaces/default", "/api/v1/namespaces/other":
			write(map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": filepath.Base(r.URL.Path), "resourceVersion": "1"}})
			return
		}
		for i, group := range []string{"alpha.example.com", "beta.example.com"} {
			base := "/apis/" + group + "/v1"
			if r.URL.Path == base {
				write(metav1.APIResourceList{GroupVersion: group + "/v1", APIResources: []metav1.APIResource{
					{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: []string{"get", "list"}},
					{Name: "widgets/status", Kind: "Widget", Namespaced: true, Verbs: []string{"get"}},
					{Name: "widgets/resize", Kind: "Widget", Namespaced: true, Verbs: []string{"get"}},
					{Name: "widgets/scale", Kind: "Scale", Group: "autoscaling", Version: "v1", Namespaced: true, Verbs: []string{"get"}},
				}})
				return
			}
			listPath := base + "/namespaces/default/widgets"
			if r.URL.Path == listPath || r.URL.Path == base+"/widgets" {
				items := []json.RawMessage{resources.Items[i]}
				if r.URL.Path == base+"/widgets" {
					var other map[string]any
					if err := json.Unmarshal(resources.Items[i], &other); err != nil {
						t.Error(err)
						return
					}
					other["metadata"].(map[string]any)["namespace"] = "other"
					otherJSON, err := json.Marshal(other)
					if err != nil {
						t.Error(err)
						return
					}
					items = append(items, otherJSON)
				}
				write(map[string]any{"apiVersion": group + "/v1", "kind": "WidgetList", "items": items})
				return
			}
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, base+"/namespaces/"), "/")
			if len(parts) == 4 && (parts[0] == "default" || parts[0] == "other") && parts[1] == "widgets" && parts[2] == "shared" && (parts[3] == "status" || parts[3] == "resize" || parts[3] == "scale") {
				var resource map[string]any
				if err := json.Unmarshal(resources.Items[i], &resource); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				resource["metadata"].(map[string]any)["namespace"] = parts[0]
				resource["spec"] = map[string]any{"allowed": parts[3] == "resize"}
				if parts[3] == "scale" {
					resource["apiVersion"] = "autoscaling/v1"
					resource["kind"] = "Scale"
					resource["spec"] = map[string]any{"replicas": 1}
				}
				write(resource)
				return
			}
		}
		t.Errorf("unexpected mock API request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	kubeconfig := filepath.Join(t.TempDir(), "config")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: mock\n  cluster:\n    server: %s\ncontexts:\n- name: mock\n  context:\n    cluster: mock\n    user: mock\ncurrent-context: mock\nusers:\n- name: mock\n  user: {}\n", server.URL)
	if err := os.WriteFile(kubeconfig, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name     string
		policy   string
		count    int
		passes   int
		failures int
		rules    int
		output   string
		values   string
	}{
		{name: "cross-group", policy: "policy.yaml", count: 2, passes: 1, failures: 1, rules: 1},
		{name: "parent-and-subresources", policy: "subresources-policy.yaml", count: 3, passes: 2, failures: 1, rules: 1},
		{name: "subresource-only", policy: "subresource-only-policy.yaml", count: 1, failures: 1, rules: 1},
		{name: "parent-and-status-policies", policy: "parent-and-status-policies.yaml", count: 2, passes: 1, failures: 1, rules: 2},
		{name: "scale-request-identity", policy: "scale-policy.yaml", count: 1, passes: 1, rules: 1},
		{name: "deleting-scale-endpoint", policy: "deleting-scale-policy.yaml", count: 1, passes: 1, rules: 1},
		{name: "native-validation-update", policy: "native-validating-scale-policy.yaml", values: "update-values.yaml", count: 1, failures: 1, rules: 1, output: "scale replicas must increase"},
		{name: "native-mutation-update", policy: "native-mutating-scale-policy.yaml", values: "update-values.yaml", count: 1, passes: 1, rules: 1, output: "replicas: 2"},
	} {
		for _, namespace := range []string{"default", ""} {
			for _, concurrency := range []int{1, 2, 4} {
				t.Run(fmt.Sprintf("%s/namespace=%s/concurrency=%d", scenario.name, namespace, concurrency), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					// The executable is supplied by the Makefile target, never by API responses or fixtures.
					args := []string{"apply", filepath.Join(fixtureDir, scenario.policy), "--cluster", "--kubeconfig", kubeconfig, "--concurrent", fmt.Sprint(concurrency), "--remove-color"}
					if scenario.values != "" {
						args = append(args, "--values-file", filepath.Join(fixtureDir, scenario.values))
					}
					if namespace != "" {
						args = append(args, "--namespace", namespace)
					}
					cmd := exec.CommandContext(ctx, binary, args...) // #nosec G204
					output, err := cmd.CombinedOutput()
					var exitErr *exec.ExitError
					if scenario.failures == 0 {
						if err != nil {
							t.Fatalf("expected success, got %v\n%s", err, output)
						}
					} else if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
						t.Fatalf("expected policy violation exit status 1, got %v\n%s", err, output)
					}
					if scenario.output != "" && !strings.Contains(string(output), scenario.output) {
						t.Errorf("missing %q in CLI output:\n%s", scenario.output, output)
					}
					multiplier := 1
					if namespace == "" {
						multiplier = 2
					}
					for _, expected := range []string{
						fmt.Sprintf("Applying %d policy rule(s) to %d resource(s)", scenario.rules, scenario.count*multiplier),
						fmt.Sprintf("pass: %d, fail: %d, warn: 0, error: 0, skip: 0", scenario.passes*multiplier, scenario.failures*multiplier),
					} {
						if !strings.Contains(string(output), expected) {
							t.Errorf("missing %q in CLI output:\n%s", expected, output)
						}
					}
				})
			}
		}
	}

	t.Run("native-namespace-parameter-scope", func(t *testing.T) {
		for _, tc := range []struct {
			name, parameterNamespace string
			wantError                bool
		}{
			{name: "implicit namespace rejected", wantError: true},
			{name: "explicit namespace accepted", parameterNamespace: "    namespace: default\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				policy := fmt.Sprintf(`apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: validate-namespaces
spec:
  failurePolicy: Fail
  paramKind:
    apiVersion: v1
    kind: ConfigMap
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: [v1]
      operations: [CREATE]
      resources: [namespaces]
  validations:
  - expression: "params.data.allowed == 'yes'"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: validate-namespaces-binding
spec:
  policyName: validate-namespaces
  validationActions: [Deny]
  paramRef:
    name: params
%s    parameterNotFoundAction: Deny
`, tc.parameterNamespace)
				path := filepath.Join(t.TempDir(), "policy.yaml")
				if err := os.WriteFile(path, []byte(policy), 0o600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, "apply", path, "--cluster", "--cluster-wide-resources", "--kubeconfig", kubeconfig, "--remove-color") // #nosec G204
				output, err := cmd.CombinedOutput()
				if tc.wantError {
					var exitErr *exec.ExitError
					if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 || !strings.Contains(string(output), "can't use namespaced paramRef to match cluster-scoped resources") {
						t.Fatalf("expected a visible parameter scope error and nonzero exit, got %v\n%s", err, output)
					}
				} else if err != nil || !strings.Contains(string(output), "pass: 1, fail: 0") {
					t.Fatalf("expected successful evaluation with explicit parameter namespace, got %v\n%s", err, output)
				}
			})
		}
	})

	t.Run("generate-exceptions-subresource-endpoint", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		args := []string{
			"apply",
			filepath.Join(fixtureDir, "subresource-only-policy.yaml"),
			"--cluster",
			"--kubeconfig", kubeconfig,
			"--namespace", "default",
			"--generate-exceptions",
			"--remove-color",
		}
		cmd := exec.CommandContext(ctx, binary, args...) // #nosec G204
		output, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("expected policy violation exit status 1, got %v\n%s", err, output)
		}
		for _, expected := range []string{
			"kind: PolicyException",
			`request.resource.group == "alpha.example.com"`,
			`request.resource.version == "v1"`,
			`request.resource.resource == "widgets"`,
			`has(request.subResource) && request.subResource == "status"`,
		} {
			if !strings.Contains(string(output), expected) {
				t.Errorf("missing %q in generated exceptions output:\n%s", expected, output)
			}
		}
	})
}
