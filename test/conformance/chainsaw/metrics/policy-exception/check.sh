#!/bin/bash
# Usage: check.sh <phase>; scrapes every admission controller pod and asserts the exact series.
set -euo pipefail

phase="$1"
pods=$(kubectl get pods -n kyverno -l app.kubernetes.io/component=admission-controller -o jsonpath='{.items[*].metadata.name}')
[ -n "$pods" ] || { echo "no admission controller pods"; exit 1; }

info='kyverno_policy_exception_info'
exp='kyverno_policy_exception_expires_at'
series() { printf '%s{exception_name="%s",exception_namespace="%s",policy_kind="%s",policy_name="%s"} 1' "$info" "$1" "$2" "$3" "$4"; }

for pod in $pods; do
  out=$(kubectl get --raw "/api/v1/namespaces/kyverno/pods/${pod}:8000/proxy/metrics")
  # Guard against an empty or partial scrape passing vacuously.
  echo "$out" | grep -q '^kyverno_' || { echo "$pod: no kyverno_ metrics in scrape"; exit 1; }

  # Drop otel_scope_* labels the exporter may add; label names are sorted, so order is stable.
  strip() { sed -E 's/,?otel_scope_[a-z_]+="[^"]*"//g'; }
  got_info=$(echo "$out" | grep "^${info}{" | strip | sort || true)
  got_exp=$(echo "$out" | grep "^${exp}{" | strip | sort || true)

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
    *) echo "unknown phase $phase"; exit 1 ;;
  esac

  if [ "$got_info" != "$want_info" ]; then
    echo "$pod: unexpected ${info} series"; echo "want:"; echo "$want_info"; echo "got:"; echo "$got_info"; exit 1
  fi
  if [ "$got_exp" != "$want_exp" ]; then
    echo "$pod: unexpected ${exp} series"; echo "want:"; echo "$want_exp"; echo "got:"; echo "$got_exp"; exit 1
  fi
done
