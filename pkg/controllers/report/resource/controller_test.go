package resource

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	kyvernoinformer "github.com/kyverno/kyverno/pkg/client/informers/externalversions"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	reportutils "github.com/kyverno/kyverno/pkg/utils/report"
	restmapperutils "github.com/kyverno/kyverno/pkg/utils/restmapper"
	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func matchResourcesFor(group, version, resource string) *admissionregistrationv1.MatchResources {
	return &admissionregistrationv1.MatchResources{
		ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{group},
						APIVersions: []string{version},
						Resources:   []string{resource},
					},
				},
			},
		},
	}
}

// TestKindsFromPolicyAndAutogen verifies that kindsFromPolicyAndAutogen aggregates kinds from a
// policy's own match constraints with every autogen'd config's match constraints - this is the fix
// for #17369: the IVPol/NIVPol branches of updateDynamicWatchers previously only looked at a policy's
// own match constraints and never picked up autogen'd targets (built-in controllers, or custom-CRD
// extraction-mode targets), so background-scan never watched/scanned them.
func TestKindsFromPolicyAndAutogen(t *testing.T) {
	restMapper, err := restmapperutils.GetRESTMapper(nil)
	assert.NilError(t, err)

	tests := []struct {
		name                    string
		matchConstraints        *admissionregistrationv1.MatchResources
		autogenMatchConstraints []*admissionregistrationv1.MatchResources
		wantKinds               []string
	}{
		{
			name:                    "no autogen configs, only base kinds",
			matchConstraints:        matchResourcesFor("", "v1", "pods"),
			autogenMatchConstraints: nil,
			wantKinds:               []string{"v1/Pod"},
		},
		{
			name:             "autogen'd kinds are included alongside the base kind",
			matchConstraints: matchResourcesFor("", "v1", "pods"),
			autogenMatchConstraints: []*admissionregistrationv1.MatchResources{
				matchResourcesFor("apps", "v1", "deployments"),
				matchResourcesFor("apps", "v1", "statefulsets"),
			},
			wantKinds: []string{"v1/Pod", "apps/v1/Deployment", "apps/v1/StatefulSet"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kinds := kindsFromPolicyAndAutogen(tt.matchConstraints, tt.autogenMatchConstraints, restMapper)
			sort.Strings(kinds)
			want := append([]string{}, tt.wantKinds...)
			sort.Strings(want)
			assert.DeepEqual(t, kinds, want)
		})
	}
}

func TestListResourceHashesPaginates(t *testing.T) {
	objects := []unstructured.Unstructured{
		{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"uid": "uid-a", "name": "config-a", "namespace": "namespace-a", "resourceVersion": "11",
			},
			"data": map[string]interface{}{"value": "a"},
		}},
		{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"uid": "uid-b", "name": "config-b", "namespace": "namespace-b", "resourceVersion": "12",
			},
			"data": map[string]interface{}{"value": "b"},
		}},
	}
	calls := 0
	list := func(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		calls++
		if calls > len(objects) {
			return nil, fmt.Errorf("unexpected LIST call %d", calls)
		}
		wantContinue := ""
		if calls == 2 {
			wantContinue = "next"
		}
		if opts.Limit != 500 || opts.Continue != wantContinue {
			return nil, fmt.Errorf("LIST options = %+v, want limit=500 and continue=%q", opts, wantContinue)
		}
		page := &unstructured.UnstructuredList{
			Items: []unstructured.Unstructured{objects[calls-1]},
		}
		page.SetResourceVersion("100")
		if calls == 1 {
			page.SetContinue("next")
		}
		return page, nil
	}

	hashes, rv, err := listResourceHashes(t.Context(), list)
	assert.NilError(t, err)
	assert.Equal(t, calls, 2)
	assert.Equal(t, rv, "100")
	assert.Equal(t, len(hashes), 2)
	for _, obj := range objects {
		assert.DeepEqual(t, hashes[obj.GetUID()], Resource{
			Hash:      reportutils.CalculateResourceHash(obj),
			Name:      obj.GetName(),
			Namespace: obj.GetNamespace(),
		})
	}
}

func TestListResourceHashesRestartsExpiredSnapshot(t *testing.T) {
	expired := false
	list := func(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		if opts.Limit != 500 {
			return nil, fmt.Errorf("LIST limit = %d, want 500", opts.Limit)
		}
		if opts.Continue != "" {
			expired = true
			return nil, apierrors.NewResourceExpired("expired continuation")
		}
		page := &unstructured.UnstructuredList{}
		var obj unstructured.Unstructured
		if expired {
			page.SetResourceVersion("20")
			obj.SetUID("new")
		} else {
			page.SetResourceVersion("10")
			page.SetContinue("next")
			obj.SetUID("old")
		}
		page.Items = []unstructured.Unstructured{obj}
		return page, nil
	}

	hashes, rv, err := listResourceHashes(t.Context(), list)
	assert.NilError(t, err)
	if rv != "20" || len(hashes) != 1 || hashes["new"].Hash == "" {
		t.Fatalf("expected only the new resource hash at version 20, got %v at %q", hashes, rv)
	}
}

