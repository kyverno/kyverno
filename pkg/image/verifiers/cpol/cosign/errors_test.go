package cosign

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	"github.com/sigstore/sigstore/pkg/signature"
	"go.uber.org/multierr"
	"gotest.tools/v3/assert"
)

// verifyAgainstTestRegistry runs cosign's own signature verification against an
// in-process registry holding one unsigned image at test/app:present, so the
// errors under test are the ones cosign really returns, not hand-built copies.
func verifyAgainstTestRegistry(t *testing.T, ref string) error {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	present, err := name.ParseReference(host + "/test/app:present")
	assert.NilError(t, err)
	img, err := random.Image(64, 1)
	assert.NilError(t, err)
	assert.NilError(t, remote.Write(present, img))

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NilError(t, err)
	verifier, err := signature.LoadECDSAVerifier(&priv.PublicKey, crypto.SHA256)
	assert.NilError(t, err)

	subject, err := name.ParseReference(host + ref)
	assert.NilError(t, err)
	_, _, err = cosign.VerifyImageSignatures(context.Background(), subject, &cosign.CheckOpts{
		SigVerifier: verifier,
		IgnoreTlog:  true,
		IgnoreSCT:   true,
	})
	return err
}

func TestIsImageNotFound(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ref  string
		want bool
	}{
		{name: "missing tag in an existing repository (MANIFEST_UNKNOWN)", ref: "/test/app:absent", want: true},
		{name: "missing repository (NAME_UNKNOWN)", ref: "/test/missing:latest", want: true},
		{name: "existing image without signatures", ref: "/test/app:present", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := verifyAgainstTestRegistry(t, tt.ref)
			assert.Assert(t, err != nil, "verification of an unsigned or missing image must fail")
			assert.Equal(t, IsImageNotFound(err), tt.want, "error: %v", err)
			assert.Equal(t, IsImageNotFound(fmt.Errorf(".attestors[0].entries[0].keys: %w", err)), tt.want, "wrapping must keep the classification")
			assert.Equal(t, IsImageNotFound(multierr.Combine(errors.New("other entry"), err)), tt.want, "combining attestor errors must keep the classification")
		})
	}
}

func TestIsImageNotFoundOtherErrors(t *testing.T) {
	t.Parallel()
	assert.Assert(t, !IsImageNotFound(nil))
	assert.Assert(t, !IsImageNotFound(errors.New("MANIFEST_UNKNOWN: manifest unknown")), "only cosign's typed subject error counts, not message text")
}
