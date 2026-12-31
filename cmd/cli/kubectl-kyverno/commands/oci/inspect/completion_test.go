package inspect

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestOutputCompletion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "empty", args: []string{"--output="}, want: "json\nyaml\n:4\n"},
		{name: "prefix", args: []string{"--output=j"}, want: "json\n:4\n"},
		{name: "unknown", args: []string{"--output=xml"}, want: ":4\n"},
		{name: "shorthand empty", args: []string{"-o", ""}, want: "json\nyaml\n:4\n"},
		{name: "shorthand prefix", args: []string{"-o", "y"}, want: "yaml\n:4\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := &cobra.Command{Use: "kyverno"}
			oci := &cobra.Command{Use: "oci"}
			oci.AddCommand(Command(nil))
			root.AddCommand(oci)
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs(append([]string{
				"__complete", "oci", "inspect",
				"--image", "registry.example.com/bundle:v1",
			}, tt.args...))

			require.NoError(t, root.Execute())
			require.Equal(t, tt.want, stdout.String())
		})
	}
}
