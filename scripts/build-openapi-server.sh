#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

TARGET_OS="${GOOS:-$(go env GOOS)}"
TARGET_ARCH="${GOARCH:-$(go env GOARCH)}"
OUT_DIR="${OUT_DIR:-$ROOT/build/openapi-server}"
mkdir -p "$OUT_DIR"

BIN="$OUT_DIR/hongguo-multi-tv-openapi-${TARGET_OS}-${TARGET_ARCH}"
echo "==> Building $BIN"
CGO_ENABLED=0 GOOS="$TARGET_OS" GOARCH="$TARGET_ARCH" \
  go build -trimpath -ldflags "-s -w" -o "$BIN" ./cmd/openapi-server
ls -lh "$BIN"
