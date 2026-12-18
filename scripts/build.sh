#!/usr/bin/env bash
set -euo pipefail

GIT_TAG="${GIT_TAG:-$(git describe --tags --exact-match 2>/dev/null || echo dev)}"
GIT_COMMIT="${GIT_COMMIT:-dev}"

STRIP_FLAGS="-s -w "
if [ "${DEBUG_BUILD:-}" = "1" ]; then
  STRIP_FLAGS=""
fi

LDFLAGS="${STRIP_FLAGS}-X \"github.com/docker/docker-agent/pkg/version.Version=${GIT_TAG}\" -X \"github.com/docker/docker-agent/pkg/version.Commit=${GIT_COMMIT}\""

BINARY_NAME="docker-agent"
case "$OSTYPE" in
  msys*|cygwin*) BINARY_NAME="${BINARY_NAME}.exe" ;;
esac

go build -ldflags "$LDFLAGS" -o "./bin/${BINARY_NAME}" ./main.go
echo "Built ./bin/${BINARY_NAME}"

if [ "${CI:-}" != "true" ]; then
  ln -sf "$(pwd)/bin/${BINARY_NAME}" "${HOME}/bin/${BINARY_NAME}" 2>/dev/null || true
fi
