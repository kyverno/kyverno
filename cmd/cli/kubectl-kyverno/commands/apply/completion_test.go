package apply

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestOutputFormatCompletion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "empty", args: []string{"--output-format="}, want: "json\nyaml\ntable\n:4\n"},
		{name: "prefix", args: []string{"--output-format=ta"}, want: "table\n:4\n"},
		{name: "separate value", args: []string{"--output-format", "y"}, want: "yaml\n:4\n"},
		{name: "unknown", args: []string{"--output-format=xml"}, want: ":4\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := &cobra.Command{Use: "kyverno"}
			root.AddCommand(Command())
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(append([]string{"__complete", "apply", "policy.yaml"}, tt.args...))

			require.NoError(t, root.Execute())
			require.Equal(t, tt.want, stdout.String())
		})
	}
}
