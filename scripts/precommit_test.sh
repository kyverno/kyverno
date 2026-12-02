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

# Create an offline golangci-lint shim that also records invocations when
# PRECOMMIT_TEST_LINT_LOG is set so tests can assert --new-from-rev arguments
# deterministically even when a real golangci-lint binary is installed.
mkdir -p "${work}/bin"
lint_shim_bin="${work}/bin/golangci-lint-shim"
cat <<'EOF' > "${lint_shim_bin}"
#!/usr/bin/env bash
set -euo pipefail
if [[ -n "${PRECOMMIT_TEST_LINT_LOG:-}" ]]; then
  printf '%s: %s\n' "$(pwd -P)" "$*" >> "${PRECOMMIT_TEST_LINT_LOG}"
fi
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
chmod +x "${lint_shim_bin}"

# Use real .tools/golangci-lint (v2) when available unless offline shims are forced;
# system PATH runners may ship golangci-lint v1, which rejects Kyverno's v2 .golangci.yml.
golangci_bin="${PRECOMMIT_TEST_GOLANGCI_LINT:-${repo_root}/.tools/golangci-lint}"
if [[ ! -x "${golangci_bin}" ]] && command -v golangci-lint >/dev/null 2>&1 && [[ "${PRECOMMIT_TEST_FORCE_SHIMS:-0}" != "1" ]]; then
  candidate_lint="$(command -v golangci-lint)"
  if "${candidate_lint}" --version 2>/dev/null | grep -Eq 'version v?2\.'; then
    golangci_bin="${candidate_lint}"
  fi
fi
if [[ ! -x "${golangci_bin}" ]]; then
  golangci_bin="${lint_shim_bin}"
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

# 5b. Unchanged package containing a go vet error in the base is skipped when another package changes.
repo_vet_scope="${work}/repo_vet_scope"
init_repo "${repo_vet_scope}"
(
  cd "${repo_vet_scope}"
  git checkout -q main
  cat <<'EOF' > pkg/beta/bad_base_vet.go
package beta

import "fmt"

func BaseVetError() string {
	return fmt.Sprintf("%d", "not-an-int")
}
EOF
  git add pkg/beta/bad_base_vet.go
  git commit -qm "seed vet error in unchanged pkg/beta"
  git update-ref refs/remotes/origin/main HEAD
  git checkout -qb scoped-feature origin/main
  cat <<'EOF' > pkg/alpha/valid_change.go
package alpha

func NextValue() int {
	return Value() + 1
}
EOF
)
run_precommit "${repo_vet_scope}"
expect_ok "vet error in unchanged package is skipped when valid package changes"

# 5c. Direct-package vet contract: unchanged reverse dependents are intentionally not vetted.
repo_revdep="${work}/repo_revdep"
init_repo "${repo_revdep}"
(
  cd "${repo_revdep}"
  git checkout -q main
  cat <<'EOF' > pkg/beta/use_alpha.go
package beta

import "example.com/precommittest/pkg/alpha"

func AlphaValue() int {
	return alpha.Value()
}
EOF
  git add pkg/beta/use_alpha.go
  git commit -qm "pkg/beta depends on alpha.Value"
  git update-ref refs/remotes/origin/main HEAD
  git checkout -qb revdep-feature origin/main
  cat <<'EOF' > pkg/alpha/alpha.go
package alpha

func UpdatedValue() int {
	return 42
}
EOF
)
run_precommit "${repo_revdep}"
expect_ok "directly changed package passes without expanding unchanged reverse dependents"

# 5d. Build-tag-only package (e.g. //go:build integration) skips go vet/lint cleanly while still checking gofmt/goimports.
repo_tags="${work}/repo_tags"
init_repo "${repo_tags}"
mkdir -p "${repo_tags}/test/integration/sample"
cat <<'EOF' > "${repo_tags}/test/integration/sample/sample_test.go"
//go:build integration

package sample_test

import "testing"

func TestIntegrationOnly(t *testing.T) {}
EOF
run_precommit "${repo_tags}" PRECOMMIT_LINT=1
expect_ok "build-constraint-excluded package skips vet and lint without failing"

printf '//go:build integration\n\npackage sample_test\nfunc   BadTaggedFormat( ) {}\n' > "${repo_tags}/test/integration/sample/sample_test.go"
run_precommit "${repo_tags}"
expect_fail "build-constraint-excluded Go file still fails gofmt check" "gofmt check failed"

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

