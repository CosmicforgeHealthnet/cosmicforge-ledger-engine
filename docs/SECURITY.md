# Threat model and release gates
Confidential financial data, tenant membership, money instructions, ledger integrity, credentials and audit evidence are the protected assets.

| Threat | Implemented foundation | Remaining live gate |
|---|---|---|
| Tenant leakage/BOLA | Server membership, explicit tenant predicates, transaction-local FORCE RLS, cross-tenant tests | Per-application and delegated authority; isolation penetration test |
| Credential misuse | Argon2id passwords, limited guesses, HttpOnly SameSite session cookie with idle and absolute expiry, hashed session tokens, local hashed short-lived credentials, no request logging, second step at every sign-in (authenticator app, backup code or email), a recent code for refunds, transfers and approvals, at most five tries per challenge and limits per account, alerts for new devices, password, second-step and team changes | Phishing-resistant passkeys, requiring the app for staff who approve money, token binding/rotation, rotation of the second-step key |
| API key misuse | Secret keys shown once and stored as SHA-256 hashes; fixed rights (read, payments, refunds that wait for a person; no transfers, team, bank accounts or keys); optional address list checked on the address the gateway adds; a recent second step to create, rotate or revoke; rotation stops the old key at once; at most five active per application; revoking is final and recorded | Live-mode keys, secret scanning partners, per-key scopes, alerts on use from new addresses |
| Duplicate operations | Atomic durable idempotency, reference uniqueness, locked transitions, unique journal, durable events | Provider idempotency, replay/evidence controls for real money |
| Ledger tampering | Immutable paired journal, scoped FK, deferred invariants, constrained types, audit events | Multi-leg posting controls, financial reconciliation, reserves, external immutable evidence/WORM |
| Abuse/DoS | Body/header bounds, deadlines, Redis limit after identity, fail closed, bounded pools | Edge WAF/IP budgets before identity, circuit breakers, load tests, quotas, multi-AZ |
| Supply chain | Pinned direct versions, lock gate, test/vet/govulncheck, digest-based build, Trivy, SBOM, Cosign | Resolve dependency lock, verify all image digests/SHAs, SAST/DAST and independent security review |
| Secret leakage | Separate credentials, no defaults, no sensitive payload logs, no local auth outside local | Vault rotation, KMS, audit CloudTrail, secret scanning and break-glass process |
| SSRF and replay | No arbitrary URL feature; the API makes no outbound requests | Signed outbound webhooks, destination allowlist/public DNS verification and egress proxy; timestamp/replay inbox |
| Insider abuse | Restricted roles, checker cannot approve their own request; an owner can, and the approval records it, immutable audit | Segregated support/admin roles, dual control, MFA and privileged access management |
| Disaster | Durable PostgreSQL transaction model and migration checks | Encrypted PITR/backup restore tests, multi-AZ, defined RPO/RTO, DR exercises |

Adopt OWASP ASVS 5.0 and NIST SSDF as verification baselines; no claim of conformance. Determine PCI DSS 4.0.1 scope with a qualified assessor when card acceptance is designed. Hosted/tokenized provider payment flows preferred; do not receive PAN/CVV/identity documents in this version. Regulatory approval, actual custodial/rail agreements, Nigeria and country-specific data/privacy obligations require legal and compliance review. Remain fail-closed.

No real customer information or funds are accepted. Access log includes method/status/duration and request ID only. Operational errors omit provider tokens and DB URLs. Store no secrets in job payloads or domain events. Audit in this scaffold is append-only to runtime roles, not tamper-proof against a DBA. External immutable audit export and signed evidence required before live.

## Security response
Incident: revoke affected identities, close provider capability routes, stop dispatch workers if money movement suspected, preserve evidence, identify affected tenants, reconcile with partners, communicate per policy, restore and verify. Do not delete financial history. Update threat model and run tests after incident.
