## Description

This test checks that the cleanup controller honours a `PolicyException` that references a `DeletingPolicy`.

## Expected Behavior

The policy matches two ConfigMaps. `not-exempted` is deleted on schedule, and `exempted`, which the exception covers, is kept.

`exempted` sorts first, so the controller would delete it before `not-exempted` if the exception were ignored.