# 7b. PRECOMMIT_MOD_TIDY=0 skips go mod tidy -diff, and Makefile forwards env vars & lint prerequisites.
run_precommit "${repo_mod}" PRECOMMIT_MOD_TIDY=0
expect_ok "PRECOMMIT_MOD_TIDY=0 skips go mod tidy -diff"
make_dry="$(make -n -C "${repo_root}" precommit GOIMPORTS="${goimports_bin}" PRECOMMIT_MOD_TIDY=0 PRECOMMIT_HOOK=1 GOLANGCI_CONFIG=.golangci.yml)"
if [[ "${make_dry}" == *'PRECOMMIT_MOD_TIDY="0"'* && "${make_dry}" == *'PRECOMMIT_HOOK="1"'* && "${make_dry}" == *'GOLANGCI_CONFIG=".golangci.yml"'* ]]; then
  pass "Makefile precommit recipe forwards PRECOMMIT_MOD_TIDY, PRECOMMIT_HOOK, and GOLANGCI_CONFIG"
else
  fail "Makefile precommit recipe did not forward expected variables: ${make_dry}"
fi

mkdir -p "${work}/empty-tools"
lint_dry="$(make -n -C "${repo_root}" precommit GOIMPORTS="${goimports_bin}" TOOLS_DIR="${work}/empty-tools" PRECOMMIT_LINT=TRUE GOLANGCI_CONFIG=.golangci.yml)"
if [[ "${lint_dry}" == *'Install golangci-lint'* && "${lint_dry}" == *'go install github.com/golangci/golangci-lint'* ]]; then
  pass "Makefile precommit runs golangci-lint prerequisite when PRECOMMIT_LINT=TRUE"
else
  fail "Makefile precommit did not run golangci-lint prerequisite when PRECOMMIT_LINT=TRUE: ${lint_dry}"
fi

nolint_dry="$(make -n -C "${repo_root}" precommit GOIMPORTS="${goimports_bin}" TOOLS_DIR="${work}/empty-tools" PRECOMMIT_LINT=0 GOLANGCI_CONFIG=.golangci.yml)"
if [[ "${nolint_dry}" != *'Install golangci-lint'* && "${nolint_dry}" != *'go install github.com/golangci/golangci-lint'* ]]; then
  pass "Makefile precommit skips golangci-lint prerequisite when PRECOMMIT_LINT=0"
else
  fail "Makefile precommit ran golangci-lint prerequisite when PRECOMMIT_LINT=0: ${nolint_dry}"
fi

bare_dry="$(make -n -C "${repo_root}" precommit GOIMPORTS="goimports" GOLANGCI_LINT="golangci-lint" TOOLS_DIR="${work}/empty-tools" PRECOMMIT_LINT=1 GOLANGCI_CONFIG=.golangci.yml)"
if [[ "${bare_dry}" != *'Install goimports'* && "${bare_dry}" != *'Install golangci-lint'* ]]; then
  pass "Makefile precommit skips .tools installation when bare PATH binaries are configured"
else
  fail "Makefile precommit ran .tools install despite bare PATH binaries: ${bare_dry}"
fi

# 8. Fork layout: stale origin/main vs up-to-date upstream/main picks upstream/main.
repo_fork="${work}/repo_fork"
init_repo "${repo_fork}"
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

# 11. PRECOMMIT_HOOK=1 validates staged Go snapshot and rejects unstaged Go/module drift.
repo_hook="${work}/repo_hook"
init_repo "${repo_hook}"
echo "# docs" > "${repo_hook}/README.md"
(cd "${repo_hook}" && git add README.md)
printf 'package alpha\nfunc   UnstagedWIP( ) int { return 1 }\n' > "${repo_hook}/pkg/alpha/wip.go"
run_precommit "${repo_hook}" PRECOMMIT_HOOK=1
expect_ok "PRECOMMIT_HOOK=1 ignores unstaged Go WIP when committing non-Go files"
rm "${repo_hook}/pkg/alpha/wip.go"

printf 'package alpha\nfunc   StagedBad( ) int { return 1 }\n' > "${repo_hook}/pkg/alpha/hook.go"
(cd "${repo_hook}" && git add pkg/alpha/hook.go)
cat <<'EOF' > "${repo_hook}/pkg/alpha/hook.go"
package alpha

