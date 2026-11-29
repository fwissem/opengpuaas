# Image for the three binaries of dra-gpu-portal: the controller, the portal and
# the operator (installed by OLM, docs/olm-packaging.md).
# Build with: podman build --build-arg APP_VERSION=<v> --build-arg APP_COMMIT=<sha> -f Containerfile .
# The build runs offline: Go modules are vendored and -mod=vendor is set.

# Stage 1: build the three binaries.
# The build arguments are APP_VERSION and APP_COMMIT: the go-toolset image sets
# an environment variable named VERSION (the Go version) that would shadow a
# build argument of the same name.
# Base: Red Hat UBI 10 Go toolset, Go 1.27.4, resolved 27 Nov 2026.
# The toolset runs as uid 1001 with a writable /opt/app-root/src.
FROM registry.access.redhat.com/ubi10/go-toolset@sha256:b9f867772f02ef0c8167b1ac327b615c9c6b06be16f5a42ea322597633d1d25e AS build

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
      -ldflags "-s -w -X github.com/fwissem/dra-gpu-portal/internal/version.Version=${APP_VERSION} -X github.com/fwissem/dra-gpu-portal/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/controller ./cmd/controller; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w -X github.com/fwissem/dra-gpu-portal/internal/version.Version=${APP_VERSION} -X github.com/fwissem/dra-gpu-portal/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/portal ./cmd/portal; \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=vendor go build -trimpath \
      -ldflags "-s -w -X github.com/fwissem/dra-gpu-portal/internal/version.Version=${APP_VERSION} -X github.com/fwissem/dra-gpu-portal/internal/version.Commit=${APP_COMMIT}" \
      -o /opt/app-root/src/out/operator ./cmd/operator

# Stage 2: runtime image with no shell and no package manager.
# Base: Red Hat UBI 9 micro, resolved 27 Nov 2026.
FROM registry.access.redhat.com/ubi9/ubi-micro@sha256:dbd325b96bcd432dd42816d31412bdf1dc0fb973b79ed310344bc23c76c068db

ARG APP_VERSION=dev
ARG APP_COMMIT=unknown

# OpenShift assigns an arbitrary uid under the restricted SCC. USER 1001 is a
# numeric non-root user, so runAsNonRoot can be verified by the kubelet.
COPY --from=build --chmod=0755 /opt/app-root/src/out/controller /usr/local/bin/controller
COPY --from=build --chmod=0755 /opt/app-root/src/out/portal /usr/local/bin/portal
COPY --from=build --chmod=0755 /opt/app-root/src/out/operator /usr/local/bin/operator

LABEL org.opencontainers.image.source="https://github.com/fwissem/dra-gpu-portal" \
      org.opencontainers.image.version="${APP_VERSION}" \
      org.opencontainers.image.description="DRA GPU Portal: GPUAssignment controller and self-service portal for GPU slices via Dynamic Resource Allocation" \
      org.opencontainers.image.licenses="Apache-2.0"

USER 1001

# The portal Deployment overrides the command to run /usr/local/bin/portal, the
# operator Deployment of the bundle to run /usr/local/bin/operator.
ENTRYPOINT ["/usr/local/bin/controller"]
