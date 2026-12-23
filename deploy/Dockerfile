# The backend with the web app. Build from the root of the repository:
#   docker build -f deploy/Dockerfile -t botless-server .
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY core/go.mod core/go.sum core/
COPY backend/go.mod backend/go.sum backend/
RUN cd backend && go mod download
COPY core core
COPY backend backend
RUN cd backend && go build -trimpath -ldflags "-s -w -extldflags '-Wl,-rpath,/opt/botless'" -o /out/botless-server ./cmd/botless-server \
 && lib="$(go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux)/lib/$(uname -m)-unknown-linux-gnu" \
 && install -m 755 "$lib/libsherpa-onnx-c-api.so" "$lib/libonnxruntime.so" /out/

FROM ubuntu:24.04
# ffmpeg and yt-dlp are for the imports: without them the rest works.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata ffmpeg python3-pip curl bzip2 \
 && pip3 install --no-cache-dir --break-system-packages yt-dlp \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /opt/botless/
COPY deploy/models.sh /opt/botless/models.sh
RUN useradd --system --uid 10001 --home /data botless && mkdir -p /data /models && chown botless /data /models
USER botless
ENV BOTLESS_LISTEN=0.0.0.0:8787 BOTLESS_DATA_DIR=/data BOTLESS_MODELS_DIR=/models
VOLUME ["/data", "/models"]
EXPOSE 8787
HEALTHCHECK --interval=15s --timeout=5s --start-period=60s CMD curl -fsS http://127.0.0.1:8787/healthz || exit 1
# The first start downloads the speech models (about 520 MB).
CMD ["sh", "-c", "/opt/botless/models.sh \"$BOTLESS_MODELS_DIR\" && exec /opt/botless/botless-server"]
