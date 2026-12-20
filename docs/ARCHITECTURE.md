# CUFS architecture foundation
Scope: Phase 0 plus deliberately bounded synthetic reference vertical slice. Source of truth: CUFS Master v2.1 and enterprise architecture pack v2.0, supported by Individual, Business and Agent v1.1. The Angular merchant portal remains a separate channel. No channel-specific financial ledger.

## Logical layers
```mermaid
flowchart TD
  CH[Pay / Individual / Business / Agent / Ecosystem] --> EDGE[WAF and API gateway]
  EDGE --> API[Versioned CUFS Go API]
  API --> ID[Identity and scoped authority]
  API --> INT[Economic Intent]
  INT --> POL[Policy / approval / risk gate]
  POL --> EXEC[Execution and provider capability port]
  EXEC --> J[Canonical ledger]
  EXEC --> TRUTH[Financial Truth]
  J --> PG[(PostgreSQL)]
  INT --> PG
  PG --> EV[Transactional outbox and River queue]
  EV --> W[Independent Go workers]
  W --> OBS[Durable consumer receipts]
  API --> R[(Redis rate limiter)]
  EXEC -. blocked live .-> PSP[Licensed provider / bank]
```
Deployment is a modular monolith with separate API/worker/migrate entrypoints. Business channels cannot directly modify databases or providers. Tenant ID is a merchant/organisation scope, not an identity: one user can hold memberships in multiple legal entities. Future person/agent/platform principals share canonical identity and authority, not separate ledgers. Current vertical slice supports merchant memberships only.
- Environment marker recorded in each database, checked by migration/API/worker/seed. Accidental staging-to-production DB reuse fails before startup.
- Database: PostgreSQL, scoped transactions with RLS and explicit predicates, constrained journal pair, audit events, durable event envelopes. Sandbox-only mode DB checks.
- Redis: distributed subject/tenant fixed-window rate limiter, non-authoritative, fail-closed.
- River: same PostgreSQL transaction as intent/audit/outbox, durable jobs; independently scalable worker. The consumer writes an idempotent receipt and, in the same transaction, notifications for the right members. No webhook delivery yet. Outbox remains durable; future broker relay publishes versioned events with inbox deduplication, ordering per aggregate and reconciliation.
- Cloud: AWS reference architecture per blueprint. ECS first, independently scalable API and workers. Add MSK/EventBridge for multiple external consumers/fanout/replay only once ordering, retention and throughput requirements are known.
- Own accounts: email and password (Argon2id), with a random session token in an HttpOnly, SameSite=Strict cookie. Passwords, codes and sessions are stored only as hashes, and the API reaches them only through database functions. A forgotten password is replaced through an emailed single-use link. Sign-up creates nothing until the person opens the emailed link and repeats the password; then the account and its shop are created together. Every sign-in needs a second step: a code from an authenticator app (TOTP), a single-use backup code, or without an app a code by email. A browser can be trusted for 30 days; a new password or app ends that. Creating or deciding a refund or transfer needs a code from the last five minutes, whatever the browser. Authenticator secrets are encrypted with a key that only the API and worker have, and emailed codes are calculated from that key, so the database holds neither. Owners invite people by email, change roles and remove members in the app. The database itself checks for every change that the session belongs to an owner with a recent second step, keeps at least one owner, and ends invitations whose sender is no longer an owner.
- Notifications: each one is stored for the app, and a separate job emails it through Resend when the person wants that topic by email. Security messages are always emailed. Jobs hold only IDs, and the provider recognises a repeated email for 24 hours. The app asks for news every 30 seconds without keeping the session open. Not built yet: instant and mobile push.
- Local only credentials are explicitly seeded, hashed, limited to 8 hours, and cannot be enabled in staging or production. No live keys issued.
- Role-specific least privilege DB connections. RLS is defense-in-depth, not a substitute for parameterised SQL and server-side tenant resolution. RLS scopes can be set by trusted application code, so a compromised runtime DB credential is still high impact.
- Production deployment mode does NOT unlock live processing. No application, environment flag or provider adapter can enable real money in this release.

## Reference financial lifecycle
Payment reference: created -> sandbox_confirmed, with one synthetic double-entry journal for the payment and one for its fee (merchant payable to fee income). The fee comes from the price list in use at that moment (`cufs.tariffs`, test prices, never edited) and the database checks it. A refund does not return the fee. A simulation requires the owner or sandbox_operator role and is logged. No provider finality.
Refund and transfer: approval_pending -> approved or rejected. Approval is not execution. A refund names a confirmed payment of the same tenant; pending plus approved refunds cannot exceed it, enforced under a payment row lock by both the store and a database trigger. Refunds created before this link can only be rejected. No balance reservation, settlement or real payout occurs. Production implementation must use linked original intent / beneficiary validation, reserves, checks, steps, independent approval, partner idempotency, unknown outcome verification, event evidence, reversible accounting and reconciliation.
Settlement account: in_review -> approved or rejected. The first approved account of a shop is its default; another one becomes the default only through its own approved request. The database checks both, keeps every request and stores only the last four digits of the number. Approval is not a check with the bank.

Settlement: draft -> ready (both worked out, not stored) -> paid -> reconciled. A payment is due on the next working day; everything due and unpaid is one ready batch. It pays out all available money: gross - fees - money held for refunds and transfers + what is left from earlier. Paying stores the batch with its payments and posts one journal entry (merchant payable to clearing); the database checks the sums, the bank account and that held money stays. Payouts and new transfers of one shop take turns, and a transfer cannot ask for more than is available. A person simulates both steps; nothing is sent.

Dispute: evidence_required -> submitted -> under_review -> won or lost; withdrawn at any time, and accepted (lost without contest) before submission. A payment can be disputed once, and its refunds plus the dispute cannot exceed it. While open, the amount is held: it is not in the available balance and settlements keep it back. A lost dispute posts one journal entry (merchant payable to clearing). If the payment was already paid out, the balance goes below zero and the next settlement makes up for it. Evidence is one file each for order, delivery and correspondence (PDF, PNG or JPEG, up to 1 MB, checked by content, stored in the database under row-level security, always served as a download) and a written statement; nothing changes after submission or after the deadline of seven days. A person plays the bank; nothing is sent.

Amounts are integer minor units; NGN only in scaffold. Journal pair enforces equal debit/credit and distinct scoped accounts. This is not a universal multi-leg ledger; multi-currency, fees, reversals, reservations, balances and full risk policies are future gates. Actual funds reside at licensed custodians.
Idempotency key is scoped by tenant, mode, actor, operation and canonical payload digest. Concurrent retries return the same intent, conflicting payloads fail 409. Reference uniqueness provides an additional guard. Replays return current resource, not an original response snapshot. Confirmation and approvals lock the intent row and are state-idempotent; no execution outside DB.
External timeout is UNKNOWN, not failed; before future retry query stable provider reference or reconcile. Never treat an HTTP 200 or callback alone as final settlement. Event consumers must be idempotent and unknown outcomes reconciled. Not implemented: actual provider orchestration, standardized risk rules, cryptographic signing/inbox, nonlocal step-up/multifactor enforcement at execution, external webhooks, full transaction finality.
