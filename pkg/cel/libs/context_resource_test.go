package libs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/kyverno/kyverno/pkg/clients/dclient"
	"github.com/kyverno/sdk/extensions/cel/libs/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// newWireContextProvider wires a real client-go dynamic client (so
// (*rest.Request).AbsPath and path.Join actually run) into a contextProvider,
// pointed at an httptest server that records every request path it sees.
// A fake dynamic client (k8s.io/client-go/dynamic/fake) never builds a URL,
// so it cannot tell "rejected by our validator" apart from "not found in the
// tracker" - this is the only double that can (GHSA-4pqm-wqq6-h9q2).
func newWireContextProvider(t *testing.T, body []byte) (*contextProvider, *[]string) {
	t.Helper()
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	dyn, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)

	// "pods" isn't in the fake discovery client's built-in defaults; add it
	// alongside them so both the pods/status and the configmaps cases below
	// resolve to a GVR.
	disco := dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{{Version: "v1", Resource: "pods"}})
	return &contextProvider{client: dclient.NewFakeClientWithDisco(dyn, nil, disco)}, &requests
}

func objBody(apiVersion, kind, namespace, name string) []byte {
	b, _ := json.Marshal(map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]any{"namespace": namespace, "name": name},
	})
	return b
}

func listBody(apiVersion, kind string) []byte {
	b, _ := json.Marshal(map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"items":      []any{},
	})
	return b
}

// Test_GetResource_RejectsTraversal covers GHSA-4pqm-wqq6-h9q2: a "." or ".."
// (or any other unsafe character) hidden in the resource, subresource, name,
// namespace, or apiVersion argument must never reach the dynamic client,
// since client-go's AbsPath joins these into a single path with path.Join,
// which resolves such segments and can redirect the request to an entirely
// different resource, namespace, or API group/version. The assertion that
// matters is not just "an error came back" - it's that zero HTTP requests
// were made; without that, a case can pass for the wrong reason (e.g. a
// well-formed request that happens to 404).
//
// The name and namespace rows are defense in depth: client-go's own
// validateNamespaceWithOptionalName already rejects those, so they stay green
// even with our validation removed. Every other row here fails without it.
func Test_GetResource_RejectsTraversal(t *testing.T) {
	cases := []struct {
		name      string
		apiVer    string
		resource  string
		namespace string
		objName   string
	}{
		{"traversal via subresource escapes to another resource type", "v1", "pods/../../secrets", "tenant-ns", "top-secret"},
		{"traversal via subresource escapes the namespace", "v1", "pods/../../../namespaces/kube-system/secrets", "tenant-ns", "top-secret"},
		{"bare dot resource", "v1", ".", "tenant-ns", "mypod"},
		{"bare dotdot resource", "v1", "..", "tenant-ns", "mypod"},
		{"trailing slash on resource", "v1", "pods/", "tenant-ns", "mypod"},
		{"percent-encoded traversal in subresource", "v1", "pods/..%2f..%2fsecrets", "tenant-ns", "mypod"},
		{"traversal via object name", "v1", "pods", "tenant-ns", "../../secrets/top-secret"},
		{"traversal via namespace", "v1", "pods", "..", "mypod"},
		{"traversal via apiVersion group", "../v1", "pods", "tenant-ns", "mypod"},
		{"traversal via apiVersion version", "apps/..", "pods", "tenant-ns", "mypod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp, requests := newWireContextProvider(t, objBody("v1", "Pod", "tenant-ns", "mypod"))
			_, err := cp.GetResource(tc.apiVer, tc.resource, tc.namespace, tc.objName)
			assert.Error(t, err)
			assert.Empty(t, *requests, "no request must be sent for a traversal input")
		})
	}
}

func Test_GetResource_AllowsLegitimateRequest(t *testing.T) {
	cp, requests := newWireContextProvider(t, objBody("v1", "ConfigMap", "tenant-ns", "local-cm"))

	res, err := cp.GetResource("v1", "configmaps", "tenant-ns", "local-cm")
	require.NoError(t, err)
	assert.Equal(t, "local-cm", res.GetName())
	assert.Equal(t, []string{"GET /api/v1/namespaces/tenant-ns/configmaps/local-cm"}, *requests)
}

