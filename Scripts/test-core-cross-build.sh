#!/usr/bin/env bash
# Cross-builds the Go mail core with cgo for the targets a non-Apple shell would link (issue #33, AR-14): the C
# library of Services/PlainpostGo/core/cmd/libplainpostcore (the entry Scripts/build-core.sh builds as an archive for
# Apple) and the core's packages, for
#
#   android/arm64    a c-shared library (.so); zig target aarch64-linux-musl, GOOS=android (see "Android" below)
#   windows/amd64    a c-archive (.a); zig target x86_64-windows-gnu
#
#   Scripts/test-core-cross-build.sh                      both targets
#   Scripts/test-core-cross-build.sh android/arm64        one target (also: windows/amd64)
#   Scripts/test-core-cross-build.sh --toolchain-only     download and verify zig, build nothing
#
# It exits non-zero after trying every target, naming each failure ("FAILED: <target>: <step>"). It needs go, curl,
# tar and sha256sum/shasum; it needs no sudo and no Android NDK or MinGW.
#
# Toolchain: zig $ZIG_VERSION (pinned below, with the SHA-256 of each host's tarball from
# ziglang.org/download/index.json), downloaded once into
# ${PLAINPOST_TOOLCHAIN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/plainpost/toolchains}, verified against the pinned
# checksum before it is unpacked, and reused when present. `zig cc` is the C compiler cgo uses.
#
# Build tags: the Apple build's "libsqlite3 sqlite_omit_load_extension" links the platform SQLite. There is none to
# link for these targets (no sqlite3.h, no libsqlite3), so they build mattn/go-sqlite3's bundled amalgamation with
# "sqlite_fts5 sqlite_omit_load_extension": the core's search needs FTS5, which the amalgamation only has with
# sqlite_fts5 (core/store/sqlite fails its first open without it).
#
# Android: Go has no -buildmode=c-archive for android ("not supported on android/arm64"); an Android shell loads a
# c-shared .so, so that is what is built. zig ships no bionic (the NDK's libc), so there is no aarch64-linux-android
# sysroot to compile against without the NDK. The library is compiled with zig's aarch64-linux-musl target instead and
# Go is told GOOS=android, so Go builds its android code paths and the C that cgo compiles (SQLite's amalgamation and
# the runtime's cgo glue) uses no bionic-only API. Two bionic-only things have stand-ins in a temp dir: runtime/cgo's
# android glue uses <android/log.h> and -llog (the script supplies that header and a do-nothing liblog.a), and the
# "netgo" tag keeps package net off its cgo resolver, whose getnameinfo call is typed for bionic and does not compile
# against musl. This proves the Go sources, the tags and cgo build for android/arm64; it does not link against bionic.
# The Android shell's own pipeline builds the shipped .so with the NDK's clang, without the stand-ins.
#
# Scripts/test-contracts.sh runs it as its "core-cross-build" step. A Linux build machine runs it on demand.
set -euo pipefail

root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
module="$root/Services/PlainpostGo"
package="./core/cmd/libplainpostcore"
tags="sqlite_fts5 sqlite_omit_load_extension"

ZIG_VERSION="0.16.0"
# host (zig's "<arch>-<os>") -> SHA-256 of zig-<host>-<ZIG_VERSION>.tar.xz, from ziglang.org/download/index.json.
zig_sha256() {
  case "$1" in
    x86_64-linux) echo "70e49664a74374b48b51e6f3fdfbf437f6395d42509050588bd49abe52ba3d00" ;;
    aarch64-linux) echo "ea4b09bfb22ec6f6c6ceac57ab63efb6b46e17ab08d21f69f3a48b38e1534f17" ;;
    aarch64-macos) echo "b23d70deaa879b5c2d486ed3316f7eaa53e84acf6fc9cc747de152450d401489" ;;
    x86_64-macos) echo "0387557ed1877bc6a2e1802c8391953baddba76081876301c522f52977b52ba7" ;;
    *) return 1 ;;
  esac
}

targets=()
toolchain_only=0
for arg in "$@"; do
  case "$arg" in
    android/arm64 | windows/amd64) targets+=("$arg") ;;
    --toolchain-only) toolchain_only=1 ;;
    -h | --help) awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"; exit 0 ;;
    *) echo "usage: $0 [android/arm64] [windows/amd64] [--toolchain-only]" >&2; exit 2 ;;
  esac
done
[ "${#targets[@]}" -gt 0 ] || targets=(android/arm64 windows/amd64)

command -v go >/dev/null || { echo "test-core-cross-build.sh: go isn't on PATH" >&2; exit 1; }
command -v curl >/dev/null || { echo "test-core-cross-build.sh: curl isn't on PATH" >&2; exit 1; }
sha256_of() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) host=x86_64-linux ;;
  Linux-aarch64 | Linux-arm64) host=aarch64-linux ;;
  Darwin-arm64) host=aarch64-macos ;;
  Darwin-x86_64) host=x86_64-macos ;;
  *) echo "test-core-cross-build.sh: no pinned zig for $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac
expected="$(zig_sha256 "$host")"

cache="${PLAINPOST_TOOLCHAIN_CACHE:-${XDG_CACHE_HOME:-${HOME:?HOME is not set}/.cache}/plainpost/toolchains}"
zig_dir="$cache/zig-$host-$ZIG_VERSION"
zig="$zig_dir/zig"

scratch="$(mktemp -d "${TMPDIR:-/tmp}/plainpost-cross-build.XXXXXX")"
trap 'rm -rf "$scratch"' EXIT

