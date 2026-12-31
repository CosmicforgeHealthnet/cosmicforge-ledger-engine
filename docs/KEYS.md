# Keys and secrets

No key or password belongs in this repository, in an image, in a log or in a message. They live in Doppler, one config for each environment, and
no value is ever used in two environments. Whoever may change a value there does not need access to the database, and the programs that use a value cannot change it.

## What there is

| Name | Owner | What for | Kind | Change it | If it is lost |
|---|---|---|---|---|---|
| `SECOND_STEP_KEY`, the **main key** | Security | Seals authenticator apps and kept webhook secrets; calculates emailed codes, backup-code digests, webhook secrets, checkout links and test-bank signatures; signs ID tokens | At least 32 random characters. HMAC-SHA256, AES-256-GCM, Ed25519 | Every year, and when it may have leaked: below | Doppler keeps earlier values. Without any copy: `reset-second-step` for everyone with an app, and every shop makes new webhook secrets |
| `DB_MIGRATOR_PASSWORD`, `DB_API_PASSWORD`, `DB_WORKER_PASSWORD`, `POSTGRES_PASSWORD` | Operations | One database account each | Random | Every year. `ALTER ROLE` in PostgreSQL and the new value in Doppler, then deploy | Set a new one |
| `REDIS_PASSWORD` | Operations | Limits on tries | Random | Every year: change it in Doppler and deploy | Set a new one |
| `RESEND_API_KEY` | Operations | Sending email, nothing else | From Resend | Every year: make a new one, deploy, then delete the old one at Resend | Make a new one |
| Doppler token on the server | Operations | Reads one config | From Doppler | Every year, and when somebody with access leaves | Make a new one |
| `VPS_SSH_KEY` in GitHub | Operations | Deploying to staging | Ed25519 | Every year, and when somebody with access leaves | Make a new pair |
| Certificates of PostgreSQL and Redis | Operations | Encryption inside the server | RSA 3072, made on the server. The key of their authority is thrown away | `deployments/vps/certs.sh` says how | Made again |
| Signature of the images | GitHub and Sigstore | Proves that our workflow built an image | A new one for each build, kept by nobody | Nothing to do | Nothing to do |
| API keys, app secrets | The shop, or the app | Calling the API | Random, kept only as a digest | In the console, or with `merchant.sh app-secret` | Make a new one |
| Event keys of apps | The app | Signs its events | Ed25519; we have only the public half | `merchant.sh app` with the new public half | The app makes a new pair |

`merchant.sh keys` shows the record of the main keys: a name calculated from each key, when it was first and last used, whether it leaked or was retired and why, and what still
depends on it. It never shows a key. That record cannot be deleted. Doppler keeps the record of who changed a value.

Still open: a key service (KMS) that does the sealing itself, so that no program ever holds the main key. It is needed before live money, and which one depends on where live runs.

## Changing the main key

Nobody is signed out, no shop changes anything, and open checkout links keep working. Do it in this order: each step is a change in Doppler and then a deployment.
Look at `merchant.sh keys` before and after each one.

1. **Make the new key known.** Run `openssl rand -hex 32` and put the result into `SECOND_STEP_KEY_OTHERS`. Do not send it to anybody. Deploy. Nothing uses it yet,
   but `/v1/oauth/keys` already shows its public half, so apps know it in time. Wait a day.
2. **Swap them.** The new key goes into `SECOND_STEP_KEY`, the old one into `SECOND_STEP_KEY_OTHERS`. Deploy. From now on everything new is made with the new key. The worker moves
   authenticator apps and webhook secrets to it at once, and again every hour. Backup codes cannot be moved, because only a digest is kept: everyone who has some gets an email asking for new ones.
3. **Retire the old key**, two weeks later: `merchant.sh key-retire -key <name> -reason "yearly change"`. It refuses while the key is in use or something still needs it, and says what.
   Backup codes that nobody replaced end here; the app itself keeps working.
4. **Remove it.** Empty `SECOND_STEP_KEY_OTHERS` and deploy. Keep the old key in the vault, away from the servers, for as long as a backup from its time exists.

If `merchant.sh keys` still counts authenticator apps after a few hours, the worker log says `unreadable`: neither key opens them. Those people need `reset-second-step`.

After step 2, do not go back to a release from before layout 45: it knows only one key.

A program with a wrong or missing key does not start, and says which key is missing. The deployment then puts the release from before back.

An alert comes when a key has been in use for a year (`key_old`), and when a replaced one is still not retired after a month (`key_left`).

### When it may have leaked

1. Do step 2 at once with a new key, without step 1. Before you deploy, run `merchant.sh key-leaked -key <name of the old key> -reason "<what happened>"`.
   After the deployment nothing that the old key signs is believed any more: no ID token, no emailed code, no message from a test bank. It still opens what it sealed, so that this can move.
2. Wait until `merchant.sh keys` shows no authenticator apps and no webhook endpoints for it, then run `key-retire`. For a leaked key there is no waiting time. Empty `SECOND_STEP_KEY_OTHERS` and deploy.
3. If the database or a backup may have leaked **as well**, whoever has both can read the secrets themselves. Changing the key does not help against that: use `reset-second-step` for everyone
   with an authenticator app, and ask every shop to rotate its webhook secrets with "stop the old one at once".

### After restoring a backup

A backup from before a change needs the key of its time. The programs refuse to start and name that key: put it into `SECOND_STEP_KEY_OTHERS`. The worker then moves everything again; retire the old key as above.
A backup from before layout 45 has no record of keys: start it once with only the key of its time, then change the key.
