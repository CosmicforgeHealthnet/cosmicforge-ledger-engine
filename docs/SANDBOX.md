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
| Partial refund | ₦4,000.00 of a ₦10,000.00 payment, approved by a second test person | Approved, ₦6,000.00 still refundable, then `refund.succeeded` |
| Settlement mismatch | A simulated bank statement ₦1.00 short of what CUFS expects | Flagged; nothing paid or reconciled |

The records stay: they show in Payments and Balances, join settlements, and their webhooks are sent, so you can
check your own server too. Their references start with `TEST-`. The steps act as test people with only the
role each needs; they are not you.

Who can run: owners, developers and sandbox operators, 30 runs an hour per shop. API keys cannot.

    POST /v1/merchants/{tenant}/sandbox/scenarios/{scenario}/run   {}
    GET  /v1/merchants/{tenant}/sandbox/scenarios

The API description is public at `GET /v1/openapi.json`.

# Paying on the checkout page

Every checkout is a sandbox one: no real card is charged and no real transfer is possible. The page only takes the
test cards below, so a real card number is never typed into it. The page lists them under **Test cards** too.

| Card number | Result |
|---|---|
| 4111 1111 1111 1111 (Visa) | Approved at once |
| 5555 5555 5555 4444 (Mastercard) | The bank asks for a code; `123456` approves |
| 5060 9900 0000 0000 001 (Verve) | The bank asks for a code; `123456` approves |
| 4000 0000 0000 9995 (Visa) | Declined |
| 4000 0000 0000 3006 (Visa) | The bank asks for a code, then declines |
| 4000 0000 0000 0341 (Visa) | Approved; later charges of the saved card are declined |
| 4000 0000 0000 0259 (Visa) | No answer at first; approved after about half a minute |
| 4000 0000 0000 0267 (Visa) | No answer at first; declined after about half a minute |

Use any future expiry date (such as 12 / 30) and any 3-digit CVC. Any other number is refused with "This card
number is not complete or has a typing mistake" or "not a test card". A wrong bank code is refused; after too
many failed tries, cards are paused for a while and a bank transfer still works.

**Bank transfer.** Choose Bank transfer and the page shows an account for this payment only, open for 30
minutes. Then either:

- press **Simulate the transfer** on the page: the pretend bank sends what is still due and the payment is
  done, or
- send any amount from the shop's side, from the console or with
  `POST /v1/merchants/{tenant}/checkout-sessions/{id}/simulate-transfer {"amount_minor":…}` (owner or sandbox
  operator). Exact or more pays it, and more is returned; less waits for the rest; money for a closed session is
  returned.

Either way the customer goes back to the shop's `return_url`, and `checkout.completed` and `payment.succeeded` are
sent as for a card.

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

`subject_ref` says whose payout account it is: the shop's own number for the person. One person can have several
accounts, each with its own `reference`. A recipient without it can be told once, by sending the same call again with
it. Fraud signals of CosmicForge apps find the person by it, or by `reference` when it is missing.

Who can: a shop's server with its secret key, and owners and makers with a recent second step. Every role can
read. Checks are limited to 60 a minute and additions to 300 an hour per shop.

# Payouts

    POST /v1/merchants/{tenant}/payouts      {"amount_minor":250000,"currency":"NGN","recipient_id":"…","reference":"WD-1001","reason":"Weekly earnings"}
    GET  /v1/merchants/{tenant}/payouts?recipient=…&state=approval_pending
    GET  /v1/merchants/{tenant}/payouts/{id}

A payout is a transfer to a recipient. A shop's server asks for it with its secret key and an `Idempotency-Key`;
owners and makers can ask too, with a recent second step. It takes money that is available now and holds it.
Then an owner or checker approves or rejects it on the Transfers page (or `POST /intents/{id}/approve`), and is
told by email that one is waiting. Approved is not paid yet: the simulated bank carries it out, normally within
seconds, and then its state is `succeeded` and `payout.succeeded` is sent. When it was rejected, or the bank refused
it, `payout.failed` is sent; `decision_reason` or `failure_reason` says why. The webhook carries the recipient with its reference, so the shop knows whose
withdrawal it was. A recipient that was disabled gets no new payout, and a waiting one can then only be rejected.

