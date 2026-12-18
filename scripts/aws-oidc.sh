#!/usr/bin/env bash
set -euo pipefail
: "${AWS_ROLE_ARN:?}" "${AWS_REGION:?}" "${ACTIONS_ID_TOKEN_REQUEST_URL:?}" "${ACTIONS_ID_TOKEN_REQUEST_TOKEN:?}" "${GITHUB_ENV:?}"
umask 077
token="$(mktemp "$RUNNER_TEMP/cufs-oidc.XXXXXX")"
curl --silent --show-error --fail --max-time 15 --header "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=sts.amazonaws.com" | jq -er '.value' > "$token"
{
 echo "AWS_WEB_IDENTITY_TOKEN_FILE=$token"
 echo "AWS_ROLE_ARN=$AWS_ROLE_ARN"
 echo "AWS_REGION=$AWS_REGION"
 echo "AWS_DEFAULT_REGION=$AWS_REGION"
} >> "$GITHUB_ENV"
