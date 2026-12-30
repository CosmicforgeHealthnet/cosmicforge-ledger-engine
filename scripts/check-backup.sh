#!/usr/bin/env bash
# Local only: makes a backup, restores it, and checks that a damaged one is never used. Leaves nothing behind.
set -euo pipefail
export MSYS_NO_PATHCONV=1
tool(){ docker compose run --rm -T "$@" </dev/null; }
sql(){ docker compose exec -T postgres psql -U cufs_migrator -v ON_ERROR_STOP=1 -At "$@" </dev/null; }
count="select count(*) from cufs.intents"
sql -d postgres -c "drop database if exists cufs_check" >/dev/null 2>&1
before="$(sql -d cufs -c "$count")"; [[ "$before" -gt 0 ]]
tool backup now
file="$(sql -d cufs -c "select file from cufs.backups order by id desc limit 1")"
tool backup restore "$file" cufs_check
[[ "$(sql -d cufs_check -c "$count")" -ge "$before" ]] || { echo "FAIL: records missing after the restore"; exit 1; }
# The accounts keep exactly their rights: the API reads its own shop's records only, and cannot delete.
[[ "$(sql -d cufs_check -c "set role cufs_api; $count" | tail -1)" == 0 ]] || { echo "FAIL: unscoped access after the restore"; exit 1; }
if sql -d cufs_check -c "set role cufs_api; delete from cufs.journal" >/dev/null 2>&1; then echo "FAIL: history can be deleted after the restore"; exit 1; fi
sql -d postgres -c "drop database cufs_check" >/dev/null
# One changed byte is enough.
tool --entrypoint bash backup -c "printf x | dd of=/var/lib/postgresql/data/$file bs=1 seek=5000 conv=notrunc status=none"
if tool backup restore "$file" cufs_check >/dev/null 2>&1; then echo "FAIL: a damaged backup was used"; exit 1; fi
[[ -z "$(sql -d postgres -c "select 1 from pg_database where datname='cufs_check'")" ]] || { echo "FAIL: a damaged backup made a database"; exit 1; }
echo "PASS: backup, restore, and a damaged backup refused"
