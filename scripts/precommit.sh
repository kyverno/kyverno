#!/usr/bin/env bash
#
# Fast pre-commit / pre-push checks scoped to changed Go files and packages:
#   1. gofmt -l on changed Go files
#   2. goimports -l on changed Go files
#   3. go vet on changed Go packages
#   4. go mod tidy -diff
#   5. (optional, PRECOMMIT_LINT=1) golangci-lint on changed Go packages
#
# Environment variables:
#   PRECOMMIT_BASE      Base git ref to diff committed branch changes against
#                       (auto-detects the closest of upstream/main, origin/main, main, or HEAD)
#   PRECOMMIT_LINT      Set to 1, true, or yes to also run golangci-lint on changed packages
#   PRECOMMIT_MOD_TIDY  Set to 0, false, or no to skip go mod tidy -diff (enabled by default)
#   GOIMPORTS           Path to goimports binary (defaults to .tools/goimports or PATH)
#   GOLANGCI_LINT       Path to golangci-lint binary (defaults to .tools/golangci-lint or PATH)
#   GOLANGCI_CONFIG     Path to golangci-lint config (defaults to .golangci.yml)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd -P)"
ROOT_DIR="${PRECOMMIT_ROOT:-${REPO_ROOT}}"
ROOT_DIR="$(cd "${ROOT_DIR}" && pwd -P)"
cd "${ROOT_DIR}"

export CGO_ENABLED="${CGO_ENABLED:-0}"

GOIMPORTS="${GOIMPORTS:-}"
if [[ -z "${GOIMPORTS}" ]]; then
  if [[ -x "${ROOT_DIR}/.tools/goimports" ]]; then
    GOIMPORTS="${ROOT_DIR}/.tools/goimports"
  elif [[ -x "${REPO_ROOT}/.tools/goimports" ]]; then
    GOIMPORTS="${REPO_ROOT}/.tools/goimports"
  else
    GOIMPORTS="goimports"
  fi
fi

GOLANGCI_LINT="${GOLANGCI_LINT:-}"
if [[ -z "${GOLANGCI_LINT}" ]]; then
  if [[ -x "${ROOT_DIR}/.tools/golangci-lint" ]]; then
    GOLANGCI_LINT="${ROOT_DIR}/.tools/golangci-lint"
  elif [[ -x "${REPO_ROOT}/.tools/golangci-lint" ]]; then
    GOLANGCI_LINT="${REPO_ROOT}/.tools/golangci-lint"
  else
    GOLANGCI_LINT="golangci-lint"
  fi
fi

if [[ -z "${GOLANGCI_CONFIG:-}" ]]; then
  if [[ -f "${ROOT_DIR}/.golangci.yml" ]]; then
    GOLANGCI_CONFIG="${ROOT_DIR}/.golangci.yml"
  else
    GOLANGCI_CONFIG="${REPO_ROOT}/.golangci.yml"
  fi
fi
PRECOMMIT_BASE="${PRECOMMIT_BASE:-}"
PRECOMMIT_LINT="${PRECOMMIT_LINT:-}"
PRECOMMIT_MOD_TIDY="${PRECOMMIT_MOD_TIDY:-1}"

log() { echo "[precommit] $*" >&2; }
err() { echo "[precommit] ERROR: $*" >&2; }

is_enabled() {
  case "${1:-}" in
    1|true|TRUE|yes|YES) return 0 ;;
    *) return 1 ;;
  esac
}

is_disabled() {
  case "${1:-}" in
    0|false|FALSE|no|NO) return 0 ;;
    *) return 1 ;;
  esac
}

if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  err "must be run inside a Git working tree"
  exit 1
fi

head_exists=0
if git rev-parse --verify --quiet HEAD >/dev/null 2>&1; then
  head_exists=1
fi

# Resolve merge_base for committed changes on the current branch.
merge_base=""
base_label=""
if [[ -n "${PRECOMMIT_BASE}" ]]; then
  if ! git rev-parse --verify --quiet "${PRECOMMIT_BASE}^{commit}" >/dev/null 2>&1; then
    err "PRECOMMIT_BASE='${PRECOMMIT_BASE}' does not resolve to a commit"
    exit 1
  fi
  if [[ "${head_exists}" -eq 1 ]]; then
    merge_base="$(git merge-base HEAD "${PRECOMMIT_BASE}")"
    base_label="${PRECOMMIT_BASE}"
  fi
elif [[ "${head_exists}" -eq 1 ]]; then
  best_dist=""
  for candidate in upstream/main origin/main; do
    if git rev-parse --verify --quiet "${candidate}^{commit}" >/dev/null 2>&1; then
      if mb="$(git merge-base HEAD "${candidate}" 2>/dev/null)"; then
        dist="$(git rev-list --count "${mb}..HEAD")"
        if [[ -z "${best_dist}" || "${dist}" -lt "${best_dist}" ]]; then
          best_dist="${dist}"
          merge_base="${mb}"
          base_label="${candidate}"
        fi
      fi
    fi
  done
  if [[ -z "${merge_base}" ]]; then
    if git rev-parse --verify --quiet "main^{commit}" >/dev/null 2>&1; then
      merge_base="$(git merge-base HEAD main 2>/dev/null || git rev-parse HEAD)"
      base_label="main"
    else
      merge_base="$(git rev-parse HEAD)"
      base_label="HEAD"
    fi
  fi
