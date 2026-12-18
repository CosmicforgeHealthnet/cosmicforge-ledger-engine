# Operations
## Local
1. Install Docker Engine/Desktop with Compose v2, make, Python3. Use Go 1.26.12 if native.
2. Run make lock (first checkout only) to resolve the pinned direct dependencies, generate go.sum, format sources. Review changes and run go mod verify; commit go.mod/go.sum before CI.
3. make local-up; check docker compose ps; make seed (writes private 8h credentials to .local/tenant.json).
4. curl http://localhost:8080/health/ready (lists postgres, redis, river and worker; causes of a "down" are in the API log); make integration. Metrics http://localhost:9090/metrics (localhost only).
5. make local-down retains volume. For a wholly disposable local database only, docker compose down -v deletes it and all synthetic data. Do not use on staging/production.

## Non-local
Separate DB/Redis/vault/IdP and account; only sandbox data. See deployments/aws/README.md. Provision OIDC issuer token introspection and pre-authorized tenant/membership via controlled administrative workflow. No public signup or tenant provisioning endpoint currently. Managed identities and separate secrets. Never copy the local database, .env or local tokens.

Release: run CI; verify go.sum, test reports, scan results, SBOM and signature. Provision infrastructure and configure environment policies/required reviewers. Trigger release on main. Verify stage public/readiness and capability status; run tenant-specific integration tests with approved synthetic credentials in staging before reviewer approves production. Production image is the exact stage digest; release workflow verifies signature and checks task configuration. A deployment named production remains sandbox-only, not financial go-live.

## Recovery
ECS deployment script attempts restoring former service revisions on failure; database migrations are forward-only. Use expand/contract migrations so old/new versions coexist. Runtime startup accepts a schema newer than the build (so the previous image can restart or roll back) and refuses an older one; a migration that breaks the previous release therefore breaks rollback. Do not automatically down-migrate or restore a database after postings. Restore isolated copy first, compare intent/journal/outbox and partner evidence, test then cut over with finance/security approval. Mock local reset is not production recovery.

## Observability
Private Prometheus-compatible metrics: request count, failed count and rate-limit denials. Request logs include request ID, status and latency. Track River retry/discard backlog, DB connections/locks, latency, errors, synthetic journal-to-intent mismatches and consumer receipt lag via secured DBA monitoring. Add alert routing and OTel tracing with PII-redaction before live.