# Results of refunds and transfers

An approved refund or transfer goes `approved`, `processing`, then `succeeded` or `failed`. The balance changes only
on `succeeded`; until then the money is held, and after `failed` it is free again. These exact amounts give special
results:

| Amount | Result |
|---|---|
| ₦101.01 (`10101`) | The bank refuses it: `failed` |
| ₦102.02 (`10202`) | No answer at first, then `succeeded` |
| ₦103.03 (`10303`) | No answer at first, then `failed` |
| ₦104.04 (`10404`) | Never an answer: it stays `processing` with its money held, and is asked about again and again |
| anything else | `succeeded` |

A refund or transfer needs money in the balance (`not_enough_available`, 409). The fee of a payment is not given back, so
a full refund may take the balance below zero by that fee; the next payments make up for it.

# Cancelling, changing and expiry

    POST /v1/merchants/{tenant}/intents/{id}/cancel   {"reason":"Wrong person"}
    POST /v1/merchants/{tenant}/intents/{id}/change   {"change_reason":"Typing mistake","amount_minor":150000}

Both work for a refund or payout until it is sent, before or after its approval, and its money is free again. Once the bank
was asked, the answer is `conflict`. An owner, maker or checker can cancel; an owner or maker can change. A shop's server
can do both with its secret key.

A change never touches the old request. It closes, and a new one takes its place, linked by `replaced_by` and `replaces`.
The new one needs an approval of its own, even when the old one had one. It needs an `Idempotency-Key`. When the new
request is not possible, the old one stays as it was.

A request that was not sent by `expires_at` closes by itself. Choose the time when you ask, at most 90 days ahead; without
one it is 30 days. This also counts for one that was approved but is held.

A closed request has the state `rejected` when nobody had approved it, or `failed` when somebody had, and `closed` says
`cancelled`, `expired` or `changed`. A step of a plan ends only with its plan. A payout of a batch can be cancelled alone,
but not changed.

# Plans

    POST /v1/merchants/{tenant}/plans   {"reference":"VISIT-42","reason":"Visit of 29 December","steps":[
      {"type":"split","payment_id":"...","shares":[{"to":"recipient","recipient_id":"...","amount_minor":850000}]},
      {"type":"payout","recipient_id":"...","from_shares":true,"amount_minor":850000},
      {"type":"refund","payment_id":"...","amount_minor":50000}]}
    GET  /v1/merchants/{tenant}/plans?progress=needs_attention
    GET  /v1/merchants/{tenant}/plans/{id}
    POST /v1/merchants/{tenant}/plans/{id}/approve   {"reason":"..."}      or /reject

A plan is up to 20 steps that belong together: all of them happen, or the ones that did are undone. The order is splits,
then payouts, then at most one refund. One approval covers all steps. The splits then happen at once, and the money of
every other step is held, so a plan never stops halfway for want of money.

When a step fails, the steps after it are never sent, and the ones before it are undone, the last one first. A split
gets a reversing entry. For a payout the bank is asked to bring the money back. A refund cannot be taken back from a
customer, which is why it comes last. The plan ends as `succeeded`, `undone`, or `needs_attention`: something could not
be undone, `undo_failure` says why, and a person must sort it out. The owners and the person who asked are told by email.

To try it: a payout of ₦101.01 (`10101`) is refused, so the plan is undone. A payout of ₦105.05 (`10505`) succeeds, but its
bank does not give it back: put it before a payout of ₦101.01, and the plan ends as `needs_attention`.

