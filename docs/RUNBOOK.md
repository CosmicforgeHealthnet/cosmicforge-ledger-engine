# Operations
## Local
1. Install Docker Engine/Desktop with Compose v2, make, Python3. Use Go 1.26.12 if native.
2. Run make lock (first checkout only) to resolve the pinned direct dependencies, generate go.sum, format sources. Review changes and run go mod verify; commit go.mod/go.sum before CI.
3. make local-up; check docker compose ps; make seed (writes private 8h credentials to .local/tenant.json).
4. curl http://localhost:8080/health/ready (lists postgres, redis, river and worker; causes of a "down" are in the API log); make integration. Metrics http://localhost:9090/metrics (localhost only).
5. make local-down retains volume. For a wholly disposable local database only, docker compose down -v deletes it and all synthetic data. Do not use on staging/production.

## Non-local
Separate DB/Redis/vault/IdP and account; only sandbox data. See deployments/aws/README.md. Provision OIDC issuer token introspection and pre-authorized tenant/membership via controlled administrative workflow. No public signup or tenant provisioning endpoint currently. Managed identities and separate secrets. Never copy the local database, .env or local tokens.

Branches: short-lived `feature/...` branches merge into `staging` by pull request. `main` holds only code that has been tested on staging: bring it up to date by merging `staging` into it, never by committing to it directly.

Release:
1. A push to `staging` runs CI, builds, scans and signs one image, and deploys it to the staging VPS (staging.yml, docs/VPS.md). Building and deploying are skipped until the repository variable DEPLOY_ENABLED is `true`.
2. Test staging with approved synthetic credentials and check /health/ready.
3. Merge `staging` into `main`, then run the production workflow from `main` by hand with the commit that was tested on staging. It refuses a commit that is not in `main` or has no successful staging deployment, verifies the signature, copies the same image digest to AWS and deploys it to ECS without rebuilding. Starting it is the approval, because required reviewers are not available to private repositories on every GitHub plan.
4. To roll back, run it again with the previously released commit.

Protect `main` and `staging` (pull request and passing CI required), and restrict the staging environment to the `staging` branch and the production environment to `main`. A deployment named production remains sandbox-only, not financial go-live.

## Recovery
ECS deployment script attempts restoring former service revisions on failure; database migrations are forward-only. Use expand/contract migrations so old/new versions coexist. Runtime startup accepts a schema newer than the build (so the previous image can restart or roll back) and refuses an older one; a migration that breaks the previous release therefore breaks rollback. Do not automatically down-migrate or restore a database after postings. Restore isolated copy first, compare intent/journal/outbox and partner evidence, test then cut over with finance/security approval. Mock local reset is not production recovery.

## Observability
Private Prometheus-compatible metrics: request count, failed count and rate-limit denials. Request logs include request ID, status and latency. Track River retry/discard backlog, DB connections/locks, latency, errors, synthetic journal-to-intent mismatches and consumer receipt lag via secured DBA monitoring. Add alert routing and OTel tracing with PII-redaction before live.
