package imageverify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
)

type negDiag struct {
	attestor string
	err      error
}

func negativeCacheScope(creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike) (string, bool) {
	if creds == nil {
		return "", true
	}
	encoded, err := json.Marshal(creds)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(encoded)
	var ns string
	if policy != nil {
		ns = policy.GetNamespace()
	}
	return ns + ":" + hex.EncodeToString(sum[:]), true
}

func hasTransientDiag(diags []negDiag) bool {
	for _, d := range diags {
		if isTransientVerifyError(d.err) {
			return true
		}
	}
	return false
}

func toNegativeDiags(diags []negDiag) []imageverifycache.NegativeDiagnostic {
	if len(diags) == 0 {
		return nil
	}
	out := make([]imageverifycache.NegativeDiagnostic, 0, len(diags))
	for _, d := range diags {
		errMsg := ""
		if d.err != nil {
			errMsg = d.err.Error()
		}
		out = append(out, imageverifycache.NegativeDiagnostic{
			Attestor: d.attestor,
			Err:      errMsg,
		})
	}
	return out
}

// isTransientVerifyError reports whether err represents a transient failure
// (network, registry 429/5xx, TUF metadata fetch, or context cancellation/timeout)
// that must never be stored in the negative verification cache.
func isTransientVerifyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	if hasTransientTransportError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"too many requests",
		"request timeout",
		"unauthorized",
		"forbidden",
		"status code 401",
		"status code 403",
		"status code 408",
		"status code 429",
		"http 429",
		"status code 500",
		"status code 502",
		"status code 503",
		"status code 504",
		"tuf",
		"connection refused",
		"connection reset",
		"i/o timeout",
		"tls handshake timeout",
		"context canceled",
		"context deadline exceeded",
		"unexpected eof",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// hasTransientTransportError reports whether any registry transport error in
// err's tree has a transient status. errors.As would stop at the first one, so
// a 400 joined before a 507 would hide the server failure.
func hasTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	if transportErr, ok := err.(*transport.Error); ok && isTransientStatus(transportErr.StatusCode) {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, e := range wrapped.Unwrap() {
			if hasTransientTransportError(e) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return hasTransientTransportError(wrapped.Unwrap())
	}
	return false
}

func isTransientStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return status >= http.StatusInternalServerError
}
