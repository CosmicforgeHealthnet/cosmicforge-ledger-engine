-- Run using the migration role only. Runtime roles MUST NOT own schema or BYPASSRLS.
CREATE SCHEMA IF NOT EXISTS cufs;
REVOKE ALL ON SCHEMA cufs FROM PUBLIC;
CREATE TABLE cufs.tenants (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 120),
 active boolean NOT NULL DEFAULT true, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE cufs.memberships (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), issuer text NOT NULL, subject text NOT NULL,
 role text NOT NULL CHECK(role IN ('owner','maker','checker','developer','auditor','sandbox_operator')),
 active boolean NOT NULL DEFAULT true, PRIMARY KEY(tenant_id,issuer,subject)
);
CREATE TABLE cufs.local_tokens (
 token_hash text PRIMARY KEY CHECK(length(token_hash)=64), tenant_id uuid NOT NULL,
 issuer text NOT NULL DEFAULT 'local' CHECK(issuer='local'), subject text NOT NULL, expires_at timestamptz NOT NULL,
 revoked_at timestamptz, FOREIGN KEY(tenant_id,issuer,subject) REFERENCES cufs.memberships(tenant_id,issuer,subject)
);
-- Security-definer lookup returns only the role or matching identity; runtime has no raw directory access.
CREATE FUNCTION cufs.membership_role(p_issuer text,p_subject text,p_tenant uuid) RETURNS text
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce((SELECT m.role FROM cufs.memberships m JOIN cufs.tenants t ON t.id=m.tenant_id
 WHERE m.tenant_id=p_tenant AND m.issuer=p_issuer AND m.subject=p_subject AND m.active AND t.active),'')
$$;
CREATE FUNCTION cufs.authenticate_local(p_hash text,p_tenant uuid) RETURNS TABLE(subject text, role text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT m.subject,m.role FROM cufs.local_tokens k JOIN cufs.memberships m USING(tenant_id,issuer,subject)
 JOIN cufs.tenants t ON t.id=m.tenant_id WHERE k.token_hash=p_hash AND k.tenant_id=p_tenant
 AND k.expires_at>now() AND k.revoked_at IS NULL AND m.active AND t.active
$$;
REVOKE ALL ON FUNCTION cufs.membership_role(text,text,uuid),cufs.authenticate_local(text,uuid) FROM PUBLIC;
CREATE TABLE cufs.intents (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'),
 id uuid NOT NULL DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK(kind IN ('payment','refund','transfer')),
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000),
 currency text NOT NULL CHECK(currency='NGN'), reference text NOT NULL CHECK(length(reference) BETWEEN 1 AND 100),
 state text NOT NULL CHECK(state IN ('created','approval_pending','approved','rejected','sandbox_confirmed')),
 created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,reference)
);
CREATE TABLE cufs.idempotency (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'),
 actor text NOT NULL, operation text NOT NULL, key text NOT NULL, request_hash text NOT NULL,
 resource_id uuid NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,actor,operation,key),
 FOREIGN KEY(tenant_id,mode,resource_id) REFERENCES cufs.intents(tenant_id,mode,id) DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE cufs.approvals (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), intent_id uuid NOT NULL,
 maker text NOT NULL, checker text NOT NULL CHECK(checker<>maker), decision text NOT NULL CHECK(decision IN ('approved','rejected')),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,intent_id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id)
);
CREATE TABLE cufs.ledger_accounts (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'),
 id uuid NOT NULL DEFAULT gen_random_uuid(), code text NOT NULL CHECK(code IN ('SIM_CLEARING','SIM_MERCHANT_PAYABLE')),
 currency text NOT NULL CHECK(currency='NGN'), normal_side text NOT NULL CHECK(normal_side IN ('debit','credit')),
 CHECK((code='SIM_CLEARING' AND normal_side='debit') OR (code='SIM_MERCHANT_PAYABLE' AND normal_side='credit')),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,code,currency), UNIQUE(tenant_id,mode,id,currency)
);
-- A balanced two-leg journal primitive. Both accounts are in the same tenant, mode and currency.
-- Expanded multi-leg journal, reserve/hold and external evidence are later implementation gates.
CREATE TABLE cufs.journal (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 intent_id uuid NOT NULL, debit_account uuid NOT NULL, credit_account uuid NOT NULL,
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000), currency text NOT NULL CHECK(currency='NGN'),
 evidence_type text NOT NULL CHECK(evidence_type='sandbox_simulation'), created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,intent_id), CHECK(debit_account<>credit_account),
 FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,debit_account,currency) REFERENCES cufs.ledger_accounts(tenant_id,mode,id,currency),
 FOREIGN KEY(tenant_id,mode,credit_account,currency) REFERENCES cufs.ledger_accounts(tenant_id,mode,id,currency)
);
CREATE TABLE cufs.audit_events (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 actor text NOT NULL, action text NOT NULL, aggregate_id uuid NOT NULL, happened_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id)
);
CREATE TABLE cufs.outbox (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 event_type text NOT NULL, aggregate_id uuid NOT NULL, version integer NOT NULL DEFAULT 1 CHECK(version>0),
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(tenant_id,mode,id)
);
CREATE TABLE cufs.event_receipts (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), event_id uuid NOT NULL, consumer text NOT NULL,
 observed_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(tenant_id,mode,event_id,consumer),
 FOREIGN KEY(tenant_id,mode,event_id) REFERENCES cufs.outbox(tenant_id,mode,id)
);
CREATE TABLE cufs.applications (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'),
 id uuid NOT NULL DEFAULT gen_random_uuid(), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 100),
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,name)
);
CREATE TABLE cufs.customers (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'),
 id uuid NOT NULL DEFAULT gen_random_uuid(), reference text NOT NULL CHECK(length(reference) BETWEEN 1 AND 100),
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,reference)
);
-- Database state transitions enforce the sandbox-only model and prevent identity/amount rewriting.
CREATE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at)
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state='sandbox_confirmed') OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_intent BEFORE UPDATE ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.guard_intent_update();
CREATE FUNCTION cufs.immutable() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$ BEGIN RAISE EXCEPTION 'immutable financial/audit history'; END $$;
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['journal','ledger_accounts','approvals','audit_events','outbox','event_receipts','idempotency'] LOOP
 EXECUTE format('CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
 FOREACH t IN ARRAY ARRAY['intents','idempotency','approvals','ledger_accounts','journal','audit_events','outbox','event_receipts','applications','customers'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 END LOOP;
END $$;
CREATE INDEX intents_list ON cufs.intents(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX audit_list ON cufs.audit_events(tenant_id,mode,happened_at DESC);
CREATE INDEX outbox_list ON cufs.outbox(tenant_id,mode,created_at);
CREATE INDEX journal_debit ON cufs.journal(tenant_id,mode,debit_account);
CREATE INDEX journal_credit ON cufs.journal(tenant_id,mode,credit_account);
