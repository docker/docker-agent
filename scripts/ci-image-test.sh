#!/usr/bin/env bash
# Tests ci-image-mode.sh, ci-publish-images.sh and the way ci.yml connects them.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir "$TMP/bin"

cat > "$TMP/bin/docker" << 'MOCK'
#!/usr/bin/env bash
echo "$*" >> "$DOCKER_CALLS"
MOCK
chmod +x "$TMP/bin/docker"

export PATH="$TMP/bin:$PATH" DOCKER_CALLS="$TMP/calls" GITHUB_OUTPUT="$TMP/output"
export IMAGE=org/image TEMPLATE=org/template
export GITHUB_REF=refs/heads/main GITHUB_REF_NAME=main GITHUB_SHA=abc123

fail() {
  echo "ci-image-test.sh: $1" >&2
  exit 1
}

# mode PUBLISH CONNECTION_ID
mode() {
  : > "$GITHUB_OUTPUT"
  PUBLISH="$1" CONNECTION_ID="$2" ACTIONS_ID_TOKEN_REQUEST_URL=https://token.example \
    "$ROOT/scripts/ci-image-mode.sh" > /dev/null 2>&1
}

mode true connection || fail 'a publishing run must succeed'
diff -u - "$GITHUB_OUTPUT" << 'EOF' || fail 'unexpected outputs of a publishing run'
builder=cloud
platforms=linux/amd64,linux/arm64
publish=true
image-outputs=type=image,name=org/image:ci-staging,push=true
template-outputs=type=image,name=org/template:ci-staging,push=true
provenance=mode=max
git-tag=main
git-commit=abc123
record-upload=false
EOF

mode false connection || fail 'a run that does not publish must succeed'
diff -u - "$GITHUB_OUTPUT" << 'EOF' || fail 'unexpected outputs of a run that does not publish'
builder=cloud
platforms=linux/amd64,linux/arm64
publish=false
image-outputs=type=cacheonly
template-outputs=type=cacheonly
provenance=false
git-tag=pr
git-commit=dev
record-upload=true
EOF

mode false '' || fail 'a run without Build Cloud must succeed'
diff -u - <(grep -E '^(builder|platforms|.*-outputs|record-upload)=' "$GITHUB_OUTPUT") << 'EOF' || fail 'unexpected outputs without Build Cloud'
builder=local
platforms=linux/amd64
image-outputs=type=cacheonly
template-outputs=type=cacheonly
record-upload=false
EOF

if mode true ''; then fail 'publishing without Build Cloud must fail'; fi

image_digest="sha256:$(printf 'a%.0s' {1..64})"
template_digest="sha256:$(printf 'b%.0s' {1..64})"

# publish IMAGE_DIGEST TEMPLATE_DIGEST VERSION TAG...
publish() {
  : > "$DOCKER_CALLS"
  IMAGE_DIGEST="$1" TEMPLATE_DIGEST="$2" VERSION="$3" \
    DOCKER_METADATA_OUTPUT_JSON="$(jq -n '{tags: $ARGS.positional}' --args "${@:4}")" \
    "$ROOT/scripts/ci-publish-images.sh" > /dev/null 2>&1
}

publish "$image_digest" "$template_digest" edge org/image:edge || fail 'publishing main must succeed'
diff -u - "$DOCKER_CALLS" << EOF || fail 'unexpected commands on main'
buildx imagetools create -t org/image:edge org/image@$image_digest
buildx imagetools inspect org/image:edge
buildx imagetools create -t org/template:edge org/template@$template_digest
buildx imagetools inspect org/template:edge
EOF

GITHUB_REF=refs/tags/v1.2.3 GITHUB_REF_NAME=v1.2.3 \
  publish "$image_digest" "$template_digest" 1.2.3 org/image:1.2.3 org/image:latest || fail 'publishing a release must succeed'
diff -u - "$DOCKER_CALLS" << EOF || fail 'unexpected commands on a release'
buildx imagetools create -t org/image:1.2.3 -t org/image:latest org/image@$image_digest
buildx imagetools inspect org/image:1.2.3
buildx imagetools create -t org/template:1.2.3 -t org/template:latest org/template@$template_digest
buildx imagetools inspect org/template:1.2.3
EOF

for bad in '' latest "$template_digest-more"; do
  if publish "$image_digest" "$bad" edge org/image:edge; then fail "template digest '$bad' must fail"; fi
  [ ! -s "$DOCKER_CALLS" ] || fail "template digest '$bad' must not move any tag"
  if publish "$bad" "$template_digest" edge org/image:edge; then fail "image digest '$bad' must fail"; fi
  [ ! -s "$DOCKER_CALLS" ] || fail "image digest '$bad' must not move any tag"
done

# step_outputs STEP_ID prints the `outputs` input of a build step.
step_outputs() {
  sed -n "/^        id: $1\$/,/^          outputs:/s/^          outputs: //p" "$ROOT/.github/workflows/ci.yml"
}

# shellcheck disable=SC2016 # workflow expressions
{
  [ "$(step_outputs image)" = '${{ steps.mode.outputs.image-outputs }}' ] || fail 'the image step must use the outputs of the mode step'
  [ "$(step_outputs template)" = '${{ steps.mode.outputs.template-outputs }}' ] || fail 'the template step must use the outputs of the mode step'
  for line in \
    'run: ./scripts/ci-image-mode.sh' \
    'image-digest: ${{ steps.image.outputs.digest }}' \
    'template-digest: ${{ steps.template.outputs.digest }}' \
    ' IMAGE_DIGEST: ${{ needs.image.outputs.image-digest }}' \
    ' TEMPLATE_DIGEST: ${{ needs.image.outputs.template-digest }}' \
    'run: ./scripts/ci-publish-images.sh'; do
    grep -qF -- "$line" "$ROOT/.github/workflows/ci.yml" || fail "ci.yml must contain: $line"
  done
}

echo 'ci-image-test.sh: OK'
