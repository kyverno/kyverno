package evaluator

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

func updateTestJob(containers ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"name": "j", "namespace": "default"},
		"spec":       map[string]any{"template": map[string]any{"spec": map[string]any{"containers": containers}}},
	}}
}

func updateTestContainer(name, image string) any {
	return map[string]any{"name": name, "image": image}
}

// updateTestRequest builds a request for object, an UPDATE of old unless old is nil.
func updateTestRequest(t *testing.T, object, old *unstructured.Unstructured) (*admissionv1.AdmissionRequest, admission.Attributes) {
	t.Helper()
	gvk := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	gvr := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	raw, err := object.MarshalJSON()
	require.NoError(t, err)
	request := &admissionv1.AdmissionRequest{
		Kind:            metav1.GroupVersionKind(gvk),
		Resource:        metav1.GroupVersionResource(gvr),
		RequestResource: &metav1.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"},
		Name:            "j",
		Namespace:       "default",
		Operation:       admissionv1.Create,
		Object:          runtime.RawExtension{Raw: raw},
	}
	if old == nil {
		return request, admission.NewAttributesRecord(object, nil, gvk, "default", "j", gvr, "", admission.Create, nil, false, nil)
	}
	raw, err = old.MarshalJSON()
	require.NoError(t, err)
	request.Operation = admissionv1.Update
	request.OldObject = runtime.RawExtension{Raw: raw}
	return request, admission.NewAttributesRecord(object, old, gvk, "default", "j", gvr, "", admission.Update, nil, false, nil)
}

func updateTestPolicy(t *testing.T, spec policiesv1beta1.ImageValidatingPolicySpec) CompiledPolicy {
	t.Helper()
	spec.MatchImageReferences = []policiesv1beta1.MatchImageReference{{Glob: "example.com/*"}}
	compiled, errs := NewCompiler(nil).Compile(&policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ivpol-update"},
		Spec:       spec,
	}, nil)
	require.Empty(t, errs)
	return compiled
}

func TestUpdateKeepsUnchangedImages(t *testing.T) {
	a := updateTestContainer("a", "example.com/a:v1")
	b := updateTestContainer("b", "example.com/b:v1")
	containers := "/spec/template/spec/containers/"
	compiled := updateTestPolicy(t, policiesv1beta1.ImageValidatingPolicySpec{})
	for _, tc := range []struct {
		name    string
		old     []any // nil for a CREATE
		new     []any
		patched []string
		denied  bool // by the digest check, with nothing pinned
	}{
		{name: "create", new: []any{a}, patched: []string{containers + "0/image"}, denied: true},
		{name: "unchanged", old: []any{a, b}, new: []any{a, b}},
		{name: "reordered", old: []any{a, b}, new: []any{b, a}},
		{name: "new tag", old: []any{a}, new: []any{updateTestContainer("a", "example.com/a:v2")}, patched: []string{containers + "0/image"}, denied: true},
		{name: "added container", old: []any{a}, new: []any{a, b}, patched: []string{containers + "1/image"}, denied: true},
		// an image one field kept is not exempt where another field newly holds it
		{name: "added container reusing a tag", old: []any{a}, new: []any{a, updateTestContainer("c", "example.com/a:v1")}, patched: []string{containers + "1/image"}, denied: true},
		{name: "changed to another container's tag", old: []any{a, b}, new: []any{a, updateTestContainer("b", "example.com/a:v1")}, patched: []string{containers + "1/image"}, denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var old *unstructured.Unstructured
			if tc.old != nil {
				old = updateTestJob(tc.old...)
			}
			object := updateTestJob(tc.new...)
			request, attr := updateTestRequest(t, object, old)
			cfg := config.NewDefaultConfiguration(false)

			patches, err := compiled.MutateDigest(context.Background(), mutationImages{}, nil, nil, attr, request, nil, *object, nil, cfg, nil)
			require.NoError(t, err)
			var patched []string
			for _, patch := range patches {
				patched = append(patched, patch.Path)
			}
			require.Equal(t, tc.patched, patched)

			result, err := compiled.Evaluate(context.Background(), mutationImages{}, nil, nil, attr, request, nil, true, nil, nil)
			require.NoError(t, err)
			require.NoError(t, result.Error)
			require.Equal(t, !tc.denied, result.Result, result.Message)
		})
	}
}

