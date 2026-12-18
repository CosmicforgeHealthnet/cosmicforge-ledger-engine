#!/usr/bin/env bash
set -euo pipefail
# Local only; verifies actual restricted role rather than running as the owner.
tenant="$(python3 -c 'import json;print(json.load(open(".local/tenant.json"))["tenant_id"])')"
[[ "$tenant" =~ ^[0-9a-f-]{36}$ ]]
count="$(docker compose exec -T postgres psql -U cufs_api -d cufs -At -c "select count(*) from cufs.intents")"
[[ "$count" == "0" ]] || { echo "FAIL: unscoped access"; exit 1; }
docker compose exec -T postgres psql -U cufs_api -d cufs -v ON_ERROR_STOP=1 -v tenant="$tenant" <<'SQL'
BEGIN;
SELECT set_config('cufs.tenant_id',:'tenant',true),set_config('cufs.mode','sandbox',true);
DO $$ BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.intents) THEN RAISE EXCEPTION 'scoped records missing'; END IF;
 IF EXISTS(SELECT 1 FROM cufs.intents WHERE tenant_id::text<>current_setting('cufs.tenant_id')) THEN RAISE EXCEPTION 'cross tenant data'; END IF;
END $$;
ROLLBACK;
SQL
# Attempting access to raw local token digests is not permitted.
if docker compose exec -T postgres psql -U cufs_api -d cufs -v ON_ERROR_STOP=1 -c 'SELECT token_hash FROM cufs.local_tokens LIMIT 1' >/dev/null 2>&1; then
 echo "FAIL: raw credential table exposed"; exit 1
fi
if docker compose exec -T postgres psql -U cufs_api -d cufs -v ON_ERROR_STOP=1 -c 'DELETE FROM cufs.journal' >/dev/null 2>&1; then
 echo "FAIL: API can delete journal"; exit 1
fi
echo "PASS: runtime privilege and row-level isolation checks"
