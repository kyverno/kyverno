package cosign

import (
	"errors"

	"github.com/sigstore/cosign/v3/pkg/cosign"
)

// IsImageNotFound reports whether err means the image being verified could not
// be resolved in its registry. cosign returns ErrImageTagNotFound only when the
// registry answers 404 while resolving the subject reference to a digest, before
// any signature or attestation is fetched. A missing signature is reported as a
// different error, so this never matches an unsigned image.
func IsImageNotFound(err error) bool {
	var notFound *cosign.ErrImageTagNotFound
	return errors.As(err, &notFound)
}
