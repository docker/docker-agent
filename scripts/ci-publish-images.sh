#!/usr/bin/env bash
# Moves the public tags of the image and of the sandbox template onto the
# digests built by the `image` job of the same run.
set -euo pipefail

# Check both before moving any tag, so that one repository is not left behind.
for digest in "$IMAGE_DIGEST" "$TEMPLATE_DIGEST"; do
  if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "the image job returned an invalid digest: '$digest'" >&2
    exit 1
  fi
done

tags=()
while read -r tag; do
  tags+=(-t "$tag")
done < <(jq -r '.tags[]' <<< "$DOCKER_METADATA_OUTPUT_JSON")
docker buildx imagetools create "${tags[@]}" "${IMAGE}@${IMAGE_DIGEST}"
docker buildx imagetools inspect "${IMAGE}:${VERSION}"

if [[ "$GITHUB_REF" == refs/tags/v* ]]; then
  template_version="${GITHUB_REF_NAME#v}"
  tags=(-t "${TEMPLATE}:${template_version}" -t "${TEMPLATE}:latest")
else
  template_version=edge
  tags=(-t "${TEMPLATE}:edge")
fi
docker buildx imagetools create "${tags[@]}" "${TEMPLATE}@${TEMPLATE_DIGEST}"
docker buildx imagetools inspect "${TEMPLATE}:${template_version}"
