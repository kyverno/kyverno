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
expect_success "self-signed admission certificate is not guarded" v1.36.0 \
  --set admissionController.tlsKeyAlgorithm=MLDSA65 \
  --set admissionController.createSelfSignedCert=true
expect_success "self-signed cleanup certificate is not guarded" v1.36.0 \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65 \
  --set cleanupController.createSelfSignedCert=true
expect_success "disabled cleanup controller is not guarded" v1.37.0 \
  --set cleanupController.enabled=false \
  --set cleanupController.tlsKeyAlgorithm=MLDSA65

log "all managed ML-DSA chart guard checks passed"
