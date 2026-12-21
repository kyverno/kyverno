package api

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/logging"
	imageutils "github.com/kyverno/kyverno/pkg/utils/image"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type ImageInfo struct {
	imageutils.ImageInfo
	// Pointer is the path to the image object in the resource
	Pointer          string   `json:"jsonPointer"`
	ImagePullSecrets []string `json:"imagePullSecrets"`
}

// podSpecPaths are the locations of the pod spec in each kind. registeredExtractors is built from it.
var podSpecPaths = map[string][]string{
	"Pod":                   {"spec"},
	"DaemonSet":             {"spec", "template", "spec"},
	"Deployment":            {"spec", "template", "spec"},
	"ReplicaSet":            {"spec", "template", "spec"},
	"ReplicationController": {"spec", "template", "spec"},
	"StatefulSet":           {"spec", "template", "spec"},
	"Job":                   {"spec", "template", "spec"},
	"CronJob":               {"spec", "jobTemplate", "spec", "template", "spec"},
}

// registeredExtractors are the image extractors of each kind, built from its pod spec path.
var registeredExtractors = func() map[string][]imageExtractor {
	m := make(map[string][]imageExtractor, len(podSpecPaths))
	for kind, path := range podSpecPaths {
		m[kind] = BuildStandardExtractors(path...)
	}
	return m
}()

type imageExtractor struct {
	Fields []string
	Key    string
	Value  string
	Name   string
}

func (i *imageExtractor) ExtractFromResource(resource interface{}, cfg config.Configuration) (map[string]ImageInfo, error) {
	imageInfo := map[string]ImageInfo{}
	if err := extract(resource, []string{}, i.Key, i.Value, i.Fields, &imageInfo, cfg, []string{}); err != nil {
		return nil, err
	}
	return imageInfo, nil
}

func extract(
	obj interface{},
	path []string,
	keyPath string,
	valuePath string,
	fields []string,
	imageInfos *map[string]ImageInfo,
	cfg config.Configuration,
	pullSecrets []string,
) error {
	if obj == nil {
		return nil
	}
	if len(fields) > 0 && fields[0] == "*" {
		switch typedObj := obj.(type) {
		case []interface{}:
			for i, v := range typedObj {
				switch v.(type) {
				case map[string]interface{}:
					if err := extract(v, append(path, strconv.Itoa(i)), keyPath, valuePath, fields[1:], imageInfos, cfg, pullSecrets); err != nil {
						return err
					}
				case []interface{}:
					if err := extract(v, append(path, strconv.Itoa(i)), keyPath, valuePath, fields, imageInfos, cfg, pullSecrets); err != nil {
						return err
					}
				}
			}
			return nil
		case map[string]interface{}:
			for i, v := range typedObj {
				switch v.(type) {
				case map[string]interface{}, []interface{}:
					if err := extract(v, append(path, i), keyPath, valuePath, fields[1:], imageInfos, cfg, pullSecrets); err != nil {
						return err
					}
				}
			}
			return nil
		}
	}
	output, ok := obj.(map[string]interface{})
	if !ok {
		return fmt.Errorf("invalid image config")
	}
	if secrets, ok := output["imagePullSecrets"].([]interface{}); ok {
		for _, secret := range secrets {
			if secretMap, ok := secret.(map[string]interface{}); ok {
				if secretName, ok := secretMap["name"].(string); ok {
					pullSecrets = append(pullSecrets, secretName)
				}
			}
		}
	}
	if len(fields) == 0 {
		pointer := fmt.Sprintf("/%s/%s", strings.Join(path, "/"), valuePath)
		key := pointer
		if keyPath != "" {
			key, ok = output[keyPath].(string)
			if !ok {
				return fmt.Errorf("invalid key")
			}
		}
		value, ok := output[valuePath].(string)
		if !ok || strings.TrimSpace(value) == "" {
			// the image may not be present
			logging.V(4).Info("image information is not present", "pointer", pointer)
			return nil
		}
		if imageInfo, err := imageutils.GetImageInfo(value, cfg); err != nil {
			return fmt.Errorf("invalid image '%s' (%s)", value, err.Error())
		} else {
			logging.V(4).Info("image information present", "pointer", pointer, "keyPath", keyPath, "output", output, "secrets", pullSecrets)
			(*imageInfos)[key] = ImageInfo{*imageInfo, pointer, pullSecrets}
		}
		return nil
	}
	currentPath := fields[0]
	return extract(output[currentPath], append(path, currentPath), keyPath, valuePath, fields[1:], imageInfos, cfg, pullSecrets)
}

func BuildStandardExtractors(tags ...string) []imageExtractor {
	extractors := make([]imageExtractor, 0, 4)
	for _, tag := range []string{"initContainers", "containers", "ephemeralContainers"} {
		t := make([]string, 0, len(tags)+1+1)
		t = append(t, tags...)
		t = append(t, tag)
		t = append(t, "*")
		extractors = append(extractors, imageExtractor{Fields: t, Key: "name", Value: "image", Name: tag})
	}
	// Image volumes (spec.volumes[*].image.reference) are pulled from a registry like
	// container images, and the workload reads their files. The reference sits one
	// level below the volume, so the extractor descends into `image` and reads
	// `reference`, keyed by its JSON pointer since `image` carries no name. Volumes
	// without an `image` field are skipped.
	v := make([]string, 0, len(tags)+3)
	v = append(v, tags...)
	v = append(v, "volumes", "*", "image")
	extractors = append(extractors, imageExtractor{Fields: v, Key: "", Value: "reference", Name: "imageVolumes"})
	return extractors
}

func lookupImageExtractor(kind string) []imageExtractor {
	return registeredExtractors[kind]
}

func ExtractImagesFromResource(resource unstructured.Unstructured, cfg config.Configuration) (map[string]map[string]ImageInfo, error) {
	infos := map[string]map[string]ImageInfo{}

	// Extract images using existing logic (imagePullSecrets are now part of ImageInfo struct)
	extractors := lookupImageExtractor(resource.GetKind())
	if extractors != nil && len(extractors) == 0 {
		return nil, fmt.Errorf("no extractors found for %s", resource.GetKind())
	}
	for _, extractor := range extractors {
		if infoMap, err := extractor.ExtractFromResource(resource.Object, cfg); err != nil {
			return nil, err
		} else if len(infoMap) > 0 {
			infos[extractor.Name] = infoMap
		}
	}
	return infos, nil
}

// ExtractImagePullSecrets returns the names in the pod spec's imagePullSecrets.
// They apply to every image of the resource. Kinds without a known pod spec return nil.
func ExtractImagePullSecrets(resource unstructured.Unstructured) []string {
	path, ok := podSpecPaths[resource.GetKind()]
	if !ok {
		return nil
	}
	secrets, found, err := unstructured.NestedSlice(resource.Object, append(path, "imagePullSecrets")...)
	if err != nil || !found {
		return nil
	}
	var names []string
	for _, secret := range secrets {
		if secretMap, ok := secret.(map[string]any); ok {
			if name, ok := secretMap["name"].(string); ok && name != "" && !strings.Contains(name, "/") {
				names = append(names, name)
			}
		}
	}
	return names
}
