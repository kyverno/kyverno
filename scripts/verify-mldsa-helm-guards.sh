#!/usr/bin/env bash
# Verify chart compatibility guards for Kyverno-managed ML-DSA certificates.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHART_DIR="${ROOT_DIR}/charts/kyverno"
HELM="${HELM:-helm}"

log() { echo "[verify-mldsa-helm-guards] $*"; }
fail() { echo "[verify-mldsa-helm-guards] FAIL: $*" >&2; exit 1; }

render() {
  local version="$1"
  shift
  "${HELM}" template verify "${CHART_DIR}" --kube-version "${version}" "$@" >/dev/null
}

expect_failure() {
  local description="$1" version="$2" expected="$3"
  shift 3
  local output
  if output="$(render "${version}" "$@" 2>&1)"; then
    fail "${description}: chart unexpectedly rendered on Kubernetes ${version}"
  fi
  if [[ "${output}" != *"${expected}"* ]]; then
    fail "${description}: expected diagnostic '${expected}', got: ${output}"
  fi
  log "  OK   ${description}"
}

expect_success() {
  local description="$1" version="$2"
  shift 2
  render "${version}" "$@" || fail "${description}: chart failed to render on Kubernetes ${version}"
  log "  OK   ${description}"
}

expect_template_contains() {
  local description="$1" template="$2" expected="$3"
  if ! grep -Fq "$expected" "${CHART_DIR}/templates/${template}"; then
    fail "${description}: expected '${expected}' in ${template}"
  fi
  log "  OK   ${description}"
}

log "checking managed ML-DSA Kubernetes version guards"
expect_template_contains "admission downgrade guard checks the active CA bundle" \
  admission-controller/deployment.yaml 'kyverno.io/tls-ca-bundle-algorithm'
expect_template_contains "cleanup downgrade guard checks the active CA bundle" \
  cleanup-controller/deployment.yaml 'kyverno.io/tls-ca-bundle-algorithm'
expect_failure "admission rejects Kubernetes 1.37" v1.37.0 \
  'admissionController MLDSA65 serving certificates require Kubernetes v1.38+' \
  --set admissionController.tlsKeyAlgorithm=MLDSA65
expect_failure "cleanup rejects Kubernetes 1.37" v1.37.0 \
  'cleanupController MLDSA65 serving certificates require Kubernetes v1.38+' \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65
expect_success "admission accepts Kubernetes 1.38" v1.38.0 \
  --set admissionController.tlsKeyAlgorithm=MLDSA65
expect_success "cleanup accepts Kubernetes 1.38" v1.38.0 \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65

log "checking supported algorithm and certificate-management exceptions"
expect_success "RSA remains supported on Kubernetes 1.37" v1.37.0 \
  --set admissionController.tlsKeyAlgorithm=RSA \
  --set cleanupController.tlsKeyAlgorithm=RSA
expect_success "cert-manager managed admission certificate is not guarded" v1.37.0 \
  --set admissionController.tlsKeyAlgorithm=MLDSA65 \
  --set admissionController.certManager.enabled=true
expect_success "cert-manager managed cleanup certificate is not guarded" v1.37.0 \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65 \
  --set cleanupController.certManager.enabled=true
expect_success "self-signed admission certificate is not guarded" v1.37.0 \
  --set admissionController.tlsKeyAlgorithm=MLDSA65 \
  --set admissionController.createSelfSignedCert=true
expect_success "self-signed cleanup certificate is not guarded" v1.37.0 \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65 \
  --set cleanupController.createSelfSignedCert=true
expect_success "disabled cleanup controller is not guarded" v1.37.0 \
  --set cleanupController.enabled=false \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65

command -v python3 >/dev/null || fail "python3 is required to verify live-lookup Secret-read guards"

