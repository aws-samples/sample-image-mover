# Build the manager binary
FROM golang:1.25 AS builder
ARG TARGETOS
ARG TARGETARCH
# GOPROXY is overrideable so callers in restricted networks can pass
# `direct` (or a corporate proxy URL) without forking the Dockerfile.
ARG GOPROXY=https://proxy.golang.org,direct

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN GOPROXY=${GOPROXY} go mod download

# Copy the Go source (relies on .dockerignore to filter)
COPY . .

# Build both binaries:
#   /manager — the reconciler (cmd/main.go), default ENTRYPOINT.
#   /worker  — the scale-out worker (cmd/worker/main.go), invoked via
#             `command: ["/worker"]` in the K8s Job pod template the
#             reconciler creates in --execution-mode=scaleout. Shipping
#             both in one image keeps a single chart appVersion / tag
#             driving both binaries (PRD docs/04-prd-scale-out.md §10 S4).
# the GOARCH has no default value to allow the binary to be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} GOPROXY=${GOPROXY} go build -a -o manager cmd/main.go
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} GOPROXY=${GOPROXY} go build -a -o worker cmd/worker/main.go

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
COPY --from=builder /workspace/worker .
USER 65532:65532

ENTRYPOINT ["/manager"]