func TestWatchers_SkipsBackgroundDisabledPolicies(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	listWatch := metav1.Verbs{"list", "watch"}
	kube := kubefake.NewSimpleClientset()
	kube.Resources = []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{
			{Name: "secrets", SingularName: "secret", Kind: "Secret", Namespaced: true, Verbs: listWatch},
			{Name: "configmaps", SingularName: "configmap", Kind: "ConfigMap", Namespaced: true, Verbs: listWatch},
		},
	}}

	secretsGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	configMapsGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		secretsGVR:    "SecretList",
		configMapsGVR: "ConfigMapList",
	})

	secretsListCalls := 0
	dyn.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetResource() == secretsGVR {
			secretsListCalls++
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", fmt.Errorf("forbidden"))
		}
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "List"}}
		list.SetResourceVersion("1")
		if action.GetResource() == configMapsGVR {
			list.Items = []unstructured.Unstructured{{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata":   map[string]any{"name": "cm-1", "namespace": "default", "uid": "cm-uid"},
			}}}
		}
		return true, list, nil
	})

	dc, err := dclient.NewClient(ctx, dyn, kube, time.Hour, false, nil)
	require.NoError(t, err)

	bgDisabled := &policiesv1beta1.EvaluationConfiguration{
		Background: &policiesv1beta1.BackgroundConfiguration{Enabled: ptr.To(false)},
	}
	mutatingBGDisabled := &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
		Background: &policiesv1beta1.BackgroundConfiguration{Enabled: ptr.To(false)},
	}

	client := versionedfake.NewSimpleClientset(
		&policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "vpol-secrets-no-bg"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				EvaluationConfiguration: bgDisabled,
				MatchConstraints:        matchResourcesFor("", "v1", "secrets"),
			},
		},
		&policiesv1beta1.NamespacedValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "nvpol-secrets-no-bg", Namespace: "default"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				EvaluationConfiguration: bgDisabled,
				MatchConstraints:        matchResourcesFor("", "v1", "secrets"),
			},
		},
		&policiesv1beta1.MutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "mpol-secrets-no-bg"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: mutatingBGDisabled,
				MatchConstraints:        matchResourcesFor("", "v1", "secrets"),
			},
		},
		&policiesv1beta1.NamespacedMutatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "nmpol-secrets-no-bg", Namespace: "default"},
			Spec: policiesv1beta1.MutatingPolicySpec{
				EvaluationConfiguration: mutatingBGDisabled,
				MatchConstraints:        matchResourcesFor("", "v1", "secrets"),
			},
		},
		&policiesv1beta1.ImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "ivpol-secrets-no-bg"},
			Spec: policiesv1beta1.ImageValidatingPolicySpec{
				EvaluationConfiguration: bgDisabled,
				MatchConstraints:        matchResourcesFor("", "v1", "secrets"),
			},
		},
		&policiesv1beta1.NamespacedImageValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "nivpol-secrets-no-bg", Namespace: "default"},
			Spec: policiesv1beta1.ImageValidatingPolicySpec{
				EvaluationConfiguration: bgDisabled,
				MatchConstraints:        matchResourcesFor("", "v1", "secrets"),
			},
		},
		&policiesv1beta1.ValidatingPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "vpol-cm-bg-enabled"},
			Spec: policiesv1beta1.ValidatingPolicySpec{
				MatchConstraints: matchResourcesFor("", "v1", "configmaps"),
			},
		},
	)

	factory := kyvernoinformer.NewSharedInformerFactory(client, time.Second)
	c := NewController(
		dc,
		factory.Policies().V1beta1().ValidatingPolicies(),
		factory.Policies().V1beta1().NamespacedValidatingPolicies(),
		factory.Policies().V1beta1().MutatingPolicies(),
		factory.Policies().V1beta1().NamespacedMutatingPolicies(),
		factory.Policies().V1beta1().ImageValidatingPolicies(),
		factory.Policies().V1beta1().NamespacedImageValidatingPolicies(),
		nil, nil, nil, nil, nil,
	).(*controller)
	t.Cleanup(c.stopDynamicWatchers)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	require.NoError(t, c.updateDynamicWatchers(ctx))
	require.Equal(t, 0, secretsListCalls, "secrets must not be listed when all matching policies disable background evaluation")
	require.Contains(t, c.GetAllResourceKeys(), "default/cm-uid")
	require.Nil(t, c.dynamicWatchers[secretsGVR])
	require.NotNil(t, c.dynamicWatchers[configMapsGVR])
}