func StagedBad() int {
	return 1
}
EOF
run_precommit "${repo_hook}" PRECOMMIT_HOOK=1
expect_fail "PRECOMMIT_HOOK=1 rejects staged invalid file masked by unstaged fix" "working tree differs from staged index"

(cd "${repo_hook}" && git checkout -- pkg/alpha/hook.go)
run_precommit "${repo_hook}" PRECOMMIT_HOOK=1
expect_fail "PRECOMMIT_HOOK=1 fails gofmt on staged unformatted Go file" "gofmt check failed"

cat <<'EOF' > "${repo_hook}/pkg/alpha/hook.go"
package alpha

func StagedGood() int {
	return 1
}
EOF
(cd "${repo_hook}" && git add pkg/alpha/hook.go)
echo "scratch" > "${repo_hook}/NOTES.txt"
cat <<'EOF' >> "${repo_hook}/pkg/beta/beta.go"

func UnstagedBetaHelper() int { return 2 }
EOF
run_precommit "${repo_hook}" PRECOMMIT_HOOK=1
expect_fail "PRECOMMIT_HOOK=1 rejects unstaged Go edits in another package while committing Go changes" "working tree differs from staged index"

(cd "${repo_hook}" && git checkout -- pkg/beta/beta.go)
run_precommit "${repo_hook}" PRECOMMIT_HOOK=1
expect_ok "PRECOMMIT_HOOK=1 passes clean staged Go snapshot alongside untracked non-Go files"

# 12. Nested Go module under hack/ covers discovery, go vet, go mod tidy -diff, and PRECOMMIT_LINT=1.
repo_nested="${work}/repo_nested"
init_repo "${repo_nested}"
mkdir -p "${repo_nested}/hack/subtool"
(
  cd "${repo_nested}"
  git checkout -q main
  cat <<'EOF' > hack/subtool/go.mod
module example.com/subtool

go 1.24.0
EOF
  cat <<'EOF' > hack/subtool/main.go
package main

import "fmt"

func main() {
	fmt.Println("ok")
}
EOF
  git add hack/subtool
  git commit -qm "add nested hack/subtool module"
  git update-ref refs/remotes/origin/main HEAD
  git checkout -qb nested-feature origin/main
)

cat <<'EOF' > "${repo_nested}/hack/subtool/main.go"
package main

import "fmt"

func greeting() string {
	return "ok"
}

func main() {
	fmt.Println(greeting())
}
EOF
run_precommit "${repo_nested}"
expect_ok "clean nested module under hack/ passes"
run_precommit "${repo_nested}" PRECOMMIT_LINT=1
expect_ok "PRECOMMIT_LINT=1 passes on clean nested module under hack/"

# 12b. Verify --new-from-rev arguments passed to golangci-lint for root, nested, and hook runs.
lint_log="${work}/lint_invocations.log"
: > "${lint_log}"
fork_mb="$(cd "${repo_fork}" && git merge-base HEAD upstream/main)"
run_precommit "${repo_fork}" PRECOMMIT_LINT=1 GOLANGCI_LINT="${lint_shim_bin}" PRECOMMIT_TEST_LINT_LOG="${lint_log}"
expect_ok "recorded root PRECOMMIT_LINT=1 invocation"
if grep -Fq -- "--new-from-rev=${fork_mb}" "${lint_log}"; then
  pass "root PRECOMMIT_LINT=1 passes selected merge-base to --new-from-rev"
else
  fail "root PRECOMMIT_LINT=1 missing --new-from-rev=${fork_mb}: $(cat "${lint_log}")"
fi

: > "${lint_log}"
nested_mb="$(cd "${repo_nested}" && git merge-base HEAD origin/main)"
run_precommit "${repo_nested}" PRECOMMIT_LINT=1 GOLANGCI_LINT="${lint_shim_bin}" PRECOMMIT_TEST_LINT_LOG="${lint_log}"
expect_ok "recorded nested module PRECOMMIT_LINT=1 invocation"
if grep -Fq -- "hack/subtool:" "${lint_log}" && grep -Fq -- "--new-from-rev=${nested_mb}" "${lint_log}"; then
  pass "nested PRECOMMIT_LINT=1 passes selected merge-base to --new-from-rev"
else
  fail "nested PRECOMMIT_LINT=1 missing hack/subtool or --new-from-rev=${nested_mb}: $(cat "${lint_log}")"
