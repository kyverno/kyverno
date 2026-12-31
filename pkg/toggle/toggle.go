package toggle

import (
	"os"
	"strconv"
	"strings"
)

var defaultPolicyHTTPBlocklist = []string{
	"169.254.169.254/32",       // AWS/GCP/Azure metadata service
	"169.254.169.253/32",       // GCP metadata service alternate
	"fd00:ec2::254/128",        // AWS IMDS IPv6 endpoint
	"metadata.google.internal", // GCP metadata service hostname
	"127.0.0.0/8",              // IPv4 loopback
	"::1/128",                  // IPv6 loopback
}

const (
	// protect managed resource
	ProtectManagedResourcesFlagName    = "protectManagedResources"
	ProtectManagedResourcesDescription = "Set the flag to 'true', to enable managed resources protection."
	protectManagedResourcesEnvVar      = "FLAG_PROTECT_MANAGED_RESOURCES"
	defaultProtectManagedResources     = false
	// protect generation labels
	ProtectGenerationLabelsFlagName    = "protectGenerationLabels"
	ProtectGenerationLabelsDescription = "Set the flag to 'false', to disable generation label protection webhook."
	protectGenerationLabelsEnvVar      = "FLAG_PROTECT_GENERATION_LABELS"
	defaultProtectGenerationLabels     = true
	// force failure policy ignore
	ForceFailurePolicyIgnoreFlagName    = "forceFailurePolicyIgnore"
	ForceFailurePolicyIgnoreDescription = "Set the flag to 'true', to force set Failure Policy to 'ignore'."
	forceFailurePolicyIgnoreEnvVar      = "FLAG_FORCE_FAILURE_POLICY_IGNORE"
	defaultForceFailurePolicyIgnore     = false
	// enable deferred context loading
	EnableDeferredLoadingFlagName    = "enableDeferredLoading"
	EnableDeferredLoadingDescription = "enable deferred loading of context variables"
	enableDeferredLoadingEnvVar      = "FLAG_ENABLE_DEFERRED_LOADING"
	defaultEnableDeferredLoading     = true
	// generate validating admission policies
	GenerateValidatingAdmissionPolicyFlagName    = "generateValidatingAdmissionPolicy"
	GenerateValidatingAdmissionPolicyDescription = "Set the flag to 'false', to disable the generation of ValidatingAdmissionPolicies."
	generateValidatingAdmissionPolicyEnvVar      = "FLAG_GENERATE_VALIDATING_ADMISSION_POLICY"
	defaultGenerateValidatingAdmissionPolicy     = true
	// generate mutating admission policies
	GenerateMutatingAdmissionPolicyFlagName    = "generateMutatingAdmissionPolicy"
	GenerateMutatingAdmissionPolicyDescription = "Set the flag to 'true', to generate mutating admission policies."
	generateMutatingAdmissionPolicyEnvVar      = "FLAG_GENERATE_MUTATING_ADMISSION_POLICY"
	defaultGenerateMutatingAdmissionPolicy     = false
	// dump mutate patches
	DumpMutatePatchesFlagName    = "dumpPatches"
	DumpMutatePatchesDescription = "Set the flag to 'true', to dump mutate patches."
	dumpMutatePatchesEnvVar      = "FLAG_DUMP_PATCHES"
	defaultDumpMutatePatches     = false
	// enable http calls in namespaced policies (CVE-2026-4789)
	AllowHTTPInNamespacedPoliciesFlagName    = "allowHTTPInNamespacedPolicies"
	AllowHTTPInNamespacedPoliciesDescription = "Set to 'true' to enable CEL http.Get/Post in namespaced policies. Disabled by default due to SSRF risk (CVE-2026-4789); enable only when combined with restrictive network policies."
	allowHTTPInNamespacedPoliciesEnvVar      = "FLAG_ENABLE_HTTP_IN_NAMESPACED_POLICIES"
	defaultAllowHTTPInNamespacedPolicies     = false
	// enable namespaced policies
	EnableNamespacedPoliciesFlagName    = "enableNamespacedPolicies"
	EnableNamespacedPoliciesDescription = "Set the flag to 'false' to disable namespaced policies (NamespacedValidatingPolicy, NamespacedMutatingPolicy, NamespacedGeneratingPolicy, NamespacedImageValidatingPolicy and NamespacedDeletingPolicy). Namespaced policies are authored by namespace tenants; a future release disables them by default."
	enableNamespacedPoliciesEnvVar      = "FLAG_ENABLE_NAMESPACED_POLICIES"
	defaultEnableNamespacedPolicies     = true
	// http blocklist / allowlist flag names
	HTTPBlocklistFlagName    = "httpBlocklist"
	HTTPBlocklistDescription = "Comma-separated list of CIDR ranges or hostnames blocked from CEL http.Get/Post and apiCall.service calls. Overrides the built-in defaults when set. Example: '169.254.169.254,metadata.google.internal'."
	httpBlocklistEnvVar      = "FLAG_HTTP_BLOCKLIST"
	HTTPAllowlistFlagName    = "httpAllowlist"
	HTTPAllowlistDescription = "Comma-separated list of URL prefixes (scheme+host[+path]) permitted in CEL http.Get/Post and apiCall.service calls. When set, only matching URLs are allowed. Example: 'https://api.example.com,https://webhook.corp/v1/'."
	httpAllowlistEnvVar      = "FLAG_HTTP_ALLOWLIST"
	// verify the platform images of a multi-arch image index
	EnableMultiArchImageVerificationFlagName    = "enableMultiArchImageVerification"
	EnableMultiArchImageVerificationDescription = "Set the flag to 'true' to turn on the automatic fallback to the platform images of a multi-arch image index. When enabled, Kyverno verifies the platform images only for an attestor that fails on the index digest, and every platform image must verify. Calls with an arch argument verify the matching platform images whether or not the flag is set."
	enableMultiArchImageVerificationEnvVar      = "FLAG_ENABLE_MULTI_ARCH_IMAGE_VERIFICATION"
	defaultEnableMultiArchImageVerification     = false
)

