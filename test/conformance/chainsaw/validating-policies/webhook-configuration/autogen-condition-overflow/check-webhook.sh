#!/usr/bin/env bash
# Regression check for https://github.com/kyverno/kyverno/issues/18880.
# The policy webhook carries the 22 pod rule match conditions plus a rewritten
# copy for each autogen target (deployments and cronjobs), 66 conditions in
# total. The API server rejects a webhook with more than 64 match conditions,
# so the webhook must still be installed with a non-empty count within the
# limit.
set -o errexit
set -o nounset
set -o pipefail

webhook_config="kyverno-resource-validating-webhook-cfg"
policy_path="/vpol/webhook-autogen-condition-overflow"
max_match_conditions=64
poll_attempts=30
poll_interval=2

# Emits one tab separated line per webhook exposing a service: name, service
# path, failure policy, match condition count and resources covered by its rules.
read_webhooks() {
  # shellcheck disable=SC2016 # the go-template must not be expanded by the shell
  kubectl get validatingwebhookconfiguration "${webhook_config}" -o go-template='{{range $webhook := .webhooks}}{{if $webhook.clientConfig.service}}{{$webhook.name}}{{"\t"}}{{$webhook.clientConfig.service.path}}{{"\t"}}{{$webhook.failurePolicy}}{{"\t"}}{{if $webhook.matchConditions}}{{len $webhook.matchConditions}}{{else}}0{{end}}{{"\t"}}{{range $webhook.rules}}{{range .resources}}{{.}}{{" "}}{{end}}{{end}}{{"\n"}}{{end}}{{end}}'
}

collect() {
  local webhooks webhook_name webhook_path failure_policy match_conditions covered
  if ! webhooks="$(read_webhooks)"; then
    echo "failed to read ${webhook_config}" >&2
    return 1
  fi
  summary_lines=()
  violations=""
  covered_resources=""
  serving_webhooks=0
  while IFS=$'\t' read -r webhook_name webhook_path failure_policy match_conditions covered; do
    if [ "${webhook_path}" != "${policy_path}" ]; then
      continue
    fi
    serving_webhooks=$((serving_webhooks + 1))
    summary_lines+=("webhook ${webhook_name}: failurePolicy=${failure_policy} matchConditions=${match_conditions}")
    covered_resources="${covered_resources} ${covered}"
    case "${match_conditions}" in
      ''|*[!0-9]*)
        violations="${violations}${webhook_name}: could not read the match condition count; "
        continue
        ;;
    esac
    if [ "${failure_policy}" != "Fail" ]; then
      violations="${violations}${webhook_name}: failurePolicy must be Fail, got '${failure_policy}'; "
    fi
    if [ "${match_conditions}" -lt 1 ]; then
      violations="${violations}${webhook_name}: no match conditions were generated; "
    fi
    if [ "${match_conditions}" -gt "${max_match_conditions}" ]; then
      violations="${violations}${webhook_name}: ${match_conditions} match conditions exceed the API server limit of ${max_match_conditions}; "
    fi
  done <<< "${webhooks}"
}

# The webhook controller records the policy as ready while building the desired
# configuration, before the configuration update succeeds, so poll until a
# webhook serving the policy path appears.
attempt=1
while true; do
  collect
  if [ "${serving_webhooks}" -gt 0 ]; then
    break
  fi
  if [ "${attempt}" -ge "${poll_attempts}" ]; then
    echo "no webhook in ${webhook_config} serves ${policy_path} after ${poll_attempts} attempts" >&2
    exit 1
  fi
  attempt=$((attempt + 1))
  sleep "${poll_interval}"
done

printf '%s\n' "${summary_lines[@]}"

# Coverage is checked across every webhook serving the policy path, so a fix
# may split the conditions over several webhooks.
for resource in pods deployments cronjobs; do
  case " ${covered_resources} " in
    *" ${resource} "*) ;;
    *) violations="${violations}no webhook rule covers ${resource}; " ;;
  esac
done

if [ -n "${violations}" ]; then
  echo "${violations}" >&2
  exit 1
fi

echo "${serving_webhooks} webhook(s) serve ${policy_path} with 1 to ${max_match_conditions} match conditions"
