#!/bin/bash
# Builds the adapter of Lodestar's Zig ssz module at a commit of
# ChainSafe/lodestar:
#
#   build.sh <commit> <out>
#
# fetches Lodestar at the commit into work/ (a shallow checkout), installs
# the Zig release its build manifest asks for (minimum_zig_version, the
# one Lodestar's own builds use; zig.sh), fetches hashtree-z, the library's
# SHA-256 binding, at the commit the manifest pins (built with its own
# build.zig, which assembles hashtree), generates
# the type definitions for both forks and presets from the harness types,
# and builds the one driver binary (both forks, both presets: the sizes
# are compile-time, so each preset is its own set of types) against the
# library's modules as the manifest wires them (modules.py), with the
# build options at their defaults. The mode is Lodestar's release build:
# ReleaseSafe for the baseline CPU. The driver is compiled to one object
# and linked once per layout seed by the system's cc with the lld Zig
# ships (its section shuffle), against Zig's compiler-rt built as a
# library the way Zig builds it for an executable (the memory routines
# of a Zig binary are compiler-rt's). Leaves the launchers
# out/<fork>-<seed> and out/<fork>.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
COMMIT="$1"
OUT="$2"

# checkout <repo> <dir> <rev>: a shallow fetch of one revision.
checkout() {
  local repo="$1" dir="$2" rev="$3"
  if [ ! -d "$dir/.git" ]; then
    git init -q "$dir"
    git -C "$dir" remote add origin "$repo"
  fi
  git -C "$dir" fetch -q --depth 1 origin "$rev"
  git -C "$dir" checkout -q FETCH_HEAD
}
mkdir -p work
checkout https://github.com/ChainSafe/lodestar work/lodestar "$COMMIT"
ZIG_VERSION="$(python3 modules.py --zig-version work/lodestar)"
source ./zig.sh
export ZIG_LOCAL_CACHE_DIR="$PWD/work/zig-cache"
read -r HASHTREE_REPO HASHTREE_REV < <(python3 modules.py --dependency work/lodestar hashtree)
checkout "$HASHTREE_REPO" work/hashtree "$HASHTREE_REV"
(cd work/hashtree && zig build -Doptimize=ReleaseFast -Dcpu=baseline "-j$BENCH_JOBS")
# A binding that imports the C declarations as a module gets them
# translated from the header its build installs.
if grep -q '@import("hashtree_c")' work/hashtree/src/root.zig; then
  zig translate-c -lc work/hashtree/zig-out/include/hashtree.h > work/hashtree_c.zig
fi

PAYLOAD="${REAL_DATA:-/srv/benchd/res/real}"
python3 ../convert_foreign.py zig ../../types/fulu/types.go src/gen_fulu.zig --roots FuluBeaconState,ElectraSignedBeaconBlock \
  --preset mainnet="$PAYLOAD/fulu/spec.json" --preset minimal="$PAYLOAD/fulu/minimal/spec.json"
python3 ../convert_foreign.py zig ../../types/gloas/types.go src/gen_gloas.zig --roots GloasBeaconState,GloasSignedBeaconBlock,GloasSignedExecutionPayloadEnvelope \
  --preset mainnet="$PAYLOAD/gloas/spec.json" --preset minimal="$PAYLOAD/gloas/minimal/spec.json"

mapfile -t MODULES < <(python3 modules.py "$PWD/work/lodestar" "$PWD/work/hashtree" "$PWD/work" ssz persistent_merkle_tree)
zig build-obj -OReleaseSafe -mcpu=baseline -lc -fPIC -ffunction-sections "-j$BENCH_JOBS" \
  --dep ssz --dep persistent_merkle_tree -Mroot=src/bench.zig "${MODULES[@]}" "-femit-bin=$PWD/work/bench.o"
zig build-lib -OReleaseFast -mcpu=baseline -fno-builtin -fPIC "-j$BENCH_JOBS" \
  "-Mroot=$ZIG_DIR/lib/compiler_rt.zig" --name compiler_rt "-femit-bin=$PWD/work/libcompiler_rt.a"

# cc finds the linker as ld.lld under a -B directory: Zig's own.
mkdir -p work/bin
printf '#!/bin/sh\nexec zig ld.lld "$@"\n' > work/bin/ld.lld
chmod +x work/bin/ld.lld

mkdir -p "$OUT"
IFS=',' read -r -a SEEDS <<< "${BENCH_SEEDS:-101}"
for seed in "${SEEDS[@]}"; do
  cc -fuse-ld=lld "-B$PWD/work/bin" "-Wl,--shuffle-sections=*=$seed" -o "$OUT/bench-$seed" \
    work/bench.o work/hashtree/zig-out/lib/libhashtree.a work/libcompiler_rt.a
  for fork in fulu gloas; do
    printf '#!/bin/sh\nexec "%s/bench-%s" --fork %s "$@"\n' "$OUT" "$seed" "$fork" > "$OUT/$fork-$seed"
    chmod +x "$OUT/$fork-$seed"
  done
done
for fork in fulu gloas; do
  ln -sf "$fork-${SEEDS[0]}" "$OUT/$fork"
done
