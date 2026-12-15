#!/bin/bash
# Zig: the release ZIG_VERSION names, from ziglang.org (prebuilt for Linux
# x86_64), checked against the SHA-256 the download index lists for it,
# with the global cache (fetched packages, the compiled standard library)
# under the toolchain directory. A version the index does not list (a
# development build) fails the build.
source "$(dirname "${BASH_SOURCE[0]}")/../../toolchains/common.sh"
: "${ZIG_VERSION:?set ZIG_VERSION (build.sh reads it from the library)}"
ZIG_DIR="$BENCH_TOOLCHAINS/zig-$ZIG_VERSION"
if [ ! -f "$ZIG_DIR/.complete" ]; then
  echo "toolchain: installing zig $ZIG_VERSION"
  fetch https://ziglang.org/download/index.json "$BENCH_TOOLCHAINS/zig-$ZIG_VERSION.index.json"
  ZIG_RELEASE="$(python3 -c '
import json, sys
release = json.load(open(sys.argv[1])).get(sys.argv[2], {}).get("x86_64-linux")
if not release:
    sys.exit("toolchain: the download index lists no zig " + sys.argv[2] + " for x86_64-linux")
print(release["tarball"], release["shasum"])
' "$BENCH_TOOLCHAINS/zig-$ZIG_VERSION.index.json" "$ZIG_VERSION")"
  read -r ZIG_URL ZIG_SHA256 <<< "$ZIG_RELEASE"
  fetch "$ZIG_URL" "$BENCH_TOOLCHAINS/zig-$ZIG_VERSION.tar.xz"
  echo "$ZIG_SHA256  $BENCH_TOOLCHAINS/zig-$ZIG_VERSION.tar.xz" | sha256sum -c --quiet -
  unpack "$BENCH_TOOLCHAINS/zig-$ZIG_VERSION.tar.xz" "$ZIG_DIR"
fi
export PATH="$ZIG_DIR:$PATH"
export ZIG_GLOBAL_CACHE_DIR="$BENCH_TOOLCHAINS/zig-cache"
