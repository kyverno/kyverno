# AGENTS.md — cmd/cli/kubectl-kyverno/utils/common

This package holds shared helpers for the Kyverno CLI, including resource fetching from local files or a live cluster (`ResourceFetcher`) and subresource name parsing.

## Subresource Names (`ParseSubresourceName`)

Subresource names (for example `subresources[].subresource.name` in values files) must have the form `<parent>/<subresource>` (e.g. `deployments/scale`):

- Exactly one `/` separator.
- Both the parent and subresource segments must be non-empty.
- `scale`, `deployments/`, `/scale`, and `deployments/scale/extra` are rejected with an error; never index the result of `strings.Split` directly.

## Cluster Resource Fetching (`listResources`, `loadResourcesConcurrently`)

1. **Malformed Subresources Are Skipped**: Both the sequential (`listResources`) and concurrent (`loadResourcesConcurrently`, used when `Concurrency > 1`) paths validate each subresource with `ParseSubresourceName`, log the failure at `V(3)`, and skip that entry rather than panicking or aborting the fetch.
2. **Empty Loader Inputs Are Skipped**: The concurrent loader (`loader.LoadResourcesConcurrent`) rejects an empty resource type list, so `loadResourcesConcurrently` calls it for standard GVKs only when `len(gvks) > 0` and for subresource GVKs only when at least one valid subresource remains. Subresource-only policies (empty `gvkMap`) must still load their subresources.
3. **Test Seam**: The package-level `loadResourcesConcurrent` variable wraps the loader so tests can record or stub the resource types passed to it; restore it with `t.Cleanup`.
