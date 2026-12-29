#!/usr/bin/env bash
set -euo pipefail

generator=github.com/docker/docker-agent/sdk/typescript/gen
packages=$(go list -race ./...)
others=()
found=0
while IFS= read -r package; do
  [ -n "$package" ] || continue
  if [ "$package" = "$generator" ]; then
    found=$((found + 1))
  else
    others+=("$package")
  fi
done <<< "$packages"

if [ "$found" -ne 1 ] || [ "${#others[@]}" -eq 0 ]; then
  echo "race package discovery must include exactly one $generator and other packages" >&2
  exit 1
fi

gen_log=$(mktemp)
gen_pid=""
others_pid=""
# shellcheck disable=SC2329 # invoked by EXIT/signal traps
cleanup() {
  local pid
  for pid in "$others_pid" "$gen_pid"; do
    if [ -n "$pid" ]; then
      kill -TERM -- -"$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  others_pid=""
  gen_pid=""
  rm -f "$gen_log"
}
# shellcheck disable=SC2329 # invoked by signal traps
on_signal() {
  local sig=$1
  cleanup
  trap - "$sig" EXIT
  kill -s "$sig" "$$"
}
trap cleanup EXIT
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

# Temporary mitigation for https://github.com/golang/go/issues/81122:
# x/tools sizes its type-check semaphore from GOMAXPROCS at startup. Serializing
# the generator reduces race coverage for parallel type checks; it is not a fix.
set -m
GOMAXPROCS=1 go test -race -shuffle=on -count=1 "$generator" </dev/null >"$gen_log" 2>&1 &
gen_pid=$!

go test -race -shuffle=on -count=1 "${others[@]}" </dev/null &
others_pid=$!
set +m

others_status=0
wait "$others_pid" || others_status=$?
others_pid=""

gen_status=0
wait "$gen_pid" || gen_status=$?
gen_pid=""

cat "$gen_log"

if [ "$others_status" -ne 0 ]; then
  exit "$others_status"
fi
exit "$gen_status"
