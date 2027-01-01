# Connecting a CosmicForge app

For the engineers of CosmicForge's own apps, such as HealthNet. Sandbox only: no real money moves.

An app connects to CUFS for four things:

1. **Payments and accounts**, through the same API as any shop's server. There is no second set of payment rules for our own apps.
2. **One identity**: people sign in to every app with one CosmicForge account.
3. **Events**: the app reports what happened, such as "the appointment took place".
4. **Fraud signals**: the app warns about a person, and money for that person waits in every CosmicForge app until somebody of CosmicForge looked.

CUFS never needs names, medical details or trip details. Do not send them: unknown fields are refused.

## Getting connected

CosmicForge adds the app with the operator command (`merchant app`, see [VPS.md](VPS.md)); a shop cannot. You need:

- the merchant and the application that the app's payments belong to;
- the scopes: `read`, `payments`, `people`, `events`, `sign_in`, `signals`. Ask only for what the app uses;
- for `sign_in`: the exact https addresses that people return to;
- for `events` and `signals`: the public half of an Ed25519 key. The private half never leaves your server.

You get a `client_id` (the app's short name) and a secret (`as_test_…`), shown once. Keep the secret on your server, never in a phone or web app.
After a new secret is made, the old one works for one more day.

## The app's own pass

```
POST /v1/oauth/token
Content-Type: application/x-www-form-urlencoded

grant_type=client_credentials&client_id=healthnet&client_secret=as_test_…
```

The answer has an `access_token` (`at_test_…`) and your `merchant_id`. The pass works for 15 minutes; ask for a new one before it ends. `scope`
asks for less than everything. Use it as `Authorization: Bearer at_test_…` on `/v1/merchants/{merchant_id}/…`.

With it you do what a shop's server does with a secret key: start checkouts, payments, refunds (a person still approves them), payouts to
recipients and accounts for customers. The answers and errors are the same. Payments are recorded under your application. Repeating a request with the
same `Idempotency-Key` gives the first result, also after your secret changed.

## Sign in with CosmicForge

This is OpenID Connect with the authorisation code and PKCE (S256). A library finds everything at `/.well-known/openid-configuration`.

1. Send the person to the `authorization_endpoint` with `client_id`, `redirect_uri`, `response_type=code`, `scope=openid email`, `state`, `nonce`,
   `code_challenge` and `code_challenge_method=S256`.
2. They sign in, with their second step, and see what your app asks for. They come back to `redirect_uri` with `code`, `state` and `iss`.
3. Your server swaps the code, within two minutes and once: `grant_type=authorization_code` with `code`, `redirect_uri`, `code_verifier` and your credentials.
4. Check the `id_token`: signature (EdDSA, keys at `jwks_uri`), `iss`, `aud`, `exp` and `nonce`. Then start your own session.

`sub` is this person's ID **for your app**. It never changes. Another app gets a different ID for the same person, so nobody can compare lists.
`email` comes only when it was asked for and agreed to. A person can disconnect your app at any time; you keep the ID for your records and nothing else.

`jwks_uri` can hold more than one key while we change ours: choose the one that `kid` names, and look again when you see a new `kid`.
ID tokens are signed with EdDSA only. If your library expects RS256, set `id_token_signed_response_alg` to `EdDSA`.

The page at the `authorization_endpoint` belongs to the web app and is not built yet. Until then only the API side can be tried.

## People you already know

`POST /v1/merchants/{merchant_id}/people` with `{"subject_ref": "user-1042", "roles": ["doctor"]}` gives a person an ID before they ever sign in with CosmicForge.
`subject_ref` is your own number for them; an email or a name is refused. Roles: `customer`, `doctor`, `driver`, `fleet_owner`, `agent`, `vendor`, `landlord`.
Send it again to change the roles.

When that person signs in with CosmicForge, add `subject_ref` when you swap the code. Their ID stays the same. `subject_taken` means that this number, or
this person, already belongs to somebody else in your app.

## Events

`POST /v1/merchants/{merchant_id}/app-events`

```json
{
  "event_id": "6f1c0e0a-3b52-4a1c-9d5f-2f4f0c1f7a11",
  "event_type": "appointment.completed",
  "schema_version": 1,
  "occurred_at": "2026-12-30T10:00:00Z",
  "producer": "healthnet",
  "tenant_ref": "<your merchant_id>",
  "jurisdiction": "NG",
  "actor_ref": "<the person's ID, optional>",
  "intent_id": "<the payment, optional>",
  "correlation_id": null,
  "causation_id": null,
  "entity_version": 1,
  "payload": { "reference": "APT-1042" }
}
```

| Subject | Events |
|---|---|
| appointment | `completed`, `cancelled`, `missed` |
| order | `delivered`, `cancelled`, `returned` |
| trip | `completed`, `cancelled` |
| booking | `completed`, `cancelled` |

- `payload.reference` is your own number, without spaces. There is no place for anything else.
- `entity_version` goes up by one with everything that happens to that one appointment, order, trip or booking. The highest one counts, so a late event cannot undo a newer one.
- Sign the **raw** body: `CosmicForge-Signature: t=<unix time>,ed25519=<base64url signature of "t.body">`. A signature older than 5 minutes is refused, so sign again when you try again.
- `202` means it is stored. `200` means we had it already. Try again with the **same** body and `event_id` after a timeout, a `429` or a `5xx`.
  A `409` means that the `event_id` was used for something else.

```js
// Node.js
const crypto = require('crypto');
function sign(rawBody, privateKey) {
  const t = Math.floor(Date.now() / 1000);
  return `t=${t},ed25519=${crypto.sign(null, Buffer.from(`${t}.${rawBody}`), privateKey).toString('base64url')}`;
}
```

`GET …/app-events` shows each event and what became of it: `applied`, `outdated` (something newer was known) or `conflict` (it contradicts an event of
the same version, or names another payment; the first one stays). `GET …/app-outcomes?payment=…` shows where each appointment, order, trip or booking stands.

An event is a record, not an instruction. It never pays, refunds or releases money.

## Fraud signals

`POST /v1/merchants/{merchant_id}/signals`, signed like an event:

```json
{
  "signal_id": "0b8d5c1e-7a0f-4f7e-9f55-6c1f0a7f2d10",
  "person_id": "<the ID that we gave you for the person>",
  "kind": "account_takeover",
  "strength": "suspected",
  "reference": "CASE-1042",
  "seen_at": "2026-12-31T10:00:00Z"
}
```

| Kind | When |
|---|---|
| `account_takeover` | Somebody else seems to use the account |
| `identity_misuse` | They seem to use the identity of somebody else, or an invented one |
| `mule` | They seem to pass on money for others |
| `payment_abuse` | Stolen cards, or false claims to get money back |
| `fraud_ring` | They seem to work together with others to cheat |
| `fake_activity` | Appointments, trips, orders or bookings that seem never to have happened |

- `strength` is `suspected`, or `confirmed` when your team is sure. `reference` is your own case number and may be left out. There is no place for a description: do not try to send health or trip details.
- `201` means it is stored, `200` that we had it already. Send the **same** body again after a timeout. An app can report 200 in 24 hours (`too_many_signals`).
- What it does: refunds and payouts that the person receives, asks for or approves wait for a person of CosmicForge (`"hold":"in_review"`), in every app and shop. It never refuses or moves money, and it does not
  stop somebody from paying or signing in. Some kinds count only when an app is sure or two apps warn about the same person.
- We recognise your person in a payout or refund when the recipient has your `subject_ref`, or when the customer's `reference` is that number. Without a `subject_ref` we look at the recipient's `reference`. Always use the same number. Two apps know that they mean the same human only when that person signed in to both with CosmicForge.
- It ends by itself, normally after 90 days (`ends_at`). To take it back sooner, sign and send `{"id": "<our id>", "reason": "mistake"}` (or `solved`) to `POST …/signals/{id}/withdraw`. What was held already still needs a decision.
- `GET …/signals` shows your own signals and what became of them. You never learn what another app said, and nobody learns what you said except CosmicForge's compliance staff and auditors. Do not tell the person or the shop that they were reported; send them to CosmicForge support.
