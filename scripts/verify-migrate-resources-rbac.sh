#!/usr/bin/env bash
# Asserts the post-upgrade migrate-resources hook ClusterRole stays scoped to
# crds.migration.resources: one rule per configured resource, with exactly the
# get/list/update verbs and no resourceNames; and exactly two CRD rules, limited
# by resourceNames. An empty resourceNames list means "all names" in Kubernetes
# RBAC, so with no configured resources the CRD rules must be absent.
# Needs no cluster: it renders the chart with `helm template`. PyYAML comes from
# the chart-testing virtualenv in the check-ct-lint job.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HELM="${HELM:-helm}"
KUBE_VERSION="${KUBE_VERSION:-v1.25.0}"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

render() {
  "${HELM}" template kyverno "${ROOT_DIR}/charts/kyverno" --namespace kyverno \
    --kube-version "${KUBE_VERSION}" \
    --show-only templates/hooks/post-upgrade-migrate-resources.yaml "$@"
}

check() {
  # check <case> <values file or ''>; the expected resources are the rest.
  local name="$1" values="$2"
  shift 2
  local -a args=()
  [[ -n "${values}" ]] && args=(-f "${values}")
  render "${args[@]}" | python3 -c '
import sys, yaml
name, expected = sys.argv[1], sys.argv[2:]
role = next(d for d in yaml.safe_load_all(sys.stdin)
            if d and d.get("kind") == "ClusterRole")
rules = role.get("rules") or []

def fail(msg):
    sys.exit("migrate-resources RBAC (%s): %s" % (name, msg))

crd_rules = [r for r in rules if r.get("apiGroups") == ["apiextensions.k8s.io"]]
other = [r for r in rules if r not in crd_rules]
for r in rules:
    if "*" in r.get("resources", []) or "*" in r.get("apiGroups", []):
        fail("wildcard in rule %r" % (r,))
if len(other) != len(expected):
    fail("expected %d resource rules, got %d" % (len(expected), len(other)))
for r, want in zip(other, expected):
    plural, group = want.split(".", 1)
    if r["apiGroups"] != [group] or r["resources"] != [plural]:
        fail("unexpected rule %r for %s" % (r, want))
    if sorted(r.get("verbs") or []) != ["get", "list", "update"]:
        fail("resource rule %s verbs %r, want ['get', 'list', 'update']"
             % (want, r.get("verbs")))
    if r.get("resourceNames"):
        fail("resource rule %s must not restrict resourceNames, got %r"
             % (want, r["resourceNames"]))
    extra = sorted(set(r) - {"apiGroups", "resources", "verbs"})
    if extra:
        fail("resource rule %s sets unexpected fields %s" % (want, extra))
if not expected:
    if crd_rules:
        fail("CRD rules rendered with no configured resources: %r" % (crd_rules,))
else:
    if len(crd_rules) != 2:
        fail("expected 2 CRD rules, got %d: %r" % (len(crd_rules), crd_rules))
    got = {(tuple(r["resources"]), tuple(r.get("verbs") or [])): r.get("resourceNames")
           for r in crd_rules}
    if len(got) != 2:
        fail("duplicate CRD rules: %r" % (crd_rules,))
    for key, verbs in ((("customresourcedefinitions",), ("get",)),
                       (("customresourcedefinitions/status",), ("update",))):
        if got.get((key, verbs)) != expected:
            fail("%s %s resourceNames %r, want %r"
                 % (key[0], verbs[0], got.get((key, verbs)), expected))
    extra = sorted({f for r in crd_rules
                    for f in set(r) - {"apiGroups", "resources", "verbs", "resourceNames"}})
    if extra:
        fail("CRD rules set unexpected fields %s" % (extra,))
' "${name}" "$@"
}

# Default values: read the configured list back from the chart.
mapfile -t DEFAULTS < <("${HELM}" show values "${ROOT_DIR}/charts/kyverno" | python3 -c '
import sys, yaml
print("\n".join(yaml.safe_load(sys.stdin)["crds"]["migration"]["resources"]))')
check default "" "${DEFAULTS[@]}"

printf 'crds:\n  migration:\n    resources:\n      - widgets.example.com\n' > "${TMP}/override.yaml"
check override "${TMP}/override.yaml" widgets.example.com

printf 'crds:\n  migration:\n    resources: []\n' > "${TMP}/empty.yaml"
check empty "${TMP}/empty.yaml"

printf 'migrate-resources hook RBAC scope verified\n'
