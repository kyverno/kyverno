# AGENTS.md — cmd/cli/kubectl-kyverno/commands/fix/test

This package implements the `kubectl-kyverno fix test` CLI command, which fixes `kyverno-test.yaml` files and, with `--save`, writes them back to disk.

## Load Errors and Saving

- **Critical Invariant**: If any document in a test file fails to load, that file must **never** be rewritten, with or without `--force`. Saving it would delete the documents that could not be loaded.
- With `--save`, the command prints a warning and leaves the file byte-for-byte unchanged.
- Other files in the same run are still fixed and saved.

`TestCommand_SaveWithLoadError` and `TestCommand_SaveWithLoadErrorInOtherFile` in `command_test.go` cover this.
