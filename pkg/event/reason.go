package event

// Reason types of Event Reasons
type Reason string

const (
	PolicyViolation Reason = "PolicyViolation"
	PolicyApplied   Reason = "PolicyApplied"
	PolicyError     Reason = "PolicyError"
	PolicySkipped   Reason = "PolicySkipped"
	// LegacyPolicyPresent is reported once at startup when legacy (non-policies.kyverno.io)
	// policy custom resources are still present in the cluster.
	LegacyPolicyPresent Reason = "LegacyPolicyPresent"
	// OrphanedWebhookConfigPresent is reported once at startup when webhook configuration
	// objects from an old Kyverno install, no longer created or used by this version, are
	// still present in the cluster.
	OrphanedWebhookConfigPresent Reason = "OrphanedWebhookConfigPresent"
	// DeprecatedFieldPresent is reported on every reconcile of a GlobalContextEntry that still
	// uses a deprecated field (jmesPath).
	DeprecatedFieldPresent Reason = "DeprecatedFieldPresent"
	// GlobalContextEntryInvalid is reported when the controller refuses to serve a GlobalContextEntry
	// it cannot run, once per entry generation.
	GlobalContextEntryInvalid Reason = "GlobalContextEntryInvalid"
)
