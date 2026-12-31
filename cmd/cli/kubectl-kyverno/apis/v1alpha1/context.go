package v1alpha1

import (
	"github.com/kyverno/kyverno/api/kyverno"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope="Cluster"

// Values declares values to be loaded by the Kyverno CLI
type Context struct {
	metav1.TypeMeta   `json:",inline,omitempty"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	ContextSpec `json:"spec"`
}

type ContextSpec struct {
	// deprecate, use ClusterResource to define Kubernetes specific resources
	Resources []unstructured.Unstructured `json:"resources,omitempty"`
	Images    []ImageData                 `json:"images,omitempty"`
}

type ImageData struct {
	Image         string       `json:"image"`
	ResolvedImage string       `json:"resolvedImage"`
	Registry      string       `json:"registry"`
	Repository    string       `json:"repository"`
	Tag           string       `json:"tag,omitempty"`
	Digest        string       `json:"digest,omitempty"`
	ImageIndex    *kyverno.Any `json:"imageIndex,omitempty"`
	// Manifest is the manifest of a single-platform image. It is left empty for a
	// multi-platform image, whose entries are listed under platforms.
	Manifest *kyverno.Any `json:"manifest,omitempty"`
	// ConfigData is the config of a single-platform image. It is left empty for a
	// multi-platform image, whose entries are listed under platforms.
	ConfigData *kyverno.Any `json:"config,omitempty"`
	// Platforms lists the entries of the index of a multi-platform image, in index order.
	// Each entry can be loaded as its own image by its reference through another images entry
	// carrying that reference, its manifest and its config.
	// +optional
	Platforms []ImagePlatform `json:"platforms,omitempty"`
	// PlatformsOmitted is set instead of platforms when the index has more entries than are
	// listed; it gives the reason. The index still loads, config and manifest are not populated.
	// +optional
	PlatformsOmitted string `json:"platformsOmitted,omitempty"`
}

// ImagePlatform describes one entry of the index of a multi-platform image.
type ImagePlatform struct {
	// Reference is the repository of the image joined with the entry digest ("repo@sha256:...").
	Reference string `json:"reference"`
	// Digest is the digest of the entry.
	// +optional
	Digest string `json:"digest,omitempty"`
	// MediaType is the media type of the entry.
	// +optional
	MediaType string `json:"mediaType,omitempty"`
	// Size is the size of the entry manifest in bytes.
	// +optional
	Size int64 `json:"size,omitempty"`
	// Platform is the platform the entry was built for.
	// +optional
	Platform *ImagePlatformInfo `json:"platform,omitempty"`
}

// ImagePlatformInfo is the platform an index entry was built for.
type ImagePlatformInfo struct {
	// OS is the operating system, for example linux.
	// +optional
	OS string `json:"os,omitempty"`
	// Architecture is the CPU architecture, for example amd64 or arm64.
	// +optional
	Architecture string `json:"architecture,omitempty"`
	// Variant is the architecture variant, for example v8.
	// +optional
	Variant string `json:"variant,omitempty"`
}
