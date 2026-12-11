#!/usr/bin/env bash
set -euo pipefail

kind_bin="${1:?usage: build-mldsa-kind-node.sh <kind> <kubernetes-source> <image>}"
source_dir="${2:?usage: build-mldsa-kind-node.sh <kind> <kubernetes-source> <image>}"
image="${3:?usage: build-mldsa-kind-node.sh <kind> <kubernetes-source> <image>}"
kubernetes_commit=6e35dc20ce6d3cf5de0e8cb53e9af16e6955b0f6

actual_commit="$(git -C "$source_dir" rev-parse HEAD)"
if [[ "$actual_commit" != "$kubernetes_commit" ]]; then
  echo "expected Kubernetes source at $kubernetes_commit, got $actual_commit" >&2
  exit 1
fi

version_file="$(mktemp)"
trap 'rm -f "$version_file"' EXIT
cat > "$version_file" <<EOF
KUBE_GIT_COMMIT=$kubernetes_commit
KUBE_GIT_TREE_STATE=clean
KUBE_GIT_VERSION=v1.38.0-alpha.0
KUBE_GIT_MAJOR=1
KUBE_GIT_MINOR=38
EOF

# kind runs the source build in a Docker container; KUBE_GIT_VERSION alone
# stays on the host. The version file is copied into the build container by
# Kubernetes' build scripts so the API server advertises valid Kubernetes semver.
KUBE_GIT_VERSION_FILE="$version_file" GOFLAGS=-buildvcs=false \
  "$kind_bin" build node-image --type=source "$source_dir" --image "$image"
