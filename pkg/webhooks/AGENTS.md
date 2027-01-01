# AGENTS.md — pkg/webhooks

The actual `AdmissionReview` HTTP handlers. No package doc comments exist here — this file is the closest thing to
one. See [ARCHITECTURE.md](../../ARCHITECTURE.md) for how this fits between `pkg/engine`/`pkg/cel` and
`pkg/background`.

## Routing is per CEL policy kind, each with its own webhook handler

Since 1.20 removed legacy `kyverno.io` execution (#17710), there is no single shared admission
dispatcher for resource requests. Each CEL policy kind is served from its own route in `server.go`
by its own handler package under `pkg/webhooks/resource/`:

- `pkg/webhooks/resource/vpol` — `ValidatingPolicy`/`NamespacedValidatingPolicy`, served at
  `/vpol/*policies` / `/nvpol/*policies`, evaluated synchronously inside a `wait.Group`.
- `pkg/webhooks/resource/ivpol` — `ImageValidatingPolicy`/`NamespacedImageValidatingPolicy`,
  served at `/ivpol/{validate,mutate}/*policies` / `/nivpol/{validate,mutate}/*policies`.
- `pkg/webhooks/resource/mpol` — `MutatingPolicy`/`NamespacedMutatingPolicy`, served at
  `/mpol/*policies` / `/nmpol/*policies`.
- `pkg/webhooks/resource/gpol` — `GeneratingPolicy`/`NamespacedGeneratingPolicy`, served at
  `/gpol/*policies` / `/ngpol/*policies`. For non-dry-run requests it calls `h.urGenerator.Apply`
  (`pkg/webhooks/updaterequest/generator.go`) to queue background generation as an `UpdateRequest`;
  a dry-run request returns immediately with no `UpdateRequest` created
  (`admissionutils.IsDryRun(request.AdmissionRequest)` guard). See
  [pkg/background/AGENTS.md](../background/AGENTS.md) for what happens after the `UpdateRequest` is
  created.

`pkg/webhooks/resource/validation/utils.go`'s `NeedsReports` is the one piece of the former shared
resource-admission package kept across the deletion; it's still imported by the surviving CEL
handlers.

## `updaterequest.go` only ever creates a marker CR — it never performs the mutation itself

`handleBackgroundApplies` deliberately uses `context.Background()` + a 30s timeout instead of the inbound HTTP
request context, because the request context is cancelled the moment the webhook handler returns but background
work must outlive it. `Apply` (in `pkg/webhooks/updaterequest/generator.go`) silently no-ops for a `Generate`-type
request with empty `RuleContext`, and otherwise spawns a detached goroutine (`go g.applyResource(context.TODO(), ur)`)
that retries creating the `UpdateRequest` object with exponential backoff, then flips its status to `Pending`. The
real generate/mutate-existing side effects happen later, in `pkg/background`, which watches these objects — this
package's job ends at creating the CR.

## Legacy `kyverno.io` policy writes are denied at the route level, not inside the handlers

Starting in 1.20, `handlers.AdmissionHandler.WithLegacyPolicyDenial()`
(`pkg/webhooks/handlers/legacy.go`) denies create/update requests for the legacy `kyverno.io`
policy kinds (`ClusterPolicy`, `Policy`, `CleanupPolicy`, `ClusterCleanupPolicy`, legacy
`PolicyException`) before they reach `pkg/webhooks/policy`, the legacy exception handler, or the
cleanup admission handler. It is wired on the policy and exception routes in `server.go`, and on
the cleanup-controller's server, *outside* `WithSubResourceFilter()` — that filter returns success
for every subresource request before the inner handler runs, so a gate placed inside it would
never see a subresource write and would reintroduce the blanket subresource bypass the 1.20 change
removes. The decision function is `deprecations.DenyLegacyWrite` (`pkg/deprecations/block.go`);
the webhook rule tables it depends on for registration live in `pkg/deprecations/webhookrules.go`,
the single source of truth consumed by `pkg/controllers/webhook`, `cmd/kyverno/main.go`, and
`cmd/cleanup-controller/main.go`. The typed `Validate` methods in this package no longer contain
the block themselves; they only run once the gate has already let a request through.

## Namespaced policy writes are gated by the EnableNamespacedPolicies toggle

<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:86648d3015d79ee3df871cd1b7dfb275256270ba1f1cd5d4141b90e54562b7a0 -->

`handlers.AdmissionHandler.WithNamespacedPolicyDenial()` (`pkg/webhooks/handlers/namespaced.go`)
denies creates, and updates that change `spec`, of the five `policies.kyverno.io` Namespaced* kinds
when `--enableNamespacedPolicies` is false. The flag defaults to `true` in this release; a future release
will default it to `false`. Deletes delegate to the inner handler;
updates that leave `spec` unchanged are allowed without delegating, so an inactive spec that fails
validation (for example an ivpol credential-scope violation) is not revalidated and the object can
still be relabeled or have its finalizers removed. It is wired on the `/policyvalidate` route *inside* `WithSubResourceFilter()`
(unlike the legacy gate), so status writes are never denied. Policies whose `spec.evaluation.mode` belongs
to another controller (Kyverno Authz) and CEL `PolicyException` are not gated here.

<!-- /coderabbit-ai-generated:v1 -->

## Only the CEL PolicyException handler validates; the legacy handler is a success-only stub

`pkg/webhooks/celexception` (CEL `policies.kyverno.io` `PolicyException`) is the only PolicyException
handler that validates anything. The legacy `kyverno.io` `PolicyException` route
(`/exceptionvalidate`) is still registered in `server.go` and wrapped in `WithLegacyPolicyDenial()`,
but its webhook configuration only sends create/update requests (`LegacyExceptionRule`), and the gate
denies those before the handler runs — except the narrow finalizer-removal recovery update on a
terminating object, which the gate answers successfully on its own. That carve-out requires the
finalizer set to strictly shrink and everything else to remain semantically equal as decoded
JSON values (`apiequality.Semantic.DeepEqual`), apart from `resourceVersion`/`managedFields`
bookkeeping, so combining finalizer removal with a label, annotation, or spec change is denied.
The handler is an inline success-only stub in
`cmd/kyverno/main.go`, so it never validates anything.

Only the CEL handler compiles `matchConditions` as CEL expressions — and it grandfathers
already-stored expressions under a looser validation environment than brand-new ones (see
[pkg/cel/AGENTS.md](../cel/AGENTS.md)'s PolicyException section for the mechanism).

## Recent bug pattern: namespace-scoping/routing for CEL policy variants

Several recent fixes are specifically about namespaced CEL policy kinds being served at the wrong admission path or
evaluated with the wrong scope (`f68ce3153`, `57f69eb73`, `b3629e853`). If you're adding or touching a
`Namespaced*Policy` admission path, check these first — this is a recurring class of bug here, not a one-off.