TMP_DIR="$(mktemp -d)"
SERVER_PID=""
cleanup() {
  if [[ -n "${SERVER_PID}" ]]; then
    kill "${SERVER_PID}" 2>/dev/null || true
    wait "${SERVER_PID}" 2>/dev/null || true
    SERVER_PID=""
  fi
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

cat <<'PY' > "${TMP_DIR}/fake_apiserver.py"
import json
import os
import re
import signal
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

VERSION = os.environ["FAKE_KUBE_VERSION"]
MODE = os.environ["FAKE_SECRET_MODE"]
PORT_FILE = os.environ["FAKE_PORT_FILE"]
SECRET_LOG = os.environ["FAKE_SECRET_LOG"]

match = re.match(r"^v?(\d+)\.(\d+)", VERSION)
if not match:
    raise SystemExit(f"invalid kube version: {VERSION}")
MAJOR, MINOR = match.group(1), match.group(2)
LOG_LOCK = threading.Lock()


RESOURCES = {
    "v1": [
        ("secrets", "secret", True, "Secret"),
        ("configmaps", "configmap", True, "ConfigMap"),
        ("services", "service", True, "Service"),
        ("serviceaccounts", "serviceaccount", True, "ServiceAccount"),
        ("namespaces", "namespace", False, "Namespace"),
    ],
    "apps/v1": [
        ("deployments", "deployment", True, "Deployment"),
    ],
    "apiextensions.k8s.io/v1": [
        ("customresourcedefinitions", "customresourcedefinition", False, "CustomResourceDefinition"),
    ],
    "rbac.authorization.k8s.io/v1": [
        ("clusterroles", "clusterrole", False, "ClusterRole"),
        ("clusterrolebindings", "clusterrolebinding", False, "ClusterRoleBinding"),
        ("roles", "role", True, "Role"),
        ("rolebindings", "rolebinding", True, "RoleBinding"),
    ],
    "batch/v1": [
        ("jobs", "job", True, "Job"),
    ],
    "policy/v1": [
        ("poddisruptionbudgets", "poddisruptionbudget", True, "PodDisruptionBudget"),
    ],
}


def resource_list(group_version):
    payload = {
        "kind": "APIResourceList",
        "groupVersion": group_version,
        "resources": [
            {
                "name": name,
                "singularName": singular,
                "namespaced": namespaced,
                "kind": kind,
                "verbs": ["get", "list", "watch"],
            }
            for name, singular, namespaced, kind in RESOURCES[group_version]
        ],
    }
    if "/" in group_version:
        payload["apiVersion"] = "v1"
    return payload


class Handler(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        return

    def _send(self, code, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _status(self, code, reason, message):
        self._send(
            code,
            {
                "kind": "Status",
                "apiVersion": "v1",
                "status": "Failure",
                "message": message,
                "reason": reason,
                "code": code,
            },
        )

    def do_GET(self):
        path = urlparse(self.path).path
        if path == "/version":
            self._send(
                200,
                {
                    "major": MAJOR,
                    "minor": MINOR,
                    "gitVersion": VERSION,
                    "platform": "linux/amd64",
                },
            )
            return
        if path == "/api":
            self._send(200, {"kind": "APIVersions", "versions": ["v1"]})
            return
        if path == "/apis":
            groups = []
            for gv in RESOURCES:
                if "/" not in gv:
                    continue
                group, ver = gv.split("/", 1)
                groups.append(
                    {
                        "name": group,
                        "versions": [{"groupVersion": gv, "version": ver}],
                        "preferredVersion": {"groupVersion": gv, "version": ver},
                    }
                )
            self._send(200, {"kind": "APIGroupList", "apiVersion": "v1", "groups": groups})
            return
        if path == "/api/v1":
            self._send(200, resource_list("v1"))
            return
        if path.startswith("/apis/"):
            gv = path[len("/apis/"):]
            if gv in RESOURCES:
                self._send(200, resource_list(gv))
                return
        secret_match = re.match(r"^/api/v1(?:/namespaces/[^/]+)?/secrets(?:/([^/]+))?$", path)
        if secret_match:
            name = secret_match.group(1) or ""
            with LOG_LOCK:
                with open(SECRET_LOG, "a", encoding="utf-8") as handle:
                    handle.write(f"{path}\n")
            if MODE == "deny-all" or (MODE == "deny-cleanup-only" and "cleanup-controller" in name):
                self._status(403, "Forbidden", f'secrets "{name}" is forbidden')
            else:
                self._status(404, "NotFound", f'secrets "{name}" not found')
            return
        self._status(404, "NotFound", f"{path} not found")


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
with open(PORT_FILE + ".tmp", "w", encoding="utf-8") as handle:
    handle.write(str(server.server_address[1]))
os.replace(PORT_FILE + ".tmp", PORT_FILE)
try:
    server.serve_forever(poll_interval=0.05)
except (KeyboardInterrupt, SystemExit):
    pass
finally:
    server.server_close()
PY

CASE_INDEX=0
run_with_fake_apiserver() {
  local version="$1" mode="$2" out_file="$3" err_file="$4" secret_log="$5"
  shift 5
  CASE_INDEX=$((CASE_INDEX + 1))
  local port_file="${TMP_DIR}/port-${CASE_INDEX}"
  local kubeconfig="${TMP_DIR}/kubeconfig-${CASE_INDEX}"
  : > "${secret_log}"

  FAKE_KUBE_VERSION="${version}" FAKE_SECRET_MODE="${mode}" \
    FAKE_PORT_FILE="${port_file}" FAKE_SECRET_LOG="${secret_log}" \
    python3 "${TMP_DIR}/fake_apiserver.py" &
  SERVER_PID=$!

  local port=""
  for _ in $(seq 1 100); do
    if [[ -s "${port_file}" ]]; then
      port="$(cat "${port_file}")"
      break
    fi
    if ! kill -0 "${SERVER_PID}" 2>/dev/null; then
      wait "${SERVER_PID}" || true
      SERVER_PID=""
      fail "fake Kubernetes API server exited before listening"
    fi
    sleep 0.05
  done
  [[ -n "${port}" ]] || fail "timed out waiting for fake Kubernetes API server"

  cat <<EOF > "${kubeconfig}"
apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: http://127.0.0.1:${port}
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user:
    token: test-token
EOF
  chmod 600 "${kubeconfig}"

  local status=0
  "${HELM}" template verify "${CHART_DIR}" \
    --dry-run=server \
    --disable-openapi-validation \
    --namespace kyverno \
    --kubeconfig "${kubeconfig}" \
    --kube-version "${version}" \
    "$@" >"${out_file}" 2>"${err_file}" || status=$?

  kill "${SERVER_PID}" 2>/dev/null || true
  wait "${SERVER_PID}" 2>/dev/null || true
  SERVER_PID=""
  return "${status}"
}

assert_secret_requests() {
  local description="$1" secret_log="$2" pattern="$3" expectation="$4"
  local count=0
  if [[ -z "${pattern}" ]]; then
    count="$(wc -l < "${secret_log}" | tr -d '[:space:]')"
  else
    count="$(grep -Fc "${pattern}" "${secret_log}" || true)"
  fi
  case "${expectation}" in
    zero)
      if [[ "${count}" -ne 0 ]]; then
        fail "${description}: expected 0 Secret requests matching '${pattern}', got ${count}: $(tr '\n' ' ' < "${secret_log}")"
      fi
      ;;
    nonzero)
      if [[ "${count}" -eq 0 ]]; then
        fail "${description}: expected at least 1 Secret request matching '${pattern}', got 0"
      fi
      ;;
    *)
      fail "unknown secret request expectation: ${expectation}"
      ;;
  esac
}

