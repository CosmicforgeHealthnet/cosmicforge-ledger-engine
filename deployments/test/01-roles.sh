#!/bin/sh
set -eu
# Disposable test database. Uses the cloud role template so migrations run as a non-superuser owner.
psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f /roles/database-roles.sql
psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" <<'SQL'
ALTER DATABASE cufs OWNER TO cufs_migrator;
ALTER ROLE cufs_migrator PASSWORD 'test-only';
ALTER ROLE cufs_api PASSWORD 'test-only';
ALTER ROLE cufs_worker PASSWORD 'test-only';
SQL