func Test_GetResource_AllowsLegitimateSubresource(t *testing.T) {
	cp, requests := newWireContextProvider(t, objBody("v1", "Pod", "tenant-ns", "mypod"))

	res, err := cp.GetResource("v1", "pods/status", "tenant-ns", "mypod")
	require.NoError(t, err)
	assert.Equal(t, "mypod", res.GetName())
	assert.Equal(t, []string{"GET /api/v1/namespaces/tenant-ns/pods/mypod/status"}, *requests)
}

func Test_GetResource_AllowsClusterScopedRequest(t *testing.T) {
	cp, requests := newWireContextProvider(t, objBody("v1", "ConfigMap", "", "cluster-cm"))

	_, err := cp.GetResource("v1", "configmaps", "", "cluster-cm")
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /api/v1/configmaps/cluster-cm"}, *requests)
}

// Test_ListResources_RejectsUnsafeResourceArgument covers GHSA-4pqm-wqq6-h9q2
// for List specifically. Pre-fix, List is exploitable, not merely malformed:
// the "resource" string is passed unsplit into
// groupVersion.WithResource(resource), and makeURLSegments appends it as a
// single path segment, so path.Join resolves embedded ".." the same way it
// does for Get/Post. The advisory's claim that List is unaffected is wrong;
// resource.list('v1', 'configmaps/../../../namespaces/kube-system/secrets')
// reaches /api/v1/namespaces/kube-system/secrets on the wire pre-fix.
func Test_ListResources_RejectsUnsafeResourceArgument(t *testing.T) {
	cases := []struct {
		name      string
		apiVer    string
		resource  string
		namespace string
	}{
		{"traversal via resource escapes the namespace", "v1", "configmaps/../../../namespaces/kube-system/secrets", "tenant-ns"},
		{"percent-encoded traversal in resource", "v1", "configmaps%2f..%2fsecrets", "tenant-ns"},
		{"traversal via namespace", "v1", "pods", ".."},
		{"traversal via apiVersion", "../v1", "pods", "tenant-ns"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp, requests := newWireContextProvider(t, listBody("v1", "PodList"))
			_, err := cp.ListResources(tc.apiVer, tc.resource, tc.namespace, nil)
			assert.Error(t, err)
			assert.Empty(t, *requests, "no request must be sent for a traversal input")
		})
	}
}

func Test_ListResources_AllowsLegitimateRequest(t *testing.T) {
	cp, requests := newWireContextProvider(t, listBody("v1", "PodList"))

	_, err := cp.ListResources("v1", "pods", "tenant-ns", nil)
	require.NoError(t, err)
	require.Len(t, *requests, 1)
	assert.Equal(t, "GET /api/v1/namespaces/tenant-ns/pods", (*requests)[0])
}

// Test_PostResource_RejectsTraversal covers GHSA-4pqm-wqq6-h9q2 for Post: the
// subresource position is exploitable the same way it is for Get.
func Test_PostResource_RejectsTraversal(t *testing.T) {
	cases := []struct {
		name      string
		resource  string
		namespace string
	}{
		{"traversal via subresource escapes to another resource type", "pods/../../secrets", "tenant-ns"},
		{"traversal via namespace", "pods", ".."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp, requests := newWireContextProvider(t, objBody("v1", "Pod", "tenant-ns", "created-via-traversal"))
			_, err := cp.PostResource("v1", tc.resource, tc.namespace, map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata":   map[string]any{"name": "created-via-traversal"},
			})
			assert.Error(t, err)
			assert.Empty(t, *requests, "no request must be sent for a traversal input")
		})
	}
}

func Test_PostResource_AllowsLegitimateRequest(t *testing.T) {
	cp, requests := newWireContextProvider(t, objBody("v1", "ConfigMap", "tenant-ns", "created-cm"))

	_, err := cp.PostResource("v1", "configmaps", "tenant-ns", map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "created-cm"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"POST /api/v1/namespaces/tenant-ns/configmaps"}, *requests)
}

