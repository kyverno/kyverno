## Description

Regression for [kyverno/kyverno#18880](https://github.com/kyverno/kyverno/issues/18880): 22 Pod
conditions with deployments and cronjobs autogen make 22 x 3 = 66 webhook match
conditions, over the API server limit of 64, so the controller folds them (a
conjunction, matching unchanged).

- The target webhook keeps `failurePolicy: Fail`, at most 64 conditions, the last
  condition key in at least three expressions (one per target group) and rules for
  pods, deployments and cronjobs; folded names, count and order are not asserted.
  This proves rules and last-key coverage, not that every prefilter survives.
- A Pod and a Deployment with all 22 labels are denied (the Pod exercises folded
  CEL); the allowed Deployment is functional coverage, not prefilter proof.
- VAP skip coverage is omitted: Docker baseline confirmed the 66 > 64 failure with
  the default flag.