func TestWatchers_EnablesWatchersForEnabledCELPolicies(t *testing.T) {
	t.Parallel()

	bgEnabled := &policiesv1beta1.EvaluationConfiguration{
		Background: &policiesv1beta1.BackgroundConfiguration{Enabled: ptr.To(true)},
	}
	mutatingBGEnabled := &policiesv1beta1.MutatingPolicyEvaluationConfiguration{
		Background: &policiesv1beta1.BackgroundConfiguration{Enabled: ptr.To(true)},
	}

	tests := []struct {
		name    string
		objects []runtime.Object
	}{
		{
			name: "ValidatingPolicy enabled",
			objects: []runtime.Object{&policiesv1beta1.ValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "vpol-cm-enabled"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					EvaluationConfiguration: bgEnabled,
					MatchConstraints:        matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "NamespacedValidatingPolicy enabled",
			objects: []runtime.Object{&policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "nvpol-cm-enabled", Namespace: "default"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					EvaluationConfiguration: bgEnabled,
					MatchConstraints:        matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "NamespacedValidatingPolicy omitted evaluation config",
			objects: []runtime.Object{&policiesv1beta1.NamespacedValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "nvpol-cm-default", Namespace: "default"},
				Spec: policiesv1beta1.ValidatingPolicySpec{
					MatchConstraints: matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "MutatingPolicy enabled",
			objects: []runtime.Object{&policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "mpol-cm-enabled"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					EvaluationConfiguration: mutatingBGEnabled,
					MatchConstraints:        matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "MutatingPolicy omitted evaluation config",
			objects: []runtime.Object{&policiesv1beta1.MutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "mpol-cm-default"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "NamespacedMutatingPolicy enabled",
			objects: []runtime.Object{&policiesv1beta1.NamespacedMutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "nmpol-cm-enabled", Namespace: "default"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					EvaluationConfiguration: mutatingBGEnabled,
					MatchConstraints:        matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "NamespacedMutatingPolicy omitted evaluation config",
			objects: []runtime.Object{&policiesv1beta1.NamespacedMutatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "nmpol-cm-default", Namespace: "default"},
				Spec: policiesv1beta1.MutatingPolicySpec{
					MatchConstraints: matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "ImageValidatingPolicy enabled",
			objects: []runtime.Object{&policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ivpol-cm-enabled"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					EvaluationConfiguration: bgEnabled,
					MatchConstraints:        matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "ImageValidatingPolicy omitted evaluation config",
			objects: []runtime.Object{&policiesv1beta1.ImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "ivpol-cm-default"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchConstraints: matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "NamespacedImageValidatingPolicy enabled",
			objects: []runtime.Object{&policiesv1beta1.NamespacedImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "nivpol-cm-enabled", Namespace: "default"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					EvaluationConfiguration: bgEnabled,
					MatchConstraints:        matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
		{
			name: "NamespacedImageValidatingPolicy omitted evaluation config",
			objects: []runtime.Object{&policiesv1beta1.NamespacedImageValidatingPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "nivpol-cm-default", Namespace: "default"},
				Spec: policiesv1beta1.ImageValidatingPolicySpec{
					MatchConstraints: matchResourcesFor("", "v1", "configmaps"),
				},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)

			listWatch := metav1.Verbs{"list", "watch"}
			kube := kubefake.NewSimpleClientset()
			kube.Resources = []*metav1.APIResourceList{{
				GroupVersion: "v1",
				APIResources: []metav1.APIResource{
					{Name: "configmaps", SingularName: "configmap", Kind: "ConfigMap", Namespaced: true, Verbs: listWatch},
				},
			}}

			configMapsGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				configMapsGVR: "ConfigMapList",
			})
			dyn.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
				list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "List"}}
				list.SetResourceVersion("1")
				if action.GetResource() == configMapsGVR {
					list.Items = []unstructured.Unstructured{{Object: map[string]any{
						"apiVersion": "v1",
						"kind":       "ConfigMap",
						"metadata":   map[string]any{"name": "cm-1", "namespace": "default", "uid": "cm-uid"},
					}}}
				}
				return true, list, nil
			})

			dc, err := dclient.NewClient(ctx, dyn, kube, time.Hour, false, nil)
			require.NoError(t, err)

			client := versionedfake.NewSimpleClientset(tt.objects...)
			factory := kyvernoinformer.NewSharedInformerFactory(client, time.Second)
			c := NewController(
				dc,
				factory.Policies().V1beta1().ValidatingPolicies(),
				factory.Policies().V1beta1().NamespacedValidatingPolicies(),
				factory.Policies().V1beta1().MutatingPolicies(),
				factory.Policies().V1beta1().NamespacedMutatingPolicies(),
				factory.Policies().V1beta1().ImageValidatingPolicies(),
				factory.Policies().V1beta1().NamespacedImageValidatingPolicies(),
				nil, nil, nil, nil, nil,
			).(*controller)
			t.Cleanup(c.stopDynamicWatchers)
			factory.Start(ctx.Done())
			factory.WaitForCacheSync(ctx.Done())

			require.NoError(t, c.updateDynamicWatchers(ctx))
			require.Contains(t, c.GetAllResourceKeys(), "default/cm-uid")
			require.NotNil(t, c.dynamicWatchers[configMapsGVR])
		})
	}
}