# Many payouts at once, or later

    POST /v1/merchants/{tenant}/payout-batches   {"reference":"WEEK-53","reason":"Weekly pay","send_at":"2027-01-04T08:00:00Z","payouts":[
      {"recipient_id":"...","amount_minor":2500000,"reference":"W53-ADA"},
      {"recipient_id":"...","amount_minor":1800000}]}
    GET  /v1/merchants/{tenant}/payout-batches?batch=approved
    GET  /v1/merchants/{tenant}/payout-batches/{id}
    POST /v1/merchants/{tenant}/payout-batches/{id}/approve   {"reason":"..."}      or /reject, or /cancel

A batch is 1 to 200 payouts with one approval. One payout for later is a batch of one. Asking for it needs an
`Idempotency-Key` and checks everything: when one payout is the problem, the answer names it as `item`, starting at 1, and
nothing is made. No money is held until the batch is approved; from then on all of it is, so it is there when the time comes.

`send_at` lies ahead, at most 90 days. Without it, or when it is over before somebody approves, the payouts are sent at once.
Right before a payout is sent, the shop, its approver, the recipient, the limits and the risk rules are checked again.
Every payout stands for itself: one that fails does not stop the others, and its money is free again. A batch is `finished`
when each has its result, and `succeeded` and `failed` say how many. Limits count a payout on the day of the approval.

An owner, maker or checker can cancel a batch before or after its approval. What was not sent yet is stopped and its money
is free again; what the bank was already asked for goes on. When nothing can be stopped any more, the answer is `conflict`.
Each payout sends its own webhook, and `payout_batch.finished` tells that the batch is over. People get one message for a
batch, not one for each payout.

To try it: put a payout of ₦101.01 (`10101`) between two others. It fails and the others succeed.

## Limits on money that leaves

A shop can limit its refunds and its transfers (payouts are transfers). Limits count once an owner or checker approves them. Leave out what should have no limit; a new request replaces all three numbers.

    GET  /v1/merchants/{tenant}/limits
    POST /v1/merchants/{tenant}/limits/requests   {"applies_to":"shop","kind":"transfer","per_payment_minor":5000000,"per_day_minor":50000000,"reason":"Start small"}
    POST /v1/merchants/{tenant}/limits/requests/{id}/approve   {"reason":"..."}      or /reject

`applies_to` is `shop` (everybody together) or `owner`, `maker` or `api_key` (each person or key on their own). A request over a limit is refused with `over_payment_limit`, `over_daily_limit` or `over_monthly_limit`.

CosmicForge can set a maximum above these, which no shop can change. Amounts are in kobo:

    merchant maximum -merchant all -kind transfer -payment 100000000 -day 500000000 -month none -reason "First maximum"

## Two or more approvers for large amounts

    GET  /v1/merchants/{tenant}/approval-rules
    POST /v1/merchants/{tenant}/approval-rules   {"kind":"transfer","levels":[{"from_minor":100000000,"approvers":2},{"from_minor":1000000000,"approvers":3}],"reason":"Two from 1 million"}
    POST /v1/merchants/{tenant}/approval-rules/{id}/approve   {"reason":"..."}      or /reject

Refunds and transfers (payouts are transfers) have a rule each, with up to three levels and up to five people. Without one,
a single person is enough, as before. The people approve with the same call as always. Until the last one did, the request
stays `approval_pending`, and `approvals` says how many are `needed` and `given`. One person is enough to reject.

- They are different people. An owner who approves their own request counts as one of them.
- A batch, and all payouts of a plan, count with their total. Separate requests count on their own: use limits against many small ones.
- A changed request starts again without approvals.
- Whoever leaves the team, or may not approve any more, does not count. That is checked again right before the money leaves.
- A new rule needs as many people as the most that the old one asks for, so nobody switches it off alone. A rule that asks for
  more people than the shop has owners and checkers is refused (`too_few_approvers`).

Settlements to the shop's own bank account, ledger corrections and limits still need one person.

## Permission that is lent for a time

