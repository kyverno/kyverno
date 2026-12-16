#!/usr/bin/env python3
"""Offline tests for legacy_webhook_rules_from_json in scripts/verify-legacy-policy-migration.sh (requires bash and jq).

The script runs its scenarios at the top level, so these tests extract the
function's definition and run it in a separate bash process. They check that
the snapshot ignores only the legacy-neutral kyverno-evaluation-mode match
condition, so steps A4 and A5 still catch any other webhook change.
"""

import copy
import json
from pathlib import Path
import subprocess
import unittest


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = (ROOT / "scripts/verify-legacy-policy-migration.sh").read_text()
FUNCTION_START = SCRIPT.index("legacy_webhook_rules_from_json() {")
FUNCTION = SCRIPT[FUNCTION_START : SCRIPT.index("\n}\n", FUNCTION_START) + len("\n}\n")]

EVALUATION_MODE = {
    "name": "kyverno-evaluation-mode",
    "expression": "!has(object.spec) || !has(object.spec.evaluation) || !has(object.spec.evaluation.mode)"
    " || object.spec.evaluation.mode in ['', 'Kubernetes', 'JSON']",
}
OTHER = {"name": "other", "expression": "true"}

BASE = [
    {
        "__whType": "validating",
        "metadata": {"name": "kyverno-policy-validating-webhook-cfg"},
        "webhooks": [
            {
                "name": "validate-policy.kyverno.svc",
                "admissionReviewVersions": ["v1"],
                "clientConfig": {
                    "caBundle": "Y2E=",
                    "service": {"name": "kyverno-svc", "namespace": "kyverno", "path": "/policyvalidate", "port": 443},
                },
                "failurePolicy": "Fail",
                "sideEffects": "None",
                "timeoutSeconds": 10,
                "rules": [
                    {
                        "apiGroups": ["kyverno.io"],
                        "apiVersions": ["v1"],
                        "operations": ["CREATE", "UPDATE"],
                        "resources": ["clusterpolicies"],
                        "scope": "*",
                    }
                ],
            }
        ],
    }
]


def snapshot(configs):
    result = subprocess.run(
        ["bash", "-c", FUNCTION + "legacy_webhook_rules_from_json\n"],
        input=json.dumps(configs),
        capture_output=True,
        text=True,
        check=True,
    )
    return json.loads(result.stdout)


def with_conditions(conditions):
    configs = copy.deepcopy(BASE)
    configs[0]["webhooks"][0]["matchConditions"] = conditions
    return configs


def conditions_of(result):
    return result[0]["webhookObject"].get("matchConditions")


class LegacyWebhookRulesFromJSONTest(unittest.TestCase):
    def setUp(self):
        self.baseline = snapshot(BASE)

    def test_absent_match_conditions_stay_absent(self):
        self.assertEqual(len(self.baseline), 1)
        self.assertNotIn("matchConditions", self.baseline[0]["webhookObject"])

    def test_removes_the_evaluation_mode_condition(self):
        self.assertEqual(snapshot(with_conditions([EVALUATION_MODE])), self.baseline)

    def test_deletes_an_emptied_list(self):
        self.assertIsNone(conditions_of(snapshot(with_conditions([EVALUATION_MODE]))))

    def test_keeps_a_condition_with_another_name(self):
        renamed = dict(EVALUATION_MODE, name="renamed")
        self.assertEqual(conditions_of(snapshot(with_conditions([renamed]))), [renamed])

    def test_keeps_an_evaluation_mode_condition_without_the_leading_disjuncts(self):
        narrowed = dict(EVALUATION_MODE, expression="object.spec.evaluation.mode == 'Kubernetes'")
        self.assertEqual(conditions_of(snapshot(with_conditions([narrowed]))), [narrowed])

    def test_removes_only_the_matching_condition(self):
        self.assertEqual(conditions_of(snapshot(with_conditions([EVALUATION_MODE, OTHER]))), [OTHER])


if __name__ == "__main__":
    unittest.main()
