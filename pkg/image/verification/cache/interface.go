package cache

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Client interface {
	// Set Adds an image to the cache. The image is considered to be verified for the given rule in the policy
	// The entry outomatically expires after sometime
	// Returns true when the cache entry is added
	Set(ctx context.Context, policy metav1.Object, ruleName string, imageRef string, useCache bool) (bool, error)

	// Get Searches for the image verified using the rule in the policy in the cache
	// Returns true when the cache entry is found
	Get(ctx context.Context, policy metav1.Object, ruleName string, imagerRef string, useCache bool) (bool, error)

	// SetWithPayload is like Set, but also stores verified attestation payloads: intoto
	// predicates keyed by predicate type, and lists of verified Notary/OCI referrer
	// descriptors keyed by artifact type.
	// Callers that only need a presence marker can keep using Set.
	SetWithPayload(ctx context.Context, policy metav1.Object, ruleName string, imageRef string, useCache bool, payloads map[string][]byte) (bool, error)

	// GetWithPayload is like Get, but also returns any cached attestation payloads.
	// found is true when the verification cache entry exists; payloads may be nil/empty
	// when the entry was written with Set (presence-only).
	GetWithPayload(ctx context.Context, policy metav1.Object, ruleName string, imageRef string, useCache bool) (found bool, payloads map[string][]byte, err error)

	// IsEnabled reports whether the cache can serve anything at all. Callers
	// that must do work purely to build a cache key (resolving a tag to its
	// digest, for instance) can skip it when this is false.
	IsEnabled() bool
}
