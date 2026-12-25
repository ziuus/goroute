#!/usr/bin/env bash
# Offline regression for the documented release-download path. No network or Go.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TEST_DIR="$(mktemp -d)"
trap 'rm -rf "$TEST_DIR"' EXIT
TOOLS="$TEST_DIR/tools"
mkdir -p "$TOOLS" "$TEST_DIR/archive"

# Use only known host utilities; deliberately leave Go out of PATH.
for tool in tr mkdir sed head grep mktemp tar gzip mv chmod rm; do
    ln -s "$(command -v "$tool")" "$TOOLS/$tool"
done

printf '#!/bin/sh\nprintf "synthetic GoRoute v9.8.7\\n"\n' > "$TEST_DIR/archive/goroute"
chmod +x "$TEST_DIR/archive/goroute"
tar -czf "$TEST_DIR/goroute.tar.gz" -C "$TEST_DIR/archive" goroute

cat > "$TOOLS/uname" <<'MOCK'
#!/bin/sh
case "$1" in
    -s) printf '%s\n' "$FAKE_OS";;
    -m) printf '%s\n' "$FAKE_ARCH";;
    *) exit 2;;
esac
MOCK
cat > "$TOOLS/curl" <<'MOCK'
#!/bin/sh
url=''
destination=''
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) shift; destination="$1";;
        https://*) url="$1";;
    esac
    shift
done
printf '%s\n' "$url" >> "$FAKE_LOG"
if [ "$url" = "https://api.github.com/repos/ziuus/goroute/releases/latest" ]; then
    [ "${FAKE_API_FAIL:-0}" = 0 ] || exit 22
    printf '%s\n' "$FAKE_RELEASE_JSON"
elif [ "$url" = "$FAKE_EXPECT_URL" ] && [ -n "$destination" ]; then
    # Copy archive bytes without any external executable/network.
    /bin/cat "$FAKE_ARCHIVE" > "$destination"
else
    printf 'Unexpected fixture URL: %s\n' "$url" >&2
    exit 22
fi
MOCK
chmod +x "$TOOLS/uname" "$TOOLS/curl"

run_case() {
    local os="$1" arch="$2" expected_asset="$3" json="$4"
    local home="$TEST_DIR/home-$os-$arch" log="$TEST_DIR/requests-$os-$arch"
    mkdir -p "$home"
    local expected="https://github.com/ziuus/goroute/releases/download/v9.8.7/$expected_asset"
    if ! HOME="$home" PATH="$TOOLS" FAKE_OS="$os" FAKE_ARCH="$arch" \
        FAKE_RELEASE_JSON="$json" FAKE_EXPECT_URL="$expected" \
        FAKE_ARCHIVE="$TEST_DIR/goroute.tar.gz" FAKE_LOG="$log" \
        /bin/bash "$ROOT/install.sh" > "$home/install.log" 2>&1; then
        cat "$home/install.log"
        cat "$log"
        echo "FAIL: release fallback for $os/$arch" >&2
        return 1
    fi
    grep -Fx "$expected" "$log" > /dev/null
    test -x "$home/.local/bin/goroute"
    test "$("$home/.local/bin/goroute" --version)" = "synthetic GoRoute v9.8.7"
    echo "PASS: $os/$arch -> $expected_asset"
}

run_case Linux x86_64 goroute_Linux_x86_64.tar.gz '{"tag_name": "v9.8.7"}'
run_case Linux aarch64 goroute_Linux_arm64.tar.gz '{"tag_name":"v9.8.7"}'
run_case Darwin arm64 goroute_Darwin_arm64.tar.gz $'{\n  "tag_name" : "v9.8.7"\n}'
run_case Darwin x86_64 goroute_Darwin_x86_64.tar.gz '{"tag_name":"v9.8.7"}'

run_failure() {
    local name="$1" json="$2" api_fail="$3" expected_error="$4"
    local home="$TEST_DIR/home-$name" log="$TEST_DIR/requests-$name"
    mkdir -p "$home"
    if HOME="$home" PATH="$TOOLS" FAKE_OS=Linux FAKE_ARCH=x86_64 \
        FAKE_RELEASE_JSON="$json" FAKE_API_FAIL="$api_fail" FAKE_EXPECT_URL=none \
        FAKE_ARCHIVE="$TEST_DIR/goroute.tar.gz" FAKE_LOG="$log" \
        /bin/bash "$ROOT/install.sh" > "$home/install.log" 2>&1; then
        echo "FAIL: installer unexpectedly accepted $name" >&2
        return 1
    fi
    grep -F "$expected_error" "$home/install.log" > /dev/null
    test ! -e "$home/.local/bin/goroute"
    # Only the release metadata request is allowed; never guess a stale release.
    test "$(wc -l < "$log" | tr -d ' ')" = 1
    echo "PASS: $name refused without archive request"
}

run_failure missing-tag '{"message":"No release"}' 0 "did not contain a valid release tag"
run_failure api-failure '{}' 1 "Could not resolve the latest GoRoute release"
