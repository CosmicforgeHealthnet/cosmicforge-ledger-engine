-- Deferred constraints validate the final state of a transaction, not an intermediate statement.
CREATE FUNCTION cufs.validate_intent() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; j cufs.journal%ROWTYPE; a cufs.approvals%ROWTYPE;
BEGIN
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.id;
 IF r.state='sandbox_confirmed' THEN
  SELECT * INTO j FROM cufs.journal WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id;
  IF NOT FOUND OR j.amount_minor<>r.amount_minor OR j.currency<>r.currency OR r.kind<>'payment' THEN RAISE EXCEPTION 'unbalanced sandbox financial state'; END IF;
 END IF;
 IF r.state IN ('approved','rejected') THEN
  SELECT * INTO a FROM cufs.approvals WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id;
  IF NOT FOUND OR a.maker<>r.created_by OR a.decision<>r.state THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate_intent AFTER INSERT OR UPDATE ON cufs.intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_intent();
CREATE FUNCTION cufs.validate_journal() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; d text; c text;
BEGIN
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.intent_id;
 SELECT code INTO d FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.debit_account;
 SELECT code INTO c FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.credit_account;
 IF r.state IS DISTINCT FROM 'sandbox_confirmed' OR r.amount_minor IS DISTINCT FROM NEW.amount_minor OR d IS DISTINCT FROM 'SIM_CLEARING' OR c IS DISTINCT FROM 'SIM_MERCHANT_PAYABLE' THEN RAISE EXCEPTION 'invalid journal'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate_journal AFTER INSERT ON cufs.journal DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_journal();
