#!/usr/bin/env python3
"""Executable end-to-end local tests. Only synthetic data. Run make seed before each run."""
import json, os, time, uuid, urllib.request, urllib.error
from pathlib import Path
from concurrent.futures import ThreadPoolExecutor
base=os.environ.get("API_BASE","http://localhost:8080").rstrip("/")
creds=json.loads(Path(".local/tenant.json").read_text())
other_path=Path(".local/other.json")
other=json.loads(other_path.read_text()) if other_path.exists() else None
def req(method,path,role=None,data=None,key=None,status=200,tenant=None,replace_token=None):
    headers={"Accept":"application/json"}
    if role: headers["Authorization"]="Bearer "+creds[role+"_token"]
    if replace_token: headers["Authorization"]="Bearer "+replace_token
    if data is not None: headers["Content-Type"]="application/json"
    if key: headers["Idempotency-Key"]=key
    request=urllib.request.Request(base+path.format(tenant=tenant or creds["tenant_id"]),data=None if data is None else json.dumps(data).encode(),headers=headers,method=method)
    try:
        with urllib.request.urlopen(request,timeout=20) as r: actual=r.status; result=json.load(r)
    except urllib.error.HTTPError as e:
        actual=e.code; result=json.load(e)
    if actual not in (status if isinstance(status,tuple) else (status,)):
        raise AssertionError(f"{method} {path}: {actual} not {status}; {result}")
    return result
p="/v1/merchants/{tenant}"
for i in range(30):
    try: req("GET","/health/ready"); break
    except Exception:
        if i==29: raise
        time.sleep(2)
req("GET",p+"/intents",status=401)
req("GET",p+"/intents","owner",tenant=str(uuid.uuid4()),status=401)
if other:
    req("GET",p+"/intents","owner",tenant=other["tenant_id"],status=401)
in_data={"kind":"payment","amount_minor":5000000,"currency":"NGN","reference":"SMOKE-"+uuid.uuid4().hex}
key=uuid.uuid4().hex
req("POST",p+"/intents","auditor",in_data,key,status=403)
initial=int(req("GET",p+"/balances","owner")["simulated_payable_minor"])
def create(_):
    return req("POST",p+"/intents","maker",in_data,key,status=(200,201))
with ThreadPoolExecutor(max_workers=4) as executor:
    created=list(executor.map(create,range(4)))
ids={x["id"] for x in created}
assert len(ids)==1
id=ids.pop()
if other:
    req("GET",p+"/intents/"+id,"owner",tenant=other["tenant_id"],replace_token=other["owner_token"],status=404)
req("POST",p+"/intents","maker",dict(in_data,amount_minor=1),key,status=409)
req("POST",p+"/intents/"+id+"/simulate-confirm","maker",status=403)
def confirm(_):return req("POST",p+"/intents/"+id+"/simulate-confirm","sandbox_operator")
with ThreadPoolExecutor(max_workers=4) as executor:
    assert all(x["state"]=="sandbox_confirmed" for x in executor.map(confirm,range(4)))
truth=req("GET",p+"/intents/"+id+"/truth","owner")
assert truth["financial_finality"] is False and truth["authoritative_for_live_money"] is False
balance=int(req("GET",p+"/balances","owner")["simulated_payable_minor"])
fee=req("GET",p+"/intents/"+id,"owner")["fee_minor"]
assert 0<fee<5000000 and balance-initial==5000000-fee, "duplicate or missing ledger posting"
refund=req("POST",p+"/intents","maker",{"kind":"refund","currency":"NGN","amount_minor":100,"reference":"REF-"+uuid.uuid4().hex,"payment_id":id},uuid.uuid4().hex,status=201)
assert refund["state"]=="approval_pending" and refund["payment_id"]==id
over=req("POST",p+"/intents","maker",{"kind":"refund","currency":"NGN","amount_minor":5000000,"reference":"REF-"+uuid.uuid4().hex,"payment_id":id},uuid.uuid4().hex,status=409)
assert over["code"]=="refund_exceeds_payment"
req("POST",p+"/intents/"+refund["id"]+"/approve","maker",{"reason":"test"},status=403)
assert req("POST",p+"/intents/"+refund["id"]+"/approve","checker",{"reason":"synthetic approval"})["state"]=="approved"
req("POST",p+"/intents/"+refund["id"]+"/simulate-confirm","sandbox_operator",status=409)
early=req("POST",p+"/intents","maker",{"kind":"transfer","currency":"NGN","amount_minor":100_000_000_000,"reference":"TRF-"+uuid.uuid4().hex},uuid.uuid4().hex,status=409)
assert early["code"]=="not_enough_available"
batches=req("GET",p+"/settlements","owner")["items"]
assert batches and batches[0]["state"]=="draft" and req("GET",p+"/settlements/"+batches[0]["id"]+"/payments","owner")["total"]>=1
req("POST",p+"/settlements/simulate-pay","maker",{"amount_minor":"1"},status=403)
req("POST",p+"/applications","developer",{"value":"Synthetic application "+uuid.uuid4().hex},status=201)
req("POST",p+"/customers","owner",{"value":"SYN-"+uuid.uuid4().hex},status=201)
# The worker carries out the approved refund: the money leaves the balance once, and only then.
for i in range(60):
    done=req("GET",p+"/intents/"+refund["id"],"owner")
    if done["state"]=="succeeded": break
    assert done["state"] in ("approved","processing"), done
    time.sleep(1)
