#!/usr/bin/env bash
#
# Asserts the OpenReports/reports-server chart guards and the reports-controller
# CRD sanity-check flag by rendering the chart with `helm template`.
#
# Usage: scripts/verify-openreports-chart-guards.sh

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHART_DIR="${ROOT_DIR}/charts/kyverno"
HELM="${HELM:-helm}"
KUBE_VERSION="${KUBE_VERSION:-v1.25.0}"
FLAG="--reportsCRDsSanityChecks=false"

MSG_DISABLED="OpenReports CRD installation (openreports.installCrds) cannot be enabled when the feature (openreports.enabled) is disabled"
MSG_REPORTS_SERVER="OpenReports CRD installation (openreports.installCrds) cannot be enabled together with reports-server (reportsServer.enabled)"

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT

log() { echo "[verify-openreports-chart-guards] $*"; }
fail() { echo "[verify-openreports-chart-guards] FAIL: $*" >&2; exit 1; }

render() {
  "${HELM}" template guards-verify "${CHART_DIR}" --kube-version "${KUBE_VERSION}" "$@"
}

# assert_fails NAME MESSAGE SET_ARGS...
assert_fails() {
  local name="$1" msg="$2" out status=0
  shift 2
  out="$(render "$@" 2>&1)" || status=$?
  [[ "${status}" -ne 0 ]] || fail "${name}: expected render to fail, but it succeeded"
  [[ "${out}" == *"${msg}"* ]] || fail "${name}: failed with an unexpected error:
${out}"
  log "${name}: OK (failed with expected message)"
}

# assert_succeeds NAME SET_ARGS...
assert_succeeds() {
  local name="$1"
  shift
  render "$@" > "${WORK_DIR}/out.yaml" 2> "${WORK_DIR}/err" || fail "${name}: expected render to succeed:
$(cat "${WORK_DIR}/err")"
  log "${name}: OK (rendered)"
}

# assert_flag NAME present|absent SET_ARGS...
assert_flag() {
  local name="$1" want="$2" count
  shift 2
  render "$@" > "${WORK_DIR}/out.yaml" 2> "${WORK_DIR}/err" || fail "${name}: render failed:
$(cat "${WORK_DIR}/err")"
  count="$(grep -cF -- "- ${FLAG}" "${WORK_DIR}/out.yaml" || true)"
  if [[ "${want}" == present && "${count}" -ne 1 ]]; then
    fail "${name}: expected ${FLAG} exactly once, found ${count}"
  fi
  if [[ "${want}" == absent && "${count}" -ne 0 ]]; then
    fail "${name}: expected ${FLAG} to be omitted, found ${count}"
  fi
  log "${name}: OK (${FLAG} ${want})"
}

for rc in true false; do
  assert_fails "reportsController.enabled=${rc}, openreports disabled + installCrds" "${MSG_DISABLED}" \
    --set reportsController.enabled="${rc}" --set openreports.enabled=false --set openreports.installCrds=true
  assert_fails "reportsController.enabled=${rc}, reportsServer + installCrds" "${MSG_REPORTS_SERVER}" \
    --set reportsController.enabled="${rc}" --set reportsServer.enabled=true --set openreports.installCrds=true
done

assert_succeeds "reportsController.enabled=false, valid" \
  --set reportsController.enabled=false --set openreports.enabled=true --set openreports.installCrds=false

assert_flag "reportsServer.enabled=true" present \
  --set reportsServer.enabled=true --set openreports.installCrds=false \
  --set crds.reportsServer.enabled=false --set reportsController.sanityChecks=true
assert_flag "reportsServer.enabled=false (control)" absent \
  --set reportsServer.enabled=false --set crds.reportsServer.enabled=false \
  --set reportsController.sanityChecks=true

log "OpenReports chart guards verified"
