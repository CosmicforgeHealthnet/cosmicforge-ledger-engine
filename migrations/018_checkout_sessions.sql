-- Checkout sessions: a shop's server asks for a payment, and the customer pays it on our hosted checkout page.
-- Each session has exactly one payment intent, made with it, and confirmed only through the session. A session's
-- link holds a random token; only its SHA-256 digest is kept. Card numbers are never stored: only brand and last 4.
CREATE TABLE cufs.checkout_sessions (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 payment_id uuid NOT NULL,
 description text CHECK(length(description) BETWEEN 1 AND 200 AND description !~ '[[:cntrl:]]'),
 -- Lines of the order, each {name, quantity, amount_minor}; checked by the API to add up to the amount.
 items jsonb NOT NULL DEFAULT '[]' CHECK(jsonb_typeof(items)='array' AND jsonb_array_length(items)<=20),
 customer_email text CHECK(length(customer_email)<=254 AND customer_email ~ '^[^@[:space:][:cntrl:]]+@[^@[:space:][:cntrl:]]+\.[^@[:space:][:cntrl:]]+$'),
 -- Sent by the shop: then the customer cannot change it.
 email_locked boolean NOT NULL,
 customer_phone text CHECK(customer_phone ~ '^\+?[0-9]{7,15}$'),
 methods text[] NOT NULL CHECK(cardinality(methods) BETWEEN 1 AND 2 AND methods <@ ARRAY['card','bank_transfer']),
 return_url text NOT NULL CHECK(length(return_url)<=2000 AND return_url ~ '^https?://[^[:space:][:cntrl:]]+$'),
 state text NOT NULL DEFAULT 'open' CHECK(state IN ('open','authorising','awaiting_transfer','paid','cancelled','expired')),
 expires_at timestamptz NOT NULL,
 created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 method text CHECK(method IN ('card','bank_transfer')),
 card_brand text CHECK(card_brand IN ('visa','mastercard','verve')), card_last4 text CHECK(card_last4 ~ '^[0-9]{4}$'),
 failures integer NOT NULL DEFAULT 0 CHECK(failures>=0), blocked_until timestamptz,
 transfer_bank text CHECK(length(transfer_bank) BETWEEN 1 AND 60), transfer_account text CHECK(transfer_account ~ '^[0-9]{10}$'),
 -- Money sent by bank transfer, and what of it goes back to the customer: too much, too little in time, or too late.
 received_minor bigint NOT NULL DEFAULT 0 CHECK(received_minor>=0), returned_minor bigint NOT NULL DEFAULT 0 CHECK(returned_minor>=0 AND returned_minor<=received_minor),
 paid_at timestamptz, closed_at timestamptz,
 receipt_state text NOT NULL DEFAULT 'none' CHECK(receipt_state IN ('none','queued','sent','failed')),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,payment_id),
 FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id),
 CONSTRAINT checkout_paid CHECK((state='paid')=(paid_at IS NOT NULL) AND (state<>'paid' OR method IS NOT NULL)),
 CONSTRAINT checkout_closed CHECK((state IN ('paid','cancelled','expired'))=(closed_at IS NOT NULL)),
 CONSTRAINT checkout_card CHECK(num_nonnulls(card_brand,card_last4) IN (0,2)),
 CONSTRAINT checkout_transfer CHECK(num_nonnulls(transfer_bank,transfer_account) IN (0,2)),
 CONSTRAINT checkout_receipt CHECK(receipt_state='none' OR (state='paid' AND customer_email IS NOT NULL))
);
CREATE INDEX checkout_sessions_list ON cufs.checkout_sessions(tenant_id,mode,created_at DESC,id DESC);
ALTER TABLE cufs.checkout_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.checkout_sessions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.checkout_sessions USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))
 WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.checkout_sessions FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- What the shop asked for never changes. A closed session only learns about money that arrives late, and its receipt.
CREATE FUNCTION cufs.guard_checkout() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'open' OR NEW.failures<>0 OR NEW.received_minor<>0 OR NEW.method IS NOT NULL OR NEW.receipt_state<>'none' THEN RAISE EXCEPTION 'a new checkout session is open and unused'; END IF;
  IF NEW.expires_at<=now() OR NEW.expires_at>now()+interval '24 hours' THEN RAISE EXCEPTION 'checkout session expiry out of range'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.payment_id,NEW.description,NEW.items,NEW.email_locked,NEW.customer_phone,NEW.methods,NEW.return_url,NEW.created_by,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.payment_id,OLD.description,OLD.items,OLD.email_locked,OLD.customer_phone,OLD.methods,OLD.return_url,OLD.created_by,OLD.created_at)
 THEN RAISE EXCEPTION 'immutable checkout session'; END IF;
 IF NEW.customer_email IS DISTINCT FROM OLD.customer_email AND (OLD.email_locked OR OLD.state<>'open' OR NEW.customer_email IS NULL) THEN RAISE EXCEPTION 'checkout email is fixed'; END IF;
 IF NEW.received_minor<OLD.received_minor OR NEW.returned_minor<OLD.returned_minor OR NEW.failures<OLD.failures THEN RAISE EXCEPTION 'checkout counters only grow'; END IF;
 IF NEW.method IS DISTINCT FROM OLD.method AND OLD.method IS NOT NULL AND OLD.state='paid' THEN RAISE EXCEPTION 'checkout method is fixed once paid'; END IF;
 IF OLD.state IN ('paid','cancelled','expired') THEN
  IF NEW.state<>OLD.state OR (NEW.paid_at,NEW.closed_at,NEW.method,NEW.card_brand,NEW.card_last4,NEW.expires_at) IS DISTINCT FROM (OLD.paid_at,OLD.closed_at,OLD.method,OLD.card_brand,OLD.card_last4,OLD.expires_at)
  THEN RAISE EXCEPTION 'checkout session is closed'; END IF;
  RETURN NEW;
 END IF;
 IF NEW.state<>OLD.state AND NOT (
  (OLD.state='open' AND NEW.state IN ('authorising','awaiting_transfer','paid','cancelled','expired')) OR
  (OLD.state='authorising' AND NEW.state IN ('open','paid','cancelled','expired')) OR
  (OLD.state='awaiting_transfer' AND NEW.state IN ('paid','cancelled','expired')) OR
  (OLD.state='awaiting_transfer' AND NEW.state='open' AND OLD.received_minor=0))
 THEN RAISE EXCEPTION 'invalid checkout transition'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.checkout_sessions FOR EACH ROW EXECUTE FUNCTION cufs.guard_checkout();

