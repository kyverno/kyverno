#!/usr/bin/env python3
"""Verify conformance tests wait for webhook denial before asserting a denial.

A policy reports ready before the admission controller or API server webhook
necessarily starts enforcing it. Conformance tests that expect a denial after a
`*-policy-ready.yaml` step must wait with `wait-admission-denied.yaml` first so
the test does not flake (#19381).
"""

from __future__ import annotations

import hashlib
import re
import sys
from collections.abc import Mapping
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[2]
CHAINSAW_ROOT = REPO_ROOT / "test" / "conformance" / "chainsaw"

# Unchanged legacy conformance tests that predate this check (#19381).
# Keyed by relative path -> 16-char SHA-256 content prefix so any edit to a
# listed test invalidates its exemption until `wait-admission-denied.yaml` is
# added and the entry is removed.
LEGACY_ALLOWLIST: dict[str, str] = {
    "cel/http/chainsaw-test.yaml": "2afb71805e98244f",
    "generate-validating-admission-policy/validatingpolicy/with-finegrained-exception/chainsaw-test.yaml": "9085b7e091892ab5",
    "image-validating-policies/autogen/autogen-deployments-cronjobs/chainsaw-test.yaml": "c6973d8c4c4dfd68",
    "image-validating-policies/autogen/autogen-deployments-statefulsets/chainsaw-test.yaml": "bca959845d4fd888",
    "image-validating-policies/context/configmap/chainsaw-test.yaml": "6c8ea92ade3d1a83",
    "image-validating-policies/context/globalreference/chainsaw-test.yaml": "d21923f2fc630d41",
    "image-validating-policies/context/imagedata/image-data/chainsaw-test.yaml": "ad9113d5d348234d",
    "image-validating-policies/context/imagedata/image-data-arch/chainsaw-test.yaml": "a6d60367efaed19c",
    "image-validating-policies/context/imagedata/imagereference/chainsaw-test.yaml": "d9e63da44bec02ff",
    "image-validating-policies/context/resource/chainsaw-test.yaml": "2ef9e4c17c36adfc",
    "image-validating-policies/exceptions/autogen/chainsaw-test.yaml": "0e69624aebe8dc29",
    "image-validating-policies/exceptions/regular/chainsaw-test.yaml": "68b428d618e27888",
    "image-validating-policies/exceptions/wrong-exception/chainsaw-test.yaml": "572f6e0e25f5a12c",
    "image-validating-policies/match-conditions/chainsaw-test.yaml": "0f2bf559eb3bf451",
    "image-validating-policies/security/forged-verification-annotation/chainsaw-test.yaml": "729e6788fd0df3a7",
    "image-validating-policies/standard/notary-basic/chainsaw-test.yaml": "80575236c5cbd245",
    "image-validating-policies/standard/notary-configmap-cert/chainsaw-test.yaml": "baecd3f81db2f829",
    "image-validating-policies/validation-actions/deny/chainsaw-test.yaml": "10943041b5cfe775",
    "image-validating-policies/validation-actions/none/chainsaw-test.yaml": "10943041b5cfe775",
    "image-validating-policies/validation-rules/reject/chainsaw-test.yaml": "0bc513a6b043d069",
    "namespaced-image-validating-policies/credential-scope/chainsaw-test.yaml": "3ee5285f2d64fdc6",
    "namespaced-image-validating-policies/validation-actions/deny/chainsaw-test.yaml": "bef2293e4d8abe6a",
    "namespaced-image-validating-policies/validation-rules/reject/chainsaw-test.yaml": "3d62bd4347119618",
    "namespaced-validating-policies/image-verification/secret-scope/chainsaw-test.yaml": "2f5cb0184f419c53",
    "namespaced-validating-policies/match-conditions/failure-policy/default/chainsaw-test.yaml": "f2b6284937e07ac5",
    "policy-exceptions-disabled/image-validating-policies/chainsaw-test.yaml": "aec93c599f20598a",
    "policy-exceptions-disabled/validating-policies/chainsaw-test.yaml": "22f11f2e242eec87",
    "validating-policies/autogen/autogen-deployments-statefulsets/chainsaw-test.yaml": "90ac3cb58d125a6b",
    "validating-policies/context/api-call/http-get/chainsaw-test.yaml": "93e9ba61d8b8c46c",
    "validating-policies/context/api-call/http-post/chainsaw-test.yaml": "8489575b8efdca8a",
    "validating-policies/context/configmap/chainsaw-test.yaml": "8548ac1fbbcb8a2b",
    "validating-policies/context/globalreference/chainsaw-test.yaml": "e6d866de9130ca6a",
    "validating-policies/context/image-data-arch/chainsaw-test.yaml": "bbc4e8552d116677",
    "validating-policies/context/image-data-platforms/chainsaw-test.yaml": "134d8c45f13e234b",
    "validating-policies/context/imagereference/chainsaw-test.yaml": "456e62d4e71d98a2",
    "validating-policies/context/resource/get/chainsaw-test.yaml": "458d8b371d525cec",
    "validating-policies/context/userinfo/chainsaw-test.yaml": "dc71526665120881",
    "validating-policies/exceptions/allow-specific-values/chainsaw-test.yaml": "c4733c05c20be698",
    "validating-policies/exceptions/autogen/chainsaw-test.yaml": "b123c20c7a4d3c4e",
    "validating-policies/exceptions/exclude-deployments/chainsaw-test.yaml": "6d6166bf79dc3452",
    "validating-policies/exceptions/exclude-images/chainsaw-test.yaml": "6c9e429f5516855f",
    "validating-policies/exceptions/exclude-images-autogen/chainsaw-test.yaml": "b670cfe6c64a8d8c",
    "validating-policies/exceptions/exclude-images-multiple-cel/chainsaw-test.yaml": "3732614673c48a64",
    "validating-policies/exceptions/namespaces-field/chainsaw-test.yaml": "bba19f4581913d39",
    "validating-policies/exceptions/regular/chainsaw-test.yaml": "0db72a0b02e4f4ac",
    "validating-policies/exceptions/wrong-exception/chainsaw-test.yaml": "161b9f0565b9f214",
    "validating-policies/image-verification/notary/chainsaw-test.yaml": "8036819ede38cf37",
    "validating-policies/match-conditions/cel-libs/chainsaw-test.yaml": "2c50fe36963319f8",
    "validating-policies/match-conditions/failure-policy/default/chainsaw-test.yaml": "363b56c9deb16bfd",
    "validating-policies/match-conditions/failure-policy/fail/chainsaw-test.yaml": "d3c28db47f212793",
    "validating-policies/validation-actions/none/chainsaw-test.yaml": "5816219c52577611",
    "validating-policies/validation-rules/failure-policy/fail/chainsaw-test.yaml": "ac765f81881f3fba",
    "validating-policies/validation-rules/failure-policy/ignore-violation/chainsaw-test.yaml": "130a4c9abdf0d7d9",
    "validating-policies/validation-rules/reject/chainsaw-test.yaml": "dd647aa5394d93fc",
    "validating-policies/validation-rules/with-match-conditions/chainsaw-test.yaml": "30e6523242129dc6",
}

