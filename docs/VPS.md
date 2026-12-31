# Staging on a Contabo VPS
Staging runs on one VPS with Docker and takes its secrets from Doppler. Production runs on AWS ECS: see deployments/aws/README.md. Both are sandbox only.

## What runs on the server
The server also runs other applications. Their nginx gateway (`cosmic_gateway_dev`) owns ports 80 and 443 and handles HTTPS; it forwards our domain to `cufs-api` over the Docker network `cosmic_network_dev`. Nothing of ours publishes a port. The API, worker, PostgreSQL and Redis talk over a private network with verified TLS. Metrics are not published.

## Set up once
1. **DNS.** Point the staging API name (an A record, plus AAAA only if the server uses IPv6) at the VPS address.
2. **Deployment key.** On your own computer: `ssh-keygen -t ed25519 -N "" -f cufs-staging-deploy`. The `.pub` file goes on the server, the other one into GitHub (step 6). Delete both local files afterwards.
3. **Server.** Docker is already installed, so do not run `setup-server.sh`; it is only for a new, empty server and refuses to run otherwise. As root: install the Doppler CLI, create a `deploy` user in the `docker` group with the public key from step 2, and create `/opt/cufs` owned by it.
4. **Doppler.** Create a project `cufs` with a staging config. Run `python deployments/vps/make-env.py`, replace every `REPLACE_ME` in `.local/doppler-staging.env`, import the file into the staging config, then delete the file.
5. **Doppler on the server.** Create a read-only service token for the staging config. On the server as the `deploy` user, run `read -rs T && printf '%s' "$T" | doppler configure set token --scope /opt/cufs; unset T`, paste the token and press Enter. It is not shown or kept in the shell history. Check with `cd /opt/cufs && doppler run -- printenv APP_ENV`, which must print `staging`.
6. **GitHub.** In the repository, create an environment `staging` restricted to the `staging` branch, containing:

| Name | Kind | Value |
|---|---|---|
| VPS_HOST | variable | Server address |
| VPS_USER | variable | `deploy` |
| VPS_KNOWN_HOSTS | variable | Output of `ssh-keyscan -t ed25519 <address>`, after comparing it with `/etc/ssh/ssh_host_ed25519_key.pub` on the server |
| HEALTH_URL | variable | `https://` and the staging API name |
| VPS_SSH_KEY | secret | The private key from step 2 |

7. **Gateway.** After DNS points at the server, put `deployments/vps/nginx-gateway.inc` in place with the real domain, obtain a certificate with certbot, include the file from the gateway's nginx configuration, test with `nginx -t`, and only then reload. The `X-Forwarded-For` line must stay: without it every visitor shares one limit on wrong passwords. Back up the gateway configuration first: a mistake there affects every application on the server.
8. **Switch on.** Set the repository variable `DEPLOY_ENABLED` to `true`. The next push to `staging` deploys.

## Values in Doppler
| Name | Meaning |
|---|---|
| APP_ENV | `staging` |
| API_ORIGIN | Optional. Exact public address of this API, such as `https://api-staging.example.com`. Without it apps cannot offer "Sign in with CosmicForge"; everything else works |
| STAFF_ORIGIN | Optional. Exact public address of the page where CosmicForge's own staff work, such as `https://staff-staging.example.com`. With it, `/v1/staff/` answers only to that page. Without it staff use the console's address |
| CORS_ORIGIN | Exact address of the staging web app, such as `https://app-staging.example.com`. Links in emails use it too |
| POSTGRES_PASSWORD | Database administrator, generated |
| DB_MIGRATOR_PASSWORD, DB_API_PASSWORD, DB_WORKER_PASSWORD | One per database account, generated |
| REDIS_PASSWORD | Generated |
| EMAIL_FROM | Sender of every email, such as `CosmicForge Pay <pay@example.com>`. Its domain must be verified in Resend |
| ALERT_EMAIL | Optional. One address, best a shared one, that hears about it when something needs a person |
| RESEND_API_KEY | From Resend, with sending access only |
| SECOND_STEP_KEY | Generated, at least 32 characters. The main key: it protects authenticator apps, emailed codes and webhook secrets. Change it only as KEYS.md says; the programs do not start with a wrong one |
| SECOND_STEP_KEY_OTHERS | Empty, except while the main key is being changed: then the other key. See KEYS.md |

`LOCAL_AUTH` and `ENABLE_LIVE_PAYMENTS` are fixed to `false` in compose.yaml. Passwords must be letters and digits only, as generated, because they become part of connection addresses.

