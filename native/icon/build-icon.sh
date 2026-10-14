#!/usr/bin/env bash
# Renders native/icon/blocks.svg into native/icon/blocks.icns.
# Requires: rsvg-convert (brew install librsvg), iconutil (macOS).
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
SET="$(mktemp -d)/blocks.iconset"
mkdir -p "$SET"
for s in 16 32 128 256 512; do
  rsvg-convert -w $s       -h $s       "$DIR/blocks.svg" -o "$SET/icon_${s}x${s}.png"
  rsvg-convert -w $((s*2)) -h $((s*2)) "$DIR/blocks.svg" -o "$SET/icon_${s}x${s}@2x.png"
done
iconutil -c icns "$SET" -o "$DIR/blocks.icns"
rsvg-convert -w 1024 -h 1024 "$DIR/blocks.svg" -o "$DIR/blocks.png"
echo "✓ $DIR/blocks.icns"
