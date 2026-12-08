#!/bin/sh
# Build the hub and workers (Linux + Windows) into bin/. Uses a local Go if
# there is one, else the golang container image.
set -eu
cd "$(dirname "$0")/.."
version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
ld="-s -w -X main.version=$version"
run() {
	if command -v go >/dev/null 2>&1; then
		sh -c "$1"
	else
		podman volume exists energon-gomod || podman volume create energon-gomod >/dev/null
		podman run --rm -v "$PWD":/src:Z -v energon-gomod:/go/pkg/mod -w /src docker.io/library/golang:1.26 sh -c "$1"
	fi
}
run "go vet ./... && GOOS=windows go vet ./... && go test ./... && \
  CGO_ENABLED=0 go build -trimpath -ldflags='$ld' -o bin/ ./cmd/... && \
  CGO_ENABLED=0 GOOS=windows go build -trimpath -ldflags='$ld -H=windowsgui' -o bin/energon-worker.exe ./cmd/energon-worker"
ls -l bin/