// Image volumes are compared by volume name, as containers are by theirs.
func TestUpdateImageVolumes(t *testing.T) {
	volume := func(name, image string) any {
		return map[string]any{"name": name, "image": map[string]any{"reference": "example.com/" + image}}
	}
	job := func(volumes []any) *unstructured.Unstructured {
		object := updateTestJob(updateTestContainer("a", "example.com/a:v1"))
		require.NoError(t, unstructured.SetNestedSlice(object.Object, volumes, "spec", "template", "spec", "volumes"))
		return object
	}
	x, y := volume("x", "x:v1"), volume("y", "y:v1")
	volumes := "/spec/template/spec/volumes/"
	compiled := updateTestPolicy(t, policiesv1beta1.ImageValidatingPolicySpec{})
	for _, tc := range []struct {
		name    string
		old     []any
		new     []any
		patched []string
	}{
		{name: "reordered", old: []any{x, y}, new: []any{y, x}},
		{name: "new reference", old: []any{x, y}, new: []any{x, volume("y", "y:v2")}, patched: []string{volumes + "1/image/reference"}},
		{name: "added volume reusing a reference", old: []any{x}, new: []any{x, volume("z", "x:v1")}, patched: []string{volumes + "1/image/reference"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			object := job(tc.new)
			request, attr := updateTestRequest(t, object, job(tc.old))

			patches, err := compiled.MutateDigest(context.Background(), mutationImages{}, nil, nil, attr, request, nil, *object, nil, config.NewDefaultConfiguration(false), nil)
			require.NoError(t, err)
			var patched []string
			for _, patch := range patches {
				patched = append(patched, patch.Path)
			}
			require.Equal(t, tc.patched, patched)

			result, err := compiled.Evaluate(context.Background(), mutationImages{}, nil, nil, attr, request, nil, true, nil, nil)
			require.NoError(t, err)
			require.NoError(t, result.Error)
			require.Equal(t, tc.patched == nil, result.Result, result.Message)
		})
	}
}

// A malformed image elsewhere in the object does not cost the unchanged ones their exemption.
func TestUpdateExemptsImagesBesideAMalformedOne(t *testing.T) {
	object := updateTestJob(updateTestContainer("a", "example.com/a:v1"), updateTestContainer("bad", "UPPER//bad"))
	_, attr := updateTestRequest(t, object, object.DeepCopy())
	pointers, images := unchangedImages(attr)
	require.True(t, pointers.Has("/spec/template/spec/containers/0/image"))
	require.True(t, images.Has("example.com/a:v1"))
}

// The exemption is only from the digest requirement: validations still decide, and images the
// policy's own extractors read keep needing a digest.
func TestUpdateStillEvaluatesUnchangedImages(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec policiesv1beta1.ImageValidatingPolicySpec
		want string
	}{{
		name: "validations run",
		spec: policiesv1beta1.ImageValidatingPolicySpec{
			Validations: []admissionregistrationv1.Validation{{Expression: "false", Message: "rejected"}},
		},
		want: "rejected",
	}, {
		name: "custom extractor",
		spec: policiesv1beta1.ImageValidatingPolicySpec{
			ImageExtractors: []policiesv1beta1.ImageExtractor{{Name: "own", Expression: "object.spec.template.spec.containers.map(c, c.image)"}},
		},
		want: "image example.com/a:v1 does not have a digest",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			object := updateTestJob(updateTestContainer("a", "example.com/a:v1"))
			request, attr := updateTestRequest(t, object, object.DeepCopy())
			result, err := updateTestPolicy(t, tc.spec).Evaluate(context.Background(), mutationImages{}, nil, nil, attr, request, nil, true, nil, nil)
			require.NoError(t, err)
			require.False(t, result.Result)
			require.Contains(t, result.Message, tc.want)
		})
	}
}
