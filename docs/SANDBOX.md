# Sandbox scenarios

**Developers → Sandbox & API docs** lists fixed tests. Running one makes ordinary sandbox records, as a shop's own
server would, then checks that CUFS did what it promises. No money moves.

| Scenario | What it does | Expected |
|---|---|---|
| Successful card payment | ₦10,000.00 test payment, accepted by the simulated bank | Succeeded, 1 outcome, `payment.succeeded` |
| Declined card payment | The same, declined | Failed, nothing booked, `payment.failed` |
| Timeout, then verified success | The simulated bank does not answer; verification then says succeeded; the confirmation comes twice | Succeeded once, no duplicate charge |
| Duplicate request / idempotency | The same request twice with one `Idempotency-Key` | The first payment again, marked as a replay |
| Amount or currency mismatch | The key reused for another amount, and a payment in USD | Both refused; one payment exists |
| Partial refund | ₦4,000.00 of a ₦10,000.00 payment, approved by a second test person | Approved, ₦6,000.00 still refundable, `refund.succeeded` |
| Settlement mismatch | A simulated bank statement ₦1.00 short of what CUFS expects | Flagged; nothing paid or reconciled |

The records stay: they show in Payments and Balances, join settlements, and their webhooks are sent, so you can
check your own server too. Their references start with `TEST-`. The steps act as test people with only the
role each needs; they are not you.

Who can run: owners, developers and sandbox operators, 30 runs an hour per shop. API keys cannot.

    POST /v1/merchants/{tenant}/sandbox/scenarios/{scenario}/run   {}
    GET  /v1/merchants/{tenant}/sandbox/scenarios

The API description is public at `GET /v1/openapi.json`.