// Test_NamespacedPolicyCannotEscapeItsNamespace covers issue #957's required
// test 3 at the layer the vulnerability is actually reachable from: the
// namespace-pinned CEL environment a NamespacedValidatingPolicy gets, where
// the author cannot pass a namespace argument at all and the only lever left
// is the resource string.
func Test_NamespacedPolicyCannotEscapeItsNamespace(t *testing.T) {
	cases := []struct {
		name string
		expr string
	}{
		{"get escapes to another namespace", `resource.get('v1','configmaps/../../../../namespaces/kube-system/configmaps/kv-canary','x')`},
		{"get escapes to cluster scope", `resource.get('v1','configmaps/../../../../../../apis/rbac.authorization.k8s.io/v1/clusterrolebindings/cluster-admin','x')`},
		{"list escapes to another namespace", `resource.list('v1','configmaps/../../../namespaces/kube-system/secrets')`},
		// metadata.name is required: client-go's dynamic Create rejects a nameless
		// object before any path building, which would make this pass vacuously
		{"post escapes to cluster scope", `resource.post('v1','configmaps/../../../../../../apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations',{'apiVersion':dyn('admissionregistration.k8s.io/v1'),'kind':dyn('MutatingWebhookConfiguration'),'metadata':dyn({'name':dyn('tenant-owns-the-cluster')})})`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp, requests := newWireContextProvider(t, objBody("v1", "ConfigMap", "kube-system", "kv-canary"))
			out, err := evalNamespacedResourceExpr(t, cp, "tenant-ns", tc.expr)
			assert.Error(t, err, "evaluated to %v", out)
			assert.Empty(t, *requests, "no request must leave the policy's namespace")
		})
	}
}

func Test_NamespacedPolicyReadsItsOwnNamespace(t *testing.T) {
	cp, requests := newWireContextProvider(t, objBody("v1", "ConfigMap", "tenant-ns", "local-cm"))

	_, err := evalNamespacedResourceExpr(t, cp, "tenant-ns", `resource.get('v1','configmaps','local-cm')`)
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /api/v1/namespaces/tenant-ns/configmaps/local-cm"}, *requests)
}

// evalNamespacedResourceExpr compiles and evaluates expr against the resource
// library bound to policyNamespace, which registers only the overloads that
// take no namespace argument.
func evalNamespacedResourceExpr(t *testing.T, cp *contextProvider, policyNamespace, expr string) (any, error) {
	t.Helper()
	env, err := cel.NewEnv(resource.Lib(resource.Context{ContextInterface: cp}, policyNamespace, resource.Latest(), false))
	require.NoError(t, err)
	ast, iss := env.Compile(expr)
	require.NoError(t, iss.Err())
	prg, err := env.Program(ast)
	require.NoError(t, err)
	out, _, err := prg.Eval(map[string]any{})
	if err != nil {
		return nil, err
	}
	return out.Value(), nil
}

