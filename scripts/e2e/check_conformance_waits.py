#!/usr/bin/env python3
"""Verify conformance tests wait for webhook denial before asserting a denial.

A policy reports ready before the admission controller or API server webhook
necessarily starts enforcing it. Conformance tests that expect a denial after a
`*-policy-ready.yaml` step must wait with `wait-admission-denied.yaml` first so
the test does not flake (#19381).
"""

from __future__ import annotations

import sys
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[2]
CHAINSAW_ROOT = REPO_ROOT / "test" / "conformance" / "chainsaw"

# Existing conformance tests that predate this check (#19381). Remove entries
# as tests are updated with `wait-admission-denied.yaml` or until policy
# readiness waits for admission enforcement.
LEGACY_ALLOWLIST: frozenset[str] = frozenset({
    "cel/http/chainsaw-test.yaml",
    "generate-validating-admission-policy/validatingpolicy/with-finegrained-exception/chainsaw-test.yaml",
    "image-validating-policies/autogen/autogen-deployments-cronjobs/chainsaw-test.yaml",
    "image-validating-policies/autogen/autogen-deployments-statefulsets/chainsaw-test.yaml",
    "image-validating-policies/context/configmap/chainsaw-test.yaml",
    "image-validating-policies/context/globalreference/chainsaw-test.yaml",
    "image-validating-policies/context/imagedata/image-data/chainsaw-test.yaml",
    "image-validating-policies/context/imagedata/image-data-arch/chainsaw-test.yaml",
    "image-validating-policies/context/imagedata/imagereference/chainsaw-test.yaml",
    "image-validating-policies/context/resource/chainsaw-test.yaml",
    "image-validating-policies/exceptions/autogen/chainsaw-test.yaml",
    "image-validating-policies/exceptions/regular/chainsaw-test.yaml",
    "image-validating-policies/exceptions/wrong-exception/chainsaw-test.yaml",
    "image-validating-policies/match-conditions/chainsaw-test.yaml",
    "image-validating-policies/security/forged-verification-annotation/chainsaw-test.yaml",
    "image-validating-policies/standard/notary-basic/chainsaw-test.yaml",
    "image-validating-policies/standard/notary-configmap-cert/chainsaw-test.yaml",
    "image-validating-policies/validation-actions/deny/chainsaw-test.yaml",
    "image-validating-policies/validation-actions/none/chainsaw-test.yaml",
    "image-validating-policies/validation-rules/reject/chainsaw-test.yaml",
    "namespaced-image-validating-policies/credential-scope/chainsaw-test.yaml",
    "namespaced-image-validating-policies/validation-actions/deny/chainsaw-test.yaml",
    "namespaced-image-validating-policies/validation-rules/reject/chainsaw-test.yaml",
    "namespaced-validating-policies/image-verification/secret-scope/chainsaw-test.yaml",
    "namespaced-validating-policies/match-conditions/failure-policy/default/chainsaw-test.yaml",
    "policy-exceptions-disabled/image-validating-policies/chainsaw-test.yaml",
    "policy-exceptions-disabled/validating-policies/chainsaw-test.yaml",
    "validating-policies/autogen/autogen-deployments-statefulsets/chainsaw-test.yaml",
    "validating-policies/context/api-call/http-get/chainsaw-test.yaml",
    "validating-policies/context/api-call/http-post/chainsaw-test.yaml",
    "validating-policies/context/configmap/chainsaw-test.yaml",
    "validating-policies/context/globalreference/chainsaw-test.yaml",
    "validating-policies/context/image-data-arch/chainsaw-test.yaml",
    "validating-policies/context/image-data-platforms/chainsaw-test.yaml",
    "validating-policies/context/imagereference/chainsaw-test.yaml",
    "validating-policies/context/resource/get/chainsaw-test.yaml",
    "validating-policies/context/userinfo/chainsaw-test.yaml",
    "validating-policies/exceptions/allow-specific-values/chainsaw-test.yaml",
    "validating-policies/exceptions/autogen/chainsaw-test.yaml",
    "validating-policies/exceptions/exclude-deployments/chainsaw-test.yaml",
    "validating-policies/exceptions/exclude-images/chainsaw-test.yaml",
    "validating-policies/exceptions/exclude-images-autogen/chainsaw-test.yaml",
    "validating-policies/exceptions/exclude-images-multiple-cel/chainsaw-test.yaml",
    "validating-policies/exceptions/namespaces-field/chainsaw-test.yaml",
    "validating-policies/exceptions/regular/chainsaw-test.yaml",
    "validating-policies/exceptions/wrong-exception/chainsaw-test.yaml",
    "validating-policies/image-verification/notary/chainsaw-test.yaml",
    "validating-policies/match-conditions/cel-libs/chainsaw-test.yaml",
    "validating-policies/match-conditions/failure-policy/default/chainsaw-test.yaml",
    "validating-policies/match-conditions/failure-policy/fail/chainsaw-test.yaml",
    "validating-policies/validation-actions/none/chainsaw-test.yaml",
    "validating-policies/validation-rules/failure-policy/fail/chainsaw-test.yaml",
    "validating-policies/validation-rules/failure-policy/ignore-violation/chainsaw-test.yaml",
    "validating-policies/validation-rules/reject/chainsaw-test.yaml",
    "validating-policies/validation-rules/with-match-conditions/chainsaw-test.yaml",
})

