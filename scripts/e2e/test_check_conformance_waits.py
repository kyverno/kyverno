#!/usr/bin/env python3
"""Offline unit tests for scripts/e2e/check_conformance_waits.py."""

import importlib.util
import shutil
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location(
    "check_conformance_waits",
    HERE / "check_conformance_waits.py",
)
check_waits = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check_waits)


class ConformanceWaitCheckTest(unittest.TestCase):
    """Test suite for check_conformance_waits."""

    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)

    def _write_test(self, rel_dir: str, content: str) -> Path:
        target = self.root / rel_dir / "chainsaw-test.yaml"
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
        return target

    def test_guarded_denial_passes(self):
        self._write_test(
            "suite/guarded",
            """
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  steps:
  - name: ready
    use:
      template: ../../_step-templates/validating-policy-ready.yaml
  - name: wait
    use:
      template: ../../_step-templates/wait-admission-denied.yaml
  - name: deny
    try:
    - create:
        file: bad.yaml
        expect:
        - check:
            ($error != null): true
""",
        )
        violations, stale = check_waits.validate_conformance_waits(self.root, {})
        self.assertEqual(violations, [])
        self.assertEqual(stale, [])

    def test_unguarded_denial_after_ready_is_flagged_across_all_mutation_ops(self):
        for op in ("create", "apply", "update", "patch", "delete"):
            with self.subTest(op=op):
                rel = f"suite/unguarded-{op}"
                self._write_test(
                    rel,
                    f"""
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  steps:
  - name: ready
    use:
      template: ../../_step-templates/validating-policy-ready.yaml
  - name: deny {op}
    try:
    - {op}:
        file: target.yaml
        expect:
        - check:
            ($error): "denied == null literal in message"
""",
                )
                violations, stale = check_waits.validate_conformance_waits(self.root, {})
                self.assertIn((f"{rel}/chainsaw-test.yaml", f"deny {op}"), violations)
                self.assertEqual(stale, [])

    def test_pre_ready_policy_rejection_and_null_error_forms_pass(self):
        self._write_test(
            "suite/policy-rejected",
            """
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  steps:
  - name: reject invalid policy
    try:
    - apply:
        file: invalid-policy.yaml
        expect:
        - check:
            ($error != null): true
  - name: ready valid policy
    use:
      template: ../../_step-templates/validating-policy-ready.yaml
  - name: allow good pod eq null
    try:
    - create:
        file: good.yaml
        expect:
        - check:
            ($error == null): true
  - name: allow good pod bare null
    try:
    - patch:
        file: good.yaml
        expect:
        - check:
            ($error): null
  - name: allow good pod tilde null
    try:
    - delete:
        file: good.yaml
        expect:
        - check:
            ($error): ~
  - name: allow good pod ne null false
    try:
    - update:
        file: good.yaml
        expect:
        - check:
            ($error != null): false
""",
        )
        violations, stale = check_waits.validate_conformance_waits(self.root, {})
        self.assertEqual(violations, [])
        self.assertEqual(stale, [])

    def test_second_policy_ready_phase_requires_new_wait(self):
        self._write_test(
            "suite/multi-phase",
            """
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  steps:
  - name: ready-1
    use:
      template: ../../_step-templates/validating-policy-ready.yaml
  - name: wait-1
    use:
      template: ../../_step-templates/wait-admission-denied.yaml
  - name: deny-1
    try:
    - create:
        file: bad1.yaml
        expect:
        - check:
            ($error != null): true
  - name: ready-2
    use:
      template: ../../_step-templates/validating-policy-ready.yaml
  - name: deny-2
    try:
    - create:
        file: bad2.yaml
        expect:
        - check:
            ($error != null): true
""",
        )
        violations, _ = check_waits.validate_conformance_waits(self.root, {})
        self.assertEqual(violations, [("suite/multi-phase/chainsaw-test.yaml", "deny-2")])

    def test_modified_allowlisted_test_is_flagged(self):
        test_file = self._write_test(
            "suite/legacy",
            """
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  steps:
  - name: ready
    use:
      template: ../../_step-templates/validating-policy-ready.yaml
  - name: deny
    try:
    - create:
        file: bad.yaml
        expect:
        - check:
            ($error != null): true
""",
        )
        rel = "suite/legacy/chainsaw-test.yaml"
        allowlist = {rel: check_waits.content_digest(test_file)}
        self.assertEqual(check_waits.validate_conformance_waits(self.root, allowlist), ([], []))

        test_file.write_text(test_file.read_text(encoding="utf-8") + "\n# modified\n", encoding="utf-8")
        violations, stale = check_waits.validate_conformance_waits(self.root, allowlist)
        self.assertEqual(violations, [(rel, "deny")])
        self.assertEqual(stale, [])

    def test_stale_allowlist_entry_is_reported(self):
        violations, stale = check_waits.validate_conformance_waits(
            self.root,
            {"suite/already-fixed/chainsaw-test.yaml": "0000000000000000"},
        )
        self.assertEqual(violations, [])
        self.assertEqual(stale, ["suite/already-fixed/chainsaw-test.yaml"])

    def test_repo_conformance_tests_pass_check(self):
        self.assertEqual(check_waits.main(), 0)


if __name__ == "__main__":
    unittest.main(verbosity=2)
