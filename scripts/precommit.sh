#!/usr/bin/env bash
#
# Fast pre-commit / pre-push checks scoped to directly changed Go files and packages:
#   1. gofmt -l on changed Go files
#   2. goimports -l on changed Go files
#   3. go vet on directly changed Go packages (does not expand reverse dependents,
#      keeping single-package checks to a few seconds; full repo vet runs in make vet / CI)
#   4. go mod tidy -diff
#   5. (optional, PRECOMMIT_LINT=1) golangci-lint on directly changed Go packages
#
# Environment variables:
#   PRECOMMIT_BASE      Base git ref to diff committed branch changes against
#                       (auto-detects the closest of upstream/main, origin/main, main, or HEAD)
#   PRECOMMIT_HOOK      Set to 1, true, or yes when invoked from .git/hooks/pre-commit:
#                       checks only staged index changes and rejects partially staged Go/mod files
#                       whose working-tree contents differ from the staged index snapshot
#   PRECOMMIT_LINT      Set to 1, true, or yes to also run golangci-lint on changed packages
#   PRECOMMIT_MOD_TIDY  Set to 0, false, or no to skip go mod tidy -diff (enabled by default)
#   GOIMPORTS           Path to goimports binary (defaults to .tools/goimports or PATH)
#   GOLANGCI_LINT       Path to golangci-lint binary (defaults to .tools/golangci-lint or PATH)
#   GOLANGCI_CONFIG     Path to golangci-lint config (defaults to .golangci.yml)

set -euo pipefail

ORIG_PWD="$(pwd -P)"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd -P)"
ROOT_DIR="${PRECOMMIT_ROOT:-${REPO_ROOT}}"
ROOT_DIR="$(cd "${ROOT_DIR}" && pwd -P)"
cd "${ROOT_DIR}"

export CGO_ENABLED="${CGO_ENABLED:-0}"

