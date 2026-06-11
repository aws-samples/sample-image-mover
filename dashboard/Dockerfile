# Multi-stage build for the Image Mover Dashboard.
#
# Stage 1 (frontend-builder): npm + Vite produce the static SPA
# bundle in /frontend/dist. We copy only package.json + lockfile
# first so a code-only change doesn't bust the npm install layer.
#
# Stage 2 (go-builder): build the Go backend binary, reusing the
# operator's go.mod. The .dockerignore at the repo root keeps the
# build context lean.
#
# Stage 3 (runtime): distroless:nonroot. The backend serves both the
# JSON API and the static frontend bundle from /static via the
# --static-dir flag set by the Helm chart.

FROM node:22-alpine AS frontend-builder
WORKDIR /frontend
COPY dashboard/frontend/package.json dashboard/frontend/package-lock.json ./
RUN npm ci
COPY dashboard/frontend/ ./
RUN npm run build

FROM golang:1.25 AS go-builder
ARG TARGETOS
ARG TARGETARCH
ARG GOPROXY=https://proxy.golang.org,direct
# DASHBOARD_VERSION is stamped into main.version. Defaults to "dev"
# when the build arg isn't provided (e.g. ad-hoc `docker build`);
# the Makefile passes the chart's appVersion for release builds.
ARG DASHBOARD_VERSION=dev

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN GOPROXY=${GOPROXY} go mod download

COPY . .

# Output binary name avoids the `dashboard/` directory in the build
# context (would collide and fail with "build output already exists
# and is a directory"). Renamed to dashboard-server.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} GOPROXY=${GOPROXY} \
    go build -a -ldflags "-X main.version=${DASHBOARD_VERSION}" \
    -o /workspace/bin/dashboard-server ./dashboard/backend

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=go-builder /workspace/bin/dashboard-server /dashboard-server
COPY --from=frontend-builder /frontend/dist /static
USER 65532:65532

ENTRYPOINT ["/dashboard-server"]
