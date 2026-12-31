# Webhooks

Webhooks tell your server what happened, as soon as it happens, so you don't have to keep asking the API.

## Setting up

1. In the console, go to **Developers → Webhooks → Add endpoint**, or call `POST /v1/merchants/{tenant}/webhooks`.
2. Give a public **https** address and choose the events you want.
3. Copy the **signing secret** (`whsec_…`). It is shown only once. Keep it with your other server secrets.
4. Click **Send test event** to check that your server receives it.

Only an owner or a developer can add or change endpoints. Adding one, changing its address or rotating its secret
needs a recent security code. A shop can have up to 10 endpoints.

## Events

| Event | When |
|---|---|
| `payment.succeeded` | A payment went through |
| `payment.failed` | A payment failed and will not go through |
| `refund.succeeded` | A refund was given back. Approval alone sends nothing |
| `refund.failed` | A refund was rejected, cancelled, changed or too old, or could not be sent |
| `payout.succeeded` | A payout reached the recipient. Approval alone sends nothing |
| `payout.failed` | The same for a payout to a recipient |
| `payout_batch.finished` | A batch of payouts is over. `status` is `finished`, `rejected` or `cancelled`; `succeeded` and `failed` count its payouts, which have their own events too |
| `plan.succeeded` | Every step of a plan was carried out |
| `plan.failed` | A plan was rejected, or a step failed. `status` says whether it was `undone` or `needs_attention` |
| `settlement.paid` | Money was paid out to your bank account: the bank confirmed it. Nothing is sent when it fails; the money joins the next settlement |
| `settlement.reconciled` | A settlement was matched with the bank statement |
| `dispute.updated` | A dispute was opened or changed |
| `checkout.completed` | A checkout session was paid |
| `checkout.expired` | A checkout session closed without payment |
| `webhook.test` | Sent only by "Send test event" |

Each delivery is a `POST` with a JSON body:

```json
{
  "id": "evt_0b6f…",
  "type": "payment.succeeded",
  "created_at": "2026-12-23T10:24:07Z",
  "sequence": 2,
  "livemode": false,
  "data": { "object": "payment", "id": "…", "reference": "ORDER-1042", "amount_minor": 2500000, "currency": "NGN", "status": "succeeded" }
}
```

A checkout may carry your own `metadata` (a JSON object of at most 4 KB, such as an order or booking id). It
comes back in `checkout.completed`, and in the `payment.*` and `refund.*` webhooks of that payment. The customer
never sees it. To check a payment you started, `GET /checkout-sessions?reference=…` finds its session.

A refund carries the payment it returns: `payment_id`, `payment_reference` (your order number), `application_id` and
`customer_id`, with the `reason` it was asked for. Refunds and payouts carry `decision_reason`: what the person who
approved or rejected it wrote, so a `refund.failed` says why. When the bank refused it after approval, `failure_reason` says why.
When it was closed before it was sent, `closed` is `cancelled`, `expired` or `changed`, with `closed_reason`, and `replaced_by` names the changed one.

A payment taken from a saved card carries `card_id`. `checkout.completed` carries `customer_id` and, when the
customer chose to keep the card, `saved_card_id`.

Its body is fixed when the event is first sent to an endpoint. To act on money, read the record again from the API by its `id`.

`sequence` is the place of the event among everything that happened to the same record (`data.id`): 1, 2, 3 and so on. Some of
those events have no webhook, so numbers can be missing in between. Deliveries can arrive in another order, because one may need more
tries than the next. Keep the highest number you handled for each record, and ignore a lower one. Test events have no number.

## Checking the signature

Every delivery has a header like this:

```
CosmicForge-Signature: t=1798020247,v1=5f2b…
```

`v1` is the hex HMAC-SHA256, made with your signing secret, of the time, a full stop, and the **raw** body: `t + "." + body`.
Refuse a delivery when no `v1` matches, or when `t` is more than 5 minutes from your clock, so an old delivery can't be replayed.
Compare the signatures in constant time.

```js
// Node.js, with the raw body as a Buffer (not parsed JSON)
const crypto = require('crypto');
function verify(rawBody, header, secret) {
  const parts = Object.groupBy(header.split(','), (p) => p.split('=')[0]);
  const t = parts.t?.[0]?.slice(2);
  if (!t || Math.abs(Date.now() / 1000 - Number(t)) > 300) return false;
  const want = crypto.createHmac('sha256', secret).update(`${t}.`).update(rawBody).digest();
  return (parts.v1 ?? []).some((p) => {
    const got = Buffer.from(p.slice(3), 'hex');
    return got.length === want.length && crypto.timingSafeEqual(got, want);
  });
}
```

Each delivery also has a `CosmicForge-Delivery` header holding the delivery's ID. You may receive an event more than once,
so use the event `id` to skip repeats.

## Answering, and tries

- Answer with any **2xx** within **10 seconds**. Do the slow work after answering.
- Any other answer, a redirect, a timeout or a failed connection counts as not received. The delivery is tried again
  after 1 minute, 5 minutes, 30 minutes, 1 hour, 3 hours, 6 hours, 12 hours, 24 hours and 24 hours (10 tries over about 3 days), then given up.
- An endpoint that is turned off gets no new events, and deliveries waiting for it stop.

## Delivery logs

**Developers → Delivery logs** lists every delivery: when, which event, the endpoint's answer, how many tries and the state
(pending, retrying, delivered or failed). Search by event, resource or delivery ID; filter by state, endpoint and day.
Open a delivery to see each try and the body that was sent (the customer's email is masked).

**Retry delivery** sends a delivered or failed delivery again, now. It makes a new delivery with the same body and the same
event `id`, so a server that skips repeats will skip it. It only tells your server again: it repeats no payment, refund or
payout. The endpoint must be on. Owners and developers can retry, up to 30 times an hour.

## Replaying many events

When your server was down, or you added an endpoint late, ask for the events again. Owners and developers can, up to 10 times an hour:

```
POST /v1/merchants/{tenant}/webhooks/{id}/replay
{"from": "2026-12-23T00:00:00Z", "to": "2026-12-24T00:00:00Z"}     everything of up to 31 days
{"resource_id": "…"}                                              or everything about one record
```

The answer (202) says how many `deliveries` were made. What was sent before goes out again with the same body and `id`. What the endpoint
never got, because it was off or not there yet, is sent now, and its body shows the record as it is now. Only the types the endpoint has
chosen are sent, and what is still being tried is left alone. More than 500 at once is refused with `too_many_events`: ask for a shorter time.
A replay only tells your server again. It moves no money.

## Rotating the secret

**Rotate signing secret** gives a new secret. For 24 hours both the old and the new secret sign every delivery, so you can
switch over without missing anything. If the old secret may have leaked, choose to stop it at once (`expire_now`).

## Safety

- Only public https addresses are accepted. The address is checked again each time we connect, so a name that is
  changed later to point at a private or internal address is still refused.
- Secrets are never stored in a readable form. They are calculated on our servers from a server key and a random value, or
  kept sealed with that key after it was changed. A copy of the database alone can't sign a delivery.