log "checking live-lookup rendering when Secret reads are denied (HTTP 403)"
run_case_success() {
  local description="$1" version="$2" mode="$3" pattern="$4" expectation="$5"
  shift 5
  local out_file="${TMP_DIR}/out" err_file="${TMP_DIR}/err" secret_log="${TMP_DIR}/secrets"
  if ! run_with_fake_apiserver "${version}" "${mode}" "${out_file}" "${err_file}" "${secret_log}" "$@"; then
    fail "${description}: render failed on Kubernetes ${version}: $(cat "${err_file}")"
  fi
  assert_secret_requests "${description}" "${secret_log}" "${pattern}" "${expectation}"
  log "  OK   ${description}"
}

run_case_failure() {
  local description="$1" version="$2" mode="$3" expected="$4" pattern="$5" expectation="$6"
  shift 6
  local out_file="${TMP_DIR}/out" err_file="${TMP_DIR}/err" secret_log="${TMP_DIR}/secrets"
  if run_with_fake_apiserver "${version}" "${mode}" "${out_file}" "${err_file}" "${secret_log}" "$@"; then
    fail "${description}: render unexpectedly succeeded on Kubernetes ${version}"
  fi
  local output
  output="$(cat "${err_file}")"
  if ! grep -Fqi "${expected}" "${err_file}"; then
    fail "${description}: expected diagnostic '${expected}', got: ${output}"
  fi
  assert_secret_requests "${description}" "${secret_log}" "${pattern}" "${expectation}"
  log "  OK   ${description}"
}

