# Image for the five binaries of opengpuaas: the controller, the portal, the
# operator (installed by OLM, docs/olm-packaging.md), hold, the process of
# the allocation pod (internal/controller/allocationpod.go), and attach, the
# helper of the OpenShift AI option (deploy/components/openshift-ai).
# Build with: podman build --build-arg APP_VERSION=<v> --build-arg APP_COMMIT=<sha> -f Containerfile .
# The build runs offline: Go modules are vendored and -mod=vendor is set.

# Stage 1: build the five binaries.
# The build arguments are APP_VERSION and APP_COMMIT: the go-toolset image sets
# an environment variable named VERSION (the Go version) that would shadow a
# build argument of the same name.
# Base: Red Hat UBI 10 Go toolset 1.27.4-1796900342, Go 1.27.4, resolved 11 Dec 2026.
# Newest published toolset: no Go 1.27.5 toolset exists yet (11 Dec 2026). Move to it
# once published (Go 1.27.5 fixes the net/http advisories GO-2026-7049/7051/7052).
# go.mod names toolchain go1.27.5; until the toolset has it, GOTOOLCHAIN=local keeps the
# build on the image's Go and never downloads a toolchain (a disconnected build must not).
# The toolset runs as uid 1001 with a writable /opt/app-root/src.
FROM registry.access.redhat.com/ubi10/go-toolset@sha256:f849d31b244fa3c304a8bc4f0b2138bb4894f442006d2bcc319bd7982fc358b4 AS build

ENV GOTOOLCHAIN=local
ARG APP_VERSION=dev
ARG APP_COMMIT=unknown
# Compile jobs the build may run at once; empty means the Go default (every CPU the build host
# shows). A bounded value keeps the peak memory of the build low on small machines and changes
# nothing in the produced binaries.
ARG BUILD_JOBS=
ENV GOMAXPROCS=${BUILD_JOBS}

WORKDIR /opt/app-root/src
COPY --chown=1001:0 . .

RUN set -eu; \
    mkdir -p /opt/app-root/src/out; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w -X github.com/fwissem/opengpuaas/internal/version.Version=${APP_VERSION} -X github.com/fwissem/opengpuaas/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/controller ./cmd/controller; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w -X github.com/fwissem/opengpuaas/internal/version.Version=${APP_VERSION} -X github.com/fwissem/opengpuaas/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/portal ./cmd/portal; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w -X github.com/fwissem/opengpuaas/internal/version.Version=${APP_VERSION} -X github.com/fwissem/opengpuaas/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/operator ./cmd/operator; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w -X github.com/fwissem/opengpuaas/internal/version.Version=${APP_VERSION} -X github.com/fwissem/opengpuaas/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/attach ./cmd/attach; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w" \
      -o /opt/app-root/src/out/hold ./cmd/hold

# Stage 2: runtime image with no shell, no package manager and no C library.
# Base: Red Hat Hardened Images static (CA certificates, timezone data, a non-root user), tag 1794255913, still the newest on 4 Dec 2026.
FROM registry.access.redhat.com/hi/static@sha256:cac22d5a26d90c14801f8e48cc99dcb8a08f270cdc9ebaa205ac5b29f8a3d2fa

ARG APP_VERSION=dev
ARG APP_COMMIT=unknown

COPY --from=build --chmod=0755 /opt/app-root/src/out/controller /usr/local/bin/controller
COPY --from=build --chmod=0755 /opt/app-root/src/out/portal /usr/local/bin/portal
COPY --from=build --chmod=0755 /opt/app-root/src/out/operator /usr/local/bin/operator
COPY --from=build --chmod=0755 /opt/app-root/src/out/hold /usr/local/bin/hold
COPY --from=build --chmod=0755 /opt/app-root/src/out/attach /usr/local/bin/attach

LABEL org.opencontainers.image.source="https://github.com/fwissem/opengpuaas" \
      org.opencontainers.image.version="${APP_VERSION}" \
      org.opencontainers.image.description="OpenGPUaaS: GPUReservation controller and self-service portal for GPU slices via Dynamic Resource Allocation" \
      org.opencontainers.image.licenses="Apache-2.0"

# The base runs as uid 65532; a numeric USER lets the kubelet verify runAsNonRoot (OpenShift assigns an arbitrary uid anyway).
USER 65532

# The portal Deployment overrides the command to run /usr/local/bin/portal, the
# operator Deployment of the bundle to run /usr/local/bin/operator, the
# controller's allocation pods to run /usr/local/bin/hold, the helper of the
# OpenShift AI option to run /usr/local/bin/attach.
ENTRYPOINT ["/usr/local/bin/controller"]
