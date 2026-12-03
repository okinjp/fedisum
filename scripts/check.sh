#!/bin/sh
# Local / CI checks. Requires Go >= 1.26 (modernc deps).
set -eu
go mod verify
test -z "$(gofmt -l .)" || { gofmt -l .; echo "gofmt needed"; exit 1; }
go vet ./...
go test -race ./... 2>/dev/null || go test ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/fedisum ./cmd/fedisum
sha256sum dist/fedisum
