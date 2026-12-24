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

A recipient is somebody a shop pays out to, such as a seller, driver or partner. A shop checks their
account, keeps them as a recipient, and asks for payouts to them.

The banks are all made up, so none can be taken for a real one, and nothing reaches a real bank:

    GET  /v1/merchants/{tenant}/banks
    POST /v1/merchants/{tenant}/banks/resolve        {"bank_code":"900001","account_number":"0123456789"}

`resolve` gives a made-up name on the account, the same every time. Two numbers fail on purpose:

| Account number | Answer |
|---|---|
| `0000000000` | 422 `account_not_found` |
| `9999999999` | 503 `bank_unavailable`, try again later |
| any other 10 digits | 200 with `account_name` and `last4` |

    POST /v1/merchants/{tenant}/recipients           {"bank_code":"900001","account_number":"0123456789","reference":"seller:42"}
    GET  /v1/merchants/{tenant}/recipients?reference=seller:42&state=active
    GET  /v1/merchants/{tenant}/recipients/{id}
    POST /v1/merchants/{tenant}/recipients/{id}/disable   {}

A recipient keeps the bank, the name the check found and the last four digits; the whole number is never stored.
`reference` is the shop's own name for the recipient, such as its own user id. Asked again with the reference of an
active recipient and the same account, the call gives that one back (200), so a server can repeat it safely. A
new account for the same reference needs the old recipient disabled first. A recipient is never changed, only
disabled, and a disabled one stays disabled.

Who can: a shop's server with its secret key, and owners and makers with a recent second step. Every role can
read. Checks are limited to 60 a minute and additions to 300 an hour per shop.

# Payouts

    POST /v1/merchants/{tenant}/payouts      {"amount_minor":250000,"currency":"NGN","recipient_id":"…","reference":"WD-1001","reason":"Weekly earnings"}
    GET  /v1/merchants/{tenant}/payouts?recipient=…&state=approval_pending
    GET  /v1/merchants/{tenant}/payouts/{id}

A payout is a transfer to a recipient. A shop's server asks for it with its secret key and an `Idempotency-Key`;
owners and makers can ask too, with a recent second step. It takes money that is available now and holds it.
Then an owner or checker approves or rejects it on the Transfers page (or `POST /intents/{id}/approve`), and is
told by email that one is waiting. Approved, it counts as paid in the sandbox and `payout.succeeded` is sent;
rejected, `payout.failed`. The webhook carries the recipient with its reference, so the shop knows whose
withdrawal it was. A recipient that was disabled gets no new payout, and a waiting one can then only be rejected.

# Saved cards

    POST /v1/merchants/{tenant}/checkout-sessions   {"amount_minor":500000,"return_url":"…","customer_id":"…","save_card":true}
    GET  /v1/merchants/{tenant}/cards?customer=…
    POST /v1/merchants/{tenant}/cards/{id}/charge   {"amount_minor":500000,"reference":"INV-2001"}
    POST /v1/merchants/{tenant}/cards/{id}/remove   {}

A shop that wants to charge a customer again later, such as for a subscription, opens a checkout with one of its
customer records and `save_card: true`. The checkout page then shows an unticked "Save this card for future
payments" box. Only when the customer ticks it and the payment succeeds is the card kept: its brand, last four
digits and expiry, never the number or CVC. The session's `saved_card_id` and the `checkout.completed` webhook say
which card it is.

`POST /cards/{id}/charge` takes a payment at once, with no customer there and no bank code. It needs an
`Idempotency-Key`, like any payment, and its answer is final: `sandbox_confirmed` with `payment.succeeded`, or
`sandbox_failed` with `payment.failed`. Both webhooks carry `card_id`. A removed or expired card is refused
(`card_removed`, `card_expired`); a card expires at the end of its month, Lagos time. Remove a card whenever the
customer asks; it is never charged again.

| Test card | At checkout | Later charges |
|---|---|---|
| 4111 1111 1111 1111 | Approved | Approved |
| 5555 5555 5555 4444, 5060 9900 0000 0000 001 | Bank code, then approved | Approved |
| 4000 0000 0000 0341 | Approved | Declined, as a card that ran out of money |
