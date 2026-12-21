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
	// PostResources mocks resource.Post calls made by CEL policies.
	// Entries are checked in order and the first match wins.
	// They only apply to offline evaluation: a Test that sets clusterResources, or
	// apply with --cluster, fails when postResources is set. Put the objects the policy
	// needs in resources instead.
	// +optional
	PostResources []PostResource `json:"postResources,omitempty"`
}

// PostResource is a canned response for resource.Post.
type PostResource struct {
	// APIVersion is the API version passed to resource.Post, e.g. authorization.k8s.io/v1.
	APIVersion string `json:"apiVersion"`
	// Resource is the resource passed to resource.Post, e.g. subjectaccessreviews.
	Resource string `json:"resource"`
	// Namespace is the namespace passed to resource.Post. Empty matches cluster-scoped calls only.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Match is an assertion tree over the posted body, using the same syntax as checks[].match
	// in a Test. Omit it to match any body. Expressions are compiled when the context file
	// loads. An expression that reads a key the body doesn't have skips this entry with a
	// warning; any other evaluation error fails the call.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Match *kyverno.Any `json:"match,omitempty"`
	// Response is the object returned to the policy.
	// +kubebuilder:pruning:PreserveUnknownFields
	Response *kyverno.Any `json:"response"`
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
