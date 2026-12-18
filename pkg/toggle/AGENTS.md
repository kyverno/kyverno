# AGENTS.md — pkg/toggle

The preferred, canonical mechanism for shared, env-backed feature flags — not the only one in the repo; a separate
container-argument-only convention also exists for flags that don't need env-var/`Toggles`-interface plumbing (see
[docs/dev/feature-flags/README.md](../../docs/dev/feature-flags/README.md)). Two files: `toggle.go` (flag
declarations + parsing) and `context.go` (the `Toggles` interface + context DI seam).

## There are two different kinds of flag — don't mix them up

- **Bool toggles** go through the `Toggles` interface in `context.go`.
- **String-slice flags** (`HTTPBlocklist`, `HTTPAllowlist`) are read directly via `toggle.HTTPBlocklist.Values()` /
  `.Reset()` — they are **not** part of the `Toggles` interface and never go through `FromContext`. If your new flag
  is a list, follow the `StringSliceFlag` pattern in `toggle.go`, not the steps below.

## Adding a new bool toggle — the complete, verified checklist

Using `ProtectManagedResources` as the worked example (a flag that's fully wired end-to-end):

1. `toggle.go`: add the 4 consts (`<Name>FlagName`, `<Name>Description`, unexported `<name>EnvVar`, unexported
   `default<Name>`).
2. `toggle.go`: add the package var — `<Name> = newToggle(default<Name>, <name>EnvVar)`.
3. `context.go`: add the method to the `Toggles` interface — `<Name>() bool`.
4. `context.go`: implement it on `defaultToggles` — `func (defaultToggles) <Name>() bool { return <Name>.Enabled() }`.
5. **Register the CLI flag in every `cmd/*/main.go` binary that needs it.** This step is NOT centralized — each
   binary opts in individually with `flagset.Func(toggle.<Name>FlagName, toggle.<Name>Description, toggle.<Name>.Parse)`.
   `ProtectManagedResources` is registered in `cmd/kyverno/main.go` and `cmd/cleanup-controller/main.go` because
   `pkg/webhooks/server.go` and `pkg/controllers/deleting` consume it. `AllowHTTPInNamespacedPolicies` /
   `HTTPBlocklist` / `HTTPAllowlist` are registered in **four** binaries because CEL HTTP calls happen in all of
   them. This registration step gates **CLI-flag exposure only** — `Enabled()` (`toggle.go`) reads the toggle's
   env var via `os.Getenv(t.envVar)` directly, regardless of whether `flagset.Func` was ever called for it, so an
   unregistered toggle is still settable by env var *if something calls `.Enabled()`/the interface method for it*.
   **Forgetting this step is still the most common way to break a new toggle**, just not for the reason it looks
   like: `AutogenV2` has consts, a var, an interface method, and a `defaultToggles` impl, and its env var genuinely
   works if you set it — but nothing in the codebase calls `.AutogenV2()` on the `Toggles` interface, on any
   binary's CLI *or* in any consuming code path, so the value (from either source) has no effect. Don't use it as a
   "this is how it's done" reference; use `ProtectManagedResources`.
6. Consume it at call sites via `toggle.FromContext(ctx).<Name>()`.

**Exception — the one centralized flag**: `EnableDeferredLoading` is wired once through `cmd/internal`'s shared
`Configuration` interface/`With<Feature>()` option pattern instead of being hand-copied per binary. Only follow this
pattern if the new toggle should apply uniformly to every binary that opts into that shared configuration path —
otherwise use the per-binary registration above.

## The context DI seam is barely used outside tests

<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:526d53621274216c631c8d1035f2d5b0d4b09d0f9fc4a273c5e06f136539fd93 -->

Tests can use `toggle.NewContext(...)` to inject a fake `Toggles`, including the platform fallback tests in
`pkg/cel/libs/imageverify`. Production callers do not inject toggles, so `FromContext(ctx)` uses
`defaultToggles{}`, which reads the package singletons configured by CLI flags or environment variables.

<!-- /coderabbit-ai-generated:v1 -->

## Adding an interface method requires updating the test mock too

`context_test.go` defines a hand-rolled `mockToggles` struct implementing every `Toggles` method — no generated
mock, no testify mock. Add your new method there too or the package won't compile. There's no shared/exported
toggle-mocking fixture for other packages' tests — outside code either sets env vars (`t.Setenv`) or calls
`toggle.<Name>.Parse(...)` on the real singleton directly (bool toggles have no reset helper, unlike
`StringSliceFlag.Reset()`).
