# Common CLI utilities

## Cluster resource loading

`ResourceFetcher.getFromCluster` discovers the policy's matched ordinary resources
and subresource endpoints before loading them. With concurrency greater than one,
ordinary resources still use `loader.LoadResourcesConcurrent`, including when the
same policy also matches subresources. That loader accepts GVKs only: fetch
subresources through `listResources` and merge the results without replacing
ordinary resources. Subresource-only matches must not invoke the concurrent
loader with an empty list of resource types. Propagate discovery and mapping
errors from policy extraction. With
`--continue-on-error`, a partial discovery failure matched only through a
wildcard produces a warning while served APIs are still scanned. Explicitly
selected group/versions, total discovery failure, and cancellation remain fatal.
Unserved group/version/resource combinations and absent subresources are
nonmatches. Keep scanning the served endpoints in the same policy.
Each sequential list and get request has its own five-minute timeout. Release each
request context immediately; there is no shared total deadline for a large scan.
Propagate cancellation and deadline failures.
Individual API errors abort in strict mode; with `--continue-on-error` they emit a warning and skip the failed endpoint. Successful parent LISTs are cached across subresources, while concurrent ordinary results are not reused because they do not carry per-endpoint success status.

## Identity rules

- Ordinary results are keyed by full group/version/kind, namespace, and name.
  Kind alone loses same-named objects from different API groups or versions.
- Discovery may omit a subresource's group or version. Fill each missing field
  from its parent before storing the discovery entry or assigning the result's GVK;
  preserve explicit child fields.
- `subresourceKey` includes the child's GVK, the parent's group/version/resource,
  and the subresource name. Child GVK alone collapses `status` and `resize`, or
  different parents' `scale` endpoints returning the same Scale GVK.
- Loaded subresource keys also include parent identity and subresource name, plus
  namespace and object name. A parent and its subresources can share a GVK and
  object name and must all survive. Keep the object name as the last `::` component
  because resource-path filtering reads it there.

Subresource GETs use the listed parent object's namespace, including when the scan
has no namespace filter. Carry `ResourceRequestInfo` separately from the object
through policy evaluation: the admission GVR identifies the parent endpoint, the
subresource name remains explicit, and the response object retains its actual GVK.
Do not encode this bookkeeping into user resource annotations or spec fields.

## Regression checks

Run `go test ./cmd/cli/kubectl-kyverno/utils/common -count=1` for discovery,
identity, and mixed ordinary/subresource loading coverage. Run
`make test-cli-local-cluster` for the actual CLI against a local mock Kubernetes
API; it checks resource counts, policy failures, and process exit status at
concurrency 1, 2, and 4. This target is included in `make test-cli-local` and
requires no deployed cluster.
