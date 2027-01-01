package test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadTestGitSourceSchemeCase(t *testing.T) {
	const testFile = `apiVersion: cli.kyverno.io/v1alpha1
kind: Test
metadata:
  name: scheme-case
policies:
- policy.yaml
resources:
- resources.yaml
`
	tests := []struct {
		name       string
		path       string
		gitBranch  string
		wantBranch string
		wantFiles  []string
	}{{
		name:       "lower case scheme with branch in path",
		path:       "https://github.com/kyverno/policies/release-1.0",
		wantBranch: "release-1.0",
		wantFiles:  []string{"/best-practices/kyverno-test.yaml", "/kyverno-test.yaml"},
	}, {
		name:       "upper case scheme with branch in path",
		path:       "HTTPS://github.com/kyverno/policies/release-1.0",
		wantBranch: "release-1.0",
		wantFiles:  []string{"/best-practices/kyverno-test.yaml", "/kyverno-test.yaml"},
	}, {
		name:       "mixed case scheme with directory and branch flag",
		path:       "HtTpS://github.com/kyverno/policies/best-practices/",
		gitBranch:  "main",
		wantBranch: "main",
		wantFiles:  []string{"/best-practices/kyverno-test.yaml"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotURL, gotBranch string
			orig := cloneRepo
			t.Cleanup(func() { cloneRepo = orig })
			cloneRepo = func(url string, fs billy.Filesystem, branch string, _ http.BasicAuth) (*git.Repository, error) {
				gotURL, gotBranch = url, branch
				for _, dir := range []string{"/", "/best-practices/"} {
					if err := util.WriteFile(fs, dir+"kyverno-test.yaml", []byte(testFile), 0o644); err != nil {
						return nil, err
					}
				}
				return nil, nil
			}

			tests, err := loadTest(tt.path, "kyverno-test.yaml", tt.gitBranch)
			require.NoError(t, err)
			assert.Equal(t, "https://github.com/kyverno/policies", gotURL)
			assert.Equal(t, tt.wantBranch, gotBranch)
			var gotFiles []string
			for _, tc := range tests {
				require.NoError(t, tc.Err)
				gotFiles = append(gotFiles, filepath.ToSlash(tc.Path))
			}
			assert.Equal(t, tt.wantFiles, gotFiles)
		})
	}
}

func TestLoadTestGitSourceSchemeCaseCloneError(t *testing.T) {
	var gotURL string
	orig := cloneRepo
	t.Cleanup(func() { cloneRepo = orig })
	cloneRepo = func(url string, _ billy.Filesystem, _ string, _ http.BasicAuth) (*git.Repository, error) {
		gotURL = url
		return nil, errors.New("clone failed")
	}

	tests, err := loadTest("HtTpS://github.com/kyverno/policies/main", "kyverno-test.yaml", "")
	require.ErrorContains(t, err, "failed to clone repository")
	require.ErrorContains(t, err, "clone failed")
	assert.Equal(t, "https://github.com/kyverno/policies", gotURL)
	assert.Empty(t, tests)
}

// A git URL with a host but no path (e.g. "http://github.com") must not panic
// loadTest with a slice-bounds error on gitURL.Path[1:]; it should return an
// "invalid URL path" error instead.
func Test_loadTest_URLWithoutPath(t *testing.T) {
	_, err := loadTest("http://github.com", "kyverno-test.yaml", "")
	if err == nil {
		t.Fatal("expected an error for a URL without a path, got nil")
	}
	if !strings.Contains(err.Error(), "invalid URL path") {
		t.Fatalf("expected an \"invalid URL path\" error, got: %v", err)
	}
}
