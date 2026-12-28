#!/usr/bin/env bash
# Fast local feedback loop: lint and test only Go packages changed since base.
set -euo pipefail

base=""
if [ "$#" -gt 0 ]; then
  base="$1"
elif git rev-parse --verify origin/main >/dev/null 2>&1; then
  base="$(git merge-base HEAD origin/main 2>/dev/null || true)"
elif git rev-parse --verify main >/dev/null 2>&1; then
  base="$(git merge-base HEAD main 2>/dev/null || true)"
elif git rev-parse --verify HEAD~1 >/dev/null 2>&1; then
  base="$(git rev-parse HEAD~1 2>/dev/null || true)"
fi

changed_files=""
if [ -n "$base" ]; then
  changed_files="$(git diff --name-only --no-renames "$base" -- '*.go')"
fi
working_files=""
if git rev-parse --verify HEAD >/dev/null 2>&1; then
  working_files="$(git diff --name-only --no-renames HEAD -- '*.go')"
fi
untracked_files="$(git ls-files --others --exclude-standard -- '*.go' 2>/dev/null || true)"

all_files="$(printf '%s\n%s\n%s\n' "$changed_files" "$working_files" "$untracked_files" | awk 'NF && !seen[$0]++')"

pkgs=()
seen_dirs=""
while IFS= read -r file; do
  [ -n "$file" ] || continue
  dir="$(dirname "$file")"
  case "$dir" in
    pkg/config/v[0-9]*) continue ;;
  esac
  if [ "$dir" = "." ]; then
    pkg="."
  else
    pkg="./$dir"
  fi
  case "$seen_dirs" in
    *"|$pkg|"*) continue ;;
  esac
  seen_dirs="${seen_dirs}|$pkg|"
  [ -d "$dir" ] || continue
  compgen -G "$dir/*.go" >/dev/null || continue
  pkgs+=("$pkg")
done <<< "$all_files"

if [ "${#pkgs[@]}" -eq 0 ]; then
  echo "quick: no changed Go packages detected"
  exit 0
fi

echo "quick: checking ${#pkgs[@]} changed package(s): ${pkgs[*]}"

if [ -x ./.cache/bin/lint ]; then
  ./.cache/bin/lint "${pkgs[@]}"
else
  go run ./lint "${pkgs[@]}"
fi

# Filter out packages whose build constraints exclude all files on the host (e.g. cmd/wasm).
native_pkgs=()
wasm_changed=0
for pkg in "${pkgs[@]}"; do
  if [ "$pkg" = "./cmd/wasm" ]; then
    wasm_changed=1
  fi
  list_err="$(go list -e -f '{{if .Error}}{{.Error.Err}}{{end}}' "$pkg" 2>&1 || true)"
  case "$list_err" in
    *"build constraints exclude all Go files"*) continue ;;
  esac
  native_pkgs+=("$pkg")
done

if [ "${#native_pkgs[@]}" -gt 0 ]; then
  if command -v golangci-lint >/dev/null 2>&1; then
    if [ -n "$base" ]; then
      GOLANGCI_LINT_CACHE="$(pwd)/.cache/lint" golangci-lint run --allow-parallel-runners --new-from-rev="$base" "${native_pkgs[@]}"
    else
      GOLANGCI_LINT_CACHE="$(pwd)/.cache/lint" golangci-lint run --allow-parallel-runners "${native_pkgs[@]}"
    fi
  fi

  # shellcheck source=/dev/null
  . ./scripts/test-env.sh "${native_pkgs[@]}" || exit 1
  go test -ldflags="-w" "${native_pkgs[@]}"
fi

if [ "$wasm_changed" -eq 1 ]; then
  echo "quick: ./cmd/wasm changed; run 'task test-wasm-js' to verify WASM tests"
fi
