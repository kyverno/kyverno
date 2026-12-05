# sdk

In-tree port of [github.com/kyverno/sdk](https://github.com/kyverno/sdk) (ported from commit
`ec436f305bf4`, the version previously pinned in `go.mod`). Kyverno now imports these packages from
`github.com/kyverno/kyverno/pkg/sdk/...` instead of the external module.

- `core/` — generic, policy-type-agnostic engine building blocks (sources, dispatchers, handlers, resulters, breakers)
- `extensions/cel/` — CEL compiler helpers, utilities and the Kyverno CEL extension libraries (`libs/*`)
- `extensions/imagedataloader/` — image metadata/manifest/referrer loading
- `extensions/registryclient/`, `extensions/regcreds/` — registry client and credential helpers
- `extensions/policy/`, `extensions/controller-runtime/` — policy engine and controller-runtime adapters
- `internal/` — tracing helpers shared by the packages above

See [CEL_GUIDE.md](./CEL_GUIDE.md) for the CEL library reference.
