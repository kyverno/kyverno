#!/bin/bash
# Usage: check.sh <phase>; scrapes every admission and cleanup controller pod and asserts the exact series.
set -euo pipefail

phase="$1"

# info <background mode> <kind> <name> <namespace> <validation mode>
info() { printf 'kyverno_policy_info{policy_background_mode="%s",policy_kind="%s",policy_name="%s",policy_namespace="%s",policy_validation_mode="%s"} 1\n' "$@"; }
# ready <kind> <name> <namespace> <value>
ready() { printf 'kyverno_policy_ready{policy_kind="%s",policy_name="%s",policy_namespace="%s"} %s\n' "$@"; }

want() {
  case "$1/$phase" in
    admission-controller/created)
      info true ValidatingPolicy metric-ready "" Audit
      info true ValidatingPolicy metric-not-ready "" Deny
      info false NamespacedValidatingPolicy metric-namespaced default Audit
      ready ValidatingPolicy metric-ready "" 1
      ready ValidatingPolicy metric-not-ready "" 0
      ready NamespacedValidatingPolicy metric-namespaced default 1
      ;;
    admission-controller/deleted)
      info true ValidatingPolicy metric-ready "" Audit
      info false NamespacedValidatingPolicy metric-namespaced default Audit
      ready ValidatingPolicy metric-ready "" 1
      ready NamespacedValidatingPolicy metric-namespaced default 1
      ;;
    # A deleting policy has no readiness, so only the info series exists.
    cleanup-controller/created) info "" DeletingPolicy metric-deleting "" "" ;;
    cleanup-controller/deleted) ;;
    *) echo "unknown phase $phase"; return 1 ;;
  esac
}

check() {
  for component in admission-controller cleanup-controller; do
    pods=$(kubectl get pods -n kyverno -l "app.kubernetes.io/component=${component}" -o jsonpath='{.items[*].metadata.name}') || return 1
    # Two replicas catch a registration that only works on the leader.
    [ "$(wc -w <<<"$pods")" -ge 2 ] || { echo "expected at least 2 ${component} pods, got: $pods"; return 1; }
    expected=$(want "$component" | sort)

    for pod in $pods; do
      out=$(kubectl get --raw "/api/v1/namespaces/kyverno/pods/${pod}:8000/proxy/metrics") || return 1
      # Guard against an empty or partial scrape passing vacuously.
      grep -q '^kyverno_' <<<"$out" || { echo "$pod: no kyverno_ metrics in scrape"; return 1; }
      # Drop the otel_scope_* labels the exporter adds; label names are sorted, so order is stable.
      got=$(grep -E '^kyverno_policy_(info|ready)\{.*policy_name="metric-' <<<"$out" | sed -E 's/otel_scope_[a-z_]+="[^"]*",?//g' | sort || true)
      if [ "$got" != "$expected" ]; then
        echo "$pod: unexpected series"; echo "want:"; echo "$expected"; echo "got:"; echo "$got"; return 1
      fi
    done
  done
}

# Retry for up to 60s: the informers and the policy status need a moment to catch up.
for _ in $(seq 1 30); do
  if check; then exit 0; fi
  sleep 2
done
echo "metrics did not converge for phase ${phase}"
exit 1
