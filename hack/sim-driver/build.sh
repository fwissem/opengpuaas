#!/usr/bin/env bash
# Build (and optionally push) the simulated DRA driver image.
# Usage: build.sh [--no-push] <image-ref> [driver-version]
set -euo pipefail

NO_PUSH=0
ARGS=()
for a in "$@"; do
  case "$a" in
    --no-push) NO_PUSH=1 ;;
    -h|--help) sed -n '2,3p' "$0"; exit 0 ;;
    *) ARGS+=("$a") ;;
  esac
done

if [ "${#ARGS[@]}" -lt 1 ] || [ "${#ARGS[@]}" -gt 2 ]; then
  echo "usage: $0 [--no-push] <image-ref> [driver-version]" >&2
  exit 2
fi
IMAGE="${ARGS[0]}"
VERSION="${ARGS[1]:-v0.5.0}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

BUILD_ARGS=(--build-arg "DRIVER_VERSION=${VERSION}")
if [ "$VERSION" != "v0.5.0" ]; then
  if [ -z "${DRIVER_SHA256:-}" ]; then
    echo "driver version ${VERSION} needs DRIVER_SHA256 set in the environment" >&2
    exit 2
  fi
  BUILD_ARGS+=(--build-arg "DRIVER_SHA256=${DRIVER_SHA256}")
fi

echo "[1/2] building ${IMAGE} (driver ${VERSION})"
podman build --file "${HERE}/Containerfile" "${BUILD_ARGS[@]}" --tag "${IMAGE}" "${HERE}"

if [ "$NO_PUSH" -eq 1 ]; then
  echo "[2/2] push skipped (--no-push)"
  exit 0
fi

DIGESTFILE="$(mktemp)"
trap 'rm -f "$DIGESTFILE"' EXIT
echo "[2/2] pushing ${IMAGE}"
podman push --digestfile "$DIGESTFILE" "${IMAGE}"
echo "pushed digest: $(cat "$DIGESTFILE")"