install_zig() {
  local tarball="zig-$host-$ZIG_VERSION.tar.xz" url actual
  url="https://ziglang.org/download/$ZIG_VERSION/$tarball"
  mkdir -p "$cache"
  echo "test-core-cross-build.sh: downloading $url"
  curl -fsSL --retry 3 -o "$scratch/$tarball" "$url" || { echo "FAILED: toolchain: download of $url" >&2; exit 1; }
  actual="$(sha256_of "$scratch/$tarball")"
  if [ "$actual" != "$expected" ]; then
    echo "FAILED: toolchain: $tarball has SHA-256 $actual, pinned $expected" >&2
    exit 1
  fi
  mkdir "$scratch/unpack"
  tar -xJf "$scratch/$tarball" -C "$scratch/unpack"
  # Unpack beside the final place, then rename: a concurrent run or a crash never leaves a half-unpacked toolchain.
  rm -rf "$zig_dir.partial.$$"
  mv "$scratch/unpack/zig-$host-$ZIG_VERSION" "$zig_dir.partial.$$"
  rm -rf "$zig_dir"
  mv "$zig_dir.partial.$$" "$zig_dir"
}

if [ ! -x "$zig" ] || [ "$("$zig" version 2>/dev/null || true)" != "$ZIG_VERSION" ]; then install_zig; fi
echo "test-core-cross-build.sh: zig $("$zig" version) ($host)"
[ "$toolchain_only" = 0 ] || exit 0

# cgo takes CC as one command, so each target gets a wrapper script around `zig cc`. -fno-sanitize=undefined: zig's
# default UBSan in debug builds needs a runtime library the library doesn't link; the core is built as -O2 release
# code, as the shells ship it.
make_cc() { # make_cc <name> <zig target> [extra flags...]
  local name="$1" target="$2"
  shift 2
  mkdir -p "$scratch/bin"
  printf '#!/bin/sh\nexec "%s" cc -target %s -fno-sanitize=undefined %s "$@"\n' "$zig" "$target" "$*" >"$scratch/bin/$name"
  chmod +x "$scratch/bin/$name"
}

failed=0
fail() { echo "FAILED: $1: $2" >&2; failed=1; }

build_target() { # build_target <goos/goarch>
  local target="$1" goos goarch zig_target cc_flags="" ld_flags="" target_tags="$tags" mode library name out
  goos="${target%/*}"
  goarch="${target#*/}"
  name="cc-${target//\//-}"
  out="$scratch/out-${target//\//-}"
  mkdir -p "$out"
  case "$target" in
    android/arm64)
      zig_target="aarch64-linux-musl"
      mode="c-shared"
      library="libplainpostgocore.so"
      target_tags="$tags netgo"
      mkdir -p "$scratch/android-stub/android" "$scratch/android-stub/lib"
      cat >"$scratch/android-stub/android/log.h" <<'HEADER'
enum { ANDROID_LOG_FATAL = 7 };
int __android_log_write(int priority, const char *tag, const char *text);
HEADER
      echo 'int __android_log_write(int priority, const char *tag, const char *text) { (void)priority; (void)tag; (void)text; return 0; }' \
        >"$scratch/android-stub/log.c"
      "$zig" cc -target "$zig_target" -c "$scratch/android-stub/log.c" -o "$scratch/android-stub/log.o" &&
        "$zig" ar rcs "$scratch/android-stub/lib/liblog.a" "$scratch/android-stub/log.o" ||
        { fail "$target" "building the liblog stand-in"; return; }
      cc_flags="-isystem $scratch/android-stub"
      ld_flags="-L$scratch/android-stub/lib"
      ;;
    windows/amd64)
      zig_target="x86_64-windows-gnu"
      mode="c-archive"
      library="libplainpostgocore.a"
      ;;
  esac
  make_cc "$name" "$zig_target" "$cc_flags"
  echo "test-core-cross-build.sh: $target: $mode (zig target $zig_target, tags \"$target_tags\")"
  (
    cd "$module"
    CGO_ENABLED=1 GOOS="$goos" GOARCH="$goarch" CC="$scratch/bin/$name" CXX="$scratch/bin/$name" GOFLAGS= \
      CGO_CFLAGS="-O2 -g" CGO_LDFLAGS="$ld_flags" \
      go build -buildmode="$mode" -trimpath -tags "$target_tags" -o "$out/$library" "$package"
  ) || { fail "$target" "go build -buildmode=$mode $package"; return; }
  [ -s "$out/$library" ] || { fail "$target" "$library is missing or empty"; return; }
  # The ABI header must agree with what cgo exported (Scripts/build-core.sh does the same for the Apple slices).
  "$scratch/bin/$name" -c -Werror -x c -o "$scratch/header-check.o" \
    -I "$module/core/cmd/libplainpostcore" "$out/${library%.*}.h" ||
    { fail "$target" "cgo's export header disagrees with pp_core.h"; return; }
  echo "test-core-cross-build.sh: $target: core packages"
  (
    cd "$module"
    CGO_ENABLED=1 GOOS="$goos" GOARCH="$goarch" CC="$scratch/bin/$name" CXX="$scratch/bin/$name" GOFLAGS= \
      CGO_LDFLAGS="$ld_flags" go build -trimpath -tags "$target_tags" ./core/...
  ) || { fail "$target" "go build ./core/..."; return; }
  echo "test-core-cross-build.sh: $target: ok ($library, $(wc -c <"$out/$library" | tr -d ' ') bytes)"
}

for target in "${targets[@]}"; do build_target "$target"; done
[ "$failed" = 0 ] || { echo "test-core-cross-build.sh: a target failed to build" >&2; exit 1; }
echo "test-core-cross-build.sh: ${targets[*]} built with zig $ZIG_VERSION"
