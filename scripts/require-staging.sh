#!/usr/bin/env bash
# Succeeds only if RELEASE_COMMIT was successfully deployed to the staging environment.
set -euo pipefail
: "${RELEASE_COMMIT:?}" "${GITHUB_REPOSITORY:?}"
[[ "$RELEASE_COMMIT" =~ ^[a-f0-9]{40}$ ]] || { echo "Give the full 40-character commit"; exit 1; }
ids="$(gh api "repos/$GITHUB_REPOSITORY/deployments?environment=staging&sha=$RELEASE_COMMIT&per_page=100" --jq '.[].id')"
for id in $ids; do
 # Look through the history: a newer staging deployment marks this one inactive.
 states="$(gh api "repos/$GITHUB_REPOSITORY/deployments/$id/statuses?per_page=100" --jq '.[].state')"
 if grep -qx success <<< "$states"; then echo "Commit passed staging (deployment $id)"; exit 0; fi
done
echo "Refused: $RELEASE_COMMIT has no successful staging deployment"
exit 1
