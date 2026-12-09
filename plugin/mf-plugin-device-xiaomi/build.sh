#!/usr/bin/env bash
# Build the Xiaomi device plugin into a MusicFree-installable zip bundle.
#
# Bundle layout (see backend/internal/deviceplugin/install.go):
#   xiaomi/manifest.json                      entry.platforms -> bin/<goos>/<goarch>/...
#   xiaomi/bin/<goos>/<goarch>/<binary>       one static binary per platform
#
# The host picks the entry matching its own GOOS/GOARCH at install time and
# extracts only that binary, so the ~35MB bundle lands as a single ~9MB binary
# on the NAS. manifest.json is generated from the matrix below (cmd/genmanifest)
# so the manifest and the binaries can never drift apart.
#
# A standalone QR login helper is built as a separate binary and placed next
# to the zip in dist/. Users run it on their own computer (not on the server)
# to obtain serviceToken / userId / passToken / deviceId.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

# Resolve go: prefer an explicit toolchain, then PATH.
if [[ -n "${GO_BIN:-}" ]]; then
  GO="$GO_BIN"
elif command -v go >/dev/null 2>&1; then
  GO="$(command -v go)"
elif [[ -x /opt/homebrew/opt/go@1.25/bin/go ]]; then
  GO=/opt/homebrew/opt/go@1.25/bin/go
else
  echo "error: go toolchain not found; set GO_BIN=/path/to/go" >&2
  exit 1
fi

PLUGIN_NAME="xiaomi"
BINARY="deviceplugin-xiaomi"
LOGIN_BIN="xiaomi-login"
OUT_DIR="$SCRIPT_DIR/dist"
BUNDLE="$OUT_DIR/$PLUGIN_NAME"
ZIP="$OUT_DIR/$PLUGIN_NAME.zip"

# Delivery matrix. Override with TARGETS="linux/amd64 linux/arm64" to ship a
# subset. darwin/* stays in the list so the plugin can be installed on a macOS
# dev machine; drop them for a Linux-only release if size matters.
TARGETS=(${TARGETS:-linux/amd64 linux/arm64 darwin/arm64 darwin/amd64})

HOST_PLATFORM="$(uname -s | tr '[:upper:]' '[:lower:]')/$(uname -m)"
case "$HOST_PLATFORM" in
  darwin/arm64 | darwin/aarch64) HOST_PLATFORM=darwin/arm64 ;;
  darwin/x86_64) HOST_PLATFORM=darwin/amd64 ;;
  linux/x86_64) HOST_PLATFORM=linux/amd64 ;;
  linux/aarch64 | linux/arm64) HOST_PLATFORM=linux/arm64 ;;
esac

rm -rf "$OUT_DIR"
mkdir -p "$BUNDLE"

for target in "${TARGETS[@]}"; do
  os="${target%%/*}"
  arch="${target##*/}"
  if [[ "$os" == "$target" || -z "$arch" ]]; then
    echo "error: invalid target '$target' (want <goos>/<goarch>)" >&2
    exit 1
  fi
  dest="$BUNDLE/bin/$target"
  mkdir -p "$dest"
  echo "==> building $BINARY ($target)"
  # CGO off keeps the binary static: a NAS running Alpine/musl then gets a
  # working exec instead of the infamous "no such file or directory".
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$GO" build -trimpath -o "$dest/$BINARY" .
  chmod 0755 "$dest/$BINARY"
done

PLATFORM_CSV="$(IFS=,; echo "${TARGETS[*]}")"
echo "==> writing bundle manifest"
"$GO" run ./cmd/genmanifest -in manifest.json -out "$BUNDLE/manifest.json" \
  -platforms "$PLATFORM_CSV" -binary "$BINARY"

# Cross-check: every declared platform must have a binary. Use -f rather than
# -x so the script also works on filesystems (e.g. Windows/NTFS) that cannot
# store an executable bit; chmod above still sets 0755 on Unix runners.
for target in "${TARGETS[@]}"; do
  if [[ ! -f "$BUNDLE/bin/$target/$BINARY" ]]; then
    echo "error: missing binary for $target" >&2
    exit 1
  fi
done

if ! printf '%s\n' "${TARGETS[@]}" | grep -qx "$HOST_PLATFORM"; then
  echo "warning: this build has no binary for the current host ($HOST_PLATFORM);" >&2
  echo "         you will not be able to install it locally to test." >&2
fi

echo "==> packaging $ZIP"
(cd "$OUT_DIR" && zip -qr "$PLUGIN_NAME.zip" "$PLUGIN_NAME")

# Standalone login helper: LEGACY. Login now runs inside the plugin and is
# driven by the host (auth.begin/auth.poll), so the QR flow no longer needs a
# binary on the user's own machine. Set WITH_LOGIN_HELPER=1 only to hand out
# credentials for an older server that predates the auth API.
if [[ "${WITH_LOGIN_HELPER:-0}" == "1" ]]; then
  echo "==> building $LOGIN_BIN helper (legacy)"
  GOOS=darwin GOARCH=arm64 "$GO" build -o "$OUT_DIR/${LOGIN_BIN}-darwin-arm64" ./cmd/xiaomi-login
  GOOS=darwin GOARCH=amd64 "$GO" build -o "$OUT_DIR/${LOGIN_BIN}-darwin-amd64" ./cmd/xiaomi-login
  GOOS=linux  GOARCH=amd64 "$GO" build -o "$OUT_DIR/${LOGIN_BIN}-linux-amd64"  ./cmd/xiaomi-login
  GOOS=windows GOARCH=amd64 "$GO" build -o "$OUT_DIR/${LOGIN_BIN}-windows-amd64.exe" ./cmd/xiaomi-login
  chmod 0755 "$OUT_DIR"/$LOGIN_BIN-* 2>/dev/null || true
fi

echo "Built: $ZIP"
du -sh "$ZIP" 2>/dev/null || true
echo "Platforms: ${TARGETS[*]}"
echo "Install plugin via admin UI: 设备插件 → 商店安装 / 上传 ZIP，或 POST /rest/api/v1/plugin-store/install"
echo "Then click 登录 in the plugin card: the QR code is rendered in the admin UI."
