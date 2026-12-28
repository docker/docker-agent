#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# Regression: caller arguments such as -n=false must never make prefetch execute a test binary.
mkdir -p "$tmp/probe/scripts"
cp .env.test "$tmp/probe/"
cp scripts/test-env.sh "$tmp/probe/scripts/"
cat > "$tmp/probe/go.mod" <<'GOMOD'
module probe

go 1.24
GOMOD
cat > "$tmp/probe/probe_test.go" <<'GOTEST'
package probe

import (
	"os"
	"testing"
)

func TestProbe(t *testing.T) {
	if err := os.WriteFile(os.Getenv("PROBE_MARKER"), []byte(os.Getenv("OPENAI_API_KEY")), 0o600); err != nil {
		t.Fatal(err)
	}
}
GOTEST
(
	cd "$tmp/probe"
	export GOFLAGS=-json
	export OPENAI_API_KEY=polluted
	export HTTP_PROXY=http://127.0.0.1:1
	export PROBE_MARKER="$tmp/probe/ran"
	# shellcheck source=/dev/null
	. ./scripts/test-env.sh . -n=false -run TestProbe 2>"$tmp/probe/stderr"
	[ ! -s "$tmp/probe/stderr" ]
	[ "${OPENAI_API_KEY}" = "" ]
	if [ "${OS-}" = "Windows_NT" ]; then
		[ "${HTTP_PROXY}" = "" ]
	else
		[ -z "${HTTP_PROXY+x}" ]
	fi
)
[ ! -e "$tmp/probe/ran" ]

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
case "$1" in
  build)
    exit 0
    ;;
  list)
    shift
    for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
      [ "${!name}" = polluted ] || exit 1
    done
    echo "prefetch $*" >> "$CALLS_LOG"
    echo "unexpected stdout"
    echo "unexpected stderr" >&2
    exit "$PREFETCH_STATUS"
    ;;
  test)
    shift
    echo "test${*:+ $*}" >> "$CALLS_LOG"
    while IFS='=' read -r name _; do
      [ -z "$name" ] || [ "${!name-}" = "" ] || exit 1
    done < .env.test
    for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
      if [ "${OS-}" = "Windows_NT" ]; then
        [ "${!name+x}" = "x" ] && [ "${!name}" = "" ] || exit 1
      else
        [ -z "${!name+x}" ] || exit 1
      fi
    done
    [ "$UNRELATED_TEST_ENV" = keep ]
    ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$tmp/go"
export PATH="$tmp:$PATH"
export CALLS_LOG="$tmp/calls"

for status in 0 1; do
  : > "$CALLS_LOG"
  export PREFETCH_STATUS="$status"
  (
    # shellcheck source=/dev/null
    . ./scripts/test-env.sh
    go test
  ) > "$tmp/stdout"
  [ ! -s "$tmp/stdout" ]
  diff -u <(printf 'prefetch -test -- ./...\ntest\n') "$CALLS_LOG"
done

: > "$CALLS_LOG"
export PREFETCH_STATUS=0
(
  export OS=Windows_NT
  # shellcheck source=/dev/null
  . ./scripts/test-env.sh
  go test
) > "$tmp/stdout"
[ ! -s "$tmp/stdout" ]
diff -u <(printf 'prefetch -test -- ./...\ntest\n') "$CALLS_LOG"

: > "$CALLS_LOG"
export PREFETCH_STATUS=0
(
  # shellcheck source=/dev/null
  . ./scripts/test-env.sh -tags=binary_required ./pkg/fuzzy ./e2e/binary/...
  go test
) > "$tmp/stdout"
[ ! -s "$tmp/stdout" ]
diff -u <(printf 'prefetch -test -tags=binary_required -- ./pkg/fuzzy ./e2e/binary/...\ntest\n') "$CALLS_LOG"

# Exercise caller-supplied build flags (including a flag value that looks like a
# `--` delimiter) and -n=false through the Taskfile entry points.
mkdir -p "$tmp/work/scripts" "$tmp/work/.cache/bin"
cp Taskfile.yml .env.test "$tmp/work/"
cp scripts/test-env.sh "$tmp/work/scripts/"
cat > "$tmp/work/.cache/bin/gotestreport" <<'MOCK'
#!/usr/bin/env bash
cat >/dev/null
MOCK
chmod +x "$tmp/work/.cache/bin/gotestreport"

: > "$CALLS_LOG"
RUNNER_TEMP="$tmp" task -d "$tmp/work" test-ci PACKAGES=./e2e/binary/... -- -skip -- -tags=binary_required >/dev/null
diff -u <(printf 'prefetch -test -tags=binary_required -- ./e2e/binary/...\ntest -ldflags=-w -json ./e2e/binary/... -skip -- -tags=binary_required\n') "$CALLS_LOG"

: > "$CALLS_LOG"
task -d "$tmp/work" test -- -tags binary_required -run TestFoo >/dev/null
diff -u <(printf 'prefetch -test -tags binary_required -- ./...\ntest -ldflags=-w ./... -tags binary_required -run TestFoo\n') "$CALLS_LOG"

: > "$CALLS_LOG"
task -d "$tmp/work" test -- -n=false -run TestProbe >/dev/null
diff -u <(printf 'prefetch -test -- ./...\ntest -ldflags=-w ./... -n=false -run TestProbe\n') "$CALLS_LOG"

# Regression: missing .env.test must fail setup and prevent go test from running.
rm "$tmp/work/.env.test"
: > "$CALLS_LOG"
if task -d "$tmp/work" test >/dev/null 2>&1; then
  echo "expected task test to fail when .env.test is missing" >&2
  exit 1
fi
diff -u <(printf 'prefetch -test -- ./...\n') "$CALLS_LOG"

: > "$CALLS_LOG"
if (
  set -euo pipefail
  cd "$tmp/work"
  # shellcheck source=/dev/null
  . ./scripts/test-env.sh || exit 1
  go test
) >/dev/null 2>&1; then
  echo "expected sourcing test-env.sh to fail when .env.test is missing" >&2
  exit 1
fi
diff -u <(printf 'prefetch -test -- ./...\n') "$CALLS_LOG"

echo 'test-env regression tests passed'