resolve_exec_path() {
  local bin="$1"
  local candidate=""
  if [[ "${bin}" == */* ]]; then
    if [[ "${bin}" == /* ]]; then
      candidate="${bin}"
    elif [[ -f "${ROOT_DIR}/${bin}" && -x "${ROOT_DIR}/${bin}" ]]; then
      candidate="${ROOT_DIR}/${bin}"
    elif [[ -f "${ORIG_PWD}/${bin}" && -x "${ORIG_PWD}/${bin}" ]]; then
      candidate="${ORIG_PWD}/${bin}"
    else
      return 1
    fi
  else
    candidate="$(command -v "${bin}" 2>/dev/null)" || return 1
    if [[ "${candidate}" != /* ]]; then
      if [[ -f "${ROOT_DIR}/${candidate}" && -x "${ROOT_DIR}/${candidate}" ]]; then
        candidate="${ROOT_DIR}/${candidate}"
      elif [[ -f "${ORIG_PWD}/${candidate}" && -x "${ORIG_PWD}/${candidate}" ]]; then
        candidate="${ORIG_PWD}/${candidate}"
      else
        return 1
      fi
    fi
  fi
  if [[ ! -f "${candidate}" || ! -x "${candidate}" ]]; then
    return 1
  fi
  printf '%s/%s\n' "$(cd "$(dirname "${candidate}")" && pwd -P)" "$(basename "${candidate}")"
}

resolve_file_path() {
  local file="$1"
  local candidate=""
  if [[ "${file}" == /* ]]; then
    candidate="${file}"
  elif [[ -f "${ROOT_DIR}/${file}" ]]; then
    candidate="${ROOT_DIR}/${file}"
  elif [[ -f "${ORIG_PWD}/${file}" ]]; then
    candidate="${ORIG_PWD}/${file}"
  else
    return 1
  fi
  if [[ ! -f "${candidate}" ]]; then
    return 1
  fi
  printf '%s/%s\n' "$(cd "$(dirname "${candidate}")" && pwd -P)" "$(basename "${candidate}")"
}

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
elif resolved_cfg="$(resolve_file_path "${GOLANGCI_CONFIG}")"; then
  GOLANGCI_CONFIG="${resolved_cfg}"
fi

PRECOMMIT_BASE="${PRECOMMIT_BASE:-}"
PRECOMMIT_HOOK="${PRECOMMIT_HOOK:-}"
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

hook_mode=0
if is_enabled "${PRECOMMIT_HOOK}"; then
  hook_mode=1
fi

# Resolve merge_base for committed changes on the current branch (interactive/pre-push mode).
merge_base=""
base_label=""
if [[ "${hook_mode}" -eq 1 ]]; then
  if [[ "${head_exists}" -eq 1 ]]; then
    merge_base="$(git rev-parse HEAD)"
    base_label="HEAD (staged)"
  else
    base_label="index (initial commit)"
  fi
elif [[ -n "${PRECOMMIT_BASE}" ]]; then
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

# In Git pre-commit hook mode, tools like gofmt, goimports, go vet (including imported
# local packages), and go mod tidy inspect files on disk. When no Go/module files are
# staged, exit early; otherwise reject any unstaged or untracked Go/module changes so
# the checked files on disk match the staged commit snapshot.
if [[ "${hook_mode}" -eq 1 ]]; then
  staged_check_paths=()
  while IFS= read -r -d '' spath; do
    [[ -z "${spath}" ]] && continue
    is_ignored_tree "${spath}" && continue
    staged_check_paths+=("${spath}")
  done < <(git -c core.quotepath=false diff -z --name-only --cached -- '*.go' 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum')

  if [[ ${#staged_check_paths[@]} -eq 0 ]]; then
    log "no staged Go or module files to check"
    exit 0
  fi

  dirty_conflicts=()
  while IFS= read -r -d '' upath; do
    [[ -z "${upath}" ]] && continue
    is_ignored_tree "${upath}" && continue
    dirty_conflicts+=("${upath}")
  done < <(
    git -c core.quotepath=false diff -z --name-only -- '*.go' 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
    git -c core.quotepath=false ls-files -z --others --exclude-standard -- '*.go' 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  )

  if [[ ${#dirty_conflicts[@]} -gt 0 ]]; then
    printf '%s\n' "${dirty_conflicts[@]}" | sort -u >&2
    err "working tree differs from staged index in Go/module files; stage or stash unstaged Go changes before committing."
    exit 1
  fi
fi

# Collect touched Go file paths:
# - PRECOMMIT_HOOK=1: staged index changes only
# - Default: working-tree state of committed (since merge_base), staged, unstaged, and untracked Go files
collect_touched_go_files() {
  if [[ "${hook_mode}" -eq 1 ]]; then
    git -c core.quotepath=false diff -z --name-only --cached -- '*.go'
    return
  fi
  if [[ -n "${merge_base}" && "${head_exists}" -eq 1 ]]; then
    git -c core.quotepath=false diff -z --name-only "${merge_base}" HEAD -- '*.go'
  fi
  git -c core.quotepath=false diff -z --name-only --cached -- '*.go'
  git -c core.quotepath=false diff -z --name-only -- '*.go'
  git -c core.quotepath=false ls-files -z --others --exclude-standard -- '*.go'
}

collect_touched_mod_files() {
  if [[ "${hook_mode}" -eq 1 ]]; then
    git -c core.quotepath=false diff -z --name-only --cached -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
    return
  fi
  if [[ -n "${merge_base}" && "${head_exists}" -eq 1 ]]; then
    git -c core.quotepath=false diff -z --name-only "${merge_base}" HEAD -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  fi
  git -c core.quotepath=false diff -z --name-only --cached -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  git -c core.quotepath=false diff -z --name-only -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
  git -c core.quotepath=false ls-files -z --others --exclude-standard -- 'go.mod' 'go.sum' ':(glob)**/go.mod' ':(glob)**/go.sum'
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

path_in_array() {
  local needle="$1"
  shift
  local item
  for item in "$@"; do
    if [[ "${item}" == "${needle}" ]]; then
      return 0
    fi
  done
  return 1
}

all_go_paths=()
while IFS= read -r -d '' path; do
  [[ -z "${path}" ]] && continue
  if is_ignored_tree "${path}"; then
    continue
  fi
  if [[ ${#all_go_paths[@]} -gt 0 ]] && path_in_array "${path}" "${all_go_paths[@]}"; then
    continue
  fi
  all_go_paths+=("${path}")
done < <(collect_touched_go_files)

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
    if [[ ${#touched_submods[@]} -eq 0 ]] || ! path_in_array "${mod_dir}" "${touched_submods[@]}"; then
      touched_submods+=("${mod_dir}")
    fi
  fi
done < <(collect_touched_mod_files)

status=0

if [[ -n "${base_label}" ]]; then
  log "base ref: ${base_label}${merge_base:+ (${merge_base:0:10})}, changed Go files: ${#existing_go_files[@]}, changed root packages: ${#root_pkgs[@]}"
else
  log "changed Go files: ${#existing_go_files[@]}, changed root packages: ${#root_pkgs[@]}"
fi

# 1 & 2. gofmt -l and goimports -l on existing changed Go files.
if [[ ${#existing_go_files[@]} -gt 0 ]]; then
  if ! goimports_bin="$(resolve_exec_path "${GOIMPORTS}")"; then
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
  bad_imports="$(printf '%s\0' "${existing_go_files[@]}" | xargs -0 "${goimports_bin}" -l)" || goimports_rc=$?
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

# Filter out package directories whose Go files are all excluded by active build
# constraints (such as //go:build integration in test/integration/*), matching
# 'go vet ./...' and 'golangci-lint run ./...'. Formatting and import checks above
# still inspect those Go files directly.
filter_active_pkgs() {
  local mod_rel="$1"
  shift
  local pkgs=("$@")
  local cur_dir="${ROOT_DIR}"
  if [[ "${mod_rel}" != "." ]]; then
    cur_dir="${ROOT_DIR}/${mod_rel}"
  fi
  cur_dir="$(cd "${cur_dir}" && pwd -P)"

  local list_out=""
  local excluded_dirs=()
  if list_out="$(cd "${cur_dir}" && go list -e -f '{{if and (not .GoFiles) (not .CgoFiles) (not .TestGoFiles) (not .XTestGoFiles) .Error}}{{.Dir}}|{{.Error.Err}}{{end}}' "${pkgs[@]}" 2>/dev/null)"; then
    while IFS= read -r line; do
      [[ -z "${line}" ]] && continue
      local pdir="${line%%|*}"
      local perr="${line#*|}"
      if [[ "${perr}" == *"build constraints exclude all Go files"* ]]; then
        if [[ "${pdir}" == "${cur_dir}" ]]; then
          excluded_dirs+=(".")
        else
          excluded_dirs+=("./${pdir#"${cur_dir}/"}")
        fi
      fi
    done <<< "${list_out}"
  fi

  local pkg
  for pkg in "${pkgs[@]}"; do
    if [[ ${#excluded_dirs[@]} -gt 0 ]] && path_in_array "${pkg}" "${excluded_dirs[@]}"; then
      if [[ "${mod_rel}" == "." ]]; then
        log "skipping ${pkg} (excluded by active build constraints)"
      else
        log "skipping ${mod_rel}/${pkg#./} (excluded by active build constraints)"
      fi
      continue
    fi
    printf '%s\n' "${pkg}"
  done
}

active_root_pkgs=()
if [[ ${#root_pkgs[@]} -gt 0 ]]; then
  while IFS= read -r apkg; do
    [[ -z "${apkg}" ]] && continue
    active_root_pkgs+=("${apkg}")
  done < <(filter_active_pkgs "." "${root_pkgs[@]}")
fi

active_submod_entries=()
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
      while IFS= read -r apkg; do
        [[ -z "${apkg}" ]] && continue
        active_submod_entries+=("${mod_root}:${apkg}")
      done < <(filter_active_pkgs "${mod_root}" "${mod_pkgs[@]}")
    fi
  done < <(printf '%s\n' "${touched_submods[@]}" | sort -u)
fi

# 3. go vet on directly changed Go packages (intentionally scoped to modified package
# directories rather than reverse dependents so single-package checks finish in seconds).
if [[ ${#active_root_pkgs[@]} -gt 0 ]]; then
  log "running go vet on ${#active_root_pkgs[@]} directly changed package(s)..."
  if ! go vet "${active_root_pkgs[@]}"; then
    err "go vet failed on changed packages."
    status=1
  fi
fi

if [[ ${#active_submod_entries[@]} -gt 0 ]]; then
  while IFS= read -r mod_root; do
    [[ -z "${mod_root}" ]] && continue
    mod_pkgs=()
    for entry in "${active_submod_entries[@]}"; do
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

if [[ ${#active_root_pkgs[@]} -eq 0 && ${#active_submod_entries[@]} -eq 0 ]]; then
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

# 5. Optional golangci-lint on directly changed packages (root and nested modules).
if is_enabled "${PRECOMMIT_LINT}"; then
  if [[ ${#active_root_pkgs[@]} -gt 0 || ${#active_submod_entries[@]} -gt 0 ]]; then
    if ! lint_bin="$(resolve_exec_path "${GOLANGCI_LINT}")"; then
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

    if [[ ${#active_root_pkgs[@]} -gt 0 ]]; then
      log "running golangci-lint on ${#active_root_pkgs[@]} package(s)..."
      if ! "${lint_bin}" "${lint_args[@]}" "${active_root_pkgs[@]}"; then
        err "golangci-lint failed on changed packages."
        status=1
      fi
    fi

    if [[ ${#active_submod_entries[@]} -gt 0 ]]; then
      while IFS= read -r mod_root; do
        [[ -z "${mod_root}" ]] && continue
        mod_pkgs=()
        for entry in "${active_submod_entries[@]}"; do
          if [[ "${entry%%:*}" == "${mod_root}" ]]; then
            mod_pkgs+=("${entry#*:}")
          fi
        done
        if [[ ${#mod_pkgs[@]} -gt 0 ]]; then
          sub_lint_args=(run)
          if [[ -f "${ROOT_DIR}/${mod_root}/.golangci.yml" ]]; then
            sub_lint_args+=(-c "${ROOT_DIR}/${mod_root}/.golangci.yml")
          elif [[ -f "${GOLANGCI_CONFIG}" ]]; then
            sub_lint_args+=(-c "${GOLANGCI_CONFIG}")
          fi
          if [[ -n "${merge_base}" ]]; then
            sub_lint_args+=(--new-from-rev="${merge_base}")
          fi
          log "running golangci-lint in submodule ${mod_root} (${#mod_pkgs[@]} package(s))..."
          if ! (cd "${ROOT_DIR}/${mod_root}" && "${lint_bin}" "${sub_lint_args[@]}" "${mod_pkgs[@]}"); then
            err "golangci-lint failed in ${mod_root}."
            status=1
          fi
        fi
      done < <(printf '%s\n' "${touched_submods[@]}" | sort -u)
    fi
  else
    log "no changed Go packages to lint with golangci-lint"
  fi
fi

if [[ "${status}" -ne 0 ]]; then
  err "one or more pre-commit checks failed"
  exit "${status}"
fi

log "all pre-commit checks passed"
