# Build with podman:
#   podman build -t little-wisdom:dev .
#   podman build --platform linux/amd64,linux/arm64 --manifest little-wisdom:dev .
#
# The binary is pure Go (no cgo), so the builder cross-compiles for the
# target architecture and multi-arch builds need no emulation.

ARG GO_VERSION=1.27

FROM --platform=$BUILDPLATFORM docker.io/library/golang:${GO_VERSION} AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# timetzdata embeds the time zone database, so devices.timezone works in an
# image without /usr/share/zoneinfo.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -tags timetzdata -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/little-wisdom ./cmd/little-wisdom && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/devsim ./cmd/devsim && \
    mkdir -p /out/data

FROM scratch
ARG VERSION=dev
LABEL org.opencontainers.image.title="little-wisdom" \
      org.opencontainers.image.description="Voice assistant server for Xiaozhi-protocol devices such as Coglet" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.source="https://github.com/xphyr/little-wisdom-server"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/little-wisdom /out/devsim /usr/local/bin/
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
ENV LW_CONFIG=/etc/little-wisdom/config.jsonc
VOLUME /data
# 8000: devices (OTA, WebSocket, vision). 8081: admin (keep private).
EXPOSE 8000 8081
ENTRYPOINT ["/usr/local/bin/little-wisdom"]
CMD ["serve"]
