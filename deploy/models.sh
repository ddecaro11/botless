#!/bin/sh
# Downloads the speech models of the server into a folder and checks them.
#   deploy/models.sh <folder>
# The addresses and hashes are those of client/internal/ondevice/catalog.json.
set -eu
dir="${1:?folder}"
mkdir -p "$dir"
tmp="$dir/.download"
get() { # url sha256
  mkdir -p "$tmp"
  echo "scarico ${1##*/}"
  curl -fsSL --retry 3 -o "$tmp/file" "$1"
  echo "$2  $tmp/file" | sha256sum -c - >/dev/null
}
single() { # url sha256 destination
  [ -e "$dir/$3" ] && return
  get "$1" "$2"
  mkdir -p "$(dirname "$dir/$3")"
  mv "$tmp/file" "$dir/$3"
}
archive() { # url sha256 folder
  [ -d "$dir/$3" ] && return
  get "$1" "$2"
  mkdir -p "$tmp/out"
  tar -xjf "$tmp/file" -C "$tmp/out" --strip-components=1
  mv "$tmp/out" "$dir/$3"
  rm -f "$tmp/file"
}
single https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/silero_vad.onnx \
  9e2449e1087496d8d4caba907f23e0bd3f78d91fa552479bb9c23ac09cbb1fd6 vad/silero_vad.onnx
archive https://github.com/k2-fsa/sherpa-onnx/releases/download/speaker-segmentation-models/sherpa-onnx-pyannote-segmentation-3-0.tar.bz2 \
  24615ee884c897d9d2ba09bb4d30da6bb1b15e685065962db5b02e76e4996488 segmentation
single https://github.com/k2-fsa/sherpa-onnx/releases/download/speaker-recongition-models/3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced.onnx \
  53cab20ba8f2eb2f6e2d89ecc18e88ef3222169b61b4419cbc13666744a4574b embedding/campplus.onnx
archive https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8.tar.bz2 \
  a2bc508667e1016024d4a335627c1f3d866a0b9e70a2279fed299b18e756e3d1 asr
rm -rf "${tmp:?}"
