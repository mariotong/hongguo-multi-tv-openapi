#!/usr/bin/env bash
# Build libmydouyin_core.so (cmd/tvcore) for arm64-v8a and armeabi-v7a (16 KB page aligned).
# Usage: ./scripts/build-tvcore-jni.sh [JNI_LIBS_DIR]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

JNI_DEST="${1:-}"
OUT="${OUT_DIR:-$ROOT/build/tvcore}"
API="${ANDROID_API:-23}"

if [[ -z "${ANDROID_NDK_HOME:-}" ]]; then
  for base in "${ANDROID_HOME:-}/ndk" /opt/homebrew/share/android-commandlinetools/ndk "$HOME/Library/Android/sdk/ndk"; do
    [[ -d "$base" ]] || continue
    ANDROID_NDK_HOME="$(ls -d "$base"/*/ 2>/dev/null | sort -V | tail -1)"
    ANDROID_NDK_HOME="${ANDROID_NDK_HOME%/}"
    [[ -n "$ANDROID_NDK_HOME" ]] && break
  done
fi
[[ -d "${ANDROID_NDK_HOME:-}" ]] || { echo "Android NDK not found (set ANDROID_NDK_HOME)" >&2; exit 1; }

case "$(uname -s)" in
  Darwin) HOST=darwin-x86_64 ;;
  Linux)  HOST=linux-x86_64 ;;
  *) echo "Unsupported host $(uname -s)" >&2; exit 1 ;;
esac
TC="$ANDROID_NDK_HOME/toolchains/llvm/prebuilt/$HOST/bin"
READELF="$TC/llvm-readelf"

build_abi() {
  local abi="$1" goarch="$2" goarm="$3" cc="$4"
  local dir="$OUT/$abi" so="$OUT/$abi/libmydouyin_core.so"
  mkdir -p "$dir"
  echo "==> Building $abi ($goarch, API $API)"
  CGO_ENABLED=1 GOOS=android GOARCH="$goarch" GOARM="$goarm" CC="$cc" \
    go build -trimpath -buildmode=c-shared \
    -ldflags "-s -w -extldflags=-Wl,-z,max-page-size=16384" \
    -o "$so" ./cmd/tvcore
  rm -f "$dir/libmydouyin_core.h"

  local align
  align="$("$READELF" -lW "$so" | awk '$1=="LOAD" {print $NF}' | sort -u)"
  [[ "$align" == "0x4000" ]] || { echo "$so LOAD alignment $align, expected 0x4000" >&2; exit 1; }
  ls -lh "$so"

  if [[ -n "$JNI_DEST" ]]; then
    mkdir -p "$JNI_DEST/$abi"
    cp "$so" "$JNI_DEST/$abi/libmydouyin_core.so"
    echo "    -> $JNI_DEST/$abi/libmydouyin_core.so"
  fi
}

build_abi arm64-v8a arm64 "" "$TC/aarch64-linux-android${API}-clang"
build_abi armeabi-v7a arm "7" "$TC/armv7a-linux-androideabi${API}-clang"
