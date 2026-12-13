// Package deprecations centralizes deprecation notices for the legacy
// kyverno.io policy types, which are deprecated in favor of the
// policies.kyverno.io policy types and scheduled for removal.
package deprecations

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var fieldIndexPattern = regexp.MustCompile(`\[\d+\]`)

// MigrationGuideURL points to the guide describing how to migrate legacy
// kyverno.io policies to the policies.kyverno.io policy types.
const MigrationGuideURL = "https://kyverno.io/docs/guides/migration-to-cel/"

// replacements maps a legacy kyverno.io kind to its policies.kyverno.io replacement(s).
var replacements = map[string]string{
	"ClusterPolicy":        "ValidatingPolicy, MutatingPolicy, GeneratingPolicy or ImageValidatingPolicy",
	"Policy":               "NamespacedValidatingPolicy and the other namespaced policy types",
	"ClusterCleanupPolicy": "DeletingPolicy",
	"CleanupPolicy":        "NamespacedDeletingPolicy",
	"PolicyException":      "PolicyException",
}

type DeprecationWarning struct {
	Group   string
	Version string
	Kind    string
	Field   string
	// Replacement is the policies.kyverno.io equivalent(s) for the kind, on its
	// own (for example "DeletingPolicy"), without the surrounding removal notice
	// or migration URL. Callers that want a compact "kind -> target" rendering
	// use this instead of parsing it back out of Message. Empty for field-level
	// warnings.
	Replacement string
	Message     string
}

// Warning returns a deprecation warning for the given legacy kyverno.io kind,
// or an empty string if the kind is not a legacy policy type.
func Warning(kind string) string {
	warning, ok := BuildKindWarning("kyverno.io", "", kind)
	if !ok {
		return ""
	}
	return warning.Message
}

func BuildKindWarning(group, version, kind string) (DeprecationWarning, bool) {
	if group != "kyverno.io" {
		return DeprecationWarning{}, false
	}
	replacement, ok := replacements[kind]
	if !ok {
		return DeprecationWarning{}, false
	}
	apiVersion := group
	if version != "" {
		apiVersion = fmt.Sprintf("%s/%s", group, version)
	}
	return DeprecationWarning{
		Group:       group,
		Version:     version,
		Kind:        kind,
		Replacement: replacement,
		Message: fmt.Sprintf(
			"%s %s is deprecated and will be removed in a future release; migrate to %s (policies.kyverno.io), see %s",
			apiVersion, kind, replacement, MigrationGuideURL,
		),
	}, true
}

// IsLegacyPolicyKind reports whether kind (in the given group) is one of the legacy
// kyverno.io policy kinds subject to the 1.20 write-time block on legacy policy writes, which
// covers creates and every top-level update, including unchanged-spec and metadata-only ones,
// with only the narrow finalizer-removal and transitional status-subresource exceptions. It is an
// allow-list, not an exclusion list: GlobalContextEntry, UpdateRequest, every policies.kyverno.io
// kind, and every native Kubernetes kind are excluded by construction because they are simply
// never in the replacements table, not because of any special-case check.
func IsLegacyPolicyKind(group, kind string) bool {
	if group != "kyverno.io" {
		return false
	}
	_, ok := replacements[kind]
	return ok
}

// legacyPolicyBlockError marks an error returned by BuildKindError, so callers that otherwise treat
// load/parse failures as soft/skippable (e.g. the CLI silently skipping a non-Kyverno YAML file) can
// tell this one apart and surface it as a hard failure instead.
type legacyPolicyBlockError struct{ error }

func (e legacyPolicyBlockError) Unwrap() error { return e.error }

// IsLegacyPolicyBlockError reports whether err is (or wraps) the hard error returned by BuildKindError,
// as opposed to an unrelated YAML/parsing error.
func IsLegacyPolicyBlockError(err error) bool {
	var e legacyPolicyBlockError
	return errors.As(err, &e)
}

// BuildKindError returns a hard error rejecting a create or spec-changing update of a legacy
// kyverno.io policy kind, or false if the kind is not a legacy policy type. It reuses the same
// replacements table and migration URL as BuildKindWarning so the two messages stay consistent.
func BuildKindError(group, version, kind string) (error, bool) {
	if group != "kyverno.io" {
		return nil, false
	}
	replacement, ok := replacements[kind]
	if !ok {
		return nil, false
	}
	apiVersion := group
	if version != "" {
		apiVersion = fmt.Sprintf("%s/%s", group, version)
	}
	return legacyPolicyBlockError{fmt.Errorf(
		"%s %s: Kyverno v1.20 removed execution of legacy kyverno.io policy types and no longer accepts create or update requests for them; the API remains available for read, list, export, and delete. Migrate to %s (policies.kyverno.io), see %s",
		apiVersion, kind, replacement, MigrationGuideURL,
	)}, true
}

func NormalizeFieldPath(field string) string {
	return fieldIndexPattern.ReplaceAllString(field, "[]")
}

// GlobalContextEntry projection language constants. A projection sets exactly one of
// jmesPath or expression (enforced by GlobalContextEntryProjection.Validate()); these are
// the two values every admission warning, CLI warning, and usage metric around that choice
// should use, so the three sites classify a projection the same way instead of drifting.
const (
	ProjectionLanguageJMESPath = "jmespath"
	ProjectionLanguageCEL      = "cel"
)

// ProjectionLanguage reports which language a GlobalContextEntry projection uses, given its
// jmesPath and expression fields.
func ProjectionLanguage(jmesPath, expression string) string {
	if jmesPath != "" {
		return ProjectionLanguageJMESPath
	}
	return ProjectionLanguageCEL
}

// BuildProjectionWarning returns a field-level deprecation warning naming the given
// GlobalContextEntry projection field paths (for example "spec.projections[0].jmesPath")
// that still use jmesPath, pointing at the replacement expression (CEL) field.
func BuildProjectionWarning(paths []string) DeprecationWarning {
	fields := strings.Join(paths, ", ")
	return DeprecationWarning{
		Field: fields,
		Message: fmt.Sprintf(
			"%s is deprecated and will be removed in 1.21; migrate to the projection's expression (CEL) field instead",
			fields,
		),
	}
}

// BuildJMESPathFunctionWarning returns a field-level deprecation warning when a
// JMESPath expression uses a deprecated function (such as sha1 or md5).
func BuildJMESPathFunctionWarning(field, fn, replacement string) DeprecationWarning {
	return DeprecationWarning{
		Field:       field,
		Replacement: replacement,
		Message: fmt.Sprintf(
			"%s uses deprecated JMESPath function %s(), which will be removed in a future release; use %s() instead",
			field, fn, replacement,
		),
	}
}
