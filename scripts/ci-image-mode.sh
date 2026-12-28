#!/usr/bin/env bash
# Decides how the `image` job of ci.yml builds and what it pushes.
set -euo pipefail

# Build Cloud needs the Hub OIDC connection id and an OIDC token; the token
# endpoint is only exposed when id-token: write was granted.
if [[ -n "$CONNECTION_ID" && -n "${ACTIONS_ID_TOKEN_REQUEST_URL:-}" ]]; then
  builder=cloud
  platforms=linux/amd64,linux/arm64
elif [[ "$PUBLISH" == true ]]; then
  echo "publishing requires Build Cloud: DOCKERHUB_OIDC_CONNECTION_ID or the OIDC token is unavailable" >&2
  exit 1
else
  builder=local
  platforms=linux/amd64
  echo "::notice::Build Cloud unavailable for this run; building linux/amd64 on the runner"
fi

{
  echo "builder=$builder"
  echo "platforms=$platforms"
  if [[ "$PUBLISH" == true ]]; then
    echo "publish=true"
    # Without an explicit tag, Buildx ignores push-by-digest when it merges the
    # two platforms and writes :latest (docker/buildx#4314).
    echo "image-outputs=type=image,name=${IMAGE}:ci-staging,push=true"
    echo "template-outputs=type=image,name=${TEMPLATE}:ci-staging,push=true"
    echo "provenance=mode=max"
    echo "git-tag=${GITHUB_REF_NAME}"
    echo "git-commit=${GITHUB_SHA}"
    # Build records are useful on PRs; skip the upload for release builds.
    echo "record-upload=false"
  else
    echo "publish=false"
    echo "image-outputs=type=cacheonly"
    echo "template-outputs=type=cacheonly"
    echo "provenance=false"
    echo "git-tag=pr"
    echo "git-commit=dev"
    # A read-only token (the local case) cannot upload the record artifact.
    echo "record-upload=$([[ "$builder" == cloud ]] && echo true || echo false)"
  fi
} >> "$GITHUB_OUTPUT"
