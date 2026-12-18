#!/usr/bin/env bash
set -euo pipefail
: "${COSIGN_VERSION:?approved version}" "${COSIGN_SHA256:?approved SHA256}"
[[ "$COSIGN_VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && "$COSIGN_SHA256" =~ ^[a-f0-9]{64}$ ]]
out="$RUNNER_TEMP/cufs-tools"
mkdir -p "$out"
curl -fLsS --proto '=https' "https://github.com/sigstore/cosign/releases/download/$COSIGN_VERSION/cosign-linux-amd64" -o "$out/cosign"
printf '%s  %s\n' "$COSIGN_SHA256" "$out/cosign" | sha256sum -c -
chmod 755 "$out/cosign"
echo "$out" >> "$GITHUB_PATH"