fi

# Collect all touched Go file paths (committed since merge_base + staged + unstaged + untracked).
collect_touched_go_files() {
  if [[ -n "${merge_base}" && "${head_exists}" -eq 1 ]]; then
    git -c core.quotepath=false diff -z --name-only "${merge_base}" HEAD -- '*.go'
  fi
  git -c core.quotepath=false diff -z --name-only --cached -- '*.go'
  git -c core.quotepath=false diff -z --name-only -- '*.go'
  git -c core.quotepath=false ls-files -z --others --exclude-standard -- '*.go'
}

collect_touched_mod_files() {
  if [[ -n "${merge_base}" && "${head_exists}" -eq 1 ]]; then
    git -c core.quotepath=false diff -z --name-only "${merge_base}" HEAD -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  fi
  git -c core.quotepath=false diff -z --name-only --cached -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  git -c core.quotepath=false diff -z --name-only -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  git -c core.quotepath=false ls-files -z --others --exclude-standard -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
}

is_ignored_tree() {
  local path="$1"
  case "${path}" in
    .tools|.tools/*|vendor|vendor/*) return 0 ;;
    *) return 1 ;;
  esac
}

is_testdata_path() {
  local path="$1"
  case "${path}" in
    testdata|testdata/*|*/testdata|*/testdata/*) return 0 ;;
    *) return 1 ;;
  esac
}

# Find nearest ancestor directory (relative to ROOT_DIR) containing a go.mod file.
find_module_root() {
  local dir="$1"
  while true; do
    if [[ -f "${ROOT_DIR}/${dir}/go.mod" ]]; then
      printf '%s\n' "${dir}"
      return 0
    fi
    if [[ "${dir}" == "." || "${dir}" != */* ]]; then
      break
    fi
    dir="${dir%/*}"
  done
  printf '.\n'
}

all_go_paths=()
while IFS= read -r -d '' path; do
  [[ -z "${path}" ]] && continue
  if is_ignored_tree "${path}"; then
    continue
  fi
  all_go_paths+=("${path}")
done < <(collect_touched_go_files | sort -zu)