assert done["state"]=="succeeded", "the worker did not carry out the refund"
paid=req("GET",p+"/intents/"+id,"owner")
assert paid["refunded_minor"]==100 and paid.get("refund_pending_minor",0)==0
after=req("GET",p+"/balances","owner")
assert int(after["simulated_payable_minor"])==balance-100, "the refund did not leave the balance once"
# A share leaves the shop's money but stays in the books; taking it back needs another person.
shared=req("POST",p+"/intents/"+id+"/splits","maker",{"shares":[{"to":"tax","amount_minor":1000}]},uuid.uuid4().hex,status=201)
assert int(req("GET",p+"/balances","owner")["simulated_payable_minor"])==balance-1100
undo=req("POST",p+"/ledger/requests","maker",{"kind":"reversal","entry_id":shared["id"],"reason":"smoke test"},uuid.uuid4().hex,status=201)
req("POST",p+"/ledger/requests/"+undo["id"]+"/approve","maker",{"reason":"test"},status=403)
assert req("POST",p+"/ledger/requests/"+undo["id"]+"/approve","checker",{"reason":"ok"})["state"]=="approved"
assert int(req("GET",p+"/balances","owner")["simulated_payable_minor"])==balance-100
# A plan happens as a whole: the worker sends its refund after the split.
before=int(req("GET",p+"/balances","owner")["simulated_payable_minor"])
plan=req("POST",p+"/plans","maker",{"reason":"smoke test","steps":[{"type":"split","payment_id":id,"shares":[{"to":"reserve","amount_minor":300}]},{"type":"refund","payment_id":id,"amount_minor":200}]},uuid.uuid4().hex,status=201)
assert req("POST",p+"/plans/"+plan["id"]+"/approve","checker",{"reason":"ok"})["state"]=="running"
for i in range(60):
    plan=req("GET",p+"/plans/"+plan["id"],"owner")
    if plan["state"]!="running": break
    time.sleep(1)
assert plan["state"]=="succeeded", plan
assert int(req("GET",p+"/balances","owner")["simulated_payable_minor"])==before-500
# A limit counts once somebody else approved it. The last one takes it away again.
def limit(amount):
    ask=req("POST",p+"/limits/requests","maker",{"applies_to":"maker","kind":"refund","per_payment_minor":amount,"reason":"smoke test"},uuid.uuid4().hex,status=201)
    assert req("POST",p+"/limits/requests/"+ask["id"]+"/approve","checker",{"reason":"ok"})["state"]=="approved"
limit(50)
req("POST",p+"/plans","maker",{"reason":"smoke test","steps":[{"type":"refund","payment_id":id,"amount_minor":51}]},uuid.uuid4().hex,status=409)
limit(None)
books=req("GET",p+"/ledger/accounts","owner")["items"]
assert sum(int(x["debits_minor"])-int(x["credits_minor"]) for x in books)==0, "the books do not balance"
assert req("GET","/v1/capabilities")["live_enabled"] is False
print("PASS: authentication, cross-tenant isolation, idempotency and concurrent requests, balanced sandbox posting, approvals, refund execution, split and reversal, plan, limits, live guard, registry")
