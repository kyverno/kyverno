## Description

This test verifies that deleting a NamespacedValidatingPolicy removes only its own result from a background policy report when a cluster-scoped ValidatingPolicy with the same name also reports on the same resource.

## Steps

1. Create the `tenant-a` namespace and, in it, a deployment that has the `env` label set to `staging`.

2. Create a ValidatingPolicy named `same-name-vpol` that checks for the `env` label to be set to `prod` (background only, `Audit`).

3. Create a NamespacedValidatingPolicy with the same name, `same-name-vpol`, in the `tenant-a` namespace. It performs the same check with a different message.

4. It is expected that a policy report is generated for the deployment with two results:
    - FAIL result for the ValidatingPolicy (`policy: same-name-vpol`)
    - FAIL result for the NamespacedValidatingPolicy (`policy: tenant-a/same-name-vpol`)

5. Delete the NamespacedValidatingPolicy.

6. It is expected that the policy report is left with exactly one result, the FAIL result for the ValidatingPolicy, and no result for `tenant-a/same-name-vpol`.
