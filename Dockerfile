# syntax=docker/dockerfile:1.7
# Hardened image: static binary on scratch, runs as 65532, read-only root.
# Built by uug-ai/workflows release-create (hardened, profile standalone).
# State (checkpoint, recordings waiting for upload, upload resume state, the
# Owlet refresh token) lives in /data: mount a volume there so it survives
# restarts. The cameras stream over the LAN (TUTK, UDP): run the container on
# the cameras' network, e.g. with --network host.

FROM golang:1.26.12-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0 AS builder

ENV GOTOOLCHAIN=local

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd/ ./cmd/
COPY internal/ ./internal/
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    test "$(go env GOVERSION)" = go1.26.12 && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build \
    -mod=readonly -trimpath -buildvcs=false \
    -tags timetzdata,netgo \
    -ldflags "-w -buildid= -X main.version=${VERSION}" \
    -o /out/main ./cmd/babycam
RUN install -d -m 0755 /out/runtime /out/runtime/etc /out/runtime/etc/ssl /out/runtime/etc/ssl/certs && \
    install -m 0444 /etc/ssl/certs/ca-certificates.crt /out/runtime/etc/ssl/certs/ca-certificates.crt && \
    install -d -m 0755 /out/data

FROM builder AS test
RUN --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    test -z "$(gofmt -l cmd internal)" && \
    go vet -tags=timetzdata,netgo ./... && \
    go test -p=1 -mod=readonly -tags=timetzdata,netgo ./... && \
    CGO_ENABLED=1 go test -p=1 -race -mod=readonly -tags=timetzdata,netgo ./... && \
    /out/main version && \
    go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -tags=timetzdata,netgo ./... && \
    go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -mode=binary /out/main

FROM scratch
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED
LABEL org.opencontainers.image.title="babycam" \
      org.opencontainers.image.description="Brings Owlet baby cameras into Kerberos Hub: live view, recordings and sock vitals" \
      org.opencontainers.image.source="https://github.com/uug-ai/babycam" \
      org.opencontainers.image.vendor="UUG.AI" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.created="${CREATED}"
COPY --from=builder --chown=0:0 /out/runtime/ /
COPY --from=builder --chown=0:0 --chmod=0555 /out/main /app/main
# The only writable path; a volume mounted here keeps the runtime user's
# ownership.
COPY --from=builder --chown=65532:65532 /out/data /data

ENV BABYCAM_DATA_DIR=/data
VOLUME ["/data"]

USER 65532:65532
WORKDIR /app

# Runs `babycam run`: serves the Owlet cameras' live view in Hub, records and
# uploads clips, and polls the sock. No ports are served.
ENTRYPOINT ["/app/main"]
