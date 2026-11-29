## Description

Regression coverage for [kyverno/kyverno#18880](https://github.com/kyverno/kyverno/issues/18880).

A ValidatingPolicy with 22 match conditions on a pod rule and autogen enabled
for deployments and cronjobs produces 22 conditions for the Pod rule itself
plus one rewritten copy for each autogen target (deployments and cronjobs):
22 x 3 = 66 webhook match conditions. The API server rejects a single webhook
with more than 64 match conditions, so the generated webhook must be installed
with a non-empty condition list that stays within the limit.

## Expected Behavior

- `status.autogen.configs` contains `defaults` (deployments) and `cronjobs`,
  each with the 22 rewritten match conditions and the matching resource rule.
- The generated webhook for `/vpol/webhook-autogen-condition-overflow` exists,
  and every webhook serving that path has between 1 and 64 match conditions and
  `failurePolicy: Fail`. Together, the webhooks serving that path have rules
  covering pods, deployments and cronjobs.
- No ValidatingAdmissionPolicy is generated because pod controller autogen is
  enabled, even though the policy asks for one.
- Pods, deployments (replicas 0) and cronjobs (suspend true) carrying
  `overflow-01` to `overflow-22` are denied by the webhook.
- The same resources without `overflow-22` are allowed.

## Limits

`check-webhook.sh` needs `bash` and `kubectl`. The webhook controller reports a
policy as ready before the webhook configuration update succeeds, so the script
polls for up to 60s for a webhook serving the policy path to appear. It does not
assume a specific fix: conditions may be merged or spread over several webhooks,
as long as the webhook is installed and each match condition list stays within
the API server limit. Resource coverage is checked across all webhooks serving
the policy path.

Verified on a disposable kind cluster running Kubernetes 1.34.3 with
ValidatingAdmissionPolicy generation disabled, so the policy is enforced through
the webhook configuration only. Webhooks in that configuration that define no
match conditions are counted as zero.
