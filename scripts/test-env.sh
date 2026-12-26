# shellcheck shell=sh
# Keep the caller's proxy available for module downloads, including on CI.
go mod download || echo "test-env: go mod download failed; continuing with cached modules" >&2

# Empty assignments also override differently cased proxy names on Windows.
set -a
# shellcheck source=/dev/null
. ./.env.test && set +a
