#!/usr/bin/env bash
# Runs in GitHub Actions: copies the deployment files to the staging VPS and starts deploy.sh there.
set -euo pipefail
: "${CUFS_IMAGE:?}" "${HEALTH_URL:?}" "${VPS_HOST:?}" "${VPS_USER:?}" "${VPS_KNOWN_HOSTS:?}" "${VPS_SSH_KEY:?}" "${REGISTRY_TOKEN:?}"
[[ "$CUFS_IMAGE" =~ ^[a-z0-9.:/_-]+@sha256:[a-f0-9]{64}$ ]]
[[ "$HEALTH_URL" == https://* ]]
registry="${CUFS_IMAGE%%/*}"
umask 077; tmp="$(mktemp -d)"
printf '%s\n' "$VPS_SSH_KEY" > "$tmp/key"; printf '%s\n' "$VPS_KNOWN_HOSTS" > "$tmp/known_hosts"
# The server's identity is pinned: an unknown or changed host key stops the deployment.
vps(){ ssh -i "$tmp/key" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o "UserKnownHostsFile=$tmp/known_hosts" -o ServerAliveInterval=15 -p "${VPS_PORT:-22}" "$VPS_USER@$VPS_HOST" "$@"; }
# The registry token is short-lived and removed from the server afterwards.
trap 'vps docker logout "$registry" >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
tar -cf - deployments/vps deployments/aws/database-roles.sql | vps tar -xf - -C /opt/cufs --no-same-permissions
printf '%s' "$REGISTRY_TOKEN" | vps docker login "$registry" --username cufs --password-stdin >/dev/null
vps bash /opt/cufs/deployments/vps/deploy.sh "$CUFS_IMAGE" </dev/null
curl --fail --silent --show-error --retry 10 --retry-delay 6 --retry-all-errors --max-time 10 ${CURL_FLAGS:-} "$HEALTH_URL/health/ready" | jq -e '.status=="ready"' >/dev/null
curl --fail --silent --show-error --max-time 10 ${CURL_FLAGS:-} "$HEALTH_URL/v1/capabilities" | jq -e '.live_enabled==false and .deployment=="staging"' >/dev/null
echo "Staging is healthy at $HEALTH_URL"
