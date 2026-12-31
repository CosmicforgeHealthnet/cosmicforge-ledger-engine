# CosmicForge Universal Financial System (CUFS)
**Go backend • Financial SaaS engineering foundation • v0.1.0**

The original Angular CosmicForge Pay merchant portal is an interface to this shared core. All future Individual, Business, Agent, HealthNet, Karryam and other channels depend on CUFS, not independent money engines.

## Important scope
This is initial backend scaffolding plus a functional-intent **sandbox reference slice**, not a production-ready payments processor. Real payment, transfer, refund, settlement, custody, card processing, identity/KYC, actual merchant credential issuance and other regulated capabilities are intentionally disabled. Deployment to the production environment does not enable live money. All sample data must be fictional. No raw card or customer identity data.

### What's built in source
- Go API, worker, migration, merchant administration and local-only seed commands.
- Own accounts with password sign-in and sessions, tenant-scoped membership authorisation, local temporary credentials, restricted PostgreSQL roles and row-level policies.
- Canonical economic intent create/read/list, idempotency, approval workflow, synthetic payment confirmation, immutable balanced ledger with split payments, approved corrections, closed periods and CSV export, synthetic balance and truth projection.
- Application and fictional customer-reference registers.
- PostgreSQL transactional outbox + River worker receipt, Redis distributed per-actor limiter.
- PostgreSQL migrations with checksums and serialization, runtime DB role guard, bounded HTTP server, structured logs and Prometheus-format metrics.
- Docker multi-stage non-root image, isolated local, staging and production configs, CI tests, vulnerability scans, image/SBOM signing workflow and ECS promotion/rollback script. Terraform bootstrap, cloud deployment prerequisites, OpenAPI, threat model, runbook, mapping of 235 blueprint sections.

## Getting started (first checkout)
Install Docker Desktop or Engine, Compose v2, make and Python 3. Optional native toolchain Go 1.26.12 (not the Go board game).

```bash
make lock         # resolves direct pins, go.sum and Go formatting
make local-up     # generates local secrets, builds, migrates and starts API/worker
make seed         # creates synthetic tenant; securely stores role tokens
make test-db      # unit, database, isolation and API tests in disposable containers
make integration  # HTTP security, concurrency and sandbox financial smoke tests
```
Inspect localhost:8080/health/ready; localhost:8080/v1/capabilities; localhost:9090/metrics.
The local fixture credentials are in .local/tenant.json, valid 8h. Do not commit or share.
A second tenant can be created via `docker compose run --rm -T seed > .local/other.json` (restrict permissions first), then run the smoke suite for cross-tenant record denial.

Example request using local test credentials only:
```bash
TENANT=$(python3 -c 'import json;print(json.load(open(".local/tenant.json"))["tenant_id"])')
TOKEN=$(python3 -c 'import json;print(json.load(open(".local/tenant.json"))["maker_token"])')
curl -sS -X POST "http://localhost:8080/v1/merchants/$TENANT/intents" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-order-001-key' \
  -d '{"kind":"payment","amount_minor":5000000,"currency":"NGN","reference":"DEMO-001"}'
unset TOKEN TENANT
```

## Structure
```
cmd/                     API, worker, migration, merchant administration, local seed
internal/api/            HTTP routing and controls
internal/config/         environment validation
internal/identity/       authentication and role policy
internal/financial/      canonical intent rules
internal/store/          scoped persistence and journal
internal/events/         broker-neutral event envelope
internal/jobs/           transactional River publisher and consumer
internal/provider/       who carries out payments and payouts: interfaces, two test banks, and the router between them
internal/ratelimit/      Redis rate control
internal/telemetry/      privacy-safe metrics
migrations/              transactional schema and invariants
deployments/             local roles, staging VPS (docs/VPS.md), AWS production contract
infrastructure/         Terraform bootstrap
.github/workflows/       CI, automatic staging, manual production
api/                     OpenAPI 3.1
docs/                    architecture, traceability, security, runbook
scripts/                 provisioning, integration, release scripts
```

## Local vs staging vs production
All independent deployments with separate data and secrets. Only sandbox processing exists in this code. Staging and production API require TLS-verified PostgreSQL / authenticated TLS Redis. Do not use the Compose example as a production HA architecture. Read docs/RUNBOOK.md and deployments/aws/README.md before provisioning the reference AWS infrastructure. Branch protection, deployment reviewers, OIDC roles, verified base image digests, secret vault, IAM and workload configuration must be installed in the repository/cloud manually.

## Verification status
The source compiles and passes vet, gosec, govulncheck, unit, database, API and local end-to-end tests when run locally with Docker. `make test-db` migrates as a non-superuser and exercises the real restricted database roles; without it, database tests are skipped. The GitHub workflows, AWS deployment, Terraform and load behaviour have not been exercised. This is not a certified release. docs/VALIDATION.md records the original authoring environment and the outstanding acceptance gates.

## References
docs/ARCHITECTURE.md · docs/BLUEPRINT_TRACEABILITY.csv · docs/ANGULAR_INTEGRATION.md · docs/SECURITY.md · docs/RUNBOOK.md · docs/LOAD.md · docs/REFERENCES.md
