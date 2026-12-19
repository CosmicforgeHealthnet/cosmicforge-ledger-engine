# Angular frontend integration contract
Existing Angular PORTAL_REPOSITORY mock port must be replaced by a typed HTTP adapter; context (actor, role, organisation) is server-derived, never trusted from UI persona. The frontend ZIP purposely ships sandbox data; do not silently replace fixtures with financial facts. These are proposed initial mappings, not completed frontend integration.

| Existing screen | Backend foundation | Next gate |
|---|---|---|
| Sign in, merchant switcher | GET /v1/me/merchants: the signed-in person's merchants and role in each | Invitations |
| Overview | GET balances and intents | Real aggregation, paged filters |
| Transactions | GET intents | Payment intent/leg DTOs |
| Transaction details | GET intents/{id}, truth | Evidence timeline |
| Refunds | POST intents kind refund with payment_id, capped at the payment, checker approval | Refund execution and ledger posting |
| Customers | GET/POST customers | Privacy-safe verified customer identity |
| Balances | GET balances | Full ledger projection, currency and availability |
| Settlements | None | Settlement obligations, reconciliation |
| Transfers | POST intents kind transfer, checker approval | Beneficiary verification, reserves, dispatch |
| Settlement accounts | None | Verified partner accounts, approval |
| Disputes | None | Cases, evidence, deadlines |
| Reports | None | Async jobs and authorisation |
| Support | None | Cases and messages |
| Applications/API keys | GET/POST applications | Scoped credentials, rotate/revoke |
| Webhooks | None | Signatures, destination policy, deliveries |
| Delivery logs | Internal River observation only | Merchant-scoped delivery log |
| Sandbox/API docs | GET capabilities, OpenAPI | Client SDK and test scenarios |
| Business verification | Membership boundary only | KYB and consent |
| Team/access | Scoped roles | Onboarding, invitations, delegated grants |
| Security/notifications | Identity port, queue | Preferences, step-up, delivery |
| Pricing/policy | No pricing engine | Versioned policies and fees |

All UI mutations use genuine authorisation and validated contracts. Only synthetic payment confirmation is available. Refund/transfer approved status MUST NOT present "paid/refunded/settled". No raw PAN, CVV, bank details or real identity evidence. Use application-level scoping, issuer-specific login and server-side membership endpoints before connecting the UI to real merchants.
