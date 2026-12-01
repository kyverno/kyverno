#!/usr/bin/env bash
# Offline tests for scripts/precommit.sh, which make precommit invokes.
#
# Usage: scripts/precommit_test.sh
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "${here}/.." && pwd -P)"
precommit="${here}/precommit.sh"

work="$(mktemp -d)"
work="$(cd "${work}" && pwd -P)"
trap 'rm -rf "${work}"' EXIT

failures=0
pass() { echo "ok: $*"; }
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

# Provide a deterministic offline goimports shim when .tools/goimports is absent
# (for example in CI steps that run before make install-tools). The shim flags
# files containing "// BAD_IMPORTS" and delegates formatting checks to gofmt -l.
goimports_bin="${PRECOMMIT_TEST_GOIMPORTS:-${repo_root}/.tools/goimports}"
if [[ ! -x "${goimports_bin}" ]] && command -v goimports >/dev/null 2>&1 && [[ "${PRECOMMIT_TEST_FORCE_SHIMS:-0}" != "1" ]]; then
  goimports_bin="$(command -v goimports)"
fi
if [[ ! -x "${goimports_bin}" ]]; then
  goimports_bin="${work}/bin/goimports-shim"
  mkdir -p "${work}/bin"
  cat <<'EOF' > "${goimports_bin}"
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "-l" ]]; then
  shift
fi
for f in "$@"; do
  if grep -q '// BAD_IMPORTS' "$f"; then
    echo "$f"
  else
    gofmt -l "$f"
  fi
done
EOF
  chmod +x "${goimports_bin}"
fi

# Provide a lightweight golangci-lint shim if .tools/golangci-lint (v2) is absent.
# System PATH runners may ship golangci-lint v1, which rejects Kyverno's v2 .golangci.yml.
golangci_bin="${PRECOMMIT_TEST_GOLANGCI_LINT:-${repo_root}/.tools/golangci-lint}"
if [[ ! -x "${golangci_bin}" ]] && command -v golangci-lint >/dev/null 2>&1 && [[ "${PRECOMMIT_TEST_FORCE_SHIMS:-0}" != "1" ]]; then
  candidate_lint="$(command -v golangci-lint)"
  if "${candidate_lint}" --version 2>/dev/null | grep -Eq 'version v?2\.'; then
    golangci_bin="${candidate_lint}"
  fi
fi
if [[ ! -x "${golangci_bin}" ]]; then
  golangci_bin="${work}/bin/golangci-lint-shim"
  mkdir -p "${work}/bin"
  cat <<'EOF' > "${golangci_bin}"
#!/usr/bin/env bash
set -euo pipefail
pkgs=()
for arg in "$@"; do
  case "$arg" in
    run|-c|--config=*|--new-from-rev=*) ;;
    *.yml|*.yaml) ;;
    *) pkgs+=("$arg") ;;
  esac
