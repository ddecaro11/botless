#!/usr/bin/env bash
# Prints the licences of everything that ends up in the packages.
set -euo pipefail
cd "$(dirname "$0")/.."
cat <<'EOF'
Botless contiene software di altri autori, con le licenze riportate qui sotto.

I modelli scaricati dall'app hanno le loro licenze, indicate accanto a ognuno:
Parakeet v3 (NVIDIA, CC-BY-4.0), Whisper (OpenAI, MIT), Silero VAD (MIT),
pyannote segmentation 3.0 (MIT), 3D-Speaker CAM++ (Apache-2.0).
Per i riassunti sul computer l'app scarica llama.cpp (MIT).

EOF
one() {
  printf '\n%s\n%s\n\n' "================================================================" "$1"
  cat "$2"
}
one "OpenWhispr: programmi per la chat e per incollare" native/third_party/openwhispr/LICENSE
one "ONNX Runtime (Microsoft)" packaging/onnxruntime.LICENSE
go list -deps -f '{{with .Module}}{{if .Dir}}{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}' . ./cmd/botless | sort -u | tr '\\' / | while IFS='|' read -r name dir; do
  case $name in botless/client* | github.com/ddecaro11/*) continue ;; esac
  for f in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE*; do
    if [[ -f $f ]]; then one "$name" "$f"; fi
  done
done
