package namespacedpolicies

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	celpolicies "github.com/kyverno/kyverno/pkg/cel/policies"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/spf13/cobra"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// maxNamesPerKind caps the names printed per kind so large clusters stay readable.
const maxNamesPerKind = 5

// enableSettingHint and acknowledgeSettingHint must match charts/kyverno/values.yaml
// (checked by TestSettingHintsMatchChartValues).
const (
	enableSettingHint      = "features.namespacedPolicies.enabled=true"
	acknowledgeSettingHint = "upgrade.acknowledgeNamespacedPoliciesNotEnforced=true"
)

const policiesGroup = "policies.kyverno.io"

// kinds are the namespaced policy kinds, as (Kind, plural resource) pairs.
var kinds = []struct{ Kind, Plural string }{
	{"NamespacedValidatingPolicy", "namespacedvalidatingpolicies"},
	{"NamespacedMutatingPolicy", "namespacedmutatingpolicies"},
	{"NamespacedGeneratingPolicy", "namespacedgeneratingpolicies"},
	{"NamespacedImageValidatingPolicy", "namespacedimagevalidatingpolicies"},
	{"NamespacedDeletingPolicy", "namespaceddeletingpolicies"},
}

type kindResult struct {
	Kind  string
	Count int
	Names []string
}

type options struct {
	KubeConfig string
	Context    string
	Timeout    time.Duration
}

func Command() *cobra.Command {
	var options options
	cmd := &cobra.Command{
		Use:          "check-namespaced-policies",
		Short:        "Detect namespaced policy resources (internal, used by the Helm upgrade gate).",
		Hidden:       true,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clientConfig, err := config.CreateClientConfigWithContext(options.KubeConfig, options.Context)
			if err != nil {
				return err
			}
			apiServerClient, err := apiextensionsclientset.NewForConfig(clientConfig)
			if err != nil {
				return err
			}
			dynamicClient, err := dynamic.NewForConfig(clientConfig)
			if err != nil {
				return err
			}
			// Bound the run so a stalled API server cannot hang the release.
			ctx := context.Background()
			if options.Timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, options.Timeout)
				defer cancel()
			}
			return run(ctx, cmd.OutOrStdout(), apiServerClient, dynamicClient)
		},
	}
	cmd.Flags().StringVar(&options.KubeConfig, "kubeconfig", "", "path to kubeconfig file with authorization and master location information")
	cmd.Flags().StringVar(&options.Context, "context", "", "The name of the kubeconfig context to use")
	cmd.Flags().DurationVar(&options.Timeout, "timeout", 30*time.Second, "maximum time to wait for the cluster to answer; 0 disables the timeout")
	return cmd
}

// run prints a report and returns an error when any namespaced policies exist.
func run(ctx context.Context, out io.Writer, apiServerClient apiextensionsclientset.Interface, dynamicClient dynamic.Interface) error {
	results := make([]kindResult, 0, len(kinds))
	total := 0
	for _, k := range kinds {
		result, err := countKind(ctx, apiServerClient, dynamicClient, k.Kind, k.Plural)
		if err != nil {
			return err
		}
		results = append(results, result)
		total += result.Count
	}
	printResults(out, results, total)
	if total > 0 {
		return fmt.Errorf("found %d namespaced policy resource(s) while namespaced policies are disabled; set %s to keep enforcing them (or set %s to acknowledge they are not enforced and proceed anyway)", total, enableSettingHint, acknowledgeSettingHint)
	}
	return nil
}

// versionPreference orders the served versions to list through, newest first.
var versionPreference = []string{"v1", "v1beta1", "v1alpha1"}

// pickServedVersion returns a served version, not the storage version: a CRD can store one
// version while serving another, and the API server converts on list.
func pickServedVersion(crd *apiextensionsv1.CustomResourceDefinition) string {
	served := map[string]bool{}
	first := ""
	for _, v := range crd.Spec.Versions {
		if v.Served {
			served[v.Name] = true
			if first == "" {
				first = v.Name
			}
		}
	}
	for _, name := range versionPreference {
		if served[name] {
			return name
		}
	}
	return first
}

// countKind counts one kind across all namespaces. An absent CRD counts as zero; any other
// error is returned so a failed list cannot pass the gate as a false zero.
func countKind(ctx context.Context, apiServerClient apiextensionsclientset.Interface, dynamicClient dynamic.Interface, kind, plural string) (kindResult, error) {
	crdName := plural + "." + policiesGroup
	crd, err := apiServerClient.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crdName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return kindResult{Kind: kind}, nil
		}
		return kindResult{}, fmt.Errorf("checking CRD %s: %w", crdName, err)
	}
	servedVersion := pickServedVersion(crd)
	if servedVersion == "" {
		return kindResult{}, fmt.Errorf("CRD %s: no served version found", crdName)
	}
	gvr := schema.GroupVersionResource{Group: policiesGroup, Version: servedVersion, Resource: plural}
	var list *unstructured.UnstructuredList
	list, err = dynamicClient.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return kindResult{}, fmt.Errorf("listing %s/%s %s: %w", policiesGroup, servedVersion, plural, err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		if !ownedByKyverno(&list.Items[i]) {
			continue
		}
		names = append(names, list.Items[i].GetNamespace()+"/"+list.Items[i].GetName())
	}
	count := len(names)
	sort.Strings(names)
	if len(names) > maxNamesPerKind {
		names = names[:maxNamesPerKind]
	}
	return kindResult{Kind: kind, Count: count, Names: names}, nil
}

// ownedByKyverno reports whether Kyverno enforces the policy. Policies whose spec.evaluation.mode
// belongs to another controller, such as Kyverno Authz, are not affected by the toggle and are not counted.
func ownedByKyverno(obj *unstructured.Unstructured) bool {
	mode, _, _ := unstructured.NestedString(obj.Object, "spec", "evaluation", "mode")
	return celpolicies.IsKyvernoEvaluationMode(mode)
}

func printResults(out io.Writer, results []kindResult, total int) {
	if total == 0 {
		fmt.Fprintln(out, "no namespaced policy resources found")
		return
	}
	fmt.Fprintf(out, "found %d namespaced policy resource(s):\n", total)
	for _, result := range results {
		if result.Count == 0 {
			continue
		}
		fmt.Fprintf(out, "  - %s: %d\n", result.Kind, result.Count)
		for _, name := range result.Names {
			fmt.Fprintf(out, "      %s\n", name)
		}
		if result.Count > len(result.Names) {
			fmt.Fprintf(out, "      ... and %d more\n", result.Count-len(result.Names))
		}
	}
	fmt.Fprintf(out, "namespaced policies are disabled by this configuration and would no longer be enforced; to keep enforcing them, set %s\n", enableSettingHint)
	fmt.Fprintf(out, "to acknowledge they are not enforced and proceed anyway, set %s\n", acknowledgeSettingHint)
}