run_case_success "Kubernetes 1.38 with RSA does not query Secrets" \
  v1.38.0 deny-all "" zero \
  --set admissionController.tlsKeyAlgorithm=RSA \
  --set cleanupController.tlsKeyAlgorithm=RSA
grep -Fq "name: verify-kyverno-admission-controller" "${TMP_DIR}/out" \
  || fail "Kubernetes 1.38 with RSA did not render the admission-controller Deployment"
grep -Fq "name: verify-kyverno-cleanup-controller" "${TMP_DIR}/out" \
  || fail "Kubernetes 1.38 with RSA did not render the cleanup-controller Deployment"

run_case_success "Kubernetes 1.38 prerelease with RSA does not query Secrets" \
  v1.38.0-alpha.0 deny-all "" zero \
  --set admissionController.tlsKeyAlgorithm=RSA \
  --set cleanupController.tlsKeyAlgorithm=RSA

run_case_success "Kubernetes 1.38 with MLDSA65 does not query Secrets" \
  v1.38.0 deny-all "" zero \
  --set admissionController.tlsKeyAlgorithm=MLDSA65 \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65

run_case_failure "Kubernetes 1.37 requesting MLDSA65 fails before querying Secrets" \
  v1.37.0 deny-all "MLDSA65 serving certificates require Kubernetes v1.38+" "" zero \
  --set admissionController.tlsKeyAlgorithm=MLDSA65 \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65

run_case_failure "Kubernetes 1.37 with RSA queries Secrets and surfaces 403 Forbidden" \
  v1.37.0 deny-all "forbidden" "" nonzero \
  --set admissionController.tlsKeyAlgorithm=RSA \
  --set cleanupController.tlsKeyAlgorithm=RSA

run_case_success "Kubernetes 1.37 with cleanupController disabled skips cleanup Secret lookups" \
  v1.37.0 deny-cleanup-only "cleanup-controller" zero \
  --set admissionController.tlsKeyAlgorithm=RSA \
  --set cleanupController.enabled=false
assert_secret_requests "Kubernetes 1.37 with cleanupController disabled still checks admission Secrets" \
  "${TMP_DIR}/secrets" "kyverno-tls-" nonzero

run_case_failure "Kubernetes 1.37 with cleanupController enabled queries cleanup Secrets" \
  v1.37.0 deny-cleanup-only "forbidden" "cleanup-controller" nonzero \
  --set admissionController.tlsKeyAlgorithm=RSA \
  --set cleanupController.enabled=true \
  --set cleanupController.tlsKeyAlgorithm=RSA

log "all managed ML-DSA chart guard checks passed"