func Test_WatchedSources_RecordedAndIsolatedAcrossClones(t *testing.T) {
	t.Parallel()

	existingSecret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":            "existing-sec",
			"namespace":       "source-ns",
			"uid":             "uid-existing",
			"resourceVersion": "42",
			"labels":          map[string]any{"sync": "true"},
		},
	}}
	fakeClient, err := dclient.NewFakeClient(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "secrets"}: "SecretList",
		{Version: "v1", Resource: "pods"}:    "PodList",
	}, existingSecret)
	require.NoError(t, err)
	fakeClient.SetDiscovery(dclient.NewFakeDiscoveryClient([]schema.GroupVersionResource{
		{Version: "v1", Resource: "secrets"},
		{Version: "v1", Resource: "pods"},
	}))
	base := &contextProvider{client: fakeClient}

	// Shared admission providers (where EnableSourceTracking is NOT called) must be safe under
	// concurrent reads and retain zero watchedSources.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			reqCtx := WithRequestContext(context.Background(), base)
			_, _ = reqCtx.GetResource("v1", "secrets", "source-ns", fmt.Sprintf("sec-%d", id))
			_, _ = reqCtx.ListResources("v1", "secrets", "source-ns", map[string]string{"sync": "true"})
		}(g)
	}
	wg.Wait()
	assert.Empty(t, base.GetWatchedSources())

	// Opt-in worker via requestContext wrapper records missing Get, existing Get RV, and List ItemRVs.
	worker := WithRequestContext(context.Background(), base.Clone())
	tracker, ok := worker.(SourceTracker)
	require.True(t, ok)
	tracker.EnableSourceTracking()

	_, err = worker.GetResource("v1", "secrets", "source-ns", "source-secret")
	require.Error(t, err)

	_, err = worker.GetResource("v1", "secrets", "source-ns", "existing-sec")
	require.NoError(t, err)

	_, err = worker.ListResources("v1", "secrets", "source-ns", map[string]string{"sync": "true"})
	require.NoError(t, err)

	// Subresource Get (pods/status) must NOT record a primary-resource watch.
	_, _ = worker.GetResource("v1", "pods/status", "source-ns", "my-pod")

	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	got := tracker.GetWatchedSources()
	require.Len(t, got, 3)
	assert.Equal(t, WatchedSource{
		GVR:       secretGVR,
		Namespace: "source-ns",
		Name:      "source-secret",
		Found:     false,
	}, got[0])
	assert.Equal(t, WatchedSource{
		GVR:             secretGVR,
		Namespace:       "source-ns",
		Name:            "existing-sec",
		Found:           true,
		UID:             "uid-existing",
		ResourceVersion: "42",
	}, got[1])
	assert.NotEmpty(t, got[2].ResourceVersion)
	assert.Equal(t, WatchedSource{
		GVR:             secretGVR,
		Namespace:       "source-ns",
		Selector:        map[string]string{"sync": "true"},
		Found:           true,
		ResourceVersion: got[2].ResourceVersion,
		ItemRVs:         map[types.UID]string{"uid-existing": "42"},
	}, got[2])

	// Recreating existing-sec with a new UID during the same evaluation must update existing.UID!
	require.NoError(t, fakeClient.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Delete(context.Background(), "existing-sec", metav1.DeleteOptions{}))
	recreatedSecret := existingSecret.DeepCopy()
	recreatedSecret.SetUID("uid-recreated")
	recreatedSecret.SetResourceVersion("99")
	_, err = fakeClient.GetDynamicInterface().Resource(secretGVR).Namespace("source-ns").Create(context.Background(), recreatedSecret, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = worker.GetResource("v1", "secrets", "source-ns", "existing-sec")
	require.NoError(t, err)
	gotAfterRecreate := tracker.GetWatchedSources()
	assert.Equal(t, types.UID("uid-recreated"), gotAfterRecreate[1].UID)
	assert.Equal(t, "99", gotAfterRecreate[1].ResourceVersion)

	// Base context and a subsequent Clone() must remain isolated and default back to opt-in (disabled).
	assert.Empty(t, base.GetWatchedSources())
	freshClone := worker.Clone()
	_, _ = freshClone.GetResource("v1", "secrets", "source-ns", "existing-sec")
	assert.Empty(t, freshClone.(SourceTracker).GetWatchedSources())

	tracker.ClearWatchedSources()
	assert.Empty(t, tracker.GetWatchedSources())

	// FakeContextProvider also requires EnableSourceTracking() and isolates selector maps.
	fake := NewFakeContextProvider()
	_, _ = fake.GetResource("v1", "secrets", "ns-a", "untracked")
	assert.Empty(t, fake.GetWatchedSources())

	fake.EnableSourceTracking()
	require.NoError(t, fake.AddResource(secretGVR, existingSecret))
	_, err = fake.GetResource("v1", "secrets", "ns-a", "missing-sec")
	require.Error(t, err)
	_, err = fake.GetResource("v1", "secrets", "source-ns", "existing-sec")
	require.NoError(t, err)

	selector := map[string]string{"sync": "true"}
	_, err = fake.ListResources("v1", "secrets", "source-ns", selector)
	require.NoError(t, err)
	selector["sync"] = "mutated-by-caller"

	fakeSources := fake.GetWatchedSources()
	require.Len(t, fakeSources, 3)
	assert.Equal(t, secretGVR, fakeSources[0].GVR)
	assert.Equal(t, "missing-sec", fakeSources[0].Name)
	assert.False(t, fakeSources[0].Found)
	assert.True(t, fakeSources[1].Found)
	assert.Equal(t, types.UID("uid-existing"), fakeSources[1].UID)
	assert.Equal(t, "42", fakeSources[1].ResourceVersion)
	assert.Equal(t, secretGVR, fakeSources[2].GVR)
	assert.Equal(t, map[string]string{"sync": "true"}, fakeSources[2].Selector)
	assert.Equal(t, map[types.UID]string{"uid-existing": "42"}, fakeSources[2].ItemRVs)

	require.NoError(t, fake.AddResource(secretGVR, recreatedSecret))
	_, err = fake.GetResource("v1", "secrets", "source-ns", "existing-sec")
	require.NoError(t, err)
	assert.Equal(t, types.UID("uid-recreated"), fake.GetWatchedSources()[1].UID)
	assert.Equal(t, "99", fake.GetWatchedSources()[1].ResourceVersion)

	fakeClone := fake.Clone()
	_, _ = fakeClone.GetResource("v1", "secrets", "source-ns", "existing-sec")
	assert.Empty(t, fakeClone.(SourceTracker).GetWatchedSources())

	fake.ClearWatchedSources()
	assert.Empty(t, fake.GetWatchedSources())
}
