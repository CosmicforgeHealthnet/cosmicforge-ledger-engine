-- What CosmicForge Pay charges for a payment. A price list is never changed: new prices are a new version.
-- These are test prices. Expand step: the previous release still confirms payments, without a fee.
CREATE TABLE cufs.tariffs (
 version text NOT NULL CHECK(length(version) BETWEEN 1 AND 40), channel text NOT NULL CHECK(channel IN ('card','bank_transfer')),
 rate_bps integer NOT NULL CHECK(rate_bps BETWEEN 0 AND 1000), effective_from timestamptz NOT NULL, PRIMARY KEY(version,channel)
);
INSERT INTO cufs.tariffs(version,channel,rate_bps,effective_from) VALUES('SIM-TAR-001','card',150,now()),('SIM-TAR-001','bank_transfer',150,now());
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.tariffs FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Both stay empty for payments that were confirmed before there were fees.
ALTER TABLE cufs.intents ADD COLUMN fee_minor bigint, ADD COLUMN tariff text,
 ADD CONSTRAINT intents_fee CHECK((fee_minor IS NULL)=(tariff IS NULL) AND (fee_minor IS NULL OR (fee_minor>=0 AND fee_minor<amount_minor AND kind='payment' AND state='sandbox_confirmed')));
ALTER TABLE cufs.ledger_accounts DROP CONSTRAINT ledger_accounts_code_check, DROP CONSTRAINT ledger_accounts_check,
 ADD CONSTRAINT ledger_accounts_code_check CHECK(code IN ('SIM_CLEARING','SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME')),
 ADD CONSTRAINT ledger_accounts_side CHECK(normal_side=CASE code WHEN 'SIM_CLEARING' THEN 'debit' ELSE 'credit' END);
-- A payment now has up to two entries: the payment itself, and the fee out of it.
ALTER TABLE cufs.journal ADD COLUMN entry text NOT NULL DEFAULT 'payment' CHECK(entry IN ('payment','fee')),
 DROP CONSTRAINT journal_tenant_id_mode_intent_id_key, ADD CONSTRAINT journal_once UNIQUE(tenant_id,mode,intent_id,entry);

-- Same rules as 010. The fee can only be set while a payment is confirmed.
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id,NEW.application_id,NEW.customer_id,NEW.channel,NEW.reason)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id,OLD.application_id,OLD.customer_id,OLD.channel,OLD.reason)
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state IN ('sandbox_confirmed','sandbox_failed')) OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;
CREATE OR REPLACE FUNCTION cufs.validate_intent() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; j cufs.journal%ROWTYPE; a cufs.approvals%ROWTYPE; booked bigint; due bigint;
BEGIN
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.id;
 IF r.state='sandbox_confirmed' THEN
  SELECT * INTO j FROM cufs.journal WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id AND entry='payment';
  IF NOT FOUND OR j.amount_minor<>r.amount_minor OR j.currency<>r.currency OR r.kind<>'payment' THEN RAISE EXCEPTION 'unbalanced sandbox financial state'; END IF;
  SELECT coalesce(sum(amount_minor),0) INTO booked FROM cufs.journal WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id AND entry='fee';
  IF booked<>coalesce(r.fee_minor,0) THEN RAISE EXCEPTION 'fee does not match the ledger'; END IF;
  IF r.tariff IS NOT NULL THEN
   SELECT (r.amount_minor*t.rate_bps+5000)/10000 INTO due FROM cufs.tariffs t WHERE t.version=r.tariff AND t.channel=coalesce(r.channel,'card');
   IF due IS DISTINCT FROM r.fee_minor THEN RAISE EXCEPTION 'fee does not match the tariff'; END IF;
  END IF;
 END IF;
 IF r.state IN ('approved','rejected') THEN
  SELECT * INTO a FROM cufs.approvals WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id;
  IF NOT FOUND OR a.maker<>r.created_by OR a.decision<>r.state THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION cufs.validate_journal() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; d text; c text;
BEGIN
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.intent_id;
 SELECT code INTO d FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.debit_account;
 SELECT code INTO c FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.credit_account;
 IF r.state IS DISTINCT FROM 'sandbox_confirmed' OR (NEW.entry='payment' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_CLEARING','SIM_MERCHANT_PAYABLE',r.amount_minor))
  OR (NEW.entry='fee' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME',r.fee_minor))
 THEN RAISE EXCEPTION 'invalid journal'; END IF;
 RETURN NULL;
END $$;
