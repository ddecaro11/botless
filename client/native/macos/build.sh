#!/usr/bin/env bash
# Builds libbotlessaudio.a (universal: arm64 + x86_64) for the cgo link step.
# Run on macOS with Xcode 15.1+ (macOS 14.2 SDK) before `go build`.
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p build
for arch in arm64 x86_64; do
  swiftc -parse-as-library -emit-library -static -O \
    -module-name BotlessAudio \
    -target "${arch}-apple-macos14.2" \
    SystemAudioTap.swift -o "build/libbotlessaudio-${arch}.a"
done
lipo -create build/libbotlessaudio-arm64.a build/libbotlessaudio-x86_64.a -output build/libbotlessaudio.a
echo "built native/macos/build/libbotlessaudio.a"