## Running it
- Each deployment migrates, starts the new image, and waits for every check on `/health/ready`. If that fails, the previous image is restored and the GitHub run fails. Migrations are not undone.
- Deployments download only missing images, so PostgreSQL and Redis updates are not automatic. To take one, run `docker pull postgres:17-bookworm` and `docker pull redis:7.4-alpine` on the server, then deploy.
- Logs, on the server as `deploy`: `docker logs --tail 100 cufs-cufs-api-1` (or `cufs-worker-1`).
- An email that fails is tried again for hours, and the reason is in the worker log without the address. `status 401` or `403` means the Resend key or sender domain is wrong: correct it and deploy; waiting emails are then sent.
- After changing a setting in Doppler, deploy again by running the staging workflow.
- Changing a database password in Doppler is not enough: run `ALTER ROLE <account> PASSWORD ...` in PostgreSQL as well, then deploy.
- Anyone in the `docker` group, including the deployment key, effectively has root on this server, including the other applications on it. Protect them accordingly.

## Merchants and their members
On the server as `deploy`, using the version that is currently deployed:

```
cd /opt/cufs/deployments/vps
bash merchant.sh invite -email <email>
bash merchant.sh create -name "Shop name" -owner <email>
bash merchant.sh set -merchant <merchant ID> -user <email> -role maker
bash merchant.sh remove -merchant <merchant ID> -user <email>
bash merchant.sh disable -email <email>
bash merchant.sh reset-second-step -email <email>
bash merchant.sh list
# CosmicForge's own apps, such as HealthNet. Never add one for anybody else. See CONNECTED_APPS.md
bash merchant.sh app -merchant <merchant ID> -application <application ID> -code healthnet -name HealthNet -scopes read,payments,people,events,sign_in,signals -redirects https://app.example.com/back -event-key <public key in base64>
bash merchant.sh app-secret -code healthnet   # shown once; the one before it works one more day
bash merchant.sh app-stop -code healthnet     # ends everything the app can do, at once
bash merchant.sh apps
# The main key: which one is in use, and what still depends on an older one. See KEYS.md
bash merchant.sh keys
```

People normally sign up by themselves on the web app, which creates their account and shop. `invite` creates an account by hand and prints a code for choosing its password. The code works once, for 24 hours: give it to that person only, and never in a group chat. Use it again to reset a password, or let the person use "Forgot password?" on the sign-in page. `disable` signs the account out and blocks it; `invite` brings it back.

`set` adds a member or changes their role. A member has one role per merchant:

| Role | Can do, besides reading |
|---|---|
| owner | Everything, including approving their own requests |
| maker | Create payments, refunds and transfers |
| checker | Approve or reject other people's refunds and transfers |
| developer | Manage applications and customers |
| sandbox_operator | Confirm simulated payments |
| auditor | Nothing else |

A merchant always keeps at least one owner. Every change is written to the merchant's audit history as `operator-command`; it does not say which person ran it.

## Backups
The `backup` container makes a backup every day. It restores each one into a separate, temporary PostgreSQL and compares every table with the original at the same moment, row by row. Only a backup that is exactly the same is kept and written down in `cufs.backups`; a failed one is tried again after an hour. The last 14 are kept, readable by root and the `docker` group only.

On the server as `deploy`:

```
cd /opt/cufs/deployments/vps
bash backups.sh list
bash backups.sh now
bash backups.sh restore <file>
bash backups.sh use
bash backups.sh get <file> > <file>
```

`restore` puts a backup into a second database, `cufs_restored`; the application keeps running. `use` stops the application, puts the restored database in place of the current one, and starts it again. The one from before is kept as `cufs_before_...`. Read "Recovery" in RUNBOOK.md before `use`: everything after the backup is missing in it.

**The backups are on the same server as the database.** They help against a mistake or damaged data, not against losing the server. Until a place elsewhere is chosen, copy one away now and then with `get`. It contains everything the database does, so keep it encrypted. The secrets are not in it: on a new server, the values in Doppler are needed too, above all the same SECOND_STEP_KEY.

## Alerts
Every 10 minutes the worker looks for what needs a person: no final answer from the provider after six tries, approved money that does not move for an hour, a plan that could not be fully undone, a held payment that waits for a decision, a background job that gave up, and no tested backup for 26 hours. It writes `needs a person` to its log and, when `ALERT_EMAIL` is set, sends an email: news at most once an hour, and a reminder every day while something is open. The message holds only counts and IDs. What to do for each is in RUNBOOK.md.

A worker that does not run cannot send anything. `/health/ready` answers 503 then: let an uptime service outside this server watch it.
