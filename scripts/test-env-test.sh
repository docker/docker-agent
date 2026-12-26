#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
  export "$name=polluted"
done
export UNRELATED_TEST_ENV=keep
while IFS='=' read -r name _; do
  [ -z "$name" ] || export "$name=polluted"
done < .env.test

cat > "$tmp/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  'mod download')
    for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
      [ "${!name}" = polluted ] || exit 1
    done
    echo download
    exit "$DOWNLOAD_STATUS"
    ;;
  test)
    while IFS='=' read -r name _; do
      [ -z "$name" ] || [ "${!name}" = "" ] || exit 1
    done < .env.test
    for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
      [ "${!name-}" = "" ] || exit 1
    done
    [ "$UNRELATED_TEST_ENV" = keep ]
    echo test
    ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$tmp/go"
export PATH="$tmp:$PATH"

for status in 0 1; do
  export DOWNLOAD_STATUS="$status"
  (
    # shellcheck source=/dev/null
    . ./scripts/test-env.sh
    go test
  ) > "$tmp/calls"
  diff -u <(printf 'download\ntest\n') "$tmp/calls"
done

echo 'test-env regression tests passed'
