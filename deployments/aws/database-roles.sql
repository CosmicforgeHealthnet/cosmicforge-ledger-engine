-- TEMPLATE: execute via DBA with securely injected passwords/managed IAM auth.
-- No passwords embedded. Staging and prod are separate databases and accounts.
CREATE ROLE cufs_migrator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS;
CREATE ROLE cufs_api LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS;
CREATE ROLE cufs_worker LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOBYPASSRLS;
-- As privileged DBA, create a dedicated database called cufs, owned by cufs_migrator.
-- Provision authentication securely before connecting. Connect to the dedicated database:
REVOKE CONNECT,TEMPORARY ON DATABASE cufs FROM PUBLIC;
GRANT CONNECT ON DATABASE cufs TO cufs_migrator,cufs_api,cufs_worker;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
ALTER SCHEMA public OWNER TO cufs_migrator;
-- Migrator owns cufs and River tables; migration binary grants scoped runtime privileges.
