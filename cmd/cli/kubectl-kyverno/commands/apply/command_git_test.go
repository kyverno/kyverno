package apply

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Git source loads each YAML file separately, so it has its own check that
// an unsupported kind fails the command instead of being skipped.
func TestApplyRejectsAuthorizingPolicyFromGit(t *testing.T) {
	content, err := os.ReadFile("../../../../../test/cli/test-authorizing-policy/unsupported/policy.yaml")
	require.NoError(t, err)
	cloned := false
	config := ApplyCommandConfig{
		PolicyPaths:   []string{"https://github.com/example/policies"},
		ResourcePaths: []string{"../../../../../test/cli/test-authorizing-policy/unsupported/resources.yaml"},
		PolicyReport:  true,
		Cloner: func(_ string, fs billy.Filesystem, branch string, _ http.BasicAuth) (*git.Repository, error) {
			cloned = true
			assert.Equal(t, "main", branch)
			f, err := fs.Create("/authorizing-policy.yaml")
			if err != nil {
				return nil, err
			}
			defer f.Close()
			_, err = f.Write(content)
			return nil, err
		},
	}
	_, _, _, _, err = config.applyCommandHelper(context.TODO(), io.Discard)
	require.True(t, cloned, "the Git source was not used")
	require.Error(t, err)
	assert.ErrorIs(t, err, policy.ErrUnsupportedPolicyKind)
	assert.Contains(t, err.Error(), "policies.kyverno.io/v1alpha1 AuthorizingPolicy")
}
