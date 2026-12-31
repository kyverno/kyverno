package registryconfig

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/kyverno/kyverno/pkg/logging"
	"github.com/kyverno/sdk/extensions/regcreds"
)

var transportLogger = logging.WithName("multi-auth-transport")

// RemoteOptions returns the remote and name options for fetching image: the Kyverno user agent and a
// multi-auth transport that wraps `inner` and takes multiple keychains and tries calling the registry
// with them until one succeeds.
func RemoteOptions(ctx context.Context, image string, nameOpts []name.Option, inner http.RoundTripper, keychains ...authn.Keychain) ([]remote.Option, []name.Option, error) {
	imageRef, err := name.ParseReference(image, nameOpts...)
	if err != nil {
		return nil, nil, err
	}
	opts := []remote.Option{
		remote.WithUserAgent(regcreds.KyvernoUserAgent),
		remote.WithTransport(NewMultiAuthTransport(ctx, imageRef.Context(), inner, keychains...)),
	}
	return opts, nameOpts, nil
}

// multiAuthTransport tries each authenticator in order, moving to the next one
// when the registry answers 401 or 403.
type multiAuthTransport struct {
	target name.Repository
	inner  http.RoundTripper
	auths  []authn.Authenticator
}

// Built `multiAuthTransport`. Which is a transport that tries each authenticator in order, moving to the next one
// when the registry answers 401 or 403. During init, try to .Resolve every keychain (i.e if its a k8s secrets key
// chain, fetch the secret.. etc) and log the ones that fail.
func NewMultiAuthTransport(ctx context.Context, target name.Repository, inner http.RoundTripper, kcs ...authn.Keychain) http.RoundTripper {
	// like go-containerregistry, fall back to the default transport when none is given
	if inner == nil {
		inner = regcreds.DefaultTransport
	}
	var auths []authn.Authenticator
	for _, kc := range kcs {
		auth, err := authn.Resolve(ctx, kc, target)
		if err != nil {
			transportLogger.V(2).Info("failed to resolve keychain, skipping", "target", target.String(), "error", err.Error())
			continue
		}
		if auth == authn.Anonymous {
			continue
		}
		auths = append(auths, auth)
	}
	// a rejected credential must not block an image the registry would serve
	// anonymously, so anonymous is tried last
	if len(auths) > 0 {
		auths = append(auths, authn.Anonymous)
	}
	return &multiAuthTransport{target: target, inner: inner, auths: auths}
}

// Create a call to the registry with every registered authenticator. By building
// a new transport from the inner and the auth with NewWithContext. Some image registries
// respond back with 401 and a challenge you must solve with the token. The transport
// that go-containerregistry handles this for us hence the need for the wrapping.
func (t *multiAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// no credentials, or another host (e.g. a blob redirect): send as is
	if len(t.auths) == 0 || req.URL.Host != t.target.RegistryStr() {
		return t.inner.RoundTrip(req)
	}
	scopes := []string{t.target.Scope(transport.PullScope)}
	last := len(t.auths) - 1
	for i, auth := range t.auths {
		rt, err := transport.NewWithContext(req.Context(), t.target.Registry, auth, t.inner, scopes)
		if err != nil {
			transportLogger.V(2).Info("failed to build transport", "target", t.target.String(), "error", err.Error())
			if i < last {
				continue
			}
			return nil, err
		}
		resp, err := rt.RoundTrip(req.Clone(req.Context()))
		if i < last && shouldTryNextAuth(resp, err) {
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		return resp, err
	}
	return nil, errors.New("no authenticator to try")
}

// encapsulate all the cases on which we can try with the next authenticator. the *transport.Error
// is returned in cases where token exchange has failed on one authenticator, which should of course
// mean we can try the next authenticator
func shouldTryNextAuth(r *http.Response, err error) bool {
	if err != nil {
		var terr *transport.Error
		return errors.As(err, &terr)
	}
	return r.StatusCode == http.StatusUnauthorized || r.StatusCode == http.StatusForbidden
}
