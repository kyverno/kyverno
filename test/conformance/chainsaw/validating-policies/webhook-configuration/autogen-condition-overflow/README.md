## Description

Regression coverage for [kyverno/kyverno#18880](https://github.com/kyverno/kyverno/issues/18880).

A ValidatingPolicy with 22 match conditions on a pod rule and autogen enabled
for deployments and cronjobs produces one rewritten copy of every condition per
target (pods, deployments, cronjobs): 22 x 3 = 66 webhook match conditions. The
API server rejects a single webhook with more than 64 match conditions, so the
generated webhook must be installed with a non-empty condition list that stays
within the limit.

## Expected Behavior

- `status.autogen.configs` contains `defaults` (deployments) and `cronjobs`,
  each with the 22 rewritten match conditions and the matching resource rule.
- The generated webhook for `/vpol/webhook-autogen-condition-overflow` exists,
  and every webhook serving that path has between 1 and 64 match conditions,
  `failurePolicy: Fail` and rules covering pods, deployments and cronjobs.
- No ValidatingAdmissionPolicy is generated because pod controller autogen is
  enabled, even though the policy asks for one.
- Pods, deployments (replicas 0) and cronjobs (suspend true) carrying
  `overflow-01` to `overflow-22` are denied by the webhook.
- The same resources without `overflow-22` are allowed.

## Limits

`check-webhook.sh` needs `bash` and `kubectl`. It does not assume a specific
fix: conditions may be merged or spread over several webhooks, as long as the
webhook is installed and each match condition list stays within the API server
limit.

The fixture has not been run against a cluster; only static checks were run.
