#!/usr/bin/env bash
# scripts/docs-check-llms-txt.sh — semantic check for the generated
# /llms.txt (https://llmstxt.org/) against its source of truth,
# docs/data/nav.yml (see docs/layouts/home.llms.txt and docs/STYLE.md
# "llms.txt"). A plain `hugo` build succeeding is not enough: a broken
# groups[].items traversal (or similar template regression) can
# silently drop entries — e.g. dropping from 99 to 64 with the
# groups-only sections such as "Built-in Tools" left empty —
# while the build itself stays green. This script builds the site and
# asserts the *content* of public/llms.txt matches nav.yml exactly:
# same sections, same order, same titles, same count, every link
# matching nav.yml's URL at the SAME position (not merely "absolute
# under the site baseURL", which a wrong-but-same-origin or duplicated
# link would also satisfy), and every entry carrying a non-empty
# (whitespace-only counts as empty) `: note`.
#
# Each entry's rendered URL is compared against the expected absolute
# URL derived from nav.yml at the SAME index (BASE_URL joined with the
# nav url) - a prefix-only check ("starts with BASE_URL") would pass
# even if every entry rendered the identical link.
#
# The expected (title, url) list is built by parsing nav.yml
# STRUCTURALLY, section by section (items first, then groups[].items),
# not by independent greps over title:/url: lines in physical file
# order: the template always emits items before groups regardless of
# which key comes first in a section's YAML block, so a physical-order
# grep would silently mismatch for a groups-before-items section.
#
# For `auto_section:` entries, front matter is decoded with Hugo's own
# parser (`hugo convert toJSON`) + `jq` so YAML escapes such as
# `title: 'Acme''s Model API'` match Hugo's rendered titles exactly.
#
# Run with `--self-test` to exercise quoted/escaped front-matter titles
# against an ephemeral Hugo site fixture.
#
# Bash-3.2-compatible (no mapfile/associative arrays), matching
# scripts/workflow-lint.sh's portability note, so it also runs under
# macOS's default /bin/bash.

set -euo pipefail

cd "$(dirname "$0")/.."

BASE_URL="https://docker.github.io/docker-agent/"

cleanup_dirs=()
cleanup() {
  for d in "${cleanup_dirs[@]:-}"; do
    [ -n "$d" ] && rm -rf "$d"
  done
}
trap cleanup EXIT

extract_front_matter_title() {
  awk '/^}$/ { print; exit } { print }' "$1" | jq -r '.linkTitle // .title // ""'
}

# Match Go's strings.ToLower (simple, context-free 1:1 rune lowercasing):
# lowercasing each character independently avoids Python's contextual final
# sigma, and taking [0] maps U+0130 ('İ') to 'i' rather than 'i\u0307'.
unicode_lower() {
  python3 -c 'import sys; print("".join(c.lower()[0] for c in sys.argv[1]))' "$1"
}

