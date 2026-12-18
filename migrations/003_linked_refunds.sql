-- A refund names the confirmed payment it returns. Pending and approved refunds together can never
-- exceed that payment; rejecting one releases its amount. No money moves here.
-- Expand step: the previous release still inserts refunds without payment_id, so it stays nullable.
-- A later migration may require it once no such release can be restored.
ALTER TABLE cufs.intents ADD COLUMN payment_id uuid,
 ADD CONSTRAINT intents_payment_fk FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id),
 ADD CONSTRAINT intents_payment_only_on_refund CHECK(payment_id IS NULL OR kind='refund');
CREATE INDEX intents_refunds ON cufs.intents(tenant_id,mode,payment_id) WHERE payment_id IS NOT NULL;

CREATE FUNCTION cufs.guard_refund() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.intents%ROWTYPE; reserved numeric;
BEGIN
 IF NEW.payment_id IS NULL THEN RETURN NEW; END IF;
 -- The row lock serialises refunds of one payment; the sum below then sees every committed refund.
 SELECT * INTO p FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.payment_id FOR UPDATE;
 IF NOT FOUND OR p.kind<>'payment' OR p.state<>'sandbox_confirmed' OR p.currency<>NEW.currency THEN RAISE EXCEPTION 'payment is not refundable'; END IF;
 SELECT coalesce(sum(amount_minor),0) INTO reserved FROM cufs.intents
 WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND payment_id=NEW.payment_id AND state IN ('approval_pending','approved');
 IF reserved+NEW.amount_minor>p.amount_minor THEN RAISE EXCEPTION 'refunds exceed payment'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_refund BEFORE INSERT ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.guard_refund();

-- Same rules as 001, with the payment link also immutable.
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id)
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state='sandbox_confirmed') OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;