_MUTATION_OPS = ("create", "apply", "update")


def _expect_contains_denial(expect_list: object) -> bool:
    """Return True when an expect list asserts a non-null admission error."""
    if not isinstance(expect_list, list):
        return False
    for entry in expect_list:
        text = str(entry)
        if "$error" in text and "== null" not in text:
            return True
    return False


def _step_expects_denial(step: dict) -> bool:
    """Return True when any try operation in a step expects an admission error."""
    for item in step.get("try") or []:
        if not isinstance(item, dict):
            continue
        for op in _MUTATION_OPS:
            block = item.get(op)
            if isinstance(block, dict) and _expect_contains_denial(block.get("expect")):
                return True
    return False


def find_unguarded_denials(root: Path = CHAINSAW_ROOT) -> dict[str, str]:
    """Return mapping of relative test path -> first unguarded denial step name."""
    unguarded: dict[str, str] = {}
    for test_file in sorted(root.rglob("chainsaw-test.yaml")):
        doc = yaml.safe_load(test_file.read_text(encoding="utf-8")) or {}
        awaiting_wait = False
        for step in (doc.get("spec") or {}).get("steps") or []:
            if not isinstance(step, dict):
                continue
            template = ((step.get("use") or {}).get("template") or "").rsplit("/", 1)[-1]
            if template.endswith("policy-ready.yaml"):
                awaiting_wait = True
            elif template == "wait-admission-denied.yaml":
                awaiting_wait = False
            elif awaiting_wait and _step_expects_denial(step):
                rel = test_file.relative_to(root).as_posix()
                unguarded[rel] = step.get("name") or "<unnamed>"
                break
    return unguarded


def validate_conformance_waits(
    root: Path = CHAINSAW_ROOT,
    allowlist: frozenset[str] = LEGACY_ALLOWLIST,
) -> tuple[list[tuple[str, str]], list[str]]:
    """Return (new_violations, stale_allowlist_entries) for conformance tests."""
    unguarded = find_unguarded_denials(root)
    violations = sorted((path, step) for path, step in unguarded.items() if path not in allowlist)
    stale = sorted(path for path in allowlist if path not in unguarded)
    return violations, stale


def main() -> int:
    """Run the conformance wait check and report any unguarded or stale entries."""
    violations, stale = validate_conformance_waits()
    if violations:
        print(
            "Conformance tests expecting a denial after a *-policy-ready step "
            "must run _step-templates/wait-admission-denied.yaml first:",
            file=sys.stderr,
        )
        for path, step in violations:
            print(f"  - {path} (step: {step})", file=sys.stderr)
    if stale:
        print(
            "Remove resolved or deleted tests from LEGACY_ALLOWLIST in "
            "scripts/e2e/check_conformance_waits.py:",
            file=sys.stderr,
        )
        for path in stale:
            print(f"  - {path}", file=sys.stderr)
    return 1 if (violations or stale) else 0


if __name__ == "__main__":
    raise SystemExit(main())
