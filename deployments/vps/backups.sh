#!/usr/bin/env bash
# Runs on the staging VPS as the deploy user: looks at the backups, and brings one back.
#   backups.sh list | now          the tested backups; make one now
#   backups.sh get <file>          writes one to standard output, to keep a copy elsewhere
#   backups.sh restore <file>      restores into a second database, cufs_restored. The application notices nothing
#   backups.sh use                 stops the application, puts cufs_restored in the place of cufs, and starts it again.
#                                  The old database is kept under another name
set -euo pipefail
cd "$(dirname "$0")"
image="$(cat /opt/cufs/current-image)"
dc(){ CUFS_IMAGE="$image" doppler run -- docker compose --progress quiet "$@"; }
tool(){ dc run --rm --no-deps -T backup "$@" </dev/null; }
sql(){ dc exec -T postgres psql -U postgres -d postgres -v ON_ERROR_STOP=1 -qAt "$@"; }
case "${1:-}" in
 list|now|get) tool "$@" ;;
 restore) tool restore "${2:-}" cufs_restored ;;
 use)
  exec 9>/opt/cufs/deploy.lock; flock -n 9 || { echo "A deployment is running"; exit 1; }
  [[ "$(sql -c "select 1 from pg_database where datname='cufs_restored'" </dev/null)" == 1 ]] || { echo "Restore a backup first"; exit 1; }
  old="cufs_before_$(date -u +%Y%m%d%H%M%S)"
  dc stop cufs-api worker backup
  # Both names change together, or none.
  if sql -v old="$old" <<'SQL'
begin;
alter database cufs rename to :"old";
alter database cufs_restored rename to cufs;
commit;
SQL
  then echo "cufs is now the restored database; the one from before is $old"; else echo "Nothing was changed"; fi
  # The backup may be from before the latest release.
  dc run --rm migrate </dev/null
  dc up -d cufs-api worker backup ;;
 *) sed -n 's/^#   //p' "$0"; exit 1 ;;
esac
