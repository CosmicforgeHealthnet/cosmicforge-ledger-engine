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

# Sandbox banks and recipients

A recipient is somebody a shop will pay out to, such as a doctor or a pharmacy that works through it. Payouts
come later; for now a shop can check accounts and keep its recipients.

The banks are all made up, so none can be taken for a real one, and nothing reaches a real bank:

    GET  /v1/merchants/{tenant}/banks
    POST /v1/merchants/{tenant}/banks/resolve        {"bank_code":"900001","account_number":"0123456789"}

`resolve` gives a made-up name on the account, the same every time. Two numbers fail on purpose:

| Account number | Answer |
|---|---|
| `0000000000` | 422 `account_not_found` |
| `9999999999` | 503 `bank_unavailable`, try again later |
| any other 10 digits | 200 with `account_name` and `last4` |

    POST /v1/merchants/{tenant}/recipients           {"bank_code":"900001","account_number":"0123456789","reference":"doctor:42"}
    GET  /v1/merchants/{tenant}/recipients?reference=doctor:42&state=active
    GET  /v1/merchants/{tenant}/recipients/{id}
    POST /v1/merchants/{tenant}/recipients/{id}/disable   {}

A recipient keeps the bank, the name the check found and the last four digits; the whole number is never stored.
`reference` is the shop's own name for the recipient, such as its user id. Asked again with the reference of an
active recipient and the same account, the call gives that one back (200), so a server can repeat it safely. A
new account for the same reference needs the old recipient disabled first. A recipient is never changed, only
disabled, and a disabled one stays disabled.

Who can: a shop's server with its secret key, and owners and makers with a recent second step. Every role can
read. Checks are limited to 60 a minute and additions to 300 an hour per shop.
