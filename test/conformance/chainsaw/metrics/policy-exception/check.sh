#!/bin/bash
# Usage: check.sh <phase>; scrapes every admission controller pod and asserts the exact series.
set -euo pipefail

phase="$1"

check() {
  pods=$(kubectl get pods -n kyverno -l app.kubernetes.io/component=admission-controller -o jsonpath='{.items[*].metadata.name}') || return 1
  [ -n "$pods" ] || { echo "no admission controller pods"; return 1; }
  # Two replicas catch a registration that only works on the leader.
  [ "$(wc -w <<<"$pods")" -ge 2 ] || { echo "expected at least 2 admission controller pods, got: $pods"; return 1; }

  info='kyverno_policy_exception_info'
  exp='kyverno_policy_exception_expires_at'
  series() { printf '%s{exception_name="%s",exception_namespace="%s",policy_kind="%s",policy_name="%s"} 1' "$info" "$1" "$2" "$3" "$4"; }

  for pod in $pods; do
    out=$(kubectl get --raw "/api/v1/namespaces/kyverno/pods/${pod}:8000/proxy/metrics") || return 1
    # Guard against an empty or partial scrape passing vacuously.
    grep -q '^kyverno_' <<<"$out" || { echo "$pod: no kyverno_ metrics in scrape"; return 1; }

    # Drop otel_scope_* labels the exporter may add; label names are sorted, so order is stable.
    strip() { sed -E 's/,?otel_scope_[a-z_]+="[^"]*"//g'; }
    got_info=$(grep "^${info}{" <<<"$out" | strip | sort || true)
    got_exp=$(grep "^${exp}{" <<<"$out" | strip | sort || true)

    case "$phase" in
      created)
        want_info=$(printf '%s\n%s\n%s\n' \
          "$(series metric-no-expiry default ValidatingPolicy metric-policy-a)" \
          "$(series metric-with-expiry default MutatingPolicy metric-policy-b)" \
          "$(series metric-with-expiry default ValidatingPolicy metric-policy-a)" | sort)
        want_exp='kyverno_policy_exception_expires_at{exception_name="metric-with-expiry",exception_namespace="default"} 4.0709088e+09'
        ;;
      patched)
        want_info=$(printf '%s\n%s\n' \
          "$(series metric-no-expiry default ValidatingPolicy metric-policy-a)" \
          "$(series metric-with-expiry default ValidatingPolicy metric-policy-c)" | sort)
        want_exp='kyverno_policy_exception_expires_at{exception_name="metric-with-expiry",exception_namespace="default"} 4.0709088e+09'
        ;;
      deleted)
        want_info=''
        want_exp=''
        ;;
      *) echo "unknown phase $phase"; return 1 ;;
    esac

    if [ "$got_info" != "$want_info" ]; then
      echo "$pod: unexpected ${info} series"; echo "want:"; echo "$want_info"; echo "got:"; echo "$got_info"; return 1
    fi
    if [ "$got_exp" != "$want_exp" ]; then
      echo "$pod: unexpected ${exp} series"; echo "want:"; echo "$want_exp"; echo "got:"; echo "$got_exp"; return 1
    fi
  done
}

# Retry for up to 60s: the informer needs a moment to observe each change.
for _ in $(seq 1 30); do
  if check; then exit 0; fi
  sleep 2
done
echo "metrics did not converge for phase ${phase}"
check || true
exit 1