existing_go_files=()
raw_pkg_dirs=()
if [[ ${#all_go_paths[@]} -gt 0 ]]; then
  for path in "${all_go_paths[@]}"; do
    if is_testdata_path "${path}"; then
      continue
    fi
    if [[ -f "${ROOT_DIR}/${path}" ]]; then
      existing_go_files+=("${path}")
    fi
    dir="$(dirname "${path}")"
    raw_pkg_dirs+=("${dir}")
  done
fi

root_pkgs=()
submod_entries=()
touched_submods=()
if [[ ${#raw_pkg_dirs[@]} -gt 0 ]]; then
  while IFS= read -r dir; do
    [[ -z "${dir}" ]] && continue
    if [[ ! -d "${ROOT_DIR}/${dir}" ]]; then
      continue
    fi
    if ! compgen -G "${ROOT_DIR}/${dir}/*.go" >/dev/null; then
      continue
    fi
    mod_root="$(find_module_root "${dir}")"
    if [[ "${mod_root}" == "." ]]; then
      if [[ "${dir}" == "." ]]; then
        root_pkgs+=(".")
      else
        root_pkgs+=("./${dir}")
      fi
    else
      touched_submods+=("${mod_root}")
      if [[ "${dir}" == "${mod_root}" ]]; then
        submod_entries+=("${mod_root}:.")
      else
        rel="${dir#"${mod_root}/"}"
        submod_entries+=("${mod_root}:./${rel}")
      fi
    fi
  done < <(printf '%s\n' "${raw_pkg_dirs[@]}" | sort -u)
fi

while IFS= read -r -d '' mod_file; do
  [[ -z "${mod_file}" ]] && continue
  if is_ignored_tree "${mod_file}"; then
    continue
  fi
  mod_dir="$(dirname "${mod_file}")"
  if [[ "${mod_dir}" != "." && -f "${ROOT_DIR}/${mod_dir}/go.mod" ]]; then
    touched_submods+=("${mod_dir}")
  fi
done < <(collect_touched_mod_files | sort -zu)

status=0

if [[ -n "${base_label}" ]]; then
  log "base ref: ${base_label} (${merge_base:0:10}), changed Go files: ${#existing_go_files[@]}, changed root packages: ${#root_pkgs[@]}"
else
  log "changed Go files: ${#existing_go_files[@]}, changed root packages: ${#root_pkgs[@]}"
fi

# 1 & 2. gofmt -l and goimports -l on existing changed Go files.
if [[ ${#existing_go_files[@]} -gt 0 ]]; then
  if ! command -v "${GOIMPORTS}" >/dev/null 2>&1 && [[ ! -x "${GOIMPORTS}" ]]; then
    err "goimports not found (${GOIMPORTS}). Run 'make precommit' or 'make install-tools' first."
    exit 1
  fi

  log "running gofmt -l on ${#existing_go_files[@]} file(s)..."
  gofmt_rc=0
  unformatted="$(printf '%s\0' "${existing_go_files[@]}" | xargs -0 gofmt -l)" || gofmt_rc=$?
  if [[ "${gofmt_rc}" -ne 0 || -n "${unformatted}" ]]; then
    if [[ -n "${unformatted}" ]]; then
      printf '%s\n' "${unformatted}" >&2
    fi
    err "gofmt check failed. Run 'make fmt' (or 'gofmt -w <file>') to fix."
    status=1
  fi

  log "running goimports -l on ${#existing_go_files[@]} file(s)..."
  goimports_rc=0
  bad_imports="$(printf '%s\0' "${existing_go_files[@]}" | xargs -0 "${GOIMPORTS}" -l)" || goimports_rc=$?
  if [[ "${goimports_rc}" -ne 0 || -n "${bad_imports}" ]]; then
    if [[ -n "${bad_imports}" ]]; then
      printf '%s\n' "${bad_imports}" >&2
    fi
    err "goimports check failed. Run 'make imports' to fix."
    status=1
  fi
else
  log "no changed Go files to check with gofmt/goimports"
fi

# 3. go vet on changed Go packages.
if [[ ${#root_pkgs[@]} -gt 0 ]]; then
  log "running go vet on ${#root_pkgs[@]} package(s)..."
  if ! go vet "${root_pkgs[@]}"; then
    err "go vet failed on changed packages."
    status=1
  fi
fi

if [[ ${#submod_entries[@]} -gt 0 ]]; then
  while IFS= read -r mod_root; do
    [[ -z "${mod_root}" ]] && continue
    mod_pkgs=()
    for entry in "${submod_entries[@]}"; do
      if [[ "${entry%%:*}" == "${mod_root}" ]]; then
        mod_pkgs+=("${entry#*:}")
      fi
    done
    if [[ ${#mod_pkgs[@]} -gt 0 ]]; then
      log "running go vet in submodule ${mod_root} (${#mod_pkgs[@]} package(s))..."
      if ! (cd "${ROOT_DIR}/${mod_root}" && go vet "${mod_pkgs[@]}"); then
        err "go vet failed in ${mod_root}."
        status=1
      fi
    fi
  done < <(printf '%s\n' "${touched_submods[@]}" | sort -u)
fi

if [[ ${#root_pkgs[@]} -eq 0 && ${#submod_entries[@]} -eq 0 ]]; then
  log "no changed Go packages to vet"
fi

# 4. go mod tidy -diff.
if ! is_disabled "${PRECOMMIT_MOD_TIDY}"; then
  log "running go mod tidy -diff..."
  if ! go mod tidy -diff; then
    err "go.mod or go.sum is not tidy. Run 'go mod tidy' and commit the result."
    status=1
  fi

  if [[ ${#touched_submods[@]} -gt 0 ]]; then
    while IFS= read -r mod_root; do
      [[ -z "${mod_root}" ]] && continue
      log "running go mod tidy -diff in submodule ${mod_root}..."
      if ! (cd "${ROOT_DIR}/${mod_root}" && go mod tidy -diff); then
        err "${mod_root}/go.mod or ${mod_root}/go.sum is not tidy. Run '(cd ${mod_root} && go mod tidy)' and commit the result."
        status=1
      fi
    done < <(printf '%s\n' "${touched_submods[@]}" | sort -u)
  fi
fi

# 5. Optional golangci-lint on changed packages.
if is_enabled "${PRECOMMIT_LINT}"; then
  if [[ ${#root_pkgs[@]} -gt 0 ]]; then
    if ! command -v "${GOLANGCI_LINT}" >/dev/null 2>&1 && [[ ! -x "${GOLANGCI_LINT}" ]]; then
      err "golangci-lint not found (${GOLANGCI_LINT}). Run 'make precommit PRECOMMIT_LINT=1' or 'make install-tools' first."
      exit 1
    fi
    lint_args=(run)
    if [[ -f "${GOLANGCI_CONFIG}" ]]; then
      lint_args+=(-c "${GOLANGCI_CONFIG}")
    fi
    if [[ -n "${merge_base}" ]]; then
      lint_args+=(--new-from-rev="${merge_base}")
    fi
    log "running golangci-lint on ${#root_pkgs[@]} package(s)..."
    if ! "${GOLANGCI_LINT}" "${lint_args[@]}" "${root_pkgs[@]}"; then
      err "golangci-lint failed on changed packages."
      status=1
    fi
  else
    log "no changed root Go packages to lint with golangci-lint"
  fi
fi

if [[ "${status}" -ne 0 ]]; then
  err "one or more pre-commit checks failed"
  exit "${status}"
fi

log "all pre-commit checks passed"
