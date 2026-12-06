## Description

A policy that uses `object` as a value cannot be moved to the pod template by the autogen rewrite, so its controller rules evaluate the extracted pod template instead.

## Expected Behavior

The policy only selects the namespace of this test, as other suites share the cluster. The compliant Deployment is admitted. The Deployment and the CronJob using `hostNetwork` are rejected.
