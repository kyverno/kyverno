# AGENTS.md — cmd/cli/kubectl-kyverno/commands/oci/inspect

- Keep the `--output` (`-o`) help, validation, completion, and renderer dispatch tied to `outputFormats`. An omitted value selects human-readable text. Completion filters registered formats by prefix and suppresses filename suggestions without contacting a registry.
- Inspection reads the manifest and config via `pull.FetchDescriptor` and `bundle.ReadMetadata`. It does not download the policy content layer. Use the supplied keychain for registry access and use the local test registry for tests of the read path.
- Write the report to stdout. In text mode, escape control characters in registry-supplied values and send annotation/config mismatch warnings to stderr. In JSON and YAML modes, include those warnings in the structured report.
