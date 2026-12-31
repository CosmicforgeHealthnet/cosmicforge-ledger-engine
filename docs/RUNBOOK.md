# Operations
## Local
1. Install Docker Engine/Desktop with Compose v2, make, Python3. Use Go 1.26.12 if native.
2. Run make lock (first checkout only) to resolve the pinned direct dependencies, generate go.sum, format sources. Review changes and run go mod verify; commit go.mod/go.sum before CI.
3. make local-up; check docker compose ps; make seed (writes private 8h credentials to .local/tenant.json).
4. curl http://localhost:8080/health/ready (lists postgres, redis, river and worker; causes of a "down" are in the API log); make integration. Metrics http://localhost:9090/metrics (localhost only).
5. make local-down retains volume. For a wholly disposable local database only, docker compose down -v deletes it and all synthetic data. Do not use on staging/production.

## Non-local
Separate DB/Redis/vault and account; only sandbox data. See deployments/aws/README.md. Create accounts, merchants and memberships with the merchant command (docs/VPS.md). No public signup or tenant provisioning endpoint currently. Managed identities and separate secrets. Never copy the local database, .env or local tokens.

Branches: short-lived `feature/...` branches merge into `staging` by pull request. `main` holds only code that has been tested on staging: bring it up to date by merging `staging` into it, never by committing to it directly.

Release:
1. A push to `staging` runs CI, builds, scans and signs one image, and deploys it to the staging VPS (staging.yml, docs/VPS.md). Building and deploying are skipped until the repository variable DEPLOY_ENABLED is `true`.
2. Test staging with approved synthetic credentials and check /health/ready.
3. Merge `staging` into `main`, then run the production workflow from `main` by hand with the commit that was tested on staging. It refuses a commit that is not in `main` or has no successful staging deployment, verifies the signature, copies the same image digest to AWS and deploys it to ECS without rebuilding. Starting it is the approval, because required reviewers are not available to private repositories on every GitHub plan.
4. To roll back, run it again with the previously released commit.

Protect `main` and `staging` (pull request and passing CI required), and restrict the staging environment to the `staging` branch and the production environment to `main`. A deployment named production remains sandbox-only, not financial go-live.

## Recovery
ECS deployment script attempts restoring former service revisions on failure; database migrations are forward-only. Use expand/contract migrations so old/new versions coexist. Runtime startup accepts a schema newer than the build (so the previous image can restart or roll back) and refuses an older one; a migration that breaks the previous release therefore breaks rollback. Do not automatically down-migrate or restore a database after postings. Restore isolated copy first, compare intent/journal/outbox and partner evidence, test then cut over with finance/security approval. Mock local reset is not production recovery.

To bring a backup back on staging, with the commands in docs/VPS.md:
1. Find out what is wrong first. `backups.sh list`, choose the last backup from before the problem, and `backups.sh restore <file>`. Nothing changes for the application yet.
2. Look into `cufs_restored` and compare it with `cufs`. Write down every refund, payout and settlement that `cufs` has and `cufs_restored` does not: the provider may have paid them already.
3. `backups.sh use`. The database from before stays under another name; do not remove it until everything is compared.
4. What was approved in the backup is carried out again. Every request keeps its own key, so a provider that honours it does not pay twice. Requests made after the backup are gone: enter them again only after checking them with the provider and the bank statement.

A backup from before a change of the main key also needs the key of its time: docs/KEYS.md.

This is practised: every daily backup is restored and compared, and CI runs `scripts/check-backup.sh` for every change.

### Details that were erased since the backup

A restored backup brings back details that were erased after it was made. If the old database can still be read, list them there before it goes, for each shop:
`select kind, customer_id, session_id from cufs.privacy_requests where kind in ('erasure') and outcome='done' and created_at > '<time of the backup>'`.
Ask each shop's owner to erase those again. A retention rule does its own part again at the next daily clean-up.

Accounts that were closed since: `select account_id from cufs.account_events where action='account_closed' and happened_at > '<time of the backup>'`. In the restored database, look up the email of each,
run `merchant.sh disable -email <email>`, and then `update cufs.accounts set email='closed-'||id||'@closed.invalid' where id='<account>'`.

### Whose account a closed one was
Only with a written request that names the case: `select email, closed_at from cufs.closed_accounts where account_id='<account>'`. No program and no page can read it.

## Observability
Private Prometheus-compatible metrics: request count, failed count and rate-limit denials. Request logs include request ID, status and latency. Track River retry/discard backlog, DB connections/locks, latency, errors, synthetic journal-to-intent mismatches and consumer receipt lag via secured DBA monitoring. Add OTel tracing with PII-redaction before live.

### When an alert comes
The email and the `needs a person` lines in the worker log name the problem and up to three IDs.

| Problem | What to do |
|---|---|
| `unanswered_payout`, `unanswered_settlement`, `unanswered_return` | The money is held and the worker keeps asking. Ask the provider what became of the request with this ID (a return: plan ID and step). Never pay by hand before they answer |
| `not_moving` | Approved but no job works on it, although jobs of a worker that died are taken over after 2 to 3 minutes and lost jobs are picked up again every 5 minutes. Look in the worker log for this ID and for `job failed`; restart the worker if it stands still |
| `plan_needs_attention` | Part of the money could not be brought back. The plan shows which step and why; agree with the shop on a correction |
| `held_payment` | A risk rule held it. `merchant.sh cases` lists it with the reason, `merchant.sh decide` allows or stops it (docs/SANDBOX.md) |
| `failed_job` | A background job gave up after all its tries. The log says why, under its number. If it was an event (`cufs_event_observe_v1`), `merchant.sh events-waiting` shows it, and `merchant.sh event-replay` handles that record's events again once the cause is gone (docs/SANDBOX.md) |
| `unanswered_payment` | A card payment has had no answer for an hour. The API keeps asking; ask the provider what became of the payment with this ID. The customer cannot pay again before that |
| `provider_down` | This provider failed five times in a row for this kind of request. New requests go to the next one by themselves, or wait. `merchant.sh providers` shows how it is doing. If it lasts, set it to `draining` (docs/SANDBOX.md) |
| `provider_message` | A provider told us something that fits nothing, or it has waited for an hour. `merchant.sh provider-messages` shows it and why. `contradiction` and `moved_request` are the serious ones: money may have been sent twice, so ask the provider before anything else. `unknown_account` and `wrong_amount`: money came in that no checkout can take. Nothing was booked for any of them. When the cause is gone, `merchant.sh provider-message-retry` looks at the message again (docs/SANDBOX.md) |
| `proof_ending` | A proof about a shop or a person ends within two weeks, or ended up to two weeks ago, and nothing newer was recorded. Compliance finds it under `/v1/staff/proofs`, asks for a new one, records it and lets a colleague confirm it |
| `key_old` | The main key is a year old. Change it as docs/KEYS.md says; nobody is locked out |
| `key_left` | The main key was replaced a month ago, but the old one still counts. `merchant.sh keys` shows what depends on it; retire it (docs/KEYS.md) |
| `backup_old` | `docker logs cufs-backup-1` says why. Usually the disk is full |
