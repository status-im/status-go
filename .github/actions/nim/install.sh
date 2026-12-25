#!/usr/bin/env bash
# Puts a prebuilt, checksum-pinned Nim compiler and nimble on PATH of a GitHub runner.
set -euo pipefail

# The release and the checksums below belong to these versions.
if [ "$NIM_VERSION $NIMBLE_VERSION" != "2.2.12 0.26.1" ]; then
  echo "No pinned downloads for Nim $NIM_VERSION and nimble $NIMBLE_VERSION" >&2
  exit 1
fi
nim_release=2026-09-08-version-2-2-8e8fbf60693418dc95bb0d762fd660231d08a583

case "$RUNNER_OS-$RUNNER_ARCH" in
  Linux-X64)
    nim=linux_x64.tar.xz
    nim_sha256=7df1611449a6842af69322aa2c1206942982650a5f6bc0d37bc8ec109932f638
    nimble=linux_x64.tar.gz
    nimble_sha256=8610ad1758ffe46e4420a725142d4327d4a392a757c53aef14d764e8657f98d6 ;;
  Linux-ARM64)
    nim=linux_arm64.tar.xz
    nim_sha256=3dc04191af72a8310cf1c8ffb6f772cc3716fc5f264bc7c453ab4aecb4085221
    nimble=linux_aarch64.tar.gz
    nimble_sha256=2b0934f813cb4311ff4a99f3f174715a9cdccf6b6e3eaed56fbca20ef809b756 ;;
  macOS-ARM64)
    nim=macosx_arm64.tar.xz
    nim_sha256=130a43eff76c1c3cc78b89329a7efd892c1f65839dbc6d8e53651f3f77516fe5
    nimble=macosx_aarch64.tar.gz
    nimble_sha256=ec27b85cd743dee9814b34811cece487b53cb19a3b696e72c06a9bc4c9a18c42 ;;
  Windows-X64)
    nim=windows_x64.zip
    nim_sha256=dafe9c81f8118fac2e07ee24f3649448a590d8b0f3b55d1a97c66f99035cc8e6
    nimble=windows_x64.zip
    nimble_sha256=e158b8e501f6b1055cc5d4fef742e1eb928b685d67842a7b4e384183079b42f3 ;;
  *)
    echo "No pinned downloads for $RUNNER_OS-$RUNNER_ARCH" >&2
    exit 1 ;;
esac

temp="$RUNNER_TEMP"
[ "$RUNNER_OS" != Windows ] || temp="$(cygpath -u "$temp")"
tools="$temp/nim-toolchain"
sha256=(sha256sum)
[ "$RUNNER_OS" != macOS ] || sha256=(shasum -a 256)

fetch() { # <url> <sha256> <directory>
  local file="$temp/${1##*/}"
  curl -sSfL --retry 5 --retry-all-errors -o "$file" "$1"
  echo "$2  $file" | "${sha256[@]}" -c -
  mkdir -p "$3"
  case "$file" in
    # Git Bash on a Windows runner may have no unzip.
    *.zip) 7z x -bso0 -bsp0 "-o$(cygpath -w "$3")" "$(cygpath -w "$file")" ;;
    *) tar -xf "$file" -C "$3" ;;
  esac
  rm "$file"
}

fetch "https://github.com/nim-lang/nightlies/releases/download/$nim_release/nim-$NIM_VERSION-$nim" \
  "$nim_sha256" "$tools"
fetch "https://github.com/nim-lang/nimble/releases/download/v$NIMBLE_VERSION/nimble-$nimble" \
  "$nimble_sha256" "$tools/nimble"

# Nim ships an older nimble next to the compiler; the path added last comes first.
for dir in "$tools/nim-$NIM_VERSION/bin" "$tools/nimble"; do
  [ "$RUNNER_OS" != Windows ] || dir="$(cygpath -w "$dir")"
  echo "$dir" >> "$GITHUB_PATH"
done
