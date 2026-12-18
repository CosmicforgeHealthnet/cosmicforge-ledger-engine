#!/usr/bin/env python3
"""Package checks; not a Go compiler. Install PyYAML if not present."""
from pathlib import Path
import ast, csv, yaml, re, subprocess
root=Path(__file__).resolve().parents[1]
for p in [*root.rglob("*.yaml"),*root.rglob("*.yml")]:
    assert isinstance(yaml.safe_load(p.read_text()),dict), p
for p in (root/"scripts").glob("*.py"):
    ast.parse(p.read_text(),filename=str(p))
for p in (root/"scripts").glob("*.sh"):
    subprocess.run(["bash","-n",str(p)],check=True)
subprocess.run(["sh","-n",str(root/"deployments/local/01-roles.sh")],check=True)
rows=list(csv.DictReader((root/"docs/BLUEPRINT_TRACEABILITY.csv").open()))
assert len(rows)==235
assert set(r["Blueprint"] for r in rows)=={"CUFS Master v2.1","Individual v1.1","Business v1.1","Agent v1.1"}
assert all(r["Title"]!="Refer to blueprint" for r in rows)
for p in root.rglob("*.go"):
    s=p.read_text()
    # Remove string literals/comments, then check matching delimiters; deliberately not grammar validation.
    stripped=re.sub(r'(?s)/\*.*?\*/|//[^\n]*|`[^`]*`|"(?:\\.|[^"\\])*"|\'(?:\\.|[^\'\\])*\'','',s)
    stack=[]
    for c in stripped:
        if c in "([{":stack.append(c)
        elif c in ")]}":
            assert stack and stack.pop()=="([{"[")]}".index(c)],p
    assert not stack,p
assert not (root/".env").exists()
print("PASS: YAML, Python syntax, shell syntax, approximate Go delimiters, 235 traceability entries, no .env.")