An owner can let one person of the team ask for refunds or payouts, or approve them, although their role does not, for example during a holiday.

    POST /v1/merchants/{tenant}/mandates   {"member_id":"...","action":"approve","kind":"transfer","purpose":"While Ada is away","max_minor":5000000,"total_minor":20000000,"ends_at":"2027-01-15T17:00:00Z"}
    GET  /v1/merchants/{tenant}/mandates?lent=active
    POST /v1/merchants/{tenant}/mandates/{id}/revoke   {"reason":"..."}

`action` is `ask` or `approve`, `kind` is `refund` or `transfer` (payouts are transfers). `max_minor` is the most for one request and `total_minor` for all of
them together. `recipient_id` allows payouts to that recipient only. It can start later (`starts_at`) and lasts at most 90 days.

Whoever holds it names it: `"mandate_id":"..."` in `POST intents`, `payouts` and `intents/{id}/approve` or `/reject`. The request then shows `mandate_id`
or `decision_mandate_id` for ever. They need a fresh code as everybody else, and get a message when something is lent to them.

- Only owners lend, only to somebody of the team who is not an owner, and nobody can lend on. API keys and connected apps cannot use it.
- Nobody approves what they asked for themselves.
- It never counts where two or more people must approve, nor for batches, plans, limits, ledger corrections and settlements.
- The limits of the shop count as always. What was rejected or failed is free to use again.
- It is checked when it is used, when the request is approved, and again right before the money leaves. If it was taken back or has ended by then, the
  request fails with that reason and its money is free again. Money that is on its way already is not stopped.
- An owner takes it back at once, without a code. Whoever holds it can give it back. It also ends for good when that person leaves the team, or when
  whoever lent it is no longer an owner.

## Accounts for people, businesses and agents

An app that keeps money for its own customers opens an account for each. The account's `id` is its permanent CUFS Account ID: it stays the same when a bank or an account number changes.

    GET  /v1/merchants/{tenant}/currencies
    POST /v1/merchants/{tenant}/accounts                    {"type":"personal","currency":"NGN","name":"Ada Test","reference":"patient-7","reason":"New patient"}
    POST /v1/merchants/{tenant}/accounts/{id}/freeze        {"reason":"Lost phone"}      or /unfreeze, /close
    GET  /v1/merchants/{tenant}/account-changes
    POST /v1/merchants/{tenant}/account-moves               {"from_account_id":"…","to_account_id":"…","amount_minor":150000,"currency":"NGN","reason":"Visit"}
    GET  /v1/merchants/{tenant}/account-positions

| Type | Whose money | Who opens it |
|---|---|---|
| `personal`, `business`, `agent` | A customer's | A secret key, maker or owner, at once |
| `treasury` | The company's own | Maker or owner; a second person approves |
| `settlement` | Where the money lies: needs `institution`, and `holds` (`customer` or `company`) | Maker or owner; a second person approves |

- Freezing works at once. Nothing goes out, and only money that really arrived at the bank comes in. A second person lets the account go again.
- An account closes only when it is empty and nothing waits, and for good.
- A secret key moves its customers' money at once, because the customer asked the app. A person of the team needs a second person, and so does every move of treasury money; the money is held until then.
- Customers' money and the company's never mix (`accounts_do_not_mix`).
- `account-positions` shows what the institutions hold next to what is owed from it. The difference is always zero.

To play money that arrives, open a settlement account and send `POST account-moves/simulate-funding` as an owner or sandbox operator, from the settlement account to the customer's. `reference` is the bank's own number of the credit; it counts once.

Naira is the only approved currency. `XTS`, the code that ISO 4217 keeps for tests, has three decimals and shows that currencies never mix. Others are refused with `currency_not_approved`. Payments, payouts and settlements stay in naira.

These accounts are pretend money and are not connected to the shop's own balance, checkout or payouts to a bank.

## Risk checks

CosmicForge can have large, frequent or stopped amounts held back, and make new recipients wait. No rule is set at first. Amounts are in kobo:

    merchant risk -merchant all -kind transfer -stop none -review 100000000 -count 50 -wait 24 -reason "First rule"
    merchant cases
    merchant decide -merchant <merchant ID> -request <request ID> -decision allow -by "Ada" -reason "Called the shop"

