#!/usr/bin/env bash
# Builds blocks.app: the Go daemon + the native WKWebView shell.
set -euo pipefail

# Never trust an inherited GOROOT: a stale Cellar path (e.g. from before a
# homebrew go upgrade) breaks the build. Go finds its own toolchain.
unset GOROOT

ROOT="$(cd "$(dirname "$0")" && pwd)"
OUT="$ROOT/dist"
APP="$OUT/blocks.app"
CONTENTS="$APP/Contents"
MACOS="$CONTENTS/MacOS"
RES="$CONTENTS/Resources"

rm -rf "$APP"
mkdir -p "$MACOS" "$RES"

echo "› building Go core (blocksd)"
( cd "$ROOT/core" && go build -o "$MACOS/blocksd" ./cmd/blocksd )

echo "› compiling native shell"
swiftc -O -framework AppKit -framework WebKit \
  -o "$MACOS/blocks" "$ROOT/native/main.swift"

echo "› assembling bundle"
cp "$ROOT/native/Info.plist" "$CONTENTS/Info.plist"
cp "$ROOT/native/icon/blocks.icns" "$RES/blocks.icns"
printf 'APPL????' > "$CONTENTS/PkgInfo"

echo "› signed (ad-hoc)"
codesign --force --deep --sign - "$APP" 2>/dev/null || true

echo "✓ built $APP"
echo "  run: open \"$APP\""