fi

: > "${lint_log}"
hook_head="$(cd "${repo_hook}" && git rev-parse HEAD)"
run_precommit "${repo_hook}" PRECOMMIT_HOOK=1 PRECOMMIT_LINT=1 GOLANGCI_LINT="${lint_shim_bin}" PRECOMMIT_TEST_LINT_LOG="${lint_log}"
expect_ok "recorded PRECOMMIT_HOOK=1 PRECOMMIT_LINT=1 invocation"
if grep -Fq -- "--new-from-rev=${hook_head}" "${lint_log}"; then
  pass "PRECOMMIT_HOOK=1 PRECOMMIT_LINT=1 passes HEAD revision to --new-from-rev"
else
  fail "hook PRECOMMIT_LINT=1 missing --new-from-rev=${hook_head}: $(cat "${lint_log}")"
fi

# 12c. Relative GOLANGCI_LINT and GOLANGCI_CONFIG paths resolve to absolute paths before cd into nested modules.
mkdir -p "${repo_nested}/.tools"
cp "${lint_shim_bin}" "${repo_nested}/.tools/rel-golangci-lint"
chmod +x "${repo_nested}/.tools/rel-golangci-lint"
echo 'version: "2"' > "${repo_nested}/.tools/rel-golangci.yml"
: > "${lint_log}"
run_precommit "${repo_nested}" PRECOMMIT_LINT=1 GOLANGCI_LINT="./.tools/rel-golangci-lint" GOLANGCI_CONFIG="./.tools/rel-golangci.yml" PRECOMMIT_TEST_LINT_LOG="${lint_log}"
expect_ok "relative GOLANGCI_LINT and GOLANGCI_CONFIG succeed in nested module"
if grep -Fq -- "-c ${repo_nested}/.tools/rel-golangci.yml" "${lint_log}"; then
  pass "relative GOLANGCI_CONFIG resolves to absolute path for nested module lint"
else
  fail "nested module lint did not receive absolute config path: $(cat "${lint_log}")"
fi

: > "${lint_log}"
run_precommit "${repo_nested}" PATH=".tools:${PATH}" PRECOMMIT_LINT=1 GOLANGCI_LINT="rel-golangci-lint" GOLANGCI_CONFIG="./.tools/rel-golangci.yml" PRECOMMIT_TEST_LINT_LOG="${lint_log}"
expect_ok "bare GOLANGCI_LINT resolved via relative PATH entry succeeds in nested module"
if grep -Fq -- "hack/subtool:" "${lint_log}"; then
  pass "bare GOLANGCI_LINT via relative PATH ran inside nested module"
else
  fail "bare GOLANGCI_LINT via relative PATH did not log nested module run: $(cat "${lint_log}")"
fi

cat <<'EOF' > "${repo_nested}/hack/subtool/with_init.go"
package main

func init() {}
EOF
run_precommit "${repo_nested}" PRECOMMIT_LINT=1
expect_fail "PRECOMMIT_LINT=1 fails on lint error in nested module and identifies module" "golangci-lint failed in hack/subtool"
rm "${repo_nested}/hack/subtool/with_init.go"

cat <<'EOF' > "${repo_nested}/hack/subtool/bad_vet.go"
package main

import "fmt"

func brokenSubtoolVet() string {
	return fmt.Sprintf("%d", "not-an-int")
}
EOF
run_precommit "${repo_nested}"
expect_fail "go vet error in nested module fails and identifies module" "go vet failed in hack/subtool"
rm "${repo_nested}/hack/subtool/bad_vet.go"

cat <<'EOF' >> "${repo_nested}/hack/subtool/go.mod"

require example.com/nonexistent v0.0.0
EOF
before_submod="$(cat "${repo_nested}/hack/subtool/go.mod")"
run_precommit "${repo_nested}"
expect_fail "untidy nested go.mod fails and identifies module" "hack/subtool/go.mod or hack/subtool/go.sum is not tidy"
[[ "$(cat "${repo_nested}/hack/subtool/go.mod")" == "${before_submod}" ]] || fail "precommit rewrote hack/subtool/go.mod in place"

if [[ "${failures}" -gt 0 ]]; then
  echo "${failures} precommit_test.sh check(s) failed." >&2
  exit 1
fi
echo "All precommit_test.sh checks passed."
