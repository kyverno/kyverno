package evaluator

import (
	"context"
	"fmt"
	"testing"
	"time"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/kyverno/pkg/cel/libs"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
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
	return mutateTaskWith(t, compileTaskPolicy(t, extractors...), images, nil, task)
}

func compileTaskPolicy(t *testing.T, extractors ...string) CompiledPolicy {
	t.Helper()
	return compileTaskPolicyWith(t, func(*policiesv1beta1.ImageValidatingPolicySpec) {}, nil, extractors...)
}

func compileTaskPolicyWith(t *testing.T, edit func(*policiesv1beta1.ImageValidatingPolicySpec), exceptions []*policiesv1beta1.PolicyException, extractors ...string) CompiledPolicy {
	t.Helper()
	policy := &policiesv1beta1.ImageValidatingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "ivpol-mutate-extracted"},
		Spec: policiesv1beta1.ImageValidatingPolicySpec{
			MatchImageReferences: []policiesv1beta1.MatchImageReference{{Glob: "example.com/*"}},
			Variables:            []admissionregistrationv1.Variable{{Name: "steps", Expression: "object.spec.steps"}},
		},
	}
	for i, expression := range extractors {
		policy.Spec.ImageExtractors = append(policy.Spec.ImageExtractors, policiesv1beta1.ImageExtractor{
			Name:       "custom" + string(rune('a'+i)),
			Expression: expression,
		})
	}
	edit(&policy.Spec)
	compiled, errs := NewCompiler(nil).Compile(policy, exceptions)
	require.Empty(t, errs)
	return compiled
}

func mutateTaskWith(t *testing.T, compiled CompiledPolicy, images imagedataloader.ImageContext, libctx libs.Context, task map[string]any) (map[string]any, error) {
	t.Helper()
	return mutateRequest(t, compiled, images, libctx, task, task, nil)
}

// mutateRequest admits task, sent as raw in the request, as a create, or as an update of old.
func mutateRequest(t *testing.T, compiled CompiledPolicy, images imagedataloader.ImageContext, libctx libs.Context, task, rawTask, old map[string]any) (map[string]any, error) {
	t.Helper()
	resource := unstructured.Unstructured{Object: task}
	original := resource.DeepCopy()
	gvk := schema.GroupVersionKind{Group: "tekton.dev", Version: "v1", Kind: "Task"}
	gvr := metav1.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "tasks"}
	raw, err := (&unstructured.Unstructured{Object: rawTask}).MarshalJSON()
	require.NoError(t, err)
	request := &admissionv1.AdmissionRequest{
		Operation:       admissionv1.Create,
		Kind:            metav1.GroupVersionKind(gvk),
		Resource:        gvr,
		RequestResource: &gvr,
		Name:            "build",
		Namespace:       "default",
		Object:          runtime.RawExtension{Raw: raw},
	}
	operation := admission.Create
	var oldObject runtime.Object
	if old != nil {
		operation = admission.Update
		request.Operation = admissionv1.Update
		oldObject = &unstructured.Unstructured{Object: old}
		request.OldObject.Raw, err = (&unstructured.Unstructured{Object: old}).MarshalJSON()
		require.NoError(t, err)
	}
	attr := admission.NewAttributesRecord(&resource, oldObject, gvk, "default", "build", schema.GroupVersionResource(gvr), "", operation, nil, false, nil)

	patches, err := compiled.MutateDigest(context.Background(), images, nil, nil, attr, request, nil, resource, nil, config.NewDefaultConfiguration(false), libctx)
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

// Extractors can reach a field through request.object or the policy's variables too.
func TestMutateDigestPinsImagesReadIndirectly(t *testing.T) {
	for name, extractor := range map[string]string{
		"request.object": "request.object.spec.steps.map(s, s.image)",
		"variables":      "dyn(variables).steps.map(s, s.image)",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := mutateTask(t, mutationImages{}, task(nil, step("example.com/app:v1")), extractor)
			require.NoError(t, err)
			require.Equal(t, map[string]any{"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest}, got)
		})
	}
}

