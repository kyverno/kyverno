## Description

This test creates the following global context entries with projections:
1. A `v2beta1` projection with both `jmesPath` and `expression` set.
2. A `v2` projection with neither `jmesPath` nor `expression` set.
3. A `v2alpha1` projection without `expression` (`v2alpha1` no longer has `jmesPath`).
4. A `v2beta1` projection with only `expression` set.

## Expected Behavior

The 1st and 2nd global context entries are rejected by the `x-kubernetes-validations` rule on
`GlobalContextEntryProjection`. The 3rd is rejected because `expression` is required in `v2alpha1`.
The 4th entry gets created.
