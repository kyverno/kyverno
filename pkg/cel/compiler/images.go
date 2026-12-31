package compiler

import (
	"context"
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"github.com/kyverno/sdk/extensions/cel/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// imageVolumesExpression reads image.reference of every volume in the pod spec at podSpec.
// Kubernetes requires image.reference only on Pods: workload templates may leave it to
// config management, and CLI input can carry nulls. A null volumes list, and volumes with
// no image, a null image or a blank reference, are skipped, as pkg/utils/api skips them,
// instead of failing the extraction for the whole resource.
func imageVolumesExpression(podSpec string) string {
	return "cel.bind(volumes, (object != null ? object : oldObject)." + podSpec + ".?volumes.orValue([]), " +
		"(volumes == null ? [] : volumes).filter(v, has(v.image) && v.image != null && has(v.image.reference) && " +
		"type(v.image.reference) == string && v.image.reference.trim() != '').map(v, v.image.reference))"
}

// containerImagesExpression reads the image of every container in the list named field of the pod
// spec at podSpec. Kubernetes requires a container image only on Pods: workload templates may
// leave it to config management, and CLI input can carry nulls. Containers with no image, a null
// image or a blank one are skipped, as pkg/utils/api skips them, instead of failing the
// extraction for the whole resource.
func containerImagesExpression(podSpec, field string) string {
	return "(object != null ? object : oldObject)." + podSpec + ".?" + field + ".orValue([]).filter(e, " +
		"has(e.image) && e.image != null && type(e.image) == string && e.image.trim() != '').map(e, e.image)"
}

var (
	podImageExtractors = []v1beta1.ImageExtractor{{
		Name:       "containers",
		Expression: containerImagesExpression("spec", "containers"),
	}, {
		Name:       "initContainers",
		Expression: containerImagesExpression("spec", "initContainers"),
	}, {
		Name:       "ephemeralContainers",
		Expression: containerImagesExpression("spec", "ephemeralContainers"),
	}, {
		Name:       "imageVolumes",
		Expression: imageVolumesExpression("spec"),
	}}
	podControllerImageExtractors = []v1beta1.ImageExtractor{{
		Name:       "containers",
		Expression: containerImagesExpression("spec.template.spec", "containers"),
	}, {
		Name:       "initContainers",
		Expression: containerImagesExpression("spec.template.spec", "initContainers"),
	}, {
		Name:       "ephemeralContainers",
		Expression: containerImagesExpression("spec.template.spec", "ephemeralContainers"),
	}, {
		Name:       "imageVolumes",
		Expression: imageVolumesExpression("spec.template.spec"),
	}}
	cronJobImageExtractors = []v1beta1.ImageExtractor{{
		Name:       "containers",
		Expression: containerImagesExpression("spec.jobTemplate.spec.template.spec", "containers"),
	}, {
		Name:       "initContainers",
		Expression: containerImagesExpression("spec.jobTemplate.spec.template.spec", "initContainers"),
	}, {
		Name:       "ephemeralContainers",
		Expression: containerImagesExpression("spec.jobTemplate.spec.template.spec", "ephemeralContainers"),
	}, {
		Name:       "imageVolumes",
		Expression: imageVolumesExpression("spec.jobTemplate.spec.template.spec"),
	}}
)

var (
	pods         = metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	jobs         = metav1.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	deployments  = metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	statefulsets = metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	daemonsets   = metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	replicasets  = metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	cronjobs     = metav1.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}
	// replicationcontrollers carry a pod template at spec.template, like the apps controllers.
	replicationcontrollers = metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "replicationcontrollers"}
)

type ImageExtractor struct {
	cel.Program
}

func getImageExtractorsFromGVR(gvr metav1.GroupVersionResource) []v1beta1.ImageExtractor {
	switch gvr {
	case pods:
		return podImageExtractors
	case jobs, deployments, statefulsets, daemonsets, replicasets, replicationcontrollers:
		return podControllerImageExtractors
	case cronjobs:
		return cronJobImageExtractors
	}
	return nil
}

func (c *ImageExtractor) GetImages(ctx context.Context, data map[string]any) ([]string, error) {
	out, _, err := c.ContextEval(ctx, data)
	if err != nil {
		return nil, err
	}
	result, err := utils.ConvertToNative[[]string](out)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func CompileImageExtractors(path *field.Path, env *cel.Env, gvr *metav1.GroupVersionResource, imageExtractors ...v1beta1.ImageExtractor) (map[string]ImageExtractor, field.ErrorList) {
	var extractors []v1beta1.ImageExtractor
	if gvr != nil {
		extractors = append(extractors, getImageExtractorsFromGVR(*gvr)...)
	}
	extractors = append(extractors, imageExtractors...)
	if len(extractors) == 0 {
		return nil, nil
	}
	var allErrs field.ErrorList
	compiled := make(map[string]ImageExtractor, len(extractors))
	expectedType := types.NewListType(types.StringType)
	for i, m := range extractors {
		path := path.Index(i).Child("expression")
		ast, iss := env.Compile(m.Expression)
		if iss.Err() != nil {
			return nil, append(allErrs, field.Invalid(path, m.Expression, iss.Err().Error()))
		}
		if !ast.OutputType().IsExactType(expectedType) && !ast.OutputType().IsExactType(types.DynType) && !ast.OutputType().IsExactType(types.NewListType(types.DynType)) {
			msg := fmt.Sprintf("output is expected to be of type %s", expectedType.TypeName())
			return nil, append(allErrs, field.Invalid(path, m.Expression, msg))
		}
		prog, err := NewProgram(env, ast)
		if err != nil {
			return nil, append(allErrs, field.Invalid(path, m.Expression, err.Error()))
		}
		compiled[m.Name] = ImageExtractor{
			Program: prog,
		}
	}
	return compiled, nil
}

func ExtractImages(ctx context.Context, data map[string]any, extractors map[string]ImageExtractor) (map[string][]string, error) {
	result := make(map[string][]string, len(extractors))
	for key, value := range extractors {
		if images, err := value.GetImages(ctx, data); err != nil {
			return nil, err
		} else {
			result[key] = images
		}
	}
	return result, nil
}

// ImageExtractorProfiles contains the finite built-in extraction layouts plus
// custom-only extraction. All maps and programs are immutable after compilation.
type ImageExtractorProfiles [4]map[string]ImageExtractor

func (p ImageExtractorProfiles) ForResource(gvr *metav1.GroupVersionResource) map[string]ImageExtractor {
	if gvr != nil {
		switch *gvr {
		case pods:
			return p[1]
		case jobs, deployments, statefulsets, daemonsets, replicasets, replicationcontrollers:
			return p[2]
		case cronjobs:
			return p[3]
		}
	}
	return p[0]
}

func CompileImageExtractorProfiles(path *field.Path, env *cel.Env, custom ...v1beta1.ImageExtractor) (ImageExtractorProfiles, field.ErrorList) {
	var profiles ImageExtractorProfiles
	compiledCustom, errs := CompileImageExtractors(path, env, nil, custom...)
	if len(errs) != 0 {
		return profiles, errs
	}
	profiles[0] = compiledCustom
	for i, gvr := range []metav1.GroupVersionResource{pods, deployments, cronjobs} {
		defaults, errs := CompileImageExtractors(path, env, &gvr)
		if len(errs) != 0 {
			return profiles, errs
		}
		for name, extractor := range compiledCustom {
			defaults[name] = extractor
		}
		profiles[i+1] = defaults
	}
	return profiles, nil
}
