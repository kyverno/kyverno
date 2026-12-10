package evaluator

import (
	"context"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

// mutateTask runs MutateDigest for a policy matching example.com/* with the given images
// extractors on a Task, and returns the patches keyed by path.
func mutateTask(t *testing.T, images imagedataloader.ImageContext, task map[string]any, extractors ...string) (map[string]any, error) {
	t.Helper()
	policy := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ivpol-mutate-extracted"},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "example.com/*"}},
		},
	}
	for i, expression := range extractors {
		policy.Spec.ImageExtractors = append(policy.Spec.ImageExtractors, policiesv1beta1.ImageExtractor{
			Name:       "custom" + string(rune('a'+i)),
			Expression: expression,
		})
	}
	compiled, errs := NewCompiler(nil).Compile(policy, nil)
	require.Empty(t, errs)

	resource := unstructured.Unstructured{Object: task}
	original := resource.DeepCopy()
	gvk := schema.GroupVersionKind{Group: "tekton.dev", Version: "v1", Kind: "Task"}
	gvr := metav1.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "tasks"}
	request := &admissionv1.AdmissionRequest{
		Operation:       admissionv1.Create,
		Kind:            metav1.GroupVersionKind(gvk),
		Resource:        gvr,
		RequestResource: &gvr,
		Name:            "build",
		Namespace:       "default",
		Object:          runtime.RawExtension{Object: &resource},
	}
	attr := admission.NewAttributesRecord(&resource, nil, gvk, "default", "build", schema.GroupVersionResource(gvr), "", admission.Create, nil, false, nil)

	patches, err := compiled.MutateDigest(context.Background(), images, nil, nil, attr, request, nil, resource, nil, config.NewDefaultConfiguration(false), nil)
	require.Equal(t, original.Object, resource.Object, "the admitted object must not be modified")
	got := map[string]any{}
	for _, patch := range patches {
		require.Equal(t, "replace", patch.Operation)
		require.NotContains(t, got, patch.Path, "a field is patched once")
		got[patch.Path] = patch.Value
	}
	return got, err
}

func task(annotations map[string]any, steps ...any) map[string]any {
	return map[string]any{
		"apiVersion": "tekton.dev/v1",
		"kind":       "Task",
		"metadata":   map[string]any{"name": "build", "namespace": "default", "annotations": annotations},
		"spec":       map[string]any{"steps": steps},
	}
}

func step(image string) any { return map[string]any{"name": "s", "image": image} }

const stepImages = "object.spec.steps.map(s, s.image)"

// Images that only a policy's images extractor finds are pinned in the field they are read from.
// A field holding the same string that no extractor reads, an image already pinned and one the
// policy does not match are left alone.
func TestMutateDigestPinsExtractedImages(t *testing.T) {
	pinned := "example.com/pinned@" + imageVolumeDigest
	got, err := mutateTask(t, mutationImages{}, task(
		map[string]any{"note": "example.com/app:v1"},
		step("example.com/app:v1"), step(pinned), step("other.example/app:v1"), step("example.com/app:v1"),
	), stepImages)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest,
		"/spec/steps/3/image": "example.com/app:v1@" + imageVolumeDigest,
	}, got)
}

// Keys are escaped in the patch path, extractors may filter, and two extractors reading the same
// field patch it once.
func TestMutateDigestExtractedImagePaths(t *testing.T) {
	got, err := mutateTask(t, mutationImages{}, task(
		map[string]any{"example.com/sidecar~image": "example.com/sidecar:v1"},
		step("example.com/app:v1"),
	),
		"[object.metadata.annotations['example.com/sidecar~image']]",
		"object.spec.steps.map(s, s.image).filter(i, i.startsWith('example.com/'))",
		stepImages,
	)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"/metadata/annotations/example.com~1sidecar~0image": "example.com/sidecar:v1@" + imageVolumeDigest,
		"/spec/steps/0/image":                               "example.com/app:v1@" + imageVolumeDigest,
	}, got)
}

// An image the extractor computes is not stored in any field, so there is nothing to patch.
func TestMutateDigestSkipsComputedImages(t *testing.T) {
	got, err := mutateTask(t, mutationImages{}, task(nil, step("app:v1")),
		"object.spec.steps.map(s, 'example.com/' + s.image)")
	require.NoError(t, err)
	require.Empty(t, got)
}

// An extracted image whose digest cannot be resolved is reported, and does not cost the others
// their patch.
func TestMutateDigestExtractedImageResolutionFailure(t *testing.T) {
	got, err := mutateTask(t, failingImages{fail: "example.com/gone:v1"},
		task(nil, step("example.com/gone:v1"), step("example.com/app:v1")), stepImages)
	require.ErrorContains(t, err, "failed to resolve digest for image example.com/gone:v1")
	require.Equal(t, map[string]any{
		"/spec/steps/1/image": "example.com/app:v1@" + imageVolumeDigest,
	}, got)
}