// An extractor that would no longer return the image once pinned leaves the field alone: with a
// digest it would not be verified.
func TestMutateDigestKeepsImagesInTheExtractor(t *testing.T) {
	for name, extractor := range map[string]string{
		"exact value":      "object.spec.steps.map(s, s.image).filter(i, i == 'example.com/app:v1')",
		"tag suffix":       "object.spec.steps.map(s, s.image).filter(i, i.endsWith(':v1'))",
		"without a digest": "object.spec.steps.map(s, s.image).filter(i, !i.contains('@'))",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := mutateTask(t, mutationImages{}, task(nil, step("example.com/app:v1")), extractor)
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// Extractors are evaluated with the context of the request being mutated, also when the compiled
// policy is reused.
func TestMutateDigestExtractorUsesRequestContext(t *testing.T) {
	compiled := compileTaskPolicy(t, "object.spec.steps.map(s, s.image).filter(i, i.startsWith(string(globalContext.Get('prefix', ''))))")
	for prefix, want := range map[string]string{"example.com/a": "/spec/steps/0/image", "example.com/b": "/spec/steps/1/image"} {
		libctx := libs.NewFakeContextProvider()
		libctx.AddGlobalReference("prefix", prefix)
		got, err := mutateTaskWith(t, compiled, mutationImages{}, libctx, task(nil, step("example.com/a:v1"), step("example.com/b:v1")))
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Contains(t, got, want)
	}
}

// An extractor that fails on the resource is reported. One that fails only with the placeholder
// digest, as a registry lookup of it would, leaves that field to validation.
func TestMutateDigestExtractorFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extractor string
		wantErr   string
		want      map[string]any
	}{{
		name:      "on extraction",
		extractor: "object.spec.missing.map(s, s.image)",
		wantErr:   "failed to extract images",
		want:      map[string]any{},
	}, {
		name:      "while locating a field",
		extractor: "object.spec.steps.map(s, s.image.startsWith('example.com/bad') && s.image.contains('@') ? string(object.spec.missing) : s.image)",
		want:      map[string]any{"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := mutateTask(t, mutationImages{}, task(nil, step("example.com/app:v1"), step("example.com/bad:v1")), tc.extractor)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMutateDigestBoundsProbes(t *testing.T) {
	steps := make([]any, maxProbes+1)
	for i := range steps {
		steps[i] = step("example.com/app:v1")
	}
	got, err := mutateTask(t, mutationImages{}, task(nil, steps...), stepImages)
	require.ErrorContains(t, err, "fields hold images to pin")
	require.Len(t, got, maxProbes)
}

// Patches are applied together, so the extractors must still return every image with all of them
// in place. This one returns nothing once both steps have a digest: pinning both would leave
// neither verified, so one keeps its tag and validation rejects it.
func TestMutateDigestChecksPatchesTogether(t *testing.T) {
	for name, images := range map[string][]string{
		"different images": {"example.com/a:v1", "example.com/b:v1"},
		"same image":       {"example.com/a:v1", "example.com/a:v1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := mutateTask(t, mutationImages{}, task(nil, step(images[0]), step(images[1])),
				"object.spec.steps.all(s, s.image.contains('@')) ? [] : object.spec.steps.map(s, s.image)")
			require.NoError(t, err)
			require.Equal(t, map[string]any{"/spec/steps/0/image": images[0] + "@" + imageVolumeDigest}, got)
		})
	}
}

// Every field holding an image is pinned when the extractor removes duplicates, and a field it
// does not read stays alone even after the same image was pinned elsewhere.
func TestMutateDigestPinsRepeatedImages(t *testing.T) {
	object := task(nil, step("example.com/app:v1"), step("example.com/app:v1"))
	object["status"] = map[string]any{"image": "example.com/app:v1"}
	got, err := mutateTask(t, mutationImages{}, object, "object.spec.steps.map(s, s.image).distinct()")
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest,
		"/spec/steps/1/image": "example.com/app:v1@" + imageVolumeDigest,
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

// An extractor sees the resource as the patches to the well-known fields leave it, so an image it
// reads only then is pinned as well.
func TestMutateDigestExtractsAfterStandardPatches(t *testing.T) {
	compiled := compileTaskPolicy(t, "object.spec.containers[0].image.contains('@') ? [string(object.metadata.annotations.extra)] : []")
	pod := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": "build", "namespace": "default", "annotations": map[string]any{"extra": "example.com/extra:v1"}},
		"spec":       map[string]any{"containers": []any{step("example.com/app:v1")}},
	}}
	got, err := mutateTaskWith(t, compiled, mutationImages{}, nil, pod.Object)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"/spec/containers/0/image":    "example.com/app:v1@" + imageVolumeDigest,
		"/metadata/annotations/extra": "example.com/extra:v1@" + imageVolumeDigest,
	}, got)
}

// The stand-in digest ends in a digit and the mock digest in "a": only the real value shows that
// pinning takes this image out of the extractor.
func TestMutateDigestChecksTheResolvedDigest(t *testing.T) {
	got, err := mutateTask(t, mutationImages{}, task(nil, step("example.com/app:v1")),
		"object.spec.steps.map(s, s.image).filter(i, !i.endsWith('a'))")
	require.NoError(t, err)
	require.Empty(t, got)
}

// Copies of an image that no extractor reads do not use up the budget of the one that is read.
func TestMutateDigestIgnoresUnreadCopies(t *testing.T) {
	annotations := map[string]any{}
	for i := range maxProbes {
		annotations[fmt.Sprintf("copy-%03d", i)] = "example.com/app:v1"
	}
	got, err := mutateTask(t, mutationImages{}, task(annotations, step("example.com/app:v1")), stepImages)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest}, got)
}

