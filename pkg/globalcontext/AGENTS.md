# AGENTS.md — pkg/globalcontext

Gotchas for the GlobalContextEntry (GCE) cache/evaluation code, not covered by the general CEL or
controller docs.

- `object` binding differs by entry type and is NOT normalized between them:
  - `externalapi` (apiCall): `object` is the parsed API response body.
  - `k8sresource` (kubernetesResource): `object` is the list of matching objects directly — not
    wrapped in `{"items": [...]}`. Writing an expression that assumes the apiCall shape against a
    kubernetesResource entry (or vice versa) compiles fine and fails only at evaluation time.
- A projection evaluating to CEL null (or an empty optional) caches as a **present key with a nil
  value**. `Get` on both `externalapi.entry` and `k8sresource.entry` must use the comma-ok map
  idiom (`v, ok := m[k]`) to distinguish "cached nil" from "never computed" — a bare `v == nil`
  check collapses the two and misreports a valid nil result as "no data available".
- CEL projections (`expression`) keep their CEL-native numeric type (`int64`, `uint64`, or
  `float64`); the JMESPath twin (`jmesPath`) always produces `float64`. The two are not
  interchangeable in downstream arithmetic even for projections on the same entry.
- `jmesPath` removal schedule: removed from `kyverno.io/v2alpha1` in 1.21 (`expression` is required there);
  deprecated in 1.21 and still evaluated in `v2beta1` and `v2` (removal planned 1.22 for both at once, because
  `v2beta1` is the storage version; a maintainer-approved exception to the api-versioning notice windows).
  `pkg/engine/jmespath` and `go-jmespath` leave in 1.22 too (`kyverno jp` was removed in 1.21). The admission webhook warns on `jmesPath` for
  `v2beta1`/`v2` writes, the controller emits a `DeprecatedFieldPresent` Warning Event per reconcile, and
  `kyverno_globalcontextentry_projection_language{language="jmespath"}` counts the remaining projections.
- Projections re-evaluate on the refresh path, not at read time: `k8sresource` recomputes on every
  informer add/update/delete event (`recomputeProjections`, invoked from the handler goroutine);
  `externalapi` recomputes on its poll tick (`setData`). `Get` only ever returns the last cached
  result.

## JMESPath-to-CEL projection translation

Migrating a projection's `jmesPath` to `expression` is not a mechanical find-replace. The shapes
below are the ones that actually occur in this repo's conformance fixtures
(`test/conformance/chainsaw/*/context/*/gctxentry.yaml`); verify any expression you write against
its downstream consumer, not just against the JMESPath source.

| JMESPath | CEL `expression` | Notes |
|---|---|---|
| `items \| length(@)` | `object.items.size()` for an `apiCall` entry; `object.size()` for a `kubernetesResource` entry | Result type differs: JMESPath always returns `float64`; `.size()` returns `int64`. The right-hand form depends on the entry type, see the `object` note below the table. |
| `items[?metadata.name=='x']` | `object.items.filter(i, i.metadata.name == 'x')` | CEL `filter` is the direct analog of JMESPath's `[?...]`, but **only for fields that always exist.** JMESPath treats a missing field as a non-match and moves on; CEL raises "no such key" on the first item lacking it and fails the whole projection. Guard the predicate (`has(i.metadata.labels) && ...`) whenever the field is optional — `metadata.name` is always present, most labels and annotations are not. |
| `items[?metadata.name=='x'].metadata.labels.app` | `object.items.filter(i, i.metadata.name == 'x').map(i, i.metadata.labels.app)` | Filter projections return a list in both languages, even with exactly one match — don't collapse to a scalar unless the JMESPath source also had `\| [0]`. **Missing keys differ:** where an item lacks `labels.app`, JMESPath skips it silently; CEL raises "no such key" and fails the whole projection. Use `has(i.metadata.labels) && 'app' in i.metadata.labels` in the filter when the field may be absent. |
| `... \| [0]` | `...[0]` | **Not equivalent on an empty list.** JMESPath's `[0]` on an empty result returns `null`; CEL's `[0]` on an empty list throws a runtime error ("index out of bounds: 0") that surfaces as a projection evaluation failure. If the filtered list can legitimately be empty, guard it (e.g. with `.size() > 0 ? ...[0] : <default>`) instead of indexing directly — don't assume the two are interchangeable just because they look the same syntactically. |

The `object` binding and numeric-type notes above apply to every row in this table: an `apiCall`
entry's `object` is the parsed response (so `object.items...`), while a `kubernetesResource`
entry's `object` is already the list (so `object.filter(...)`, no `.items`).

This repo does not maintain a full JMESPath-to-CEL function parity table here; see issue #18341 for
the usage-metric-driven approach to that broader question.

## Cache reads

- Objects returned by a shared informer/lister are not owned by the consumer.
  Do not expose or mutate `unstructured.Unstructured.Object` from the informer.
- `k8sresource.listObjects` must return independent deep-copied snapshots,
  including nested maps and slices, before JMESPath evaluation or policy use.
- Preserve isolation in both directions: changing a returned snapshot cannot
  alter the lister cache, and later cache changes cannot mutate that snapshot.

## External API polling and Stop

- An external API poll may finish concurrently with `Stop` or cancellation of
  its parent context. A standalone `ctx.Err()` check before publishing is
  insufficient, because shutdown can occur immediately after the check.
- `externalapi.entry.publishMu` serializes the final cancellation check
  and cache/event publication with `Stop`. Publication callbacks must not
  call `Stop` or perform blocking Kubernetes status I/O.
- `Stop` cancels the polling context **before** acquiring the publication
  gate, then marks the entry stopped and releases the gate before waiting for
  the polling worker. This enables cancellation of in-flight status calls.
- External API status refreshes run outside `publishMu`, under the separate
  `statusMu` gate, using the cancellable polling context. `Stop` cancels before
  acquiring `statusMu`, then waits for in-flight refreshes to leave that gate.
  Completed shutdown cannot leave an outstanding refresh, and cancellation-
  driven status failures must not be logged.
- A callback already inside the publication gate can finish during concurrent
  shutdown; no subsequent callback may start publishing after `Stop`
  completes.
- Do not retry API requests after context cancellation. Real API failures
  while the entry is active still need their normal error state and event.

When changing either path, retain regression tests for nested cache isolation,
in-flight cancellation, successful/failed polls and concurrent shutdown.