done
for pkg in "${pkgs[@]}"; do
  if grep -rq 'func init()' "$pkg"/*.go 2>/dev/null; then
    echo "$pkg: don't use init function (gochecknoinits)" >&2
    exit 1
  fi
done
EOF
  chmod +x "${golangci_bin}"
fi

# init_repo <dir> initializes a clean minimal Go module git repo with origin/main.
init_repo() {
  local dir="$1"
  mkdir -p "${dir}/pkg/alpha" "${dir}/pkg/beta"
  (
    cd "${dir}"
    git init -q -b main
    git config user.email "test@kyverno.io"
    git config user.name "Kyverno Test"
    cat <<'EOF' > go.mod
module example.com/precommittest

go 1.24.0
EOF
    cat <<'EOF' > pkg/alpha/alpha.go
package alpha

func Value() int {
	return 42
}
EOF
    cat <<'EOF' > pkg/beta/beta.go
package beta

func Name() string {
	return "kyverno"
}
EOF
    git add .
    git commit -qm "initial commit"
    git update-ref refs/remotes/origin/main HEAD
    git checkout -qb feature
  )
}

run_precommit() {
  local dir="$1"
  shift
  rc=0
  out="$(env PRECOMMIT_ROOT="${dir}" GOIMPORTS="${goimports_bin}" GOLANGCI_LINT="${golangci_bin}" "$@" "${precommit}" 2>&1)" || rc=$?
}

expect_ok() {
  local name="$1"
  if [[ "${rc}" -eq 0 ]]; then
    pass "${name}"
  else
    fail "${name}: expected exit 0, got ${rc}:
${out}"
  fi
}

expect_fail() {
  local name="$1"
  local needle="$2"
  if [[ "${rc}" -eq 0 ]]; then
    fail "${name}: expected non-zero exit, got 0:
${out}"
  elif [[ "${out}" != *"${needle}"* ]]; then
    fail "${name}: expected output containing '${needle}', got:
${out}"
  else
    pass "${name}"
  fi
}

# 1. Clean repo with zero changes.
repo1="${work}/repo1"
init_repo "${repo1}"
run_precommit "${repo1}"
expect_ok "clean repository with no changes passes"

# 2. Clean committed + staged + untracked Go changes pass.
cat <<'EOF' > "${repo1}/pkg/alpha/extra.go"
package alpha

func Double() int {
	return Value() * 2
}
EOF
(cd "${repo1}" && git add pkg/alpha/extra.go && git commit -qm "add Double")
cat <<'EOF' > "${repo1}/pkg/alpha/untracked.go"
package alpha

func Triple() int {
	return Value() * 3
}
EOF
run_precommit "${repo1}"
expect_ok "clean committed and untracked single-package changes pass"

# 3. Unformatted Go file fails gofmt -l without mutating the file.
repo_fmt="${work}/repo_fmt"
init_repo "${repo_fmt}"
printf 'package alpha\nfunc   BadFormat( ) int { return 1 }\n' > "${repo_fmt}/pkg/alpha/bad_fmt.go"
before_fmt="$(cat "${repo_fmt}/pkg/alpha/bad_fmt.go")"
run_precommit "${repo_fmt}"
expect_fail "unformatted Go file fails gofmt check" "gofmt check failed"
[[ "${out}" == *"pkg/alpha/bad_fmt.go"* ]] || fail "gofmt output did not list pkg/alpha/bad_fmt.go: ${out}"
[[ "$(cat "${repo_fmt}/pkg/alpha/bad_fmt.go")" == "${before_fmt}" ]] || fail "precommit mutated bad_fmt.go in place"

# 4. Bad imports fail goimports -l without mutating the file.
repo_imp="${work}/repo_imp"
init_repo "${repo_imp}"
cat <<'EOF' > "${repo_imp}/pkg/alpha/bad_imp.go"
package alpha

import (
	"strings"
	"fmt"
)

// BAD_IMPORTS
func Greet() string {
	return fmt.Sprint(strings.TrimSpace("hi"))
}
EOF
before_imp="$(cat "${repo_imp}/pkg/alpha/bad_imp.go")"
run_precommit "${repo_imp}"
expect_fail "unsorted imports fail goimports check" "goimports check failed"
[[ "${out}" == *"pkg/alpha/bad_imp.go"* ]] || fail "goimports output did not list pkg/alpha/bad_imp.go: ${out}"
[[ "$(cat "${repo_imp}/pkg/alpha/bad_imp.go")" == "${before_imp}" ]] || fail "precommit mutated bad_imp.go in place"

# 5. go vet failure in changed package fails while untouched packages are skipped.
repo_vet="${work}/repo_vet"
init_repo "${repo_vet}"
cat <<'EOF' > "${repo_vet}/pkg/alpha/bad_vet.go"
package alpha

import "fmt"

func BrokenFormat() string {
	return fmt.Sprintf("%d", "not-an-int")
}
EOF
run_precommit "${repo_vet}"
expect_fail "go vet error in changed package fails" "go vet failed"

# 6. Deleting an unused Go file succeeds; deleting a referenced file fails go vet.
repo_del="${work}/repo_del"
init_repo "${repo_del}"
cat <<'EOF' > "${repo_del}/pkg/alpha/unused.go"
package alpha

func Unused() int {
	return 7
}
EOF
(cd "${repo_del}" && git add pkg/alpha/unused.go && git commit -qm "add unused" && git update-ref refs/remotes/origin/main HEAD)
rm "${repo_del}/pkg/alpha/unused.go"
run_precommit "${repo_del}"
expect_ok "deleting an unreferenced Go file does not fail gofmt/goimports"

cat <<'EOF' > "${repo_del}/pkg/alpha/caller.go"
package alpha

func CallValue() int {
	return Value()
}
EOF
(cd "${repo_del}" && git add -A && git commit -qm "add caller" && git update-ref refs/remotes/origin/main HEAD)
rm "${repo_del}/pkg/alpha/alpha.go"
run_precommit "${repo_del}"
expect_fail "deleting a referenced Go file fails go vet on the package" "go vet failed"

# 7. Untidy go.mod fails go mod tidy -diff without rewriting go.mod.
repo_mod="${work}/repo_mod"
init_repo "${repo_mod}"
cat <<'EOF' >> "${repo_mod}/go.mod"

require example.com/nonexistent v0.0.0
EOF
before_mod="$(cat "${repo_mod}/go.mod")"
run_precommit "${repo_mod}"
expect_fail "untidy go.mod fails go mod tidy -diff" "go.mod or go.sum is not tidy"
[[ "$(cat "${repo_mod}/go.mod")" == "${before_mod}" ]] || fail "precommit rewrote go.mod in place"

# 8. Fork layout: stale origin/main vs up-to-date upstream/main picks upstream/main.
repo_fork="${work}/repo_fork"
init_repo "${repo_fork}"
# Introduce a broken vet package on main after origin/main, then fix it before upstream/main?
# Better: keep pkg/beta broken ONLY if diffed from stale origin/main: commit a bad_fmt file on main?
# Wait: if it was fixed before upstream/main, working tree is clean; instead commit a valid change in pkg/beta
# between origin/main and upstream/main and verify base ref reported is upstream/main (1 changed pkg, not 2).
(
  cd "${repo_fork}"
  git checkout -q main
  cat <<'EOF' > pkg/beta/extra.go
package beta

func Extra() string {
	return "upstream"
}
EOF
  git add pkg/beta/extra.go
  git commit -qm "upstream commit"
  git update-ref refs/remotes/upstream/main HEAD
  git checkout -qb fork-feature upstream/main
  cat <<'EOF' > pkg/alpha/feature.go
package alpha

func Feature() int {
	return 99
}
EOF
  git add pkg/alpha/feature.go
  git commit -qm "feature commit"
)
run_precommit "${repo_fork}"
expect_ok "fork layout with upstream/main and stale origin/main passes"
[[ "${out}" == *"base ref: upstream/main"* ]] || fail "expected upstream/main to be chosen over stale origin/main, got: ${out}"
[[ "${out}" == *"changed root packages: 1"* ]] || fail "expected 1 changed package against upstream/main, got: ${out}"

# 9. Invalid PRECOMMIT_BASE fails clearly.
run_precommit "${repo1}" PRECOMMIT_BASE="refs/does-not-exist"
expect_fail "invalid PRECOMMIT_BASE fails" "does not resolve to a commit"

# 10. Optional PRECOMMIT_LINT=1 runs golangci-lint on changed packages.
repo_lint="${work}/repo_lint"
init_repo "${repo_lint}"
cat <<'EOF' > "${repo_lint}/pkg/alpha/with_init.go"
package alpha

func init() {}
EOF
run_precommit "${repo_lint}" PRECOMMIT_LINT=1
expect_fail "PRECOMMIT_LINT=1 catches gochecknoinits violation" "gochecknoinits"

rm "${repo_lint}/pkg/alpha/with_init.go"
cat <<'EOF' > "${repo_lint}/pkg/alpha/clean.go"
package alpha

func Clean() int {
	return 10
}
EOF
run_precommit "${repo_lint}" PRECOMMIT_LINT=1
expect_ok "PRECOMMIT_LINT=1 passes on clean package"

if [[ "${failures}" -gt 0 ]]; then
  echo "${failures} precommit_test.sh check(s) failed." >&2
  exit 1
fi
echo "All precommit_test.sh checks passed."
