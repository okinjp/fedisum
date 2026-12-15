# syntax=docker/dockerfile:1
# fedisum: static binary on scratch. Build image pinned by digest; the Go
# version matches CI (.github/workflows/ci.yml, SUPPLY_CHAIN.md). Update
# tag and digest together.
#
#   docker build -t fedisum .
#   docker buildx build --platform linux/amd64,linux/arm64 -t fedisum .
ARG GO_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/fedisum ./cmd/fedisum \
 && mkdir -p /out/data /out/tmp && chmod 1777 /out/tmp

FROM scratch
# HTTPS to Misskey servers and LLM APIs. Time zones (TZ=Asia/Tokyo etc.) come
# from time/tzdata embedded in the binary, so no zoneinfo files are copied.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/fedisum /usr/local/bin/fedisum
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /out/tmp /tmp
USER 65532:65532
WORKDIR /data
VOLUME /data
EXPOSE 8080
# serve migrates the database on start. SIGHUP: docker kill -s HUP <name>
ENTRYPOINT ["/usr/local/bin/fedisum"]
CMD ["serve", "-config", "/etc/fedisum/fedisum.json"]
