package imagedata

import (
	"reflect"
	"testing"

	"github.com/google/cel-go/cel"
	gcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kyverno/sdk/extensions/cel/utils"
	"github.com/kyverno/sdk/extensions/imagedataloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	multiPlatformImage  = "registry.example.com/library/app:latest"
	largeIndexImage     = "registry.example.com/library/app:large"
	singleEntryIndex    = "registry.example.com/library/app:one-entry"
	platformsOmitted    = "image index has 150 entries, more than the 128 listed"
	singlePlatformImage = "registry.example.com/library/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	amd64Digest         = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	arm64Digest         = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// platformsMock returns the descriptor shape the image data loader produces: a multi-platform
// tag exposes platforms only, and each platform reference loads as a single-platform image
// carrying config and manifest.
func platformsMock(t *testing.T) *ContextMock {
	t.Helper()
	// the platform images differ in the user they run as, so a check over every entry
	// has something to find
	single := func(arch, user string) imagedataloader.ImageDescriptor {
		return imagedataloader.ImageDescriptor{
			ImageReference: imagedataloader.ImageReference{Image: singlePlatformImage, Digest: amd64Digest},
			Manifest:       &gcrv1.Manifest{SchemaVersion: 2},
			ConfigData:     &gcrv1.ConfigFile{Architecture: arch, OS: "linux", Config: gcrv1.Config{User: user}},
		}
	}
	descriptors := map[string]imagedataloader.ImageDescriptor{
		multiPlatformImage: {
			ImageReference: imagedataloader.ImageReference{Image: multiPlatformImage, Digest: amd64Digest},
			Platforms: []imagedataloader.PlatformDescriptor{
				{
					Reference: "registry.example.com/library/app@" + amd64Digest,
					Digest:    amd64Digest,
					MediaType: "application/vnd.oci.image.manifest.v1+json",
					Size:      1024,
					Platform:  &gcrv1.Platform{OS: "linux", Architecture: "amd64"},
				},
				{
					Reference: "registry.example.com/library/app@" + arm64Digest,
					Digest:    arm64Digest,
					MediaType: "application/vnd.oci.image.manifest.v1+json",
					Size:      2048,
					Platform:  &gcrv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
				},
			},
		},
		singlePlatformImage: single("arm64", "1000:1000"),
		singleEntryIndex: {
			ImageReference: imagedataloader.ImageReference{Image: singleEntryIndex, Digest: amd64Digest},
			ConfigData:     &gcrv1.ConfigFile{Architecture: "amd64", OS: "linux", Config: gcrv1.Config{User: "0:0"}},
			Manifest:       &gcrv1.Manifest{SchemaVersion: 2},
			Platforms: []imagedataloader.PlatformDescriptor{{
				Reference: "registry.example.com/library/app@" + amd64Digest,
				Platform:  &gcrv1.Platform{OS: "linux", Architecture: "amd64"},
			}},
		},
		// an index with more entries than are listed loads without platforms, config or manifest
		largeIndexImage: {
			ImageReference:   imagedataloader.ImageReference{Image: largeIndexImage, Digest: amd64Digest},
			ImageIndex:       map[string]any{"schemaVersion": 2},
			PlatformsOmitted: platformsOmitted,
		},
		"registry.example.com/library/app@" + amd64Digest: single("amd64", "1000:1000"),
		"registry.example.com/library/app@" + arm64Digest: single("arm64", "0:0"),
	}
	return &ContextMock{
		GetImageDataFunc: func(image string, _ []remote.Option) (map[string]any, error) {
			desc, ok := descriptors[image]
			require.True(t, ok, "unexpected image %q", image)
			return utils.GetValue(desc)
		},
	}
}

func evalImage(t *testing.T, mock *ContextMock, expr string) (any, error) {
	t.Helper()
	env, err := cel.NewEnv(Lib(Context{ContextInterface: mock}, Latest(), nil, nil, nil))
	require.NoError(t, err)
	ast, issues := env.Compile(expr)
	require.NoError(t, issues.Err())
	prg, err := env.Program(ast)
	require.NoError(t, err)
	out, _, err := prg.Eval(map[string]any{})
	if err != nil {
		return nil, err
	}
	return out.ConvertToNative(reflect.TypeFor[any]())
}

func TestGetMetadata_Platforms(t *testing.T) {
	t.Parallel()
	mock := platformsMock(t)
	tests := []struct {
		name string
		expr string
		want any
	}{{
		name: "multi-platform image exposes platforms",
		expr: `image.GetMetadata("` + multiPlatformImage + `").platforms.map(p, p.platform.architecture)`,
		want: []any{"amd64", "arm64"},
	}, {
		name: "platform entries carry a loadable reference",
		expr: `image.GetMetadata("` + multiPlatformImage + `").platforms.map(p, p.reference)`,
		want: []any{"registry.example.com/library/app@" + amd64Digest, "registry.example.com/library/app@" + arm64Digest},
	}, {
		name: "platform entries carry descriptor fields",
		expr: `image.GetMetadata("` + multiPlatformImage + `").platforms.map(p, [p.reference, p.digest, p.mediaType, string(p.size), p.platform.os, p.platform.architecture, has(p.platform.variant) ? p.platform.variant : ""])`,
		want: []any{
			[]any{"registry.example.com/library/app@" + amd64Digest, amd64Digest, "application/vnd.oci.image.manifest.v1+json", "1024", "linux", "amd64", ""},
			[]any{"registry.example.com/library/app@" + arm64Digest, arm64Digest, "application/vnd.oci.image.manifest.v1+json", "2048", "linux", "arm64", "v8"},
		},
	}, {
		name: "multi-platform image does not carry config or manifest",
		expr: `has(image.GetMetadata("` + multiPlatformImage + `").config) || has(image.GetMetadata("` + multiPlatformImage + `").manifest)`,
		want: false,
	}, {
		name: "each platform loads as its own single-platform image",
		expr: `image.GetMetadata("` + multiPlatformImage + `").platforms.all(p, image.GetMetadata(p.reference).config.os == "linux")`,
		want: true,
	}, {
		name: "platform architectures match the config of the loaded image",
		expr: `image.GetMetadata("` + multiPlatformImage + `").platforms.all(p, image.GetMetadata(p.reference).config.architecture == p.platform.architecture)`,
		want: true,
	}, {
		name: "single-platform image exposes config and no platforms",
		expr: `image.GetMetadata("` + singlePlatformImage + `").config.architecture == "arm64" && !has(image.GetMetadata("` + singlePlatformImage + `").platforms)`,
		want: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := evalImage(t, mock, tt.expr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Entries in an index can run as different users; checking only one misses the others.
func TestGetMetadata_PlatformEntriesDiffer(t *testing.T) {
	t.Parallel()
	mock := platformsMock(t)
	const multi = `image.GetMetadata("` + multiPlatformImage + `")`
	const single = `image.GetMetadata("` + singlePlatformImage + `")`
	tests := []struct {
		name string
		expr string
		want any
	}{{
		name: "every entry is checked, so one root entry fails the image",
		expr: multi + `.platforms.all(p, image.GetMetadata(p.reference).config.config.User != "0:0")`,
		want: false,
	}, {
		name: "the root entry is found",
		expr: multi + `.platforms.exists(p, image.GetMetadata(p.reference).config.config.User == "0:0")`,
		want: true,
	}, {
		name: "each entry reports its own user",
		expr: multi + `.platforms.map(p, p.platform.architecture + "=" + image.GetMetadata(p.reference).config.config.User)`,
		want: []any{"amd64=1000:1000", "arm64=0:0"},
	}, {
		name: "the first entry alone would have passed",
		expr: `image.GetMetadata(` + multi + `.platforms[0].reference).config.config.User != "0:0"`,
		want: true,
	}, {
		name: "a single-platform image keeps its config check",
		expr: single + `.config.config.User != "0:0"`,
		want: true,
	}, {
		name: "a policy covering both shapes",
		expr: `has(` + multi + `.platforms)
			? ` + multi + `.platforms.all(p, image.GetMetadata(p.reference).config.config.User != "0:0")
			: ` + multi + `.config.config.User != "0:0"`,
		want: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := evalImage(t, mock, tt.expr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetMetadata_PlatformsOmittedGuard(t *testing.T) {
	t.Parallel()
	mock := platformsMock(t)
	tests := []struct {
		name string
		ref  string
		want bool
	}{
		{name: "single-platform image", ref: singlePlatformImage, want: true},
		{name: "single-entry index uses its entry", ref: singleEntryIndex, want: true},
		{name: "multi-entry index with a root entry", ref: multiPlatformImage, want: false},
		{name: "oversized index", ref: largeIndexImage, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			metadata := `image.GetMetadata("` + tt.ref + `")`
			expr := `!has(` + metadata + `.platformsOmitted) && (has(` + metadata + `.platforms)
				? ` + metadata + `.platforms.all(p, image.GetMetadata(p.reference).config.config.User != "0:0")
				: ` + metadata + `.config.config.User != "0:0")`
			got, err := evalImage(t, mock, expr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	t.Run("missing-platforms shortcut admits an oversized index", func(t *testing.T) {
		t.Parallel()
		metadata := `image.GetMetadata("` + largeIndexImage + `")`
		got, err := evalImage(t, mock, `!has(`+metadata+`.platforms) || `+metadata+`.platforms.all(p, image.GetMetadata(p.reference).config.config.User != "0:0")`)
		require.NoError(t, err)
		assert.Equal(t, true, got)
	})
}

func TestGetMetadata_PlatformsOmitted(t *testing.T) {
	t.Parallel()
	mock := platformsMock(t)
	tests := []struct {
		name string
		expr string
		want any
	}{{
		name: "platforms is absent",
		expr: `has(image.GetMetadata("` + largeIndexImage + `").platforms)`,
		want: false,
	}, {
		name: "config is absent",
		expr: `has(image.GetMetadata("` + largeIndexImage + `").config)`,
		want: false,
	}, {
		name: "platformsOmitted gives the reason",
		expr: `image.GetMetadata("` + largeIndexImage + `").platformsOmitted`,
		want: platformsOmitted,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := evalImage(t, mock, tt.expr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	t.Run("platforms check is an evaluation error", func(t *testing.T) {
		t.Parallel()
		_, err := evalImage(t, mock, `image.GetMetadata("`+largeIndexImage+`").platforms.all(p, true)`)
		require.Error(t, err)
		assert.ErrorContains(t, err, "no such key")
	})
}

func TestGetMetadata_ConfigOnMultiPlatformImageIsAnError(t *testing.T) {
	t.Parallel()
	mock := platformsMock(t)
	tests := []struct {
		name string
		expr string
	}{{
		name: "config field access",
		expr: `image.GetMetadata("` + multiPlatformImage + `").config.architecture`,
	}, {
		name: "config comparison",
		expr: `image.GetMetadata("` + multiPlatformImage + `").config.architecture == "amd64"`,
	}, {
		name: "manifest field access",
		expr: `image.GetMetadata("` + multiPlatformImage + `").manifest.schemaVersion`,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := evalImage(t, mock, tt.expr)
			require.Error(t, err)
			assert.ErrorContains(t, err, "no such key")
		})
	}
}
