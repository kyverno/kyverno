package imageverify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	imageverifycache "github.com/kyverno/kyverno/pkg/image/verification/cache"
	"github.com/kyverno/kyverno/pkg/toggle"
)

type negDiag struct {
	attestor string
	err      error
}

// negativeCacheScope returns the scope a negative verdict is cached under: the
// registry credentials that produced it. That is the policy's credentials and
<<<<<<< HEAD
// the resource's image pull secrets with their namespace, since both feed the
=======
// the resource's image pull secrets, in order, with their namespace, since both feed the
>>>>>>> f2d613f62 (fix(ivpol): scope negative verification verdicts to image pull secrets (#19374))
// keychains a verification uses. A verdict reached with one set of credentials
// isn't reused with another. It also records whether the multi-arch fallback
// was on: an index that fails without the fallback can pass with it, so a
// verdict reached with it off isn't reused with it on.
func negativeCacheScope(creds *v1beta1.Credentials, policy v1beta1.ImageValidatingPolicyLike, pullSecrets string, multiArchFallback bool) (string, bool) {
	if creds == nil && pullSecrets == "" && !multiArchFallback {
		return "", true
	}
	encoded, err := json.Marshal(struct {
		Credentials       *v1beta1.Credentials `json:"credentials,omitempty"`
		PullSecrets       string               `json:"pullSecrets,omitempty"`
		MultiArchFallback bool                 `json:"multiArchFallback,omitempty"`
	}{creds, pullSecrets, multiArchFallback})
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

// pullSecretScope names the image pull secrets of a resource for the negative
<<<<<<< HEAD
// cache scope: the namespace and the sorted, distinct secret names, or "" when
// there are none.
func pullSecretScope(namespace string, pullSecrets []string) string {
	var names []string
	for _, s := range pullSecrets {
		if s != "" {
			names = append(names, s)
		}
=======
// cache scope: the namespace and the secret names in the order the keychains try
// them, without empty names or repeats, or "" when there are none. Order matters:
// the first secret that authenticates is the one used.
func pullSecretScope(namespace string, pullSecrets []string) string {
	var names []string
	seen := make(map[string]struct{}, len(pullSecrets))
	for _, s := range pullSecrets {
		if _, dup := seen[s]; s == "" || dup {
			continue
		}
		seen[s] = struct{}{}
		names = append(names, s)
>>>>>>> f2d613f62 (fix(ivpol): scope negative verification verdicts to image pull secrets (#19374))
	}
	if len(names) == 0 {
		return ""
	}
<<<<<<< HEAD
	slices.Sort(names)
	return namespace + "/" + strings.Join(slices.Compact(names), ",")
=======
	return namespace + "/" + strings.Join(names, ",")
>>>>>>> f2d613f62 (fix(ivpol): scope negative verification verdicts to image pull secrets (#19374))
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
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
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
	var transportErr *transport.Error
	if errors.As(err, &transportErr) {
		switch transportErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		}
		if transportErr.StatusCode >= http.StatusInternalServerError {
			return true
		}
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
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// negativeScope returns the negative cache scope for this request.
func (f *IvFuncs) negativeScope() (string, bool) {
	fallback := toggle.FromContext(f.requestContext()).EnableMultiArchImageVerification()
	return negativeCacheScope(f.creds, f.policy, f.pullSecretScope, fallback)
}
