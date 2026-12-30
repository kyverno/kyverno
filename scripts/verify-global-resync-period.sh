#!/usr/bin/env bash
#
# verify-global-resync-period.sh
#
# Asserts the `--resyncPeriod` flag of the controller Deployments in a
# rendered chart: `global.resyncPeriod` reaches every controller, and a
# per-controller `resyncPeriod` overrides it for that controller only.
#
# Why this exists: each controller's deployment template renders
# `<controller>.resyncPeriod | default .Values.global.resyncPeriod`, so the
# global value reaches a controller only while its own value is unset.
# values.yaml used to default all four to `15m`, which always won and made
# `global.resyncPeriod` a silent no-op (#19514). The default render is the
# same either way, because the global value also defaults to `15m`, so
# neither chart lint nor the generated install manifest can tell a shadowing
# default from a correct one. This renders the chart with other values and
# checks each Deployment by name.
#
# This needs no cluster: `helm template` renders locally.
#
# Usage: scripts/verify-global-resync-period.sh

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHART_DIR="${ROOT_DIR}/charts/kyverno"
RELEASE_NAME="global-resync-period-verify"
# Honor a pinned helm binary passed in by the Makefile (HELM=$(HELM), the
# .tools/helm the rest of the build uses), falling back to whatever "helm"
# resolves to on PATH when run standalone.
HELM="${HELM:-helm}"
# `helm template` has no cluster to ask, so pin the version the way the
# Makefile's other `helm template --kube-version $(KUBE_VERSION)` calls do.
KUBE_VERSION="${KUBE_VERSION:-v1.25.0}"

# Values chosen to differ from each other, so a rendered flag shows which setting it came from.
DEFAULT_PERIOD="15m"    # global.resyncPeriod in values.yaml
GLOBAL_PERIOD="30m"     # a global value set by the user
CONTROLLER_PERIOD="5m"  # a per-controller value set by the user

# The controllers that render --resyncPeriod. `<name>Controller` is their value block in values.yaml
# and `<chart name>-<name>-controller` the name of their Deployment.
CONTROLLERS=(admission background cleanup reports)
CHART_NAME="$(awk '$1 == "name:" { print $2; exit }' "${CHART_DIR}/Chart.yaml")"

log() { echo "[verify-global-resync-period] $*"; }
fail() { echo "[verify-global-resync-period] FAIL: $*" >&2; exit 1; }

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT

# expect_all VALUE [CONTROLLER] records that every controller renders
# `--resyncPeriod=VALUE`, except CONTROLLER when given, which is left to `expect`.
expect_all() {
  local controller
  for controller in "${CONTROLLERS[@]}"; do
    if [[ "${controller}" != "${2:-}" ]]; then
      EXPECTED+=("${controller}-controller --resyncPeriod=${1}")
    fi
  done
}

# expect CONTROLLER PERIOD records one controller's flag. PERIOD is "absent"
# when the controller is disabled and must not be rendered at all.
expect() {
  if [[ "${2}" != "absent" ]]; then
    EXPECTED+=("${1}-controller --resyncPeriod=${2}")
  fi
}

# check LABEL [HELM_ARGS...] renders the chart and requires the render to match
# exactly what the expect calls recorded since the last check: each listed
# Deployment carries its flag once, no other controller Deployment does, and
# no other workload in the render carries the flag either.
check() {
  local label="$1" render="${WORK_DIR}/render.yaml" flags
  shift
  "${HELM}" template "${RELEASE_NAME}" "${CHART_DIR}" \
    --kube-version "${KUBE_VERSION}" \
    "$@" > "${render}"
  printf '%s\n' "${EXPECTED[@]}" | sort > "${WORK_DIR}/expected.txt"

  # Documents are split on the YAML "---" separator. The name is read only inside the
  # top-level metadata block and the flag only as a list item, so neither a label nor a
  # field that merely mentions resyncPeriod is taken for it.
  awk -v prefix="${CHART_NAME}-" -v controllers="${CONTROLLERS[*]}" '
    BEGIN {
      RS = "\n---\n"
      n = split(controllers, c, " ")
      for (i = 1; i <= n; i++) deployments[prefix c[i] "-controller"] = c[i] "-controller"
    }
    {
      if ($0 !~ /(^|\n)kind: Deployment(\n|$)/) next
      name = ""; section = ""; args = ""
      n = split($0, lines, "\n")
      for (i = 1; i <= n; i++) {
        line = lines[i]
        if (line ~ /^metadata:[[:space:]]*$/) { section = "metadata"; continue }
        if (line ~ /^[^[:space:]#]/) section = ""   # left metadata for a new top-level key
        if (section == "metadata" && name == "" && line ~ /^  name: /) { name = line; sub(/^  name: /, "", name) }
        if (line ~ /^[[:space:]]*- --resyncPeriod=/) {
          line = substr(line, index(line, "--resyncPeriod="))
          args = args (args == "" ? "" : ",") line
        }
      }
      if (name in deployments) print deployments[name], (args == "" ? "none" : args)
    }
  ' "${render}" | sort > "${WORK_DIR}/rendered.txt"

  if ! diff -u "${WORK_DIR}/expected.txt" "${WORK_DIR}/rendered.txt" >&2; then
    fail "${label}: the rendered flags differ from the expected ones (expected lines are marked -, rendered ones +). Check the resyncPeriod line in that controller's deployment.yaml, and that values.yaml leaves its resyncPeriod unset so that global.resyncPeriod applies."
  fi
  flags="$(grep -c -- '--resyncPeriod=' "${render}" || true)"
  if [ "${flags}" -ne "${#EXPECTED[@]}" ]; then
    fail "${label}: expected ${#EXPECTED[@]} --resyncPeriod flags in the whole render, found ${flags}: one is rendered outside the controller Deployments or more than once."
  fi
  EXPECTED=()
  log "  OK   ${label}"
}

log "rendering ${CHART_DIR} with --kube-version ${KUBE_VERSION}"

# The default render is what the release manifests are generated from.
expect_all "${DEFAULT_PERIOD}"
check "default values render ${DEFAULT_PERIOD} on every controller"

# The regression from #19514: a controller still rendering the default here has
# a default under its own resyncPeriod that shadows the global value.
expect_all "${GLOBAL_PERIOD}"
check "global.resyncPeriod reaches every controller" --set "global.resyncPeriod=${GLOBAL_PERIOD}"

for controller in "${CONTROLLERS[@]}"; do
  expect_all "${GLOBAL_PERIOD}" "${controller}"
  expect "${controller}" "${CONTROLLER_PERIOD}"
  check "${controller}Controller.resyncPeriod overrides global.resyncPeriod" \
    --set "global.resyncPeriod=${GLOBAL_PERIOD}" \
    --set "${controller}Controller.resyncPeriod=${CONTROLLER_PERIOD}"
done

# A disabled controller renders no Deployment, and so no flag.
expect_all "${GLOBAL_PERIOD}" cleanup
expect cleanup absent
check "a disabled controller renders no flag" \
  --set "global.resyncPeriod=${GLOBAL_PERIOD}" \
  --set cleanupController.enabled=false

log "all checks passed"
