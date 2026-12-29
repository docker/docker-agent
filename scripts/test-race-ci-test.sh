#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/bin"

cat > "$TMP/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s GOMAXPROCS=%s\n' "$*" "${GOMAXPROCS-unset}" >> "$MOCK_DIR/calls"
generator=github.com/docker/docker-agent/sdk/typescript/gen
if [ "$1" = list ]; then
  case "$SCENARIO" in
    discovery-failure) echo "$generator"; exit 1 ;;
    empty) exit 0 ;;
    missing) printf 'example/one\nexample/two\n'; exit 0 ;;
    duplicate) printf 'example/one\n%s\n%s\n' "$generator" "$generator"; exit 0 ;;
    target-only) echo "$generator"; exit 0 ;;
    *) printf 'example/one\n%s\nexample/two\n' "$generator"; exit 0 ;;
  esac
fi

wait_for_file() {
  local target=$1 i=0
  while [ ! -e "$target" ]; do
    i=$((i + 1))
    if [ "$i" -ge 200 ]; then
      echo "timed out waiting for $target" >&2
      exit 1
    fi
    sleep 0.01
  done
}

if [[ "$*" == *example/one* ]]; then
  echo ordinary-1
  if [ "$SCENARIO" = success ]; then
    : > "$MOCK_DIR/others-started"
    wait_for_file "$MOCK_DIR/gen-started"
  fi
  echo ordinary-2
  if [ "$SCENARIO" = cancel-generator ]; then
    : > "$MOCK_DIR/others-done"
    exit 0
  fi
  if [ "$SCENARIO" = fail-ordinary ] || [ "$SCENARIO" = fail-both ]; then exit 1; fi
elif [[ "$*" == *"$generator"* ]]; then
  echo generator-1
  if [ "$SCENARIO" = success ]; then
    : > "$MOCK_DIR/gen-started"
    wait_for_file "$MOCK_DIR/others-started"
  elif [ "$SCENARIO" = cancel-generator ]; then
    sleep 60 &
    child_pid=$!
    printf '%s\n' "$child_pid" > "$MOCK_DIR/gen-child.pid.tmp"
    mv "$MOCK_DIR/gen-child.pid.tmp" "$MOCK_DIR/gen-child.pid"
    wait "$child_pid"
  fi
  echo generator-2
  if [ "$SCENARIO" = fail-generator ] || [ "$SCENARIO" = fail-both ]; then exit 1; fi
fi
MOCK
chmod +x "$TMP/bin/go"
export PATH="$TMP/bin:$PATH" MOCK_DIR="$TMP" GOMAXPROCS=7

run_case() {
  local scenario=$1 expected=$2 status=0
  : > "$TMP/calls"
  rm -f "$TMP/others-started" "$TMP/gen-started"
  SCENARIO="$scenario" bash "$ROOT/scripts/test-race-ci.sh" > "$TMP/output" 2>&1 || status=$?
  if [ "$expected" = success ] && [ "$status" -ne 0 ]; then
    echo "$scenario unexpectedly failed" >&2; cat "$TMP/output" >&2; exit 1
  fi
  if [ "$expected" = failure ] && [ "$status" -eq 0 ]; then
    echo "$scenario unexpectedly succeeded" >&2; exit 1
  fi
}

assert_both_calls() {
  head -n 1 "$TMP/calls" > "$TMP/actual-list"
  head -n 1 "$TMP/expected" > "$TMP/expected-list"
  diff -u "$TMP/expected-list" "$TMP/actual-list"

  tail -n +2 "$TMP/calls" | sort > "$TMP/actual-tests"
  tail -n +2 "$TMP/expected" | sort > "$TMP/expected-tests"
  diff -u "$TMP/expected-tests" "$TMP/actual-tests"
}

cat > "$TMP/expected" <<'EOF'
list -race ./... GOMAXPROCS=7
test -race -shuffle=on -count=1 example/one example/two GOMAXPROCS=7
test -race -shuffle=on -count=1 github.com/docker/docker-agent/sdk/typescript/gen GOMAXPROCS=1
EOF

cat > "$TMP/expected-output" <<'EOF'
ordinary-1
ordinary-2
generator-1
generator-2
EOF

run_case success success
assert_both_calls
diff -u "$TMP/expected-output" "$TMP/output"

for scenario in discovery-failure empty missing duplicate target-only; do
  run_case "$scenario" failure
  head -n 1 "$TMP/expected" > "$TMP/expected-calls"
  diff -u "$TMP/expected-calls" "$TMP/calls"
done

for scenario in fail-ordinary fail-generator fail-both; do
  run_case "$scenario" failure
  assert_both_calls
  diff -u "$TMP/expected-output" "$TMP/output"
done

wait_for_path() {
  local target=$1 i=0
  while [ ! -e "$target" ]; do
    i=$((i + 1))
    if [ "$i" -ge 200 ]; then
      echo "timed out waiting for $target" >&2
      return 1
    fi
    sleep 0.01
  done
}

rm -f "$TMP/others-done" "$TMP/gen-child.pid" "$TMP/gen-child.pid.tmp"
SCENARIO=cancel-generator bash "$ROOT/scripts/test-race-ci.sh" > "$TMP/output" 2>&1 &
script_pid=$!

if ! wait_for_path "$TMP/others-done" || ! wait_for_path "$TMP/gen-child.pid"; then
  kill -TERM "$script_pid" 2>/dev/null || true
  wait "$script_pid" 2>/dev/null || true
  exit 1
fi

child_pid=$(cat "$TMP/gen-child.pid")
if ! kill -0 "$child_pid" 2>/dev/null; then
  echo "expected generator child $child_pid to be running before SIGTERM" >&2
  kill -TERM "$script_pid" 2>/dev/null || true
  wait "$script_pid" 2>/dev/null || true
  exit 1
fi

kill -TERM "$script_pid"
cancel_status=0
wait "$script_pid" || cancel_status=$?
if [ "$cancel_status" -eq 0 ]; then
  echo "cancel-generator unexpectedly succeeded" >&2
  kill -KILL "$child_pid" 2>/dev/null || true
  exit 1
fi

stopped=0
for _ in $(seq 1 200); do
  if ! kill -0 "$child_pid" 2>/dev/null; then
    stopped=1
    break
  fi
  sleep 0.01
done
if [ "$stopped" -ne 1 ]; then
  echo "generator child $child_pid was still running after SIGTERM" >&2
  kill -KILL "$child_pid" 2>/dev/null || true
  exit 1
fi

echo 'test-race-ci regression tests passed'
