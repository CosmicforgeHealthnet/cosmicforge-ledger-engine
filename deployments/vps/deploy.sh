#!/usr/bin/env bash
# Runs on the staging VPS: deploy.sh <image@sha256:digest>. Production runs on AWS, not here.
# Migrates, replaces the API and worker, checks them, and restores the previous image on failure.
set -euo pipefail
target=staging image="${1:?image}"
[[ "$image" =~ ^[a-z0-9.:/_-]+@sha256:[a-f0-9]{64}$ ]] || { echo "An image digest is required"; exit 1; }
cd "$(dirname "$0")"
state=/opt/cufs/current-image
exec 9>/opt/cufs/deploy.lock; flock -n 9 || { echo "Another deployment is running"; exit 1; }
# Catches a production Doppler token being stored on this server by mistake.
[[ "$(doppler run -- printenv APP_ENV)" == "$target" ]] || { echo "The Doppler token on this server is not for $target"; exit 1; }
if [[ "$(doppler run -- printenv)" == *REPLACE_ME* ]]; then echo "Doppler still contains REPLACE_ME values"; exit 1; fi
dc(){ CUFS_IMAGE="$image" doppler run -- docker compose "$@"; }
healthy(){
 for _ in $(seq 1 30); do
  out="$(dc exec -T redis wget -qO- http://cufs-api:8080/health/ready 2>/dev/null </dev/null || true)"
  if [[ "$out" == *'"status":"ready"'* && "$out" == *'"worker":"connected"'* ]]; then echo "$out"; return 0; fi
  sleep 3
 done
 return 1
}
start(){ dc up -d --remove-orphans cufs-api worker && healthy; }
# Download only what is missing. A registry connection can drop or hang, so limit each try and repeat.
for try in 1 2 3 4; do
 if CUFS_IMAGE="$image" timeout --kill-after=10 240 doppler run -- docker compose --profile migration pull --quiet --policy missing; then break; fi
 [[ $try -lt 4 ]] || { echo "Could not download the images"; exit 1; }
 echo "Download failed, trying again"; sleep $((try*10))
done
# Applies changes to these two before the migration uses them.
dc up -d postgres redis
dc run --rm migrate </dev/null
if start; then
 # The scripts it runs may have changed, and Compose does not notice that by itself.
 dc up -d --no-deps --force-recreate backup
 # Other applications share this server: remove only the image this deployment replaced two releases ago.
 old="$(cat "$state.previous" 2>/dev/null || true)" current="$(cat "$state" 2>/dev/null || true)"
 if [[ "$current" != "$image" ]]; then
  [[ -n "$current" ]] && echo "$current" > "$state.previous"
  [[ -n "$old" && "$old" != "$image" && "$old" != "$current" ]] && { docker image rm "$old" >/dev/null 2>&1 || true; }
 fi
 echo "$image" > "$state"; echo "Deployed $image to $target"
 exit 0
fi
echo "New version is not healthy. Recent logs:"; dc logs --tail=20 cufs-api worker || true
if [[ -s "$state" ]]; then
 image="$(cat "$state")"; echo "Restoring $image"
 start || echo "The previous version is not healthy either"
fi
exit 1
