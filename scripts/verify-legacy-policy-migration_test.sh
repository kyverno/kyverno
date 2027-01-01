#!/usr/bin/env bash
# Offline tests for the webhook normalization in
# scripts/verify-legacy-policy-migration.sh. They run the script's own
# legacy_webhook_rules_from_json and legacy_webhook_attributes functions
# against synthetic webhook configurations, so no cluster is needed.
#
# Usage: scripts/verify-legacy-policy-migration_test.sh (requires jq)
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/verify-legacy-policy-migration.sh"
failures=0

# Load only the two functions under test; sourcing the whole script would run it.
functions="$(mktemp)"
trap 'rm -f "$functions"' EXIT
sed -n '/^legacy_webhook_rules_from_json()/,/^}/p' "$script" > "$functions"
sed -n '/^legacy_webhook_attributes()/,/^}/p' "$script" >> "$functions"
for fn in legacy_webhook_rules_from_json legacy_webhook_attributes; do
  grep -q "^${fn}()" "$functions" || { echo "FAIL: ${fn} not found in ${script}"; exit 1; }
done
# shellcheck source=/dev/null
source "$functions"

# The condition that pkg/cel/policies/mode.go PolicyEvaluationModeMatchCondition returns.
mode_expression="!has(object.spec) || !has(object.spec.evaluation) || !has(object.spec.evaluation.mode) || object.spec.evaluation.mode in ['', 'Kubernetes', 'JSON']"

# condition <name> <expression> prints one match condition as JSON.
condition() {
  jq -nc --arg n "$1" --arg e "$2" '{name: $n, expression: $e}'
}

# attributes <match conditions JSON array, or null to omit the field> prints the
# normalized owning-webhook attributes of a policy validating webhook config.
attributes() {
  jq -nc --argjson mc "$1" '[{
    type: "validating",
    metadata: {name: "kyverno-policy-validating-webhook-cfg"},
    webhooks: [({
      name: "validate-policy.kyverno.svc",
      admissionReviewVersions: ["v1"],
      clientConfig: {caBundle: "Y2E=", service: {name: "kyverno-svc", namespace: "kyverno", path: "/policyvalidate", port: 443}},
      failurePolicy: "Fail",
      sideEffects: "None",
      timeoutSeconds: 10,
      rules: [{apiGroups: ["kyverno.io"], apiVersions: ["v1"], operations: ["CREATE", "UPDATE"], resources: ["clusterpolicies"], scope: "*"}]
    } + (if $mc == null then {} else {matchConditions: $mc} end))]
  }]' | legacy_webhook_rules_from_json | legacy_webhook_attributes
}

# expect_same <description> <conditions> and expect_different <description> <conditions>
# compare against the webhook without matchConditions, the 1.19 baseline.
baseline="$(attributes null)"
expect_same() {
  local actual
  actual="$(attributes "$2")"
  if [ "$actual" == "$baseline" ]; then
    echo "ok: $1"
  else
    echo "FAIL: $1"
    echo "  expected: $baseline"
    echo "  actual:   $actual"
    failures=$((failures + 1))
  fi
}
expect_different() {
  if [ "$(attributes "$2")" != "$baseline" ]; then
    echo "ok: $1"
  else
    echo "FAIL: $1 (normalized the same as the baseline)"
    failures=$((failures + 1))
  fi
}

mode="$(condition kyverno-evaluation-mode "$mode_expression")"
other="$(condition other-condition "true")"

expect_same "the evaluation mode condition is ignored" "[$mode]"
expect_same "an empty matchConditions field is removed" "[]"
expect_different "a condition with another name is detected" \
  "[$(condition other-name "$mode_expression")]"
expect_different "a clause appended to the expression is detected" \
  "[$(condition kyverno-evaluation-mode "$mode_expression || true")]"
expect_different "a changed mode list is detected" \
  "[$(condition kyverno-evaluation-mode "!has(object.spec) || !has(object.spec.evaluation) || !has(object.spec.evaluation.mode) || object.spec.evaluation.mode in ['', 'Kubernetes', 'JSON', 'Envoy']")]"
expect_different "another condition next to the evaluation mode condition is detected" \
  "[$mode, $other]"
if [ "$(attributes "[$mode, $other]")" == "$(attributes "[$other]")" ]; then
  echo "ok: a mixed list keeps the other condition"
else
  echo "FAIL: a mixed list keeps the other condition"
  failures=$((failures + 1))
fi

if [ "$failures" -gt 0 ]; then
  echo "${failures} test(s) failed"
  exit 1
fi
echo "all tests passed"
