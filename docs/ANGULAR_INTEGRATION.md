# Angular frontend integration contract
The web console has a demo with sample data and a connected app (`src/app/connected`) that shows only what this API returns. Context (actor, role, organisation) is server-derived. A screen whose backend does not exist says "Not connected yet".

Connected screens: Overview, Balances, Settlements, Settlement accounts, Disputes, Pricing & policy, Transactions, Transaction details, Refunds, Transfers, Customers, Applications (without API keys), Team & access, Security & notifications.

| Existing screen | Backend foundation | Next gate |
|---|---|---|
| Sign in, merchant switcher | GET /v1/me/merchants: the signed-in person's merchants and role in each | Invitations |
| Overview | GET summary, balances and intents | Fees, available and pending funds |
| Transactions | GET intents with search, filters and pages; simulate-confirm and simulate-fail | Payment legs |
| Transaction details | GET intents/{id}; truth gives the status in separate parts: provider, ledger, funds, settlement, bank, returned and delivery | A screen that shows the parts |
| Refunds | POST intents kind refund with payment_id, capped at the payment, checker approval, simulated execution with ledger posting | A real provider |
| Customers | GET/POST customers with search and totals | Privacy-safe verified customer identity |
| Balances | GET balances: available, pending until the next working day, held; GET intents for the activity | Public holidays |
| Settlements | GET settlements and their payments; simulate-pay (processing, then paid or failed with failure_reason) and simulate-match | Real payouts and bank statements, smallest payout, automatic payout |
| Transfers | POST intents kind transfer, checker approval, simulated execution with ledger posting | Beneficiary verification, a real provider |
| Settlement accounts | GET/POST settlement-accounts, request a default, approve or reject | Ownership check with the bank, cooling-off period |
| Bank comparison (no screen yet) | GET/POST bank-statements, their sample and lines, match and correct a line; GET bank-differences; approve with ledger/requests | Statements from a real bank |
| Lent permission (no screen yet) | GET/POST mandates, revoke one; mandate_id when asking for or deciding on a refund or payout. Show each person what was lent to them | Batches and plans |
| Disputes | GET disputes, files and statement, submit, accept; simulate-open and simulate-outcome | Cases and deadlines from a real bank, deadline reminders, file storage outside the database, virus scan |
| Reports | None | Async jobs and authorisation |
| Support | None | Cases and messages |
| Applications/API keys | GET/POST applications with totals; GET/POST applications/{app}/keys, rotate, revoke. A secret value is in the create/rotate reply only, so show it once with a copy button | Live keys, per-key scopes chosen by the shop |
| Checkout sessions | GET/POST checkout-sessions, GET one, cancel, simulate-transfer. Customer side: GET /v1/checkout/{token} and POST email, card, authorise, transfer, back, cancel, with no cookies, from CHECKOUT_ORIGIN | Hosted checkout page, live card provider, payment links in the console |
| Webhooks | None | Signatures, destination policy, deliveries |
| Delivery logs | Internal River observation only | Merchant-scoped delivery log |
| Sandbox/API docs | GET capabilities, OpenAPI | Client SDK and test scenarios |
| Business verification | Membership boundary only | KYB and consent |
| Team/access | GET team, invitations, change role, remove | Delegated grants |
| Security/notifications | Second step, sessions, notifications and email choices | SMS, push |
| Pricing/policy | GET pricing; fee_minor and tariff on each confirmed payment | Approved live prices, caps, taxes, agreements |

All UI mutations use genuine authorisation and validated contracts. Only synthetic payment confirmation is available. Refund/transfer approved or processing status MUST NOT present "paid/refunded/settled"; only succeeded does, as a sandbox result. No raw PAN, CVV or real identity evidence. Bank accounts are test details: only the bank, the account name and the last four digits are kept. Use application-level scoping, issuer-specific login and server-side membership endpoints before connecting the UI to real merchants.
