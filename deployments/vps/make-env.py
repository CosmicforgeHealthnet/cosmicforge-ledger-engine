#!/usr/bin/env python3
"""Creates .local/doppler-staging.env to upload to Doppler. Never prints a secret."""
import os, secrets, sys
from pathlib import Path
env = "staging"
values = {"APP_ENV": env, "API_DOMAIN": "REPLACE_ME", "CORS_ORIGIN": "https://REPLACE_ME",
          "OIDC_ISSUER": "https://REPLACE_ME", "OIDC_INTROSPECTION_URL": "https://REPLACE_ME",
          "OIDC_AUDIENCE": "REPLACE_ME", "OIDC_CLIENT_ID": "REPLACE_ME", "OIDC_CLIENT_SECRET": "REPLACE_ME"}
for name in ("POSTGRES_PASSWORD", "DB_MIGRATOR_PASSWORD", "DB_API_PASSWORD", "DB_WORKER_PASSWORD", "REDIS_PASSWORD"):
    values[name] = secrets.token_hex(32)
target = Path(__file__).resolve().parents[2] / ".local" / f"doppler-{env}.env"
target.parent.mkdir(mode=0o700, exist_ok=True)
try:
    fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
except FileExistsError:
    sys.exit(f"{target} already exists; not overwriting")
with os.fdopen(fd, "w", newline="\n") as f:
    f.writelines(f"{k}={v}\n" for k, v in values.items())
print(f"Created {target}. Fill in the REPLACE_ME values, upload it to Doppler, then delete it.")