An approved payout that is held shows `"hold":"waiting"` with `hold_until`, or `"hold":"in_review"`. A stopped one fails with "Stopped by a risk check" and its money is free again. A payment above `-stop` is refused with `stopped_by_risk_check`, and a settlement soon after a change of the default account with `bank_account_too_new`.

### Fraud signals between apps

A CosmicForge app can warn about a person ([CONNECTED_APPS.md](CONNECTED_APPS.md)). Refunds and payouts that this person receives, asks for or approves are then held with `"hold":"in_review"` in every shop. A signal never stops anything itself.
The shop is not told why. When each kind counts, and for how many days, is set for all apps together:

    merchant signal-rules
    merchant signal-rule -kind mule -state strong -count 90 -reason "Too many false warnings"

`any` counts every warning, `strong` only those where the app is sure or two apps warn about the same person, `off` none. Compliance and auditors see all signals under `GET /v1/staff/signals`. A wrong one ends when one person of compliance
asks (`POST /v1/staff/signals/{id}/dismiss`) and another one agrees (`…/agree`, or `…/keep`), each with a reason.

A case shows under `checks` what the check knew when it answered: the rule, the numbers and, for compliance and auditors, the signals. It never changes afterwards.

### Staff decide held payments

People of CosmicForge look at held payments after signing in, instead of on the server. The operator command makes the first security admin, who adds everybody else:

    merchant staff -email ada@example.com -name "Ada" -role security_admin -reason "First admin"
    merchant staff-stop -email ada@example.com -reason "Left"

The email must not be in a shop. Give the person the code to choose a password; they sign in and add an authenticator app. Then:

| Role | What it does |
|---|---|
| compliance | Works on cases and decides them |
| support | Takes cases, writes notes, sets the priority; sees masked names and decides nothing |
| treasury_maker, treasury_checker | Read cases |
| auditor | Reads cases, staff and the record of what staff did |
| security_admin | Looks after staff and emergency access; sees no cases |

Stopping needs one person of compliance. To let a payment go, one recommends it and another one allows it. Both give a reason and a code from the last five minutes. The worker looks again within five minutes.

In an emergency a security admin lends somebody a role for 15 minutes to 4 hours. Afterwards an auditor or another security admin reviews it.

`merchant cases` and `merchant decide` still work for whoever runs the server, and need only one person. Use them when staff cannot sign in.

## Two test banks

Everything goes to the first test bank (`simulator`) while it is well, and to the second one (`standby`) when it is not. Shops notice nothing: IDs, balances and the API stay the same. The operator can change who gets new requests:

    merchant providers
    merchant provider -code simulator -state draining -rank 0 -reason "Trying the second bank"
    merchant provider -code simulator -state active -rank 0 -reason "Back to normal"

`draining` gives a provider nothing new; it finishes what it has, and refunds of its payments still go to it. `stopped` works only when it has no open requests, unsettled payments or open disputes.

Two test cards act like a broken connection: `4000 0000 0000 0259` turns out to be paid after about half a minute, `4000 0000 0000 0267` declined. Until then the answer is 202 with `payment_pending`, and the page waits and offers no second payment.

## Messages from the test banks

The test banks can sign messages, but they never send any by themselves: tests write and sign them (`Simulator.Tell`). `merchant provider-messages` lists the last 100 that came in and what became of each.

One that was set aside can be looked at again, for example when it came before the request it is about:

    merchant provider-message-retry -message <message ID> -reason "The request was sent now"

The provider is still asked, and only its answer counts. Compliance and the treasury roles can do the same with `POST /v1/staff/provider-messages/{id}/retry`.

## Handling events again

    merchant events         -merchant <merchant ID> -request <ID of the record>
    merchant events-waiting
    merchant event-replay   -merchant <merchant ID> -request <ID of the record> -reason "The worker was down"