_MUTATION_OPS = ("create", "apply", "update", "patch", "delete")
_ERROR_EXPR_RE = re.compile(r"^\(\s*\$error\s*\)$")
_ERROR_EQ_NULL_RE = re.compile(r"^\(\s*\$error\s*==\s*null\s*\)$")
_ERROR_NE_NULL_RE = re.compile(r"^\(\s*\$error\s*!=\s*null\s*\)$")
_ERROR_VAR_RE = re.compile(r"\$error\b")


def content_digest(path: Path) -> str:
    """Return the 16-character SHA-256 hex digest of a file."""
    return hashlib.sha256(path.read_bytes()).hexdigest()[:16]


def _check_mapping_expects_denial(check: dict) -> bool:
    """Return True when a Chainsaw expect check mapping asserts an error."""
    for raw_expr, expected in check.items():
        expr = str(raw_expr).strip()
        if not _ERROR_VAR_RE.search(expr):
            continue
        if _ERROR_EXPR_RE.match(expr) and expected is None:
            continue
        if _ERROR_EQ_NULL_RE.match(expr) and expected is True:
            continue
        if _ERROR_NE_NULL_RE.match(expr) and expected is False:
            continue
        return True
    return False


def _expect_contains_denial(expect_list: object) -> bool:
    """Return True when an expect list asserts a non-null admission error."""
    if not isinstance(expect_list, list):
        return False
    for entry in expect_list:
        if not isinstance(entry, dict):
            continue
        check = entry.get("check")
        if isinstance(check, dict) and _check_mapping_expects_denial(check):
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


def find_unguarded_denials(root: Path = CHAINSAW_ROOT) -> dict[str, tuple[str, str]]:
    """Return mapping of relative test path -> (first_unguarded_step, content_digest)."""
    unguarded: dict[str, tuple[str, str]] = {}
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
                unguarded[rel] = (step.get("name") or "<unnamed>", content_digest(test_file))
                break
    return unguarded


def validate_conformance_waits(
    root: Path = CHAINSAW_ROOT,
    allowlist: Mapping[str, str] = LEGACY_ALLOWLIST,
) -> tuple[list[tuple[str, str]], list[str]]:
    """Return (violations, stale_allowlist_entries) for conformance tests."""
    unguarded = find_unguarded_denials(root)
    violations: list[tuple[str, str]] = []
    for path, (step, digest) in sorted(unguarded.items()):
        expected_digest = allowlist.get(path)
        if expected_digest is None or expected_digest != digest:
            violations.append((path, step))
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
