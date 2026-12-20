#!/usr/bin/env bash
# Builds the committed binaries from committed source and installs them in
# ../bin. The same source and Go release give the same bytes on every machine.
#
# Exits 0 when the binaries are installed, 1 on a failure, 2 on a usage error.
set -euo pipefail

readonly targets=(darwin-arm64 linux-amd64 linux-arm64)
readonly name=slack-remote-control

fail() {
  echo "rebuild-binaries.sh: $1" >&2
  exit 1
}

if (($# > 0)); then
  echo "usage: rebuild-binaries.sh (it takes no arguments)" >&2
  exit 2
fi

src=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd) || fail "cannot find the source directory"
cd "$src" || fail "cannot enter $src"
root=$(git rev-parse --show-toplevel) || fail "$src is not in a git checkout"

release=$(sed -n 's/^go //p' go.mod) || fail "cannot read go.mod"
[[ $release =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
  fail "the go line of go.mod names '$release', not a full release such as 1.27.5"
export GOTOOLCHAIN=go$release
export GOWORK=off
# Settings that change the bytes a build gives.
export GOAMD64=v1 GOARM64=v8.0
unset GOEXPERIMENT GOFIPS140

# `go env` also reports a GOFLAGS set with `go env -w`.
flags=$(go env GOFLAGS) || fail "cannot run go $release"
[[ -z $flags ]] || fail "GOFLAGS is set to '$flags'; unset it"

changes=$(git status --porcelain --untracked-files=all) || fail "git status failed"
[[ -z $changes ]] || fail "the working tree has uncommitted changes:"$'\n'"$changes"
ignored=$(git ls-files --others --ignored --exclude-standard) || fail "git ls-files failed"
[[ -z $ignored ]] || fail "src/ has gitignored files:"$'\n'"$ignored"

version=$(sed -n 's/^ *"version": *"\([^"]*\)".*$/\1/p' ../.claude-plugin/plugin.json) ||
  fail "cannot read plugin.json"
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] ||
  fail "plugin.json has the version '$version', not a semantic version"

go test ./... || fail "the tests failed"
go vet ./... || fail "go vet failed"
golangci-lint run --config "$root/.golangci.yml" || fail "golangci-lint failed"
unformatted=$(golangci-lint fmt --diff --config "$root/.golangci.yml") ||
  fail "golangci-lint fmt failed or found unformatted files:"$'\n'"$unformatted"
[[ -z $unformatted ]] || fail "files are not formatted:"$'\n'"$unformatted"

mkdir -p "$root/.claude/tmp" || fail "cannot create $root/.claude/tmp"
scratch=$(mktemp -d "$root/.claude/tmp/rebuild-binaries.XXXXXX") || fail "cannot create a scratch directory"
trap 'rm -rf "$scratch"' EXIT

for target in "${targets[@]}"; do
  CGO_ENABLED=0 GOOS=${target%-*} GOARCH=${target#*-} go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=$version" -o "$scratch/$target/$name" . ||
    fail "building for $target failed"
  chmod 755 "$scratch/$target/$name" || fail "cannot make the $target binary executable"
done

# A rename, unlike a copy, leaves a binary that is running intact.
for target in "${targets[@]}"; do
  mkdir -p "../bin/$target" || fail "cannot create bin/$target"
  mv -f "$scratch/$target/$name" "../bin/$target/$name" || fail "installing the $target binary failed"
done
