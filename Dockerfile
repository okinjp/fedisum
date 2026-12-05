# syntax=docker/dockerfile:1
# fedisum: static binary on scratch. Build image pinned by digest, same as
# .gitlab-ci.yml (SUPPLY_CHAIN.md). Update tag and digest together.
#
#   docker build -t fedisum .
#   docker buildx build --platform linux/amd64,linux/arm64 -t fedisum .
ARG GO_IMAGE=golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34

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
 && mkdir -p /out/data /out/zoneinfo /out/tmp && chmod 1777 /out/tmp \
 && cp "$(go env GOROOT)/lib/time/zoneinfo.zip" /out/zoneinfo/

FROM scratch
# HTTPS to Misskey servers and LLM APIs; time zones for TZ=Asia/Tokyo etc.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/zoneinfo/zoneinfo.zip /usr/local/share/zoneinfo.zip
COPY --from=build /out/fedisum /usr/local/bin/fedisum
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /out/tmp /tmp
ENV ZONEINFO=/usr/local/share/zoneinfo.zip
USER 65532:65532
WORKDIR /data
VOLUME /data
EXPOSE 8080
# serve migrates the database on start. SIGHUP: docker kill -s HUP <name>
ENTRYPOINT ["/usr/local/bin/fedisum"]
CMD ["serve", "-config", "/etc/fedisum/fedisum.json"]
