#!/bin/sh
set -eu
# Only disposable local PostgreSQL. Use separate cloud provisioned roles for staging/production.
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" \
  --set=api_password="$DB_API_PASSWORD" --set=worker_password="$DB_WORKER_PASSWORD" <<'SQL'
CREATE ROLE cufs_api LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS PASSWORD :'api_password';
CREATE ROLE cufs_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS PASSWORD :'worker_password';
REVOKE CONNECT,TEMPORARY ON DATABASE cufs FROM PUBLIC;
GRANT CONNECT ON DATABASE cufs TO cufs_api,cufs_worker;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
SQL
