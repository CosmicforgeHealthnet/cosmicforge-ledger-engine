#!/usr/bin/env python3
import os,secrets
from pathlib import Path
target=Path(".env")
if target.exists():
    if "SECOND_STEP_KEY=" in target.read_text():
        print(".env already exists; not overwriting")
    else:
        with target.open("a") as f:
            f.write(f"SECOND_STEP_KEY={secrets.token_hex(32)}\n")
        print("Added SECOND_STEP_KEY to .env")
else:
    fd=os.open(target,os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
    with os.fdopen(fd,"w") as f:
        for name in ("POSTGRES_PASSWORD","DB_API_PASSWORD","DB_WORKER_PASSWORD","REDIS_PASSWORD","SECOND_STEP_KEY"):
            f.write(f"{name}={secrets.token_hex(24)}\n")
    print("Generated local-only secrets in .env (mode 0600)")
