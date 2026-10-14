#!/usr/bin/env bash
# Build and launch blocks.
#
#   ./run.sh          build the .app and open the native window (normal use)
#   ./run.sh --dev    run just the Go daemon and open the UI in your browser
#                     (daemon logs print here; Ctrl-C to stop)
set -euo pipefail

# Never trust an inherited GOROOT: a stale Cellar path (e.g. from before a
# homebrew go upgrade) breaks the build. Go finds its own toolchain.
unset GOROOT

ROOT="$(cd "$(dirname "$0")" && pwd)"

if [[ "${1:-}" == "--dev" ]]; then
  ( cd "$ROOT/core" && go build -o "$ROOT/core/blocksd" ./cmd/blocksd )
  ROOTDIR="${BLOCKS_ROOT:-$ROOT}"
  echo "› starting blocksd (root: $ROOTDIR)"
  ( cd "$ROOT/core" && exec ./blocksd "$ROOTDIR" ) > /tmp/blocks-dev-hs.txt 2>/tmp/blocks-dev.log &
  DPID=$!
  trap 'kill $DPID 2>/dev/null || true' EXIT
  for _ in $(seq 1 50); do
    [ -s /tmp/blocks-dev-hs.txt ] && break
    sleep 0.1
  done
  PORT=$(sed -n 's/.*"port":\([0-9]*\).*/\1/p' /tmp/blocks-dev-hs.txt)
  TOKEN=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' /tmp/blocks-dev-hs.txt)
  URL="http://127.0.0.1:${PORT}/#token=${TOKEN}"
  echo "› UI: $URL"
  echo "› logs: /tmp/blocks-dev.log  (Ctrl-C to stop)"
  open "$URL"
  wait $DPID
  exit 0
fi

"$ROOT/build-macos.sh"
pkill -f "dist/blocks.app" 2>/dev/null || true
sleep 1
open "$ROOT/dist/blocks.app"
echo "✓ blocks is running"
