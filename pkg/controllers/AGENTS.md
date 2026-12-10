# AGENTS.md — pkg/controllers

Reconciler layer wiring the engine/webhooks/background packages into controller-runtime-style loops. See
[docs/dev/controllers/README.md](../../docs/dev/controllers/README.md) for the original controller list (has two
confirmed-stale rows, noted below).

## Shared pattern every controller follows

Most controllers implement the one-method `Controller` interface (`Run(context.Context, int)`), built via
`internal.NewController(name, ctrl, workers)` in the `cmd/*/main.go` that owns it. Internally: a named
`workqueue.TypedRateLimitingInterface`, informer→queue wiring through `pkg/utils/controller` helpers
(imported as `controllerutils`), and a single shared `controllerutils.Run(ctx, logger, ControllerName, period,
queue, workers, maxRetries, reconcileFunc, routines...)` call — identical across nearly every *queue-backed*
controller in this package. This is not a universal pattern, though — several subdirectories opt out:
`pkg/controllers/generic/logging` doesn't use a workqueue or implement `Controller.Run` at all — it's a
fire-and-forget event logger wired directly to informer callbacks. #17710 PR 4 deleted its last caller
(`cmd/cleanup-controller/main.go`'s CleanupPolicy/ClusterCleanupPolicy change logging); nothing in the tree
constructs it any more, so treat it as dead code pending removal, not a live pattern to copy.
`pkg/controllers/metrics/updaterequest` and `pkg/controllers/metrics/policyexception` are the same shape: a callback-only constructor
subscribed to an OTel scrape callback and backed by an informer lister, with no `Controller.Run`, no queue, and
no `controllerutils.Run` call. `pkg/controllers/metrics/legacypolicy` is a third shape, not either of the above:
it does implement `Controller.Run`, wired through `internal.NewController` like a queue-backed controller, but
`Run` drives a plain `wait.UntilWithContext` timer loop (`refreshInterval`, 30s) instead of a workqueue. There
is no informer behind it because #17710 PR 4 deleted the legacy engine's typed `kyverno.io` listers, which
forced the gauge onto metadata-only `list` calls instead of a watch — and that, in turn, is what let the chart
narrow the admission/cleanup controllers' RBAC for these kinds down to `list` only (no `watch`). Don't assume
the queue pattern applies to any of these three.

## Subdirectory → responsibility → leader election

Leader-elected = created inside a `leaderelection.New(...)` callback in its owning `cmd/*/main.go`; not
leader-elected = created before/outside that block, so it runs on every replica.

<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:7696ebc7cd1a1a30d2a895c895ad9132a8c4eb375dc89a3b934eeef27286d954 -->

| Subdirectory | Reconciles | Leader-elected? |
|---|---|---|
| `certmanager` | Kyverno's own webhook TLS certificate Secrets | Yes |
| `deleting` | CEL `DeletingPolicy`/`NamespacedDeletingPolicy` — see [pkg/background/AGENTS.md](../background/AGENTS.md) for why this is not UpdateRequest-driven | Yes |
| `admissionpolicygenerator` | Generates native `ValidatingAdmissionPolicy`/`MutatingAdmissionPolicy` from Kyverno CEL policies, gated by the `GenerateValidatingAdmissionPolicy`/`GenerateMutatingAdmissionPolicy` toggles | Yes |
| `globalcontext` | `GlobalContextEntry`/`ClusterGlobalContextEntry` → in-memory cache store for CEL/JMESPath external lookups | **No** — created/run before/outside the leader-election block in all four binaries that use it (`kyverno`, background, cleanup, reports controllers; in `cmd/kyverno/main.go` it's explicitly under the "start non leader controllers" comment) |
| `metrics/legacypolicy` | Reports the `kyverno_legacy_policies_total` gauge at scrape time, from counts refreshed every 30s via metadata-only `list` calls for the legacy kinds the admission and cleanup controllers each cover | **No** — created/run before/outside the leader-election block, same as `globalcontext` above |
| `metrics/updaterequest` | Updates `UpdateRequest` count/status metrics from an informer lister, read at scrape time | No (scrape-time callback, no queue) |
| `metrics/policyexception` | Reports `kyverno_policy_exception_info` and `kyverno_policy_exception_expires_at` from the `policies.kyverno.io` PolicyException informer lister at scrape time; built only when `--enablePolicyException` is on and metrics export is enabled | No (scrape-time callback, no queue) |
| `policystatus` | Aggregates and writes `.status` for CEL policies. For cluster-scoped and namespaced validating, image validating, and mutating policies, it skips modes other than empty, `Kubernetes`, or `JSON`. | Yes |
| `report/aggregate` | Aggregates intermediary Admission/BackgroundScan reports into final `PolicyReport`/`ClusterPolicyReport`, dropping results whose policy no longer exists and every legacy `source: kyverno` result; uses two separate queues (front/back) and, while legacy `ClusterPolicy`/`Policy` are still present, runs a one-time startup sweep over every existing report | Yes |
| `report/background` | Periodic background policy scans producing `BackgroundScanReport`/`ClusterBackgroundScanReport` | Yes |
| `report/resource` | Tracks which cluster resources participate in reports | Yes |
| `report/utils` | Shared helpers for the three `report/*` controllers, not a controller itself | n/a |
| `ttl` | Deletes TTL-annotated expired resources via a metadata-only client | Yes |
| `webhook` | Creates/reconciles Kyverno's dynamic `ValidatingWebhookConfiguration`/`MutatingWebhookConfiguration`, plus a watchdog routine | Yes |
| `generic/configmap` | Watches the Kyverno config ConfigMap, reloads `config.Configuration` in-memory | No (runs everywhere) |
| `generic/logging` | Generic CRD-change logger — unused since #17710 PR 4 deleted its last caller | n/a (no caller) |
| `generic/webhook` | Generic webhook-configuration reconciler, reused for cleanup/ttl webhook configs outside `cmd/kyverno` | Yes (from within leader callbacks) |

<!-- /coderabbit-ai-generated:v1 -->

`generic/webhook.NewController` takes a trailing `...Option`, and there are two options.
`WithMatchConditions(...)` appends controller-specific match conditions after the ConfigMap's; the CEL
`PolicyException` webhook in `cmd/kyverno/main.go` uses it so Kyverno skips exceptions whose evaluation mode
belongs to another controller. `WithoutConfigMatchConditions()` stops `build()` from stamping the ConfigMap's `config.matchConditions` onto the webhook configuration; the zero
value keeps stamping them, so every existing caller is unaffected. Only the two 1.20 legacy-policy-denial
configurations (the legacy `PolicyException` webhook in `cmd/kyverno/main.go` and the `CleanupPolicy`/
`ClusterCleanupPolicy` webhook in `cmd/cleanup-controller/main.go`) pass it, because a documented
`config.matchConditions` value (for example "skip this service account") would otherwise exempt a principal from
the legacy-write denial for those two configurations. Do not pass it to a resource-facing webhook.

## Admission-policy generation status

Generation and policy-status controllers both update CEL policy status. The admission-policy generator must
return status-write errors through reconciliation so the workqueue retries resource-version conflicts using a
fresh informer object. Logging and swallowing a conflict can leave `status.generated` false indefinitely even
after the native admission policy and binding were created.

For a `ValidatingPolicy`, the generated output is a set, not a pair: `vpol-<name>` plus one
`vpol-<name>-<group>` policy and binding per pod-controller autogen rewrite group (`defaults`, `cronjobs`), built
from the same `vpolautogen.Autogen` output and `RewriteExceptions` the engine evaluates. `status.generated=true`
means every member existed when it was written, because it removes the policy from Kyverno's own webhook, engine,
and background scans. When the set of a generated policy grows (a controller is added), it stays true until the
new member is created. The set is gated, applied, and garbage collected as a unit (`vap_set.go`):

- Extraction-mode autogen cannot be expressed natively, so a policy with a custom or explicit controller name, an
  unresolvable controller name, or an aliased `object` read generates nothing, including the base, and the reason
  goes in `status.conditionStatus.message`. The message stays empty on success.
- An API error while applying writes `generated=false` and returns the error. An `AlreadyExists` on create, or a
  resource-version conflict on update, retries once against the live object; only a second failure is treated as an
  apply error.
- When a generated policy becomes ungeneratable, write `generated=false` before deleting the set. The skip path
  also deletes the base and each group variant by name, so objects left by an earlier incarnation of the policy
  (same name, older owner UID) are removed too.
- `nameConflict` decides which existing objects a policy may update or delete. A variant is always generated with an
  owner reference, so a variant name held by an object that no `ValidatingPolicy` with this name owns (including an
  unowned one) is a name conflict: it is neither taken over nor deleted. The base `vpol-<name>` may still adopt or
  delete an unowned object, as before variants existed.
- The base and the variants are built from deep copies of the spec (the variants from `Autogen` output), because the
  builder shares `MatchConstraints` slices with the policy and `keepServerDefaults` writes into them. A shallow copy
  would write into the informer-cached policy.
- Stale variants are found by owner UID, not by name or label. Objects owned by a `ValidatingPolicy` with a
  different name are foreign (`vpol-x-defaults` can belong to policy `x` or to policy `x-defaults`): they are never
  updated or deleted, and a collision blocks generation until it clears. The check runs twice: in the
  conflict check against the listers, and on the copy about to be written by an update (which also covers the live
  object fetched after an `AlreadyExists`), so an object that reaches the informer mid-reconcile is not taken over. A conflict found at the write site takes the same skip path as the first check. An update is skipped when the observed object already matches, so the fields the API server defaults on `matchConstraints` are kept from the observed object.

## Two confirmed-stale rows in `docs/dev/controllers/README.md`

That table lists `admission-report-controller` and `update-request-controller` as if they were `pkg/controllers/*`
entries. Neither exists as a `ControllerName` string in the current codebase:
- The `admission-report-controller` responsibility appears folded into `report/aggregate`'s two-queue design rather
  than being its own controller.
- `update-request-controller`'s actual code lives **outside `pkg/controllers` entirely**, in the
  `pkg/background` package (`pkg/background/update_request_controller.go`), registered under the name
  `"background-controller"` in `cmd/background-controller/main.go` — not `update-request-controller`. Despite its
  name, `pkg/background` itself only processes the CEL `gpol`/`mpol` request types now (#17710 PR 2); it is not a
  "legacy controller" in the sense the README's disclaimer means. This matches that README's own disclaimer
  ("most controllers... except for some legacy controllers") but the specific name has drifted from the code. If
  you're touching that doc, fix these two rows; don't assume the table is fully current.