// request.object is what the request carried, which validation sees too: it is not replaced by the
// resource being patched.
func TestMutateDigestKeepsRawRequestObject(t *testing.T) {
	compiled := compileTaskPolicy(t, "has(request.object.metadata.namespace) ? [] : request.object.spec.steps.map(s, s.image)")
	raw := task(nil, step("example.com/app:v1"))
	delete(raw["metadata"].(map[string]any), "namespace")
	got, err := mutateRequest(t, compiled, mutationImages{}, nil, task(nil, step("example.com/app:v1")), raw, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest}, got)
}

// An image read from the old object is not traced to the field of the new one holding the same
// string.
func TestMutateDigestDoesNotPatchForOldObject(t *testing.T) {
	for name, extractor := range map[string]string{
		"oldObject":         "oldObject.spec.steps.map(s, s.image)",
		"request.oldObject": "request.oldObject.spec.steps.map(s, s.image)",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			object := task(nil, step("example.com/app:v1"))
			got, err := mutateRequest(t, compileTaskPolicy(t, extractor), mutationImages{}, nil, object, object, task(nil, step("example.com/app:v1")))
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// Pinning must not change how many times an extractor lists an image.
func TestMutateDigestKeepsImageCounts(t *testing.T) {
	image := "object.spec.steps[0].image"
	got, err := mutateTask(t, mutationImages{}, task(nil, step("example.com/app:v1")),
		image+".contains('@') ? ["+image+", "+image+"] : ["+image+"]")
	require.NoError(t, err)
	require.Empty(t, got)
}

// Validation selects images and applies the policy on the resource as pinned, so a digest that
// would end either leaves the tag for validation to reject.
func TestMutateDigestKeepsImagesSelected(t *testing.T) {
	for name, edit := range map[string]func(*policiesv1beta1.ImageValidatingPolicySpec){
		"exact image reference": func(spec *policiesv1beta1.ImageValidatingPolicySpec) {
			spec.MatchImageReferences = []policiesv1beta1.MatchImageReference{{Glob: "example.com/app:v1"}}
		},
		"match condition": func(spec *policiesv1beta1.ImageValidatingPolicySpec) {
			spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "tagged", Expression: "object.spec.steps[0].image.endsWith(':v1')"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := mutateTaskWith(t, compileTaskPolicyWith(t, edit, nil, stepImages), mutationImages{}, nil, task(nil, step("example.com/app:v1")))
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// The patches to the well-known fields are kept or withheld by what the extractors list: they stay
// when only an extracted field's pin is withdrawn, and go when they would take an image off a list.
func TestMutateDigestRollback(t *testing.T) {
	annotation := "object.metadata.annotations.extra"
	for _, tc := range []struct {
		name      string
		extractor string
		want      map[string]any
	}{{
		name:      "extracted image listed twice once pinned",
		extractor: annotation + ".contains('@') ? [" + annotation + ", " + annotation + "] : [" + annotation + "]",
		want:      map[string]any{"/spec/containers/0/image": "example.com/app:v1@" + imageVolumeDigest},
	}, {
		name:      "container image dropped once pinned",
		extractor: "object.spec.containers.map(c, c.image).filter(i, !i.contains('@'))",
		want:      map[string]any{},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := mutateTask(t, mutationImages{}, map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata":   map[string]any{"name": "build", "namespace": "default", "annotations": map[string]any{"extra": "example.com/extra:v1"}},
				"spec":       map[string]any{"containers": []any{step("example.com/app:v1")}},
			}, tc.extractor)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// An exception that comes to match only once the image has a digest would exempt the resource from
// validation, so it keeps the tag. A partial or expired one does not stop the pin.
func TestMutateDigestExceptionsOnTheResolvedImage(t *testing.T) {
	expired := metav1.NewTime(time.Now().Add(-time.Hour))
	pinned := map[string]any{"/spec/steps/0/image": "example.com/app:v1@" + imageVolumeDigest}
	for name, tc := range map[string]struct {
		spec policiesv1beta1.PolicyExceptionSpec
		want map[string]any
	}{
		"full":    {want: map[string]any{}},
		"partial": {spec: policiesv1beta1.PolicyExceptionSpec{Images: []string{"example.com/other:v1"}}, want: pinned},
		"expired": {spec: policiesv1beta1.PolicyExceptionSpec{ExpiresAt: &expired}, want: pinned},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spec := tc.spec
			spec.PolicyRefs = []policiesv1beta1.PolicyRef{{Name: "ivpol-mutate-extracted", Kind: "ImageValidatingPolicy"}}
			spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "digest", Expression: "object.spec.steps[0].image.contains('@')"}}
			compiled := compileTaskPolicyWith(t, func(*policiesv1beta1.ImageValidatingPolicySpec) {},
				[]*policiesv1beta1.PolicyException{{Spec: spec}}, stepImages)
			got, err := mutateTaskWith(t, compiled, mutationImages{}, nil, task(nil, step("example.com/app:v1")))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
