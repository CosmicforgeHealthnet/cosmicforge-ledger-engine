#!/usr/bin/env bash
# Verifies the image staging ran for RELEASE_COMMIT and copies it, byte for byte, to the production ECR.
# Prints the ECR image reference. Nothing is rebuilt: the digest must be identical in both registries.
set -euo pipefail
: "${RELEASE_COMMIT:?}" "${SOURCE_REPOSITORY:?}" "${ECR_REPOSITORY:?}" "${GITHUB_REPOSITORY:?}" "${REGISTRY_TOKEN:?}"
registry="${ECR_REPOSITORY%%/*}"
printf '%s' "$REGISTRY_TOKEN" | docker login "${SOURCE_REPOSITORY%%/*}" --username cufs --password-stdin >&2
aws ecr get-login-password | docker login "$registry" --username AWS --password-stdin >&2
digest="$(docker buildx imagetools inspect "$SOURCE_REPOSITORY:$RELEASE_COMMIT" --format '{{.Manifest.Digest}}')"
[[ "$digest" =~ ^sha256:[a-f0-9]{64}$ ]] || { echo "No image found for this commit" >&2; exit 1; }
# Tags can be moved, so the signature must also prove that staging.yml on the staging branch built this very commit.
cosign verify --certificate-identity "https://github.com/$GITHUB_REPOSITORY/.github/workflows/staging.yml@refs/heads/staging" \
 --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha "$RELEASE_COMMIT" "$SOURCE_REPOSITORY@$digest" >/dev/null
in_ecr(){ aws ecr describe-images --registry-id "${registry%%.*}" --repository-name "${ECR_REPOSITORY#*/}" --image-ids "imageDigest=$digest" --query 'imageDetails[0].imageDigest' --output text 2>/dev/null || true; }
# A rollback finds its image already there; ECR tags are immutable, so it must not be pushed twice.
[[ "$(in_ecr)" == "$digest" ]] || cosign copy "$SOURCE_REPOSITORY@$digest" "$ECR_REPOSITORY:$RELEASE_COMMIT" >&2
[[ "$(in_ecr)" == "$digest" ]] || { echo "The image in ECR does not match staging" >&2; exit 1; }
echo "$ECR_REPOSITORY@$digest"
