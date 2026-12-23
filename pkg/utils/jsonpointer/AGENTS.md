# AGENTS.md — pkg/utils/jsonpointer

`Pointer` is a parsed JSON pointer held as a `[]string` of reference tokens (`Parse`/`ParsePath`
build one, `String` renders it back with `~0`/`~1` escaping). `SkipN` and `SkipPast` never mutate
the receiver's elements: their results are normally sub-slices (`p[n:]`), so they share the backing
array with the receiver, except `SkipN` at the `n > len(p)-1` boundary, which returns a fresh empty
slice. Other helpers such as `Append` and `AppendPath` use `append(p, ...)`, which can write into
the receiver's spare backing-array capacity; do not assume they leave the backing array untouched.

## `SkipN` / `SkipPast` contracts

These two slicing helpers are the easy place to break edge-case semantics, so their behavior is
pinned by `pointer_test.go`:

- **`SkipN(n)` strips the first `n` tokens.**
  - `n < 0` is clamped to 0: the full pointer is returned and the call never panics. (Before #19145
    a negative `n` panicked with `runtime error: slice bounds out of range`.)
  - `n == 0` returns the full pointer.
  - `n > len(p)-1` returns an empty pointer (`[]string{}`); this also covers `n == 0` on an empty
    pointer.
- **`SkipPast(s)` strips every token up to and including the first occurrence of `s`.**
  - If `s` is the last token, the result is empty.
  - If `s` is not present — including the empty string when no token is empty — `slices.Index`
    returns -1, so `p[0:]` is returned: **the full pointer, i.e. a no-op.** This is intentional,
    documented behavior, not an error. Do not change it to return an empty pointer or to panic
    without updating the doc comment in `pointer.go` and the tests together.

## Testing

`pointer_test.go` is table-driven, in the same style as `TestPointer_Append`. `TestSkipN` covers
n = 0, 1, 2, 3, 4 and negative values; `TestSkipPast` covers first/middle/last/missing/empty
string. Any change to the semantics above must update the doc comments in `pointer.go` and these
tests in the same commit. Run `go test ./pkg/utils/jsonpointer/...`.
