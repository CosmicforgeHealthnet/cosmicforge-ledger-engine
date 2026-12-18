#!/usr/bin/env bash
# Runs on the staging VPS as the deploy user: creates merchants and manages who can sign in to them.
# Run it without arguments to see the options.
set -euo pipefail
cd "$(dirname "$0")"
image="$(cat /opt/cufs/current-image)"
CUFS_IMAGE="$image" exec doppler run -- docker compose --progress quiet run --rm --no-deps -T merchant "$@" </dev/null