check_llms_txt() {
  local docs_dir="$1"
  local base_url="$2"
  local want_section_count="$3"
  local nav="${docs_dir}/data/nav.yml"
  local llms="${docs_dir}/public/llms.txt"
  local status=0

  fail() {
    echo "FAIL: $1" >&2
    status=1
  }

  echo "Building docs site (${docs_dir})..."
  (cd "$docs_dir" && hugo --gc --baseURL "$base_url")

  [ -f "$llms" ] || { echo "missing $llms after build"; return 1; }

  # Decode front matter with Hugo's own parser into a temp directory so
  # auto_section title extraction matches Hugo for all valid YAML/TOML/JSON
  # front matter (including escaped quotes and apostrophes).
  local json_dir
  json_dir=$(mktemp -d)
  cleanup_dirs+=("$json_dir")
  (cd "$docs_dir" && hugo convert toJSON -o "$json_dir" >/dev/null)

  local json_root="$json_dir"
  local docs_base
  docs_base=$(basename "$(cd "$docs_dir" && pwd)")
  if [ -d "${json_dir}/content" ]; then
    json_root="${json_dir}/content"
  elif [ -d "${json_dir}/${docs_base}" ]; then
    json_root="${json_dir}/${docs_base}"
  fi

  # (a) first line is the H1.
  local first_line
  first_line=$(sed -n '1p' "$llms")
  if [ "$first_line" != "# Docker Agent" ]; then
    fail "first line is not '# Docker Agent': ${first_line}"
  fi

  # (b) a non-empty '> ' blockquote summary follows (skipping the blank
  # line between the H1 and it). NR > 1 skips the H1 line in-process
  # instead of piping through `tail`: under `set -o pipefail`, an early
  # `exit` in a downstream awk/head/etc. can SIGPIPE a still-writing
  # upstream `tail`, making the whole pipeline intermittently exit 141.
  local summary_line
  summary_line=$(awk 'NR > 1 && NF { print; exit }' "$llms")
  case "$summary_line" in
  "> "?*) ;;
  *) fail "no non-empty '> ' blockquote summary after the H1 (got: ${summary_line})" ;;
  esac

  # Expected data straight from nav.yml: section names (`- section:`) and
  # titles (`title:`, nested under either `items:` or `groups[].items:`),
  # both in file order — nav.yml's authored order is the contract.
  local expected_sections=()
  local line
  while IFS= read -r line; do
    expected_sections+=("$line")
  done < <(grep -E '^- section:' "$nav" | sed -E 's/^- section:[[:space:]]*//')

  # Structural per-section parse (see header comment above) producing
  # parallel title/url arrays in the exact order the template emits.
  # Sections with `auto_section:` discover <docs_dir>/<dir>/*/index.md pages,
  # pinning `pin_first:` first and sorting the rest case-insensitively
  # by linkTitle (falling back to title) then URL.
  local expected_titles=()
  local expected_urls=()
  local kind col1 col2
  while IFS=$'\t' read -r kind col1 col2; do
    if [ "$kind" = "item" ]; then
      expected_titles+=("$col1")
      expected_urls+=("$col2")
    elif [ "$kind" = "auto" ]; then
      local auto_dir="$col1"
      local pin_first="$col2"
      local pinned_title=""
      local pinned_url=""
      local unsorted_lines=""
      local discovered=0
      local page_file slug page_url json_file page_title lower_title

      for page_file in "${docs_dir}/${auto_dir}"/*/index.md; do
        [ -f "$page_file" ] || continue
        discovered=$((discovered + 1))
        slug=$(basename "$(dirname "$page_file")")
        page_url="/${auto_dir}/${slug}/"
        json_file="${json_root}/${auto_dir}/${slug}/index.md"
        if [ ! -f "$json_file" ]; then
          fail "missing Hugo-converted front matter for ${page_file} at ${json_file}"
          continue
        fi
        page_title=$(extract_front_matter_title "$json_file")
        if [ -z "$page_title" ]; then
          fail "${page_file} is missing a front-matter title/linkTitle"
          continue
        fi
        if [ -n "$pin_first" ] && [ "$page_url" = "$pin_first" ]; then
          pinned_title="$page_title"
          pinned_url="$page_url"
        else
          lower_title=$(unicode_lower "$page_title")
          unsorted_lines="${unsorted_lines}${lower_title}"$'\t'"${page_url}"$'\t'"${page_title}"$'\n'
        fi
      done

      if [ "$discovered" -eq 0 ]; then
        fail "auto_section '${auto_dir}' in ${nav} discovered 0 pages under ${docs_dir}/${auto_dir}/*/index.md"
        continue
      fi
      if [ -n "$pinned_url" ]; then
        expected_titles+=("$pinned_title")
        expected_urls+=("$pinned_url")
      fi
      if [ -n "$unsorted_lines" ]; then
        local _lower
        while IFS=$'\t' read -r _lower page_url page_title; do
          [ -n "$page_url" ] || continue
          expected_titles+=("$page_title")
          expected_urls+=("$page_url")
        done < <(printf '%s' "$unsorted_lines" | LC_ALL=C sort -t $'\t' -k1,1 -k2,2)
      fi
    fi
  done < <(awk '
    function unquote(s) {
      if (s ~ /^".*"$/) {
        sub(/^"/, "", s)
        sub(/"$/, "", s)
      }
      return s
    }
    # Flush the section just finished: auto_section if declared, else its
    # direct items then its groups[].items, in that order - matching the
    # template exactly, independent of key order in this nav.yml block.
    function flush_section() {
      if (auto_section != "") {
        print "auto\t" auto_section "\t" pin_first
      } else {
        for (i = 0; i < ic; i++) print "item\t" items_t[i] "\t" items_u[i]
        for (i = 0; i < gc; i++) print "item\t" groups_t[i] "\t" groups_u[i]
      }
      auto_section = ""
      pin_first = ""
      ic = 0
      gc = 0
    }
    /^- section:/ {
      flush_section()
      mode = ""
      next
    }
    /^  auto_section:/ {
      v = $0
      sub(/^  auto_section:[[:space:]]*/, "", v)
      auto_section = unquote(v)
      next
    }
    /^  pin_first:/ {
      v = $0
      sub(/^  pin_first:[[:space:]]*/, "", v)
      pin_first = unquote(v)
      next
    }
    /^  items:[[:space:]]*$/ { mode = "items"; next }
    /^  groups:[[:space:]]*$/ { mode = "groups"; next }
    mode == "items" && /^    - title:/ {
      t = $0
      sub(/^    - title:[[:space:]]*/, "", t)
      pending_title = unquote(t)
      next
    }
    mode == "items" && /^      url:/ {
      u = $0
      sub(/^      url:[[:space:]]*/, "", u)
      items_t[ic] = pending_title
      items_u[ic] = unquote(u)
      ic++
      next
    }
    mode == "groups" && /^        - title:/ {
      t = $0
      sub(/^        - title:[[:space:]]*/, "", t)
      pending_gtitle = unquote(t)
      next
    }
    mode == "groups" && /^          url:/ {
      u = $0
      sub(/^          url:[[:space:]]*/, "", u)
      groups_t[gc] = pending_gtitle
      groups_u[gc] = unquote(u)
      gc++
      next
    }
    END { flush_section() }
  ' "$nav")

  if [ "${#expected_urls[@]}" -ne "${#expected_titles[@]}" ]; then
    fail "${nav} has ${#expected_titles[@]} title: entries but ${#expected_urls[@]} url: entries - expected a 1:1 pairing"
  fi

  # Sections declared via `groups:` (as opposed to a flat `items:`) —
  # these are exactly the ones a broken groups[].items traversal would
  # silently empty out (currently Built-in Tools).
  local groups_sections=()
  while IFS= read -r line; do
    groups_sections+=("$line")
  done < <(awk '
    /^- section:/ { s=$0; sub(/^- section:[[:space:]]*/, "", s) }
    /^  groups:/  { print s }
  ' "$nav")

  # (c) exact `## ` section headings, in nav.yml order.
  local actual_sections=()
  while IFS= read -r line; do
    actual_sections+=("$line")
  done < <(grep -E '^## ' "$llms" | sed -E 's/^## //')

  if [ "${#expected_sections[@]}" -ne "$want_section_count" ]; then
    fail "${nav} defines ${#expected_sections[@]} sections, want ${want_section_count}"
  fi
  if [ "${#actual_sections[@]}" -ne "${#expected_sections[@]}" ]; then
    fail "${llms} has ${#actual_sections[@]} '## ' section(s), want ${#expected_sections[@]} (from ${nav})"
  fi
  local i got want
  for i in "${!expected_sections[@]}"; do
    got="${actual_sections[$i]:-<missing>}"
    want="${expected_sections[$i]}"
    if [ "$got" != "$want" ]; then
      fail "section #$((i + 1)): got '${got}', want '${want}' (order must match ${nav})"
    fi
  done

  # Entries: every `- [title](url): note` line, in file order.
  local entry_lines=()
  while IFS= read -r line; do
    entry_lines+=("$line")
  done < <(grep -E '^- \[' "$llms")

  # (e) entry count and order match nav.yml's title: entries.
  if [ "${#entry_lines[@]}" -ne "${#expected_titles[@]}" ]; then
    fail "${llms} has ${#entry_lines[@]} entries, want ${#expected_titles[@]} (from ${nav}) — a groups[].items or items traversal likely dropped entries"
  fi

  local entry_pattern='^- \[([^]]*)\]\(([^)]*)\): (.+)$'
  local title url note want_title want_url_path want_url trimmed_note
  for i in "${!entry_lines[@]}"; do
    line="${entry_lines[$i]}"

    # required '- [title](url): note' shape; title/url/note validated
    # individually below.
    if [[ "$line" =~ $entry_pattern ]]; then
      title="${BASH_REMATCH[1]}"
      url="${BASH_REMATCH[2]}"
      note="${BASH_REMATCH[3]}"
    else
      fail "entry #$((i + 1)) does not match '- [title](url): note': ${line}"
      continue
    fi

    want_title="${expected_titles[$i]:-<missing>}"
    if [ "$title" != "$want_title" ]; then
      fail "entry #$((i + 1)) title '${title}', want '${want_title}' (order mismatch vs ${nav})"
    fi

    # (f) link matches the expected absolute URL for THIS position exactly
    # (BASE_URL + the nav url at the same index) - not merely "starts with
    # BASE_URL", which a wrong-but-same-origin (or duplicated) link would
    # also satisfy.
    want_url_path="${expected_urls[$i]:-}"
    if [ -z "$want_url_path" ]; then
      fail "entry #$((i + 1)) ('${title}') has no corresponding url: in ${nav} at this index"
    else
      want_url="${base_url}${want_url_path#/}"
      if [ "$url" != "$want_url" ]; then
        fail "entry #$((i + 1)) ('${title}') link '${url}' does not match expected '${want_url}' (position $((i + 1)) in ${nav})"
      fi
    fi

    # (g) note must be non-empty once surrounding whitespace is trimmed,
    # so a whitespace-only description (e.g. " ") is treated as missing.
    trimmed_note="$(printf '%s' "$note" | sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//')"
    [ -n "$trimmed_note" ] || fail "entry #$((i + 1)) ('${title}') has an empty (or whitespace-only) note"
  done

  # (d) items and groups[].items are both flattened: every groups-based
  # section must contribute a non-empty run
  # of entries between its heading and the next.
  local section count
  for section in "${groups_sections[@]:-}"; do
    [ -n "$section" ] || continue
    count=$(awk -v s="## ${section}" '
      $0 == s { f=1; next }
      /^## /  { if (f) exit }
      f && /^- \[/ { n++ }
      END { print n+0 }
    ' "$llms")
    if [ "$count" -eq 0 ]; then
      fail "section '${section}' (declared via groups: in ${nav}) has no entries in ${llms}"
    fi
  done

  if [ "$status" -eq 0 ]; then
    echo "llms.txt OK: ${#entry_lines[@]} entries across ${#actual_sections[@]} sections, matching ${nav}"
  fi
  return "$status"
}

run_self_test() {
  local tmp_site
  tmp_site=$(mktemp -d)
  cleanup_dirs+=("$tmp_site")

  mkdir -p \
    "${tmp_site}/data" \
    "${tmp_site}/layouts/_partials" \
    "${tmp_site}/providers/overview" \
    "${tmp_site}/providers/acme" \
    "${tmp_site}/providers/elan" \
    "${tmp_site}/providers/istanbul" \
    "${tmp_site}/providers/izmir" \
    "${tmp_site}/providers/quoted"

  cat >"${tmp_site}/hugo.yaml" <<'EOF'
baseURL: https://docker.github.io/docker-agent/
title: Docker Agent
disableKinds: [section, taxonomy, term, rss, sitemap, "404"]
outputFormats:
  llms:
    mediaType: text/plain
    baseName: llms
    isPlainText: true
    permalinkable: false
outputs:
  home: [llms]
params:
  description: Test description.
module:
  mounts:
    - source: providers
      target: content/providers
EOF

  cp docs/layouts/home.llms.txt "${tmp_site}/layouts/home.llms.txt"
  cp docs/layouts/_partials/nav-items.html "${tmp_site}/layouts/_partials/nav-items.html"

  cat >"${tmp_site}/data/nav.yml" <<'EOF'
- section: Model Providers
  auto_section: providers
  pin_first: /providers/overview/
EOF

  cat >"${tmp_site}/providers/overview/index.md" <<'EOF'
---
title: "Model Providers"
linkTitle: "Overview"
description: "Overview page."
---
EOF

  cat >"${tmp_site}/providers/acme/index.md" <<'EOF'
---
title: 'Acme''s Model API'
description: "Provider with a YAML single-quoted escaped apostrophe."
---
EOF

  cat >"${tmp_site}/providers/elan/index.md" <<'EOF'
---
title: "Élan AI"
description: "Provider with an accented title."
---
EOF

  cat >"${tmp_site}/providers/istanbul/index.md" <<'EOF'
---
title: "İstanbul"
description: "Provider with Turkish dotted capital I (U+0130)."
---
EOF

  cat >"${tmp_site}/providers/izmir/index.md" <<'EOF'
---
title: "Izmir"
description: "Provider paired with İstanbul to verify simple 1:1 lowercasing."
---
EOF

  cat >"${tmp_site}/providers/quoted/index.md" <<'EOF'
---
title: "Foo \"Bar\" AI"
description: "Provider with YAML double-quoted escaped quotes."
---
EOF

  check_llms_txt "$tmp_site" "$BASE_URL" 1
}

if [ "${1:-}" = "--self-test" ]; then
  run_self_test
else
  check_llms_txt "docs" "$BASE_URL" 8
fi
