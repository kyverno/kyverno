package inspect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/command"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/commands/oci/internal/bundle"
	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/commands/oci/pull"
	"github.com/kyverno/kyverno/pkg/version"
)

type options struct {
	imageRef      string
	output        string
	kyvernoTarget string
}

var outputFormats = command.OutputFormats[func(io.Writer, Report) error]{
	{Name: "json", Render: writeJSON},
	{Name: "yaml", Render: writeYAML},
}

func invalidOutputFormat(format string) error {
	return fmt.Errorf("invalid output format: %s (supported formats: %s)", format, strings.Join(outputFormats.Names(""), ", "))
}

func (o options) validate() error {
	if o.imageRef == "" {
		return errors.New("image is required")
	}
	if _, ok := outputFormats.Lookup(o.output); o.output != "" && !ok {
		return invalidOutputFormat(o.output)
	}
	if o.kyvernoTarget != "" {
		if _, ok := bundle.NormalizeKyvernoVersion(o.kyvernoTarget); !ok {
			return fmt.Errorf("--kyverno-version %q is not a release version", o.kyvernoTarget)
		}
	}
	return nil
}

// execute fetches imageRef's manifest and config (D2's read path: pull.FetchDescriptor, the
// shared index guard, bundle.ReadMetadata — never the content layer) and renders a Report. out
// carries the result (text, or -o json|yaml); errOut carries text mode's annotation/config
// mismatch warnings, which structured mode instead carries in Report.Warnings with nothing
// written to errOut, so a script reading stdout alone never sees stray diagnostic lines.
func (o options) execute(ctx context.Context, out, errOut io.Writer, keychain authn.Keychain) error {
	render, ok := outputFormats.Lookup(o.output)
	if o.output != "" && !ok {
		return invalidOutputFormat(o.output)
	}

	desc, ref, err := pull.FetchDescriptor(ctx, o.imageRef, keychain)
	if err != nil {
		return err
	}
	img, err := desc.Image()
	if err != nil {
		return fmt.Errorf("loading image from manifest: %v", err)
	}

	md, err := bundle.ReadMetadata(img)
	if err != nil {
		return err
	}

	target := o.kyvernoTarget
	if target == "" {
		target = version.Version()
	}

	report, warnings := buildReport(ref, desc, md, target)

	if ok {
		return render(out, report)
	}
	for _, w := range warnings {
		if _, err := fmt.Fprintf(errOut, "Warning: %s\n", w); err != nil {
			return err
		}
	}
	return writeText(out, report, md.Config)
}
