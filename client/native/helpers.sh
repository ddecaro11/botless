#!/usr/bin/env bash
# Builds the small programs that go next to the client (see internal/helper).
#   native/helpers.sh <output folder>
# On Linux, HELPERS_TARGET=windows builds the Windows ones with MinGW.
set -euo pipefail
out="$(mkdir -p "$1" && cd "$1" && pwd)"
cd "$(dirname "$0")"
ow=third_party/openwhispr
case "${HELPERS_TARGET:-$(uname -s)}" in
Darwin)
  for x in "$ow/macos-meeting-chat.swift:meeting-chat" "$ow/macos-fast-paste.swift:fast-paste" "macos/AppleModel.swift:apple-model"; do
    src="${x%%:*}" name="botless-${x##*:}" flags=()
    [[ $src == macos/* ]] && flags=(-parse-as-library)
    for arch in arm64 x86_64; do
      swiftc -O ${flags[@]+"${flags[@]}"} -target "$arch-apple-macos14.2" "$src" -o "$out/$name-$arch"
    done
    lipo -create "$out/$name-arm64" "$out/$name-x86_64" -output "$out/$name"
    rm "${out:?}/${name:?}-arm64" "${out:?}/${name:?}-x86_64"
  done
  ;;
Linux)
  flags=() libs=(-lX11 -lXtst -lXext -lm)
  [[ -e /usr/include/linux/uinput.h ]] && flags+=(-DHAVE_UINPUT)
  if pkg-config --exists gio-2.0; then
    read -ra c <<<"$(pkg-config --cflags gio-2.0)"
    read -ra l <<<"$(pkg-config --libs gio-2.0)"
    flags+=(-DHAVE_GIO "${c[@]}")
    libs+=("${l[@]}")
  fi
  cc -O2 -w "${flags[@]}" "$ow/linux-fast-paste.c" -o "$out/botless-fast-paste" "${libs[@]}"
  ;;
*) # Windows: MinGW, in MSYS or as a cross compiler
  cc=gcc
  command -v x86_64-w64-mingw32-gcc >/dev/null && cc=x86_64-w64-mingw32-gcc
  $cc -O2 -w -static "$ow/windows-meeting-chat.c" -o "$out/botless-meeting-chat.exe" -lole32 -loleaut32 -luser32 -luuid
  $cc -O2 -w -static "$ow/windows-fast-paste.c" -o "$out/botless-fast-paste.exe" -luser32
  ;;
esac
ls "$out"/botless-*
