# Staging on a Contabo VPS
Staging runs on one VPS with Docker and takes its secrets from Doppler. Production runs on AWS ECS: see deployments/aws/README.md. Both are sandbox only.

## What runs on the server
Caddy is the only service reachable from outside (ports 80 and 443). It obtains and renews the HTTPS certificate. The API, worker, PostgreSQL and Redis talk over a private network with verified TLS. Metrics are not published.

## Set up once
1. **DNS.** Point the staging API name (an A record, plus AAAA only if the server uses IPv6) at the VPS address.
2. **Deployment key.** On your own computer: `ssh-keygen -t ed25519 -N "" -f cufs-staging-deploy`. The `.pub` file goes on the server, the other one into GitHub (step 6). Delete both local files afterwards.
3. **Server.** On a new Ubuntu 24.04 VPS, copy over `deployments/vps/setup-server.sh` and run it as root: `bash setup-server.sh "$(cat cufs-staging-deploy.pub)"`. It installs Docker and Doppler, creates the `deploy` user, and turns on the firewall and automatic security updates.
4. **Doppler.** Create a project `cufs` with a staging config. Run `python deployments/vps/make-env.py`, replace every `REPLACE_ME` in `.local/doppler-staging.env`, import the file into the staging config, then delete the file.
5. **Doppler on the server.** Create a read-only service token for the staging config. On the server as the `deploy` user, run `read -rs T && printf '%s' "$T" | doppler configure set token --scope /opt/cufs; unset T`, paste the token and press Enter. It is not shown or kept in the shell history. Check with `cd /opt/cufs && doppler run -- printenv APP_ENV`, which must print `staging`.
6. **GitHub.** In the repository, create an environment `staging` restricted to the `main` branch, containing:

| Name | Kind | Value |
|---|---|---|
| VPS_HOST | variable | Server address |
| VPS_USER | variable | `deploy` |
| VPS_KNOWN_HOSTS | variable | Output of `ssh-keyscan -t ed25519 <address>`, after comparing it with `/etc/ssh/ssh_host_ed25519_key.pub` on the server |
| HEALTH_URL | variable | `https://` and the staging API name |
| VPS_SSH_KEY | secret | The private key from step 2 |

7. **Server login.** Confirm that you can log in as yourself with an SSH key in a second window. Only then set `PasswordAuthentication no` in `/etc/ssh/sshd_config.d/00-cufs.conf` and run `systemctl restart ssh`.
8. **Switch on.** Set the repository variable `DEPLOY_ENABLED` to `true`. The next merge to `main` deploys.

## Values in Doppler
| Name | Meaning |
|---|---|
| APP_ENV | `staging` |
| API_DOMAIN | Staging API name, without `https://` |
| CORS_ORIGIN | Exact address of the staging web app, such as `https://app-staging.example.com` |
| POSTGRES_PASSWORD | Database administrator, generated |
| DB_MIGRATOR_PASSWORD, DB_API_PASSWORD, DB_WORKER_PASSWORD | One per database account, generated |
| REDIS_PASSWORD | Generated |
| OIDC_ISSUER, OIDC_INTROSPECTION_URL, OIDC_AUDIENCE, OIDC_CLIENT_ID, OIDC_CLIENT_SECRET | From the login provider. It must support token introspection and return `sub`, `iss`, `aud` and `exp`. The secret needs at least 16 characters |

`LOCAL_AUTH` and `ENABLE_LIVE_PAYMENTS` are fixed to `false` in compose.yaml. Passwords must be letters and digits only, as generated, because they become part of connection addresses.

## Running it
- Each deployment migrates, starts the new image, and waits for every check on `/health/ready`. If that fails, the previous image is restored and the GitHub run fails. Migrations are not undone.
- Logs, on the server as `deploy`: `docker logs --tail 100 cufs-api-1` (or `cufs-worker-1`).
- After changing a setting in Doppler, deploy again by running the staging workflow.
- Changing a database password in Doppler is not enough: run `ALTER ROLE <account> PASSWORD ...` in PostgreSQL as well, then deploy.
- Anyone in the `docker` group, including the deployment key, effectively has root on this server. Protect them accordingly.

## Not covered
There are no database backups: staging holds only fictional data that can be recreated. A login also needs a merchant and membership in the database, and there is no command for creating them outside local yet.