-- The customer's link names no shop, so its token is found here, outside the shops' rows. Only the functions below read it.
CREATE TABLE cufs.checkout_links (
 token_hash text PRIMARY KEY CHECK(token_hash ~ '^[0-9a-f]{64}$'),
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), session_id uuid NOT NULL,
 UNIQUE(tenant_id,mode,session_id), FOREIGN KEY(tenant_id,mode,session_id) REFERENCES cufs.checkout_sessions(tenant_id,mode,id)
);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.checkout_links FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.add_checkout_link(p_hash text,p_tenant uuid,p_session uuid) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.checkout_links(token_hash,tenant_id,mode,session_id) SELECT p_hash,p_tenant,'sandbox',p_session
 WHERE p_tenant::text=current_setting('cufs.tenant_id',true);
$$;
-- The shop and session of a link, if the shop is active. The shop's name is what the customer sees.
CREATE FUNCTION cufs.checkout_link(p_hash text) RETURNS TABLE(tenant_id uuid,session_id uuid,shop text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT l.tenant_id,l.session_id,t.name FROM cufs.checkout_links l JOIN cufs.tenants t ON t.id=l.tenant_id AND t.active WHERE l.token_hash=p_hash;
$$;

-- The payment method is chosen by the customer, so a checkout payment gets its channel when it is confirmed.
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id,NEW.application_id,NEW.customer_id,NEW.reason)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id,OLD.application_id,OLD.customer_id,OLD.reason)
 OR (NEW.channel IS DISTINCT FROM OLD.channel AND NOT (OLD.channel IS NULL AND OLD.state='created' AND NEW.state='sandbox_confirmed'))
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state IN ('sandbox_confirmed','sandbox_failed')) OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;

-- A shop's server now also learns the application of its key, so payments it asks for are recorded under it.
DROP FUNCTION cufs.api_key_principal(text,uuid);
CREATE FUNCTION cufs.api_key_principal(p_hash text,p_tenant uuid) RETURNS TABLE(id uuid,allowed_ips cidr[],application_id uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE k cufs.api_keys%ROWTYPE;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT x.* INTO k FROM cufs.api_keys x JOIN cufs.tenants t ON t.id=x.tenant_id AND t.active
  WHERE x.token_hash=p_hash AND x.tenant_id=p_tenant AND x.mode='sandbox' AND x.kind='secret' AND x.revoked_at IS NULL;
 IF NOT FOUND THEN RETURN; END IF;
 IF k.last_used_at IS NULL OR k.last_used_at<now()-interval '1 minute' THEN
  UPDATE cufs.api_keys x SET last_used_at=now() WHERE (x.tenant_id,x.mode,x.id)=(k.tenant_id,k.mode,k.id) AND x.revoked_at IS NULL;
 END IF;
 RETURN QUERY SELECT k.id,k.allowed_ips,k.application_id;
END $$;

-- The receipt for the customer, once, after the payment. Nothing is given for a session that has none waiting.
CREATE FUNCTION cufs.receipt_mail(p_tenant uuid,p_session uuid) RETURNS TABLE(email text,shop text,amount_minor bigint,reference text,method text,card_last4 text,paid_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 RETURN QUERY SELECT s.customer_email,t.name,i.amount_minor,i.reference,s.method,s.card_last4,s.paid_at
  FROM cufs.checkout_sessions s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.payment_id) JOIN cufs.tenants t ON t.id=s.tenant_id
  WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=p_session AND s.receipt_state='queued';
END $$;
CREATE FUNCTION cufs.finish_receipt(p_tenant uuid,p_session uuid,p_sent boolean) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 UPDATE cufs.checkout_sessions s SET receipt_state=CASE WHEN p_sent THEN 'sent' ELSE 'failed' END
  WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=p_session AND s.receipt_state='queued';
END $$;
REVOKE ALL ON FUNCTION cufs.add_checkout_link(text,uuid,uuid),cufs.checkout_link(text),cufs.api_key_principal(text,uuid),
 cufs.receipt_mail(uuid,uuid),cufs.finish_receipt(uuid,uuid,boolean) FROM PUBLIC;
