#!/usr/bin/env bash
# Tests src/rebuild-binaries.sh in a scratch repository with a one-file module
# and a stand-in for golangci-lint. It builds with the real Go toolchain.
set -euo pipefail

plugin=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
root=$(git -C "$plugin" rev-parse --show-toplevel)
mkdir -p "$root/.claude/tmp"
work=$(mktemp -d "$root/.claude/tmp/test-rebuild.XXXXXX")
trap 'rm -rf "$work"' EXIT
failures=0

repo=$work/repo
src=$repo/plugins/p/src
bin=$repo/plugins/p/bin
release=$(sed -n 's/^go //p' "$plugin/src/go.mod")

mkdir -p "$work/tools" "$src" "$repo/plugins/p/.claude-plugin"
cat >"$work/tools/golangci-lint" <<'EOF'
#!/usr/bin/env bash
case $1 in
  run) exit "${FAKE_LINT:-0}" ;;
  fmt) printf '%s' "${FAKE_DIFF:-}" ;;
esac
EOF
chmod +x "$work/tools/golangci-lint"
export PATH="$work/tools:$PATH"

cp "$plugin/src/rebuild-binaries.sh" "$src/"
printf '{\n  "version": "3.2.1"\n}\n' >"$repo/plugins/p/.claude-plugin/plugin.json"
printf 'module example.test/p\n\ngo %s\n' "$release" >"$src/go.mod"
printf 'package main\n\nvar version = "unset"\n\nfunc main() { println(version) }\n' >"$src/main.go"
printf '.claude/\n*.log\n' >"$repo/.gitignore"
printf 'version: "2"\n' >"$repo/.golangci.yml"

in_repo() { git -C "$repo" -c user.name=t -c user.email=t@example.test -c commit.gpgsign=false "$@"; }
commit() {
  in_repo add -A
  in_repo commit -qm "$1"
}
in_repo init -q
commit start

# expect <status> <text in the output> <what> [VARIABLE=value...] [-- argument...]
expect() {
  local want=$1 says=$2 what=$3 status=0 output
  shift 3
  local settings=()
  while (($# > 0)) && [[ $1 != -- ]]; do
    settings+=("$1")
    shift
  done
  (($# == 0)) || shift
  output=$(env ${settings[@]+"${settings[@]}"} "$src/rebuild-binaries.sh" "$@" 2>&1) || status=$?
  if [[ $status != "$want" || $output != *"$says"* ]]; then
    echo "FAIL $what: status $status, output: $output" >&2
    failures=$((failures + 1))
  fi
}

sums() { (cd "$bin" && shasum -a 256 ./*/slack-remote-control); }

expect 2 usage "an argument" -- extra
expect 1 "GOFLAGS is set" "a set GOFLAGS" GOFLAGS=-v
expect 1 "golangci-lint failed" "a lint finding" FAKE_LINT=3
expect 1 "not formatted" "an unformatted file" FAKE_DIFF=diff

touch "$src/untracked.txt"
expect 1 "uncommitted changes" "an untracked file"
rm "$src/untracked.txt"
touch "$src/debug.log"
expect 1 "gitignored files" "a gitignored file in src/"
rm "$src/debug.log"

[[ ! -e $bin ]] || {
  echo "FAIL a refused run wrote bin/" >&2
  failures=$((failures + 1))
}

expect 0 "" "a clean tree"
first=$(sums)
commit binaries
for target in darwin-arm64 linux-amd64 linux-arm64; do
  [[ $(go version "$bin/$target/slack-remote-control") == *": go$release" ]] || {
    echo "FAIL $target is not built with go$release" >&2
    failures=$((failures + 1))
  }
done

# Another commit, another GOTOOLCHAIN and a go.work give the same bytes.
printf 'go 1.1\n\nuse ./nowhere\n' >"$work/go.work"
expect 0 "" "a second run" GOTOOLCHAIN=local GOAMD64=v3
[[ $(sums) == "$first" ]] || {
  echo "FAIL a second run gives other bytes" >&2
  failures=$((failures + 1))
}

printf 'package main\n\nimport "testing"\n\nfunc TestNo(t *testing.T) { t.Fatal() }\n' >"$src/main_test.go"
commit "failing test"
expect 1 "the tests failed" "a failing test"
in_repo rm -q plugins/p/src/main_test.go
printf 'package main\n\nvar windows = 1\n' >"$src/only_linux.go"
printf '//go:build linux\n\npackage main\n\nvar broken int = "text"\n' >"$src/broken_linux.go"
commit "a target that does not build"
expect 1 "building for linux-amd64 failed" "a target that does not build"
[[ $(sums) == "$first" ]] || {
  echo "FAIL a failed build changed bin/" >&2
  failures=$((failures + 1))
}

printf 'module example.test/p\n\ngo 1.27\n' >"$src/go.mod"
commit "no full release"
expect 1 "not a full release" "a go line without a full release"

((failures == 0)) || exit 1
echo "rebuild-binaries.sh: all checks passed"
