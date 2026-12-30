#!/usr/bin/env bash
# Runs in a PostgreSQL container: backup.sh loop|now|list|get <file>|restore <file> <new database>
# Every backup is restored into a separate, temporary PostgreSQL here and must hold exactly the same data as the
# original. Only then is it kept and written down in cufs.backups. The worker sends an alert when the last one is too old.
set -euo pipefail
umask 077
dir="${BACKUP_DIR:-/var/lib/postgresql/data}" keep="${BACKUP_KEEP:-14}" db="${PGDATABASE:-cufs}" roles=/roles/database-roles.sql
sql(){ psql -v ON_ERROR_STOP=1 -qAtX "$@"; }
# One line for each table: its name, number of rows and a sum over the content of all rows.
contents="select format('select %L,count(*),coalesce(sum(hashtextextended(t::text,0)),0) from %I.%I t',n.nspname||'.'||c.relname,n.nspname,c.relname)
 from pg_class c join pg_namespace n on n.oid=c.relnamespace where c.relkind='r' and n.nspname in ('cufs','public') order by 1 \gexec"
file_ok(){ [[ "$1" =~ ^cufs-[0-9TZ]+\.dump$ && -f "$dir/$1" ]] || { echo "No such backup: $1" >&2; return 1; }; }
newest(){ ls -1 "$dir" | grep -E '^cufs-[0-9TZ]+\.dump$' | sort | tail -1; }
# load <path> <new database>: an own database, reached by nobody but our accounts.
load(){
 sql -d postgres -v name="$2" <<'SQL'
CREATE DATABASE :"name" TEMPLATE template0;
REVOKE CONNECT,TEMPORARY ON DATABASE :"name" FROM PUBLIC;
GRANT CONNECT ON DATABASE :"name" TO cufs_migrator,cufs_api,cufs_worker;
ALTER DATABASE :"name" OWNER TO cufs_migrator;
SQL
 pg_restore --exit-on-error --single-transaction -d "$2" "$1"
}
now()(
 exec 9>"$dir/lock"; flock -n 9 || { echo "Another backup is running" >&2; return 1; }
 work="$dir/work"; rm -rf "$work"; mkdir "$work"
 finish(){ pg_ctl -D "$work/pg" -m immediate stop >/dev/null 2>&1 || true; rm -rf "$work"; }
 trap finish EXIT; trap 'exit 1' TERM INT
 # The server is shared: never fill its disk.
 size="$(sql -d "$db" -c "select pg_database_size(current_database())")" free="$(df --output=avail -B1 "$dir" | tail -1)"
 (( free > size*3+2000000000 )) || { echo "Not enough free disk space for a backup" >&2; return 1; }
 # The dump and the list of contents come from the same moment, while the application keeps working.
 coproc live { sql -d "$db"; }
 exec {from}<&"${live[0]}" {to}>&"${live[1]}"
 echo "begin transaction isolation level repeatable read; select pg_export_snapshot();" >&"$to"
 read -r -t 30 snapshot <&"$from"
 pg_dump -Fc --snapshot="$snapshot" -d "$db" -f "$work/dump"
 printf '%s\n' "$contents" 'commit;' '\q' >&"$to"
 cat <&"$from" > "$work/before"
 # The restore exercise: an empty PostgreSQL with only our accounts, as on a new server.
 initdb -D "$work/pg" -U postgres --auth=trust --no-sync >/dev/null
 pg_ctl -D "$work/pg" -w -l "$work/log" -o "-c listen_addresses='' -k /tmp -c fsync=off -c max_connections=10 -c shared_buffers=64MB" start >/dev/null
 (
  export PGHOST=/tmp PGUSER=postgres PGSSLMODE=disable; unset PGPASSWORD PGDATABASE
  sql -d postgres -c 'create database cufs' ; sql -d cufs -f "$roles"; sql -d postgres -c 'drop database cufs'
  load "$work/dump" cufs
  sql -d cufs <<<"$contents" > "$work/after"
 )
 [[ -s "$work/before" ]] && cmp "$work/before" "$work/after" || { echo "The restored backup differs from the original" >&2; return 1; }
 name="cufs-$(date -u +%Y%m%dT%H%M%SZ).dump"; sync "$work/dump"; mv "$work/dump" "$dir/$name"
 sql -d "$db" -v file="$name" -v bytes="$(stat -c %s "$dir/$name")" -v sha="$(sha256sum "$dir/$name" | cut -d' ' -f1)" -v tables="$(wc -l < "$work/before")" <<'SQL'
insert into cufs.backups(file,bytes,sha256,tables) values(:'file',:'bytes',:'sha',:'tables');
SQL
 # Old ones go only after a new one was tested.
 ls -1 "$dir" | grep -E '^cufs-[0-9TZ]+\.dump$' | sort | head -n -"$keep" | while read -r old; do rm -f "$dir/$old"; done
 echo "Backup $name: restored and compared, $(wc -l < "$work/before") tables are the same"
)
case "${1:-}" in
 loop)
  trap 'kill $(jobs -p) 2>/dev/null; wait; exit 0' TERM INT
  while :; do
   last="$(newest || true)"; next=600
   if [[ -z "$last" ]] || (( $(date +%s) - $(stat -c %Y "$dir/$last") >= 86400 )); then
    # A failed one is tried again after an hour. The old ones stay.
    bash "$0" now & wait $! || { echo "Backup failed; trying again in an hour" >&2; next=3600; }
   fi
   sleep "$next" & wait $!
  done ;;
 now) now ;;
 list) sql -d "$db" -F ' | ' -c "select file,to_char(tested_at at time zone 'utc','YYYY-MM-DD HH24:MI')||' UTC',pg_size_pretty(bytes),tables||' tables' from cufs.backups order by id desc limit $keep" ;;
 get) file_ok "${2:-}"; cat "$dir/$2" ;;
 restore)
  file_ok "${2:-}"; [[ "${3:-}" =~ ^cufs_[a-z0-9_]{1,40}$ ]] || { echo "Name the new database cufs_..." >&2; exit 1; }
  # A file that changed since its test is not used. A new server has no such record; pg_restore still checks the file.
  sha="$(sql -d "$db" -v file="$2" <<<"select sha256 from cufs.backups where file=:'file'" 2>/dev/null || true)"
  [[ -z "$sha" || "$sha" == "$(sha256sum "$dir/$2" | cut -d' ' -f1)" ]] || { echo "This file is damaged: it is not the one that was tested" >&2; exit 1; }
  load "$dir/$2" "$3"; echo "Restored $2 into the database $3" ;;
 *) echo "Usage: backup.sh loop | now | list | get <file> | restore <file> <new database>" >&2; exit 1 ;;
esac
