-- What a merchant needs to recognise a payment: the application that took it, the customer code and how it
-- was paid. Plus failed test payments and the reason for a refund or transfer.
-- Expand step: the previous release still inserts without these, so they stay nullable.
ALTER TABLE cufs.intents ADD COLUMN application_id uuid, ADD COLUMN customer_id uuid, ADD COLUMN channel text, ADD COLUMN reason text,
 ADD CONSTRAINT intents_application_fk FOREIGN KEY(tenant_id,mode,application_id) REFERENCES cufs.applications(tenant_id,mode,id),
 ADD CONSTRAINT intents_customer_fk FOREIGN KEY(tenant_id,mode,customer_id) REFERENCES cufs.customers(tenant_id,mode,id),
 ADD CONSTRAINT intents_channel CHECK(channel IN ('card','bank_transfer')),
 ADD CONSTRAINT intents_reason CHECK(length(reason) BETWEEN 1 AND 200),
 ADD CONSTRAINT intents_details_on_payment CHECK(kind='payment' OR (application_id IS NULL AND customer_id IS NULL AND channel IS NULL)),
 ADD CONSTRAINT intents_reason_on_request CHECK(kind<>'payment' OR reason IS NULL),
 DROP CONSTRAINT intents_state_check,
 ADD CONSTRAINT intents_state_check CHECK(state IN ('created','approval_pending','approved','rejected','sandbox_confirmed','sandbox_failed'));
CREATE INDEX intents_by_customer ON cufs.intents(tenant_id,mode,customer_id) WHERE customer_id IS NOT NULL;
CREATE INDEX intents_by_application ON cufs.intents(tenant_id,mode,application_id) WHERE application_id IS NOT NULL;

-- Same rules as 003, with the new details also immutable and a payment also able to fail.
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