`events` shows what happened to one payment, payout, plan, batch, settlement, dispute or checkout, in order, and when each event was handled. `events-waiting` lists what nobody handled for ten minutes. `event-replay` puts all events of the record back into the queue. What was done is not done twice: a payout that was sent stays sent once, and people are told once. Staff have the same under `/v1/staff/events/{shop}/{id}`.

## Comparing with the bank statement

An owner or sandbox operator plays the bank. `GET bank-statements/sample` gives what the test bank would send for all
finished days, up to yesterday. Send it to `POST bank-statements` as it is, and every line is found. Or change it first,
together with `closing_minor`, and look at `GET bank-differences`:

| Change | Listed as |
|---|---|
| Lower or raise an amount | `wrong_amount` |
| Add a line with a new reference | `not_in_ledger` |
| Copy a line | `seen_twice` |
| Take a line out | `not_at_bank` |

`POST bank-statements/{id}/lines/{line}/correct` asks for a correction, for example `provider_fee` when the bank paid
less. Nothing changes until a checker or owner approves it under `ledger/requests`.

# Customers' details

A customer record holds the shop's own reference. The email, phone, order lines and metadata are with each checkout.

| What the customer asks | What the shop does |
| --- | --- |
| "What do you have about me?" | `POST …/customers/{id}/export` with a reason |
| "That is wrong" | `POST …/customers/{id}/correct` with `reference` or `email`, and a reason |
| "Delete my details" | `POST …/customers/{id}/erase` with a reason, or `…/checkout-sessions/{id}/erase` for somebody without a record |
| "I do not agree any more" | `POST …/consents/{id}/withdraw` |

The first three are for the owner, with a recent second step. An erasure cannot be undone. It takes away the reference, email, phone, order lines, metadata and
the path of the return address, here and in the webhook log, removes the cards and ends the consents. The payments, refunds, disputes with their files, the last
four digits and the ledger stay, because they are the books. So do reasons and order references that people wrote: never put personal details in those.
It answers `still_in_use` while a checkout, receipt, refund or dispute is not over, and `must_be_kept` while CosmicForge has to keep the details.
`GET …/privacy-requests` lists everything that was asked, also what was refused. Your own systems, and people you told, are not reached from here.

A consent has a purpose, the version of the words the customer saw, and an end, at most five years away. The consent of a saved card is made when the customer ticks the box, ends
with the card's last month, and is looked at again on every charge. Removing the card ends the consent, and the other way round.

Nothing is erased by itself until somebody decides how long details are kept: `merchant retention-set -kind checkout_details -count <days> -reason <text>`.
Then the daily clean-up erases the details of closed checkouts that are older.

# Your own account

| What a person wants | What they do |
| --- | --- |
| "What do you have about me?" | `POST /v1/me/data` |
| "My email is another one now" | `POST /v1/me/email`, then open the link in the new inbox in the browser where they are signed in |
| "Is there a warning about me?" | Not in the answer above, so that nobody who cheats is told. They ask CosmicForge, where two people can end a wrong warning |
| "Delete me" | `POST /v1/me/close` with their email typed again |

All three need a recent second step, and the person gets an email about each. Closing cannot be undone. It takes them out of every shop and app and removes the email, password,
devices, sessions and messages. What they approved and did stays, under an account that no longer says who it was. A shop needs an owner: the last one adds another owner first
(`last_owner`). Accounts of staff change only through a security admin.

Whose account it was is kept apart, only for people who were in a shop, because it must stay clear who approved money. It goes after
`merchant retention-set -kind closed_accounts -count <days> -reason <text>`, and never while a legal hold on one of their shops is open.

# Proofs

A proof says what was checked about a shop or a person, by whom, when, and until when it counts. Compliance records it under `/v1/staff/proofs`, somebody else of compliance confirms it,
and either can withdraw it. The paper itself stays with whoever checked it. The shop sees its own under `GET …/proofs`, a person in their own data.
Nothing in the sandbox needs a proof yet, and nobody really checks anything: that starts with a verification company.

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
