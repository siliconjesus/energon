# energon hub image. Build: podman build -t localhost/energon-hub:latest -f Containerfile .
FROM docker.io/library/golang:1.26 AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /energon-hub ./cmd/energon-hub && \
    mkdir -p /out/downloads && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/downloads/energon-worker-linux-amd64 ./cmd/energon-worker && \
    CGO_ENABLED=0 GOOS=windows go build -trimpath -ldflags="-s -w -H=windowsgui -X main.version=${VERSION}" -o /out/downloads/energon-worker.exe ./cmd/energon-worker && \
    cp deploy/windows/install-worker.ps1 /out/downloads/ && mkdir -m 0775 /data

FROM registry.access.redhat.com/ubi9/ubi-micro:latest
COPY --from=build /energon-hub /usr/local/bin/energon-hub
# Worker binaries and the Windows installer, served at /downloads/ for new machines.
COPY --from=build /out/downloads /downloads
COPY --from=build --chown=1001:0 /data /data
# OpenShift runs containers as a random UID in group 0; /data must be group-writable.
USER 1001
VOLUME /data
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/energon-hub", "-listen", ":8090", "-data", "/data", "-downloads", "/downloads"]
