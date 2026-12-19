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
| CORS_ORIGIN | Exact address of the staging web app, such as `https://app-staging.example.com`. Links in emails use it too |
| POSTGRES_PASSWORD | Database administrator, generated |
| DB_MIGRATOR_PASSWORD, DB_API_PASSWORD, DB_WORKER_PASSWORD | One per database account, generated |
| REDIS_PASSWORD | Generated |
| EMAIL_FROM | Sender of every email, such as `CosmicForge Pay <pay@example.com>`. Its domain must be verified in Resend |
| RESEND_API_KEY | From Resend, with sending access only |
| SECOND_STEP_KEY | Generated, at least 32 characters. It protects authenticator apps and emailed codes. Never change it: everyone with an authenticator app would be locked out until `reset-second-step` |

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
```

People normally sign up by themselves on the web app, which creates their account and shop. `invite` creates an account by hand and prints a code for choosing its password. The code works once, for 24 hours: give it to that person only, and never in a group chat. Use it again to reset a password, or let the person use "Forgot password?" on the sign-in page. `disable` signs the account out and blocks it; `invite` brings it back.

`set` adds a member or changes their role. A member has one role per merchant:

| Role | Can do, besides reading |
|---|---|
| owner | Create payments, refunds and transfers; manage applications and customers |
| maker | Create payments, refunds and transfers |
| checker | Approve or reject refunds and transfers |
| developer | Manage applications and customers |
| sandbox_operator | Confirm simulated payments |
| auditor | Nothing else |

A merchant always keeps at least one owner. Every change is written to the merchant's audit history as `operator-command`; it does not say which person ran it.

## Not covered
There are no database backups: staging holds only fictional data that can be recreated.