var (
	ProtectManagedResources           = newToggle(defaultProtectManagedResources, protectManagedResourcesEnvVar)
	ProtectGenerationLabels           = newToggle(defaultProtectGenerationLabels, protectGenerationLabelsEnvVar)
	ForceFailurePolicyIgnore          = newToggle(defaultForceFailurePolicyIgnore, forceFailurePolicyIgnoreEnvVar)
	EnableDeferredLoading             = newToggle(defaultEnableDeferredLoading, enableDeferredLoadingEnvVar)
	GenerateValidatingAdmissionPolicy = newToggle(defaultGenerateValidatingAdmissionPolicy, generateValidatingAdmissionPolicyEnvVar)
	GenerateMutatingAdmissionPolicy   = newToggle(defaultGenerateMutatingAdmissionPolicy, generateMutatingAdmissionPolicyEnvVar)
	DumpMutatePatches                 = newToggle(defaultDumpMutatePatches, dumpMutatePatchesEnvVar)
	AllowHTTPInNamespacedPolicies     = newToggle(defaultAllowHTTPInNamespacedPolicies, allowHTTPInNamespacedPoliciesEnvVar)
	EnableNamespacedPolicies          = newToggle(defaultEnableNamespacedPolicies, enableNamespacedPoliciesEnvVar)
	HTTPBlocklist                     = newStringSliceFlag(append([]string{}, defaultPolicyHTTPBlocklist...), httpBlocklistEnvVar)
	HTTPAllowlist                     = newStringSliceFlag(nil, httpAllowlistEnvVar)
	EnableMultiArchImageVerification  = newToggle(defaultEnableMultiArchImageVerification, enableMultiArchImageVerificationEnvVar)
)

type ToggleFlag interface {
	Parse(string) error
}

type Toggle interface {
	ToggleFlag
	Enabled() bool
}

type toggle struct {
	value        *bool
	defaultValue bool
	envVar       string
}

func newToggle(defaultValue bool, envVar string) Toggle {
	return &toggle{
		defaultValue: defaultValue,
		envVar:       envVar,
	}
}

func (t *toggle) Parse(in string) error {
	if value, err := getBool(in); err != nil {
		return err
	} else {
		t.value = value
		return nil
	}
}

func (t *toggle) Enabled() bool {
	if t.value != nil {
		return *t.value
	}
	if value, err := getBool(os.Getenv(t.envVar)); err == nil && value != nil {
		return *value
	}
	return t.defaultValue
}

func getBool(in string) (*bool, error) {
	if in == "" {
		return nil, nil
	}
	value, err := strconv.ParseBool(in)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// StringSliceFlag is a flag that holds a comma-separated list of string values.
// It follows the same precedence as Toggle: CLI flag > environment variable > default.
type StringSliceFlag struct {
	value        []string
	hasValue     bool
	defaultValue []string
	envVar       string
}

func newStringSliceFlag(defaultValue []string, envVar string) *StringSliceFlag {
	return &StringSliceFlag{
		defaultValue: defaultValue,
		envVar:       envVar,
	}
}

// Parse is used as the callback for flagset.Func(...). The input is a comma-separated list of values.
func (f *StringSliceFlag) Parse(in string) error {
	f.value = splitAndTrim(in)
	f.hasValue = true
	return nil
}

// Reset clears any parsed flag value, returning the flag to its unset state so that
// env var and default precedence apply again. Intended for use in tests.
func (f *StringSliceFlag) Reset() {
	f.value = nil
	f.hasValue = false
}

// Values returns the current slice value following CLI > env var > default precedence.
// The returned slice is always a defensive copy so callers cannot mutate internal state.
func (f *StringSliceFlag) Values() []string {
	if f.hasValue {
		return cloneStringSlice(f.value)
	}
	if env, ok := os.LookupEnv(f.envVar); ok {
		return splitAndTrim(env)
	}
	return cloneStringSlice(f.defaultValue)
}

func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func splitAndTrim(in string) []string {
	parts := strings.Split(in, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
