#!/usr/bin/env bash
# Tests bin/slack-remote-control with a stand-in for `uname` and for each
# binary.
set -euo pipefail

plugin=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
root=$(git -C "$plugin" rev-parse --show-toplevel)
mkdir -p "$root/.claude/tmp"
work=$(mktemp -d "$root/.claude/tmp/test-launcher.XXXXXX")
trap 'rm -rf "$work"' EXIT
failures=0

mkdir -p "$work/tools" "$work/with space"
cp "$plugin/bin/slack-remote-control" "$work/with space/"
cat >"$work/tools/uname" <<'EOF'
#!/usr/bin/env bash
if [[ $1 == -s ]]; then echo "$FAKE_OS"; else echo "$FAKE_CPU"; fi
EOF
chmod +x "$work/tools/uname"
for target in darwin-arm64 linux-amd64 linux-arm64; do
  mkdir "$work/with space/$target"
  printf '#!/usr/bin/env bash\necho "%s:$#:$*"\nexit 7\n' "$target" >"$work/with space/$target/slack-remote-control"
  chmod +x "$work/with space/$target/slack-remote-control"
done

# check <os> <cpu> <expected status> <expected output>
check() {
  local output status=0
  output=$(FAKE_OS=$1 FAKE_CPU=$2 PATH="$work/tools:$PATH" "$work/with space/slack-remote-control" post "a b" 2>&1) || status=$?
  if [[ $status != "$3" || $output != "$4" ]]; then
    echo "FAIL $1 $2: status $status, output $output" >&2
    failures=$((failures + 1))
  fi
}

check Darwin arm64 7 "darwin-arm64:2:post a b"
check Linux x86_64 7 "linux-amd64:2:post a b"
check Linux aarch64 7 "linux-arm64:2:post a b"
check Darwin x86_64 1 "slack-remote-control: no binary for OS darwin and CPU amd64"
check FreeBSD riscv64 1 "slack-remote-control: no binary for OS FreeBSD and CPU riscv64"

((failures == 0)) || exit 1
echo "launcher: all checks passed"
