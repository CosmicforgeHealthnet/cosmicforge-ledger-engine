#!/usr/bin/env python3
import os,secrets
from pathlib import Path
target=Path(".env")
if target.exists():
    print(".env already exists; not overwriting")
else:
    fd=os.open(target,os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
    with os.fdopen(fd,"w") as f:
        for name in ("POSTGRES_PASSWORD","DB_API_PASSWORD","DB_WORKER_PASSWORD","REDIS_PASSWORD"):
            f.write(f"{name}={secrets.token_hex(24)}\n")
    print("Generated local-only secrets in .env (mode 0600)")
