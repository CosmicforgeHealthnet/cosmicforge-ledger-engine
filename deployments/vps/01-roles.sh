#!/bin/sh
# Runs once, when the database is first created. Changing a password in Doppler later does not
# change it here: also run ALTER ROLE for that account.
set -eu
psql -v ON_ERROR_STOP=1 -U postgres -d cufs -f /roles/database-roles.sql
psql -v ON_ERROR_STOP=1 -U postgres -d cufs --set=m="$DB_MIGRATOR_PASSWORD" --set=a="$DB_API_PASSWORD" --set=w="$DB_WORKER_PASSWORD" <<'SQL'
ALTER DATABASE cufs OWNER TO cufs_migrator;
ALTER ROLE cufs_migrator PASSWORD :'m';
ALTER ROLE cufs_api PASSWORD :'a';
ALTER ROLE cufs_worker PASSWORD :'w';
SQL
