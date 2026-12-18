#!/usr/bin/env bash
set -euo pipefail
for _ in $(seq 1 20); do
 count=$(docker compose exec -T postgres psql -U cufs_migrator -d cufs -At -c "select count(*) from cufs.event_receipts")
 if [[ "$count" =~ ^[0-9]+$ ]] && ((count>0)); then
  echo "PASS: durable worker event receipt"
  exit 0
 fi
 sleep 2
done
echo "Worker did not persist a receipt"
exit 1
