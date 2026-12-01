## Description

This test applies a `v2beta1` and a `v2` global context entry whose projection still uses `jmesPath`.

## Expected Behavior

Both writes succeed. The admission webhook returns a deprecation warning that names the planned removal release, 1.24.
