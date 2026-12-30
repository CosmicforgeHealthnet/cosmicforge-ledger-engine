-- What a shop's customer agreed to, and what the shop holds about them: given to them, corrected, or erased. Money records stay as they are:
-- payments, refunds, the ledger and disputes point at a customer record that no longer says who it was. Staff can put a legal hold on an erasure.
-- Expand step: the previous release writes none of this. Its cards get and end their consent through the triggers below.

CREATE TABLE cufs.consent_purposes (code text PRIMARY KEY CHECK(code ~ '^[a-z_]{1,40}$'), about text NOT NULL CHECK(length(about) BETWEEN 1 AND 200));
INSERT INTO cufs.consent_purposes VALUES('saved_card','Keep a card and charge it later when the shop asks'),('contact','Send news and offers, not receipts'),
 ('share_data','Share details with somebody else that the notice names'),('identity_check','Check who the customer is with a provider');

CREATE TABLE cufs.consents (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(), customer_id uuid NOT NULL,
 purpose text NOT NULL REFERENCES cufs.consent_purposes(code),
 -- Which version of the words the customer saw. The shop keeps the words themselves.
 notice text NOT NULL CHECK(notice ~ '^[A-Za-z0-9._:-]{1,100}$'), source text NOT NULL CHECK(source IN ('checkout','shop')), recorded_by text NOT NULL CHECK(length(recorded_by) BETWEEN 1 AND 300),
 card_id uuid, given_at timestamptz NOT NULL DEFAULT now(), ends_at timestamptz NOT NULL,
 withdrawn_at timestamptz, withdrawn_by text CHECK(length(withdrawn_by) BETWEEN 1 AND 300),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,card_id), FOREIGN KEY(tenant_id,mode,customer_id) REFERENCES cufs.customers(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,card_id) REFERENCES cufs.saved_cards(tenant_id,mode,id),
 CONSTRAINT consents_card CHECK((purpose='saved_card')=(card_id IS NOT NULL) AND (source='checkout')=(card_id IS NOT NULL)),
 CONSTRAINT consents_window CHECK(card_id IS NOT NULL OR (ends_at>given_at AND ends_at<=given_at+interval '5 years')),
 CONSTRAINT consents_withdrawn CHECK(num_nonnulls(withdrawn_at,withdrawn_by) IN (0,2))
);
CREATE INDEX consents_customer ON cufs.consents(tenant_id,mode,customer_id,given_at DESC);

-- What was asked about somebody's details, by whom and why, and what came of it. It only grows, and never repeats the details.
CREATE TABLE cufs.privacy_requests (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK(kind IN ('export','correction','erasure','retention')), customer_id uuid, session_id uuid,
 outcome text NOT NULL CHECK(outcome IN ('done','still_in_use','must_be_kept')), actor text NOT NULL CHECK(length(actor) BETWEEN 1 AND 300),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), details jsonb NOT NULL DEFAULT '{}' CHECK(jsonb_typeof(details)='object'), created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,customer_id) REFERENCES cufs.customers(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,session_id) REFERENCES cufs.checkout_sessions(tenant_id,mode,id), CHECK(num_nonnulls(customer_id,session_id)=CASE kind WHEN 'retention' THEN 0 ELSE 1 END)
);
CREATE INDEX privacy_requests_list ON cufs.privacy_requests(tenant_id,mode,created_at DESC,id DESC);
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['consents','privacy_requests'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 END LOOP;
END $$;
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.privacy_requests FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.consents FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- A hold keeps details that the law or an open case needs: of a whole shop, one customer or one payment. Shops never see it, nor why.
CREATE TABLE cufs.legal_holds (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), shop_id uuid NOT NULL REFERENCES cufs.tenants(id), customer_id uuid, payment_id uuid,
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), set_by uuid NOT NULL REFERENCES cufs.staff(id), set_at timestamptz NOT NULL DEFAULT now(),
 ended_by uuid REFERENCES cufs.staff(id), end_reason text CHECK(length(end_reason) BETWEEN 1 AND 500), ended_at timestamptz,
 CHECK(num_nonnulls(customer_id,payment_id)<=1), CHECK(num_nonnulls(ended_by,end_reason,ended_at) IN (0,3)), CHECK(ended_by<>set_by)
);
CREATE INDEX legal_holds_open ON cufs.legal_holds(shop_id) WHERE ended_at IS NULL;
CREATE FUNCTION cufs.guard_hold() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF OLD.ended_at IS NOT NULL OR NEW.ended_at IS NULL OR (NEW.id,NEW.shop_id,NEW.customer_id,NEW.payment_id,NEW.reason,NEW.set_by,NEW.set_at)
  IS DISTINCT FROM (OLD.id,OLD.shop_id,OLD.customer_id,OLD.payment_id,OLD.reason,OLD.set_by,OLD.set_at) THEN RAISE EXCEPTION 'a hold can only end, once'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.legal_holds FOR EACH ROW EXECUTE FUNCTION cufs.guard_hold();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.legal_holds FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- How long details are kept without anybody asking. No days: until somebody asks. Only the operator command sets it, once it was decided.
CREATE TABLE cufs.retention_rules (what text PRIMARY KEY CHECK(what IN ('checkout_details')), days integer CHECK(days BETWEEN 30 AND 3650), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), set_at timestamptz NOT NULL DEFAULT now());
INSERT INTO cufs.retention_rules(what,reason) VALUES('checkout_details','Nobody has decided yet');

ALTER TABLE cufs.customers ADD COLUMN email text CONSTRAINT customers_email CHECK(length(email)<=254 AND email ~ '^[^@[:space:][:cntrl:]]+@[^@[:space:][:cntrl:]]+\.[^@[:space:][:cntrl:]]+$'),
 ADD COLUMN erased_at timestamptz, ADD CONSTRAINT customers_erased CHECK(erased_at IS NULL OR (email IS NULL AND reference='erased-'||id));
CREATE FUNCTION cufs.guard_customer() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF OLD.erased_at IS NOT NULL THEN RAISE EXCEPTION 'an erased customer stays erased'; END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.created_at) IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.created_at) THEN RAISE EXCEPTION 'immutable customer'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.customers FOR EACH ROW EXECUTE FUNCTION cufs.guard_customer();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.customers FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- An erased checkout keeps its money, times, method and card brand with last four digits, and the address of the shop's site without the rest.
ALTER TABLE cufs.checkout_sessions ADD COLUMN erased_at timestamptz, DROP CONSTRAINT checkout_receipt,
 ADD CONSTRAINT checkout_receipt CHECK(receipt_state='none' OR (state='paid' AND (customer_email IS NOT NULL OR (erased_at IS NOT NULL AND receipt_state<>'queued')))),
 ADD CONSTRAINT checkout_erased CHECK(erased_at IS NULL OR (closed_at IS NOT NULL AND num_nonnulls(customer_email,customer_phone,description,metadata)=0 AND items='[]'));
CREATE INDEX checkout_sessions_old ON cufs.checkout_sessions(tenant_id,mode,closed_at) WHERE erased_at IS NULL;
CREATE FUNCTION cufs.site_of(p_url text) RETURNS text LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$ SELECT regexp_replace(p_url,'^(https?://)([^/?#]*@)?([^/?#]*).*$','\1\3/') $$;
CREATE FUNCTION cufs.guard_checkout_erasure() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE gone text[] := ARRAY['customer_email','customer_phone','description','metadata','items','return_url','erased_at'];
BEGIN
 IF OLD.erased_at IS NOT NULL OR OLD.closed_at IS NULL OR NEW.erased_at<>now() OR NEW.return_url<>cufs.site_of(OLD.return_url) OR to_jsonb(NEW)-gone<>to_jsonb(OLD)-gone
 THEN RAISE EXCEPTION 'only the details of a closed checkout can be erased, once'; END IF;
 RETURN NEW;
END $$;
-- The older guards say that what the shop asked for never changes. They still do, for everything but an erasure.
DROP TRIGGER guard ON cufs.checkout_sessions;
CREATE TRIGGER guard_new BEFORE INSERT ON cufs.checkout_sessions FOR EACH ROW EXECUTE FUNCTION cufs.guard_checkout();
CREATE TRIGGER guard BEFORE UPDATE ON cufs.checkout_sessions FOR EACH ROW WHEN (NEW.erased_at IS NOT DISTINCT FROM OLD.erased_at) EXECUTE FUNCTION cufs.guard_checkout();
CREATE TRIGGER guard_erasure BEFORE UPDATE ON cufs.checkout_sessions FOR EACH ROW WHEN (NEW.erased_at IS DISTINCT FROM OLD.erased_at) EXECUTE FUNCTION cufs.guard_checkout_erasure();

-- What was sent to the shop stays in the delivery log without the customer's email and the shop's own data.
CREATE FUNCTION cufs.without_details(p jsonb) RETURNS jsonb LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE WHEN jsonb_typeof(p->'data')='object' THEN jsonb_set(p,'{data}',(p->'data')
  ||CASE WHEN p->'data' ? 'customer_email' THEN '{"customer_email":null}'::jsonb ELSE '{}' END||CASE WHEN p->'data' ? 'metadata' THEN '{"metadata":null}'::jsonb ELSE '{}' END) ELSE p END
$$;
CREATE OR REPLACE FUNCTION cufs.guard_webhook_delivery() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.endpoint_id,NEW.event_id,NEW.event_type,NEW.resource_id,NEW.created_at,NEW.retry_of)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.endpoint_id,OLD.event_id,OLD.event_type,OLD.resource_id,OLD.created_at,OLD.retry_of)
 OR (NEW.payload<>OLD.payload AND NEW.payload<>cufs.without_details(OLD.payload))
 THEN RAISE EXCEPTION 'immutable webhook delivery'; END IF;
 IF NEW.attempts<OLD.attempts THEN RAISE EXCEPTION 'attempts only grow'; END IF;
 IF OLD.state IN ('delivered','failed') AND NEW.state IS DISTINCT FROM OLD.state THEN RAISE EXCEPTION 'webhook delivery finished'; END IF;
 RETURN NEW;
END $$;

-- Every card that is kept already was the customer's choice on the checkout page, so it gets its consent from that moment.
DO $$ DECLARE t uuid; BEGIN
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT id FROM cufs.tenants LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  INSERT INTO cufs.consents(tenant_id,mode,customer_id,purpose,notice,source,recorded_by,card_id,given_at,ends_at,withdrawn_at,withdrawn_by)
   SELECT c.tenant_id,c.mode,c.customer_id,'saved_card','checkout-card-1','checkout','checkout/'||c.session_id,c.id,c.created_at,
    (make_date(c.exp_year,c.exp_month,1)+interval '1 month') AT TIME ZONE 'Africa/Lagos',c.removed_at,c.removed_by FROM cufs.saved_cards c WHERE c.tenant_id=t AND c.mode='sandbox';
 END LOOP;
 PERFORM set_config('cufs.tenant_id','',true),set_config('cufs.mode','',true);
END $$;

-- Waits for an erasure that is under way, so nothing new is ever tied to somebody who was erased.
CREATE FUNCTION cufs.live_customer(p_tenant uuid,p_customer uuid) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v timestamptz;
BEGIN
 SELECT c.erased_at INTO v FROM cufs.customers c WHERE c.tenant_id=p_tenant AND c.mode='sandbox' AND c.id=p_customer FOR KEY SHARE;
 RETURN FOUND AND v IS NULL;
END $$;
-- The consent is looked at when the money is asked for, not only when it was given.
CREATE FUNCTION cufs.guard_customer_use() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NEW.customer_id IS NOT NULL AND NOT cufs.live_customer(NEW.tenant_id,NEW.customer_id) THEN RAISE EXCEPTION 'no such customer' USING ERRCODE='23503',CONSTRAINT='intents_customer_fk'; END IF;
 IF NEW.card_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.consents c WHERE (c.tenant_id,c.mode,c.card_id)=(NEW.tenant_id,NEW.mode,NEW.card_id) AND c.withdrawn_at IS NULL AND c.ends_at>now())
 THEN RAISE EXCEPTION 'the customer does not agree to this card any more'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER customer_use BEFORE INSERT ON cufs.intents FOR EACH ROW WHEN (NEW.customer_id IS NOT NULL OR NEW.card_id IS NOT NULL) EXECUTE FUNCTION cufs.guard_customer_use();
CREATE FUNCTION cufs.guard_consent() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NOT cufs.live_customer(NEW.tenant_id,NEW.customer_id) THEN RAISE EXCEPTION 'no such customer' USING ERRCODE='23503'; END IF;
  IF NEW.withdrawn_at IS NOT NULL OR NEW.given_at>now() THEN RAISE EXCEPTION 'a new consent holds from now'; END IF;
  IF NEW.card_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.saved_cards s WHERE (s.tenant_id,s.mode,s.id,s.customer_id)=(NEW.tenant_id,NEW.mode,NEW.card_id,NEW.customer_id) AND s.state='active')
  THEN RAISE EXCEPTION 'a card''s consent is its own customer''s'; END IF;
  RETURN NEW;
 END IF;
 IF OLD.withdrawn_at IS NOT NULL OR NEW.withdrawn_at IS DISTINCT FROM now() OR to_jsonb(NEW)-ARRAY['withdrawn_at','withdrawn_by']<>to_jsonb(OLD)-ARRAY['withdrawn_at','withdrawn_by']
 THEN RAISE EXCEPTION 'a consent can only be withdrawn, once'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.consents FOR EACH ROW EXECUTE FUNCTION cufs.guard_consent();
-- A card and its consent begin and end together, whichever of the two is asked for.
CREATE FUNCTION cufs.card_consent() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_TABLE_NAME='consents' THEN
  UPDATE cufs.saved_cards c SET state='removed',removed_by=NEW.withdrawn_by,removed_at=now() WHERE (c.tenant_id,c.mode,c.id)=(NEW.tenant_id,NEW.mode,NEW.card_id) AND c.state='active';
 ELSIF TG_OP='INSERT' THEN
  INSERT INTO cufs.consents(tenant_id,mode,customer_id,purpose,notice,source,recorded_by,card_id,ends_at) VALUES(NEW.tenant_id,NEW.mode,NEW.customer_id,'saved_card','checkout-card-1','checkout','checkout/'||NEW.session_id,NEW.id,
   (make_date(NEW.exp_year,NEW.exp_month,1)+interval '1 month') AT TIME ZONE 'Africa/Lagos');
 ELSE
  UPDATE cufs.consents c SET withdrawn_at=now(),withdrawn_by=NEW.removed_by WHERE (c.tenant_id,c.mode,c.card_id)=(NEW.tenant_id,NEW.mode,NEW.id) AND c.withdrawn_at IS NULL;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER consent_begins AFTER INSERT ON cufs.saved_cards FOR EACH ROW EXECUTE FUNCTION cufs.card_consent();
CREATE TRIGGER consent_ends AFTER UPDATE ON cufs.saved_cards FOR EACH ROW WHEN (OLD.state='active' AND NEW.state='removed') EXECUTE FUNCTION cufs.card_consent();
CREATE TRIGGER card_ends AFTER UPDATE ON cufs.consents FOR EACH ROW WHEN (NEW.card_id IS NOT NULL AND OLD.withdrawn_at IS NULL AND NEW.withdrawn_at IS NOT NULL) EXECUTE FUNCTION cufs.card_consent();

-- Something about this payment still needs the customer's details: it is not over, its receipt has not left, or money may still go back.
CREATE FUNCTION cufs.payment_busy(p_tenant uuid,p_payment uuid) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.checkout_sessions s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.payment_id=p_payment AND (s.closed_at IS NULL OR s.receipt_state='queued'))
  OR EXISTS(SELECT 1 FROM cufs.intents r WHERE r.tenant_id=p_tenant AND r.mode='sandbox' AND r.payment_id=p_payment AND r.state IN ('approval_pending','approved','processing'))
  OR EXISTS(SELECT 1 FROM cufs.disputes d WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.payment_id=p_payment AND d.closed_at IS NULL)
$$;
-- With a customer, a hold on any of their payments counts too.
CREATE FUNCTION cufs.is_held(p_tenant uuid,p_customer uuid,p_payment uuid) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.legal_holds h WHERE h.shop_id=p_tenant AND h.ended_at IS NULL AND (num_nonnulls(h.customer_id,h.payment_id)=0 OR h.customer_id=p_customer OR h.payment_id=p_payment
  OR (p_payment IS NULL AND EXISTS(SELECT 1 FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=h.payment_id AND i.customer_id=p_customer))))
$$;
-- Setting a hold takes this lock alone and erasing shares it, so a hold never comes a moment too late.
CREATE FUNCTION cufs.hold_lock(p_tenant uuid,p_alone boolean) RETURNS void LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF p_alone THEN PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,43)); ELSE PERFORM pg_advisory_xact_lock_shared(hashtextextended(p_tenant::text,43)); END IF;
END $$;
CREATE FUNCTION cufs.wipe_checkouts(p_tenant uuid,p_sessions uuid[]) RETURNS integer LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE n integer; about uuid[];
BEGIN
 UPDATE cufs.checkout_sessions s SET customer_email=NULL,customer_phone=NULL,description=NULL,metadata=NULL,items='[]',return_url=cufs.site_of(s.return_url),erased_at=now()
  WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=ANY(p_sessions) AND s.erased_at IS NULL;
 GET DIAGNOSTICS n=ROW_COUNT;
 SELECT array_agg(x) INTO about FROM (SELECT unnest(ARRAY[s.id,s.payment_id]) AS x FROM cufs.checkout_sessions s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=ANY(p_sessions)
  UNION SELECT r.id FROM cufs.checkout_sessions s JOIN cufs.intents r ON (r.tenant_id,r.mode,r.payment_id)=(s.tenant_id,s.mode,s.payment_id) WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=ANY(p_sessions)) q;
 UPDATE cufs.webhook_deliveries d SET payload=cufs.without_details(d.payload) WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.resource_id=ANY(about) AND d.payload<>cufs.without_details(d.payload);
 RETURN n;
END $$;

-- The three things a shop may do. A refusal is written down like the rest, so the function answers instead of failing.
CREATE FUNCTION cufs.erase_customer(p_tenant uuid,p_customer uuid,p_actor text,p_reason text) RETURNS TABLE(id uuid,outcome text,details jsonb) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE c cufs.customers%ROWTYPE; v_outcome text := 'done'; v_details jsonb := '{}'; sessions uuid[]; cards integer; agreed integer;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 PERFORM cufs.hold_lock(p_tenant,false);
 PERFORM 1 FROM cufs.saved_cards s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.customer_id=p_customer AND s.state='active' FOR UPDATE; -- a charge takes the card first too
 SELECT * INTO c FROM cufs.customers x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_customer FOR UPDATE;
 IF NOT FOUND OR c.erased_at IS NOT NULL THEN RETURN; END IF;
 IF EXISTS(SELECT 1 FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.customer_id=p_customer AND i.kind='payment' AND cufs.payment_busy(p_tenant,i.id)) THEN v_outcome:='still_in_use';
 ELSIF cufs.is_held(p_tenant,p_customer,NULL) THEN v_outcome:='must_be_kept';
 ELSE
  UPDATE cufs.saved_cards s SET state='removed',removed_by=p_actor,removed_at=now() WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.customer_id=p_customer AND s.state='active';
  GET DIAGNOSTICS cards=ROW_COUNT;
  UPDATE cufs.consents s SET withdrawn_at=now(),withdrawn_by=p_actor WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.customer_id=p_customer AND s.withdrawn_at IS NULL;
  GET DIAGNOSTICS agreed=ROW_COUNT;
  SELECT array_agg(s.id) INTO sessions FROM cufs.checkout_sessions s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.payment_id) WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND i.customer_id=p_customer;
  v_details := jsonb_build_object('erased',jsonb_build_object('checkouts',cufs.wipe_checkouts(p_tenant,coalesce(sessions,'{}')),'cards',cards,'other_consents',agreed),
   'kept',(SELECT jsonb_build_object('payments',count(DISTINCT i.id),'refunds',count(DISTINCT r.id),'disputes',count(DISTINCT d.id)) FROM cufs.intents i
    LEFT JOIN cufs.intents r ON (r.tenant_id,r.mode,r.payment_id)=(i.tenant_id,i.mode,i.id) LEFT JOIN cufs.disputes d ON (d.tenant_id,d.mode,d.payment_id)=(i.tenant_id,i.mode,i.id)
    WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.customer_id=p_customer AND i.kind='payment'));
  UPDATE cufs.customers x SET reference='erased-'||x.id,email=NULL,erased_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_customer;
 END IF;
 RETURN QUERY INSERT INTO cufs.privacy_requests AS q (tenant_id,mode,kind,customer_id,outcome,actor,reason,details) VALUES(p_tenant,'sandbox','erasure',p_customer,v_outcome,p_actor,p_reason,v_details) RETURNING q.id,q.outcome,q.details;
END $$;
-- For somebody who paid without a customer record.
CREATE FUNCTION cufs.erase_checkout(p_tenant uuid,p_session uuid,p_actor text,p_reason text) RETURNS TABLE(id uuid,outcome text,details jsonb) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_payment uuid; v_customer uuid; v_erased timestamptz; v_outcome text := 'done'; v_details jsonb := '{}';
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 PERFORM cufs.hold_lock(p_tenant,false);
 SELECT s.payment_id,s.erased_at INTO v_payment,v_erased FROM cufs.checkout_sessions s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=p_session FOR UPDATE;
 IF NOT FOUND OR v_erased IS NOT NULL THEN RETURN; END IF;
 SELECT i.customer_id INTO v_customer FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=v_payment;
 IF cufs.payment_busy(p_tenant,v_payment) THEN v_outcome:='still_in_use';
 ELSIF cufs.is_held(p_tenant,v_customer,v_payment) THEN v_outcome:='must_be_kept';
 ELSE v_details := jsonb_build_object('erased',jsonb_build_object('checkouts',cufs.wipe_checkouts(p_tenant,ARRAY[p_session]))); END IF;
 RETURN QUERY INSERT INTO cufs.privacy_requests AS q (tenant_id,mode,kind,session_id,outcome,actor,reason,details) VALUES(p_tenant,'sandbox','erasure',p_session,v_outcome,p_actor,p_reason,v_details) RETURNING q.id,q.outcome,q.details;
END $$;
-- Only what is given changes. The email of each past checkout stays what the customer typed there.
CREATE FUNCTION cufs.correct_customer(p_tenant uuid,p_customer uuid,p_reference text,p_email text,p_actor text,p_reason text) RETURNS TABLE(id uuid,outcome text,details jsonb) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE c cufs.customers%ROWTYPE; v_outcome text := 'done'; v_details jsonb := '{}';
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 PERFORM cufs.hold_lock(p_tenant,false);
 SELECT * INTO c FROM cufs.customers x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_customer FOR UPDATE;
 IF NOT FOUND OR c.erased_at IS NOT NULL THEN RETURN; END IF;
 IF cufs.is_held(p_tenant,p_customer,NULL) THEN v_outcome:='must_be_kept';
 ELSE
  v_details := jsonb_build_object('corrected',to_jsonb(array_remove(ARRAY[CASE WHEN p_reference<>c.reference THEN 'reference' END,CASE WHEN p_email IS NOT NULL AND p_email IS DISTINCT FROM c.email THEN 'email' END],NULL)));
  UPDATE cufs.customers x SET reference=coalesce(p_reference,x.reference),email=coalesce(p_email,x.email) WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_customer;
 END IF;
 RETURN QUERY INSERT INTO cufs.privacy_requests AS q (tenant_id,mode,kind,customer_id,outcome,actor,reason,details) VALUES(p_tenant,'sandbox','correction',p_customer,v_outcome,p_actor,p_reason,v_details) RETURNING q.id,q.outcome,q.details;
END $$;

-- Once a day. Erases the oldest closed checkouts that the rule no longer keeps, and leaves what is held or still needed.
CREATE FUNCTION cufs.forget_old(p_limit integer) RETURNS integer LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_days integer; t uuid; n integer; done integer := 0; old uuid[];
BEGIN
 SELECT r.days INTO v_days FROM cufs.retention_rules r WHERE r.what='checkout_details';
 IF v_days IS NULL THEN RETURN 0; END IF;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN done>=p_limit;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  PERFORM cufs.hold_lock(t,false);
  SELECT array_agg(q.id) INTO old FROM (SELECT s.id FROM cufs.checkout_sessions s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE s.tenant_id=t AND s.mode='sandbox' AND s.erased_at IS NULL AND s.closed_at<now()-make_interval(days=>v_days) AND NOT cufs.payment_busy(t,s.payment_id) AND NOT cufs.is_held(t,i.customer_id,s.payment_id)
   ORDER BY s.closed_at LIMIT p_limit-done FOR UPDATE OF s SKIP LOCKED) q;
  IF old IS NULL THEN CONTINUE; END IF;
  n := cufs.wipe_checkouts(t,old); done := done+n;
  INSERT INTO cufs.privacy_requests(tenant_id,mode,kind,outcome,actor,reason,details) VALUES(t,'sandbox','retention','done','cosmicforge/retention','Checkout details are kept for '||v_days||' days',jsonb_build_object('erased',jsonb_build_object('checkouts',n)));
 END LOOP;
 RETURN done;
END $$;

-- Staff of compliance set a hold, and somebody else of compliance ends it.
CREATE FUNCTION cufs.staff_holds(p_session text,p_all boolean) RETURNS TABLE(id uuid,shop_id uuid,shop text,customer_id uuid,payment_id uuid,reason text,set_by text,set_at timestamptz,ended_by text,end_reason text,ended_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['compliance','auditor'],false);
 RETURN QUERY SELECT h.id,h.shop_id,t.name,h.customer_id,h.payment_id,h.reason,a.name,h.set_at,b.name,h.end_reason,h.ended_at FROM cufs.legal_holds h JOIN cufs.tenants t ON t.id=h.shop_id
  JOIN cufs.staff a ON a.id=h.set_by LEFT JOIN cufs.staff b ON b.id=h.ended_by WHERE p_all OR h.ended_at IS NULL ORDER BY h.set_at DESC,h.id LIMIT 500;
END $$;
CREATE FUNCTION cufs.staff_hold(p_session text,p_shop uuid,p_customer uuid,p_payment uuid,p_reason text) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid; v_id uuid;
BEGIN
 me := cufs.staff_check(p_session,ARRAY['compliance'],true);
 PERFORM set_config('cufs.tenant_id',p_shop::text,true),set_config('cufs.mode','sandbox',true);
 IF NOT EXISTS(SELECT 1 FROM cufs.tenants t WHERE t.id=p_shop)
  OR (p_customer IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.customers c WHERE c.tenant_id=p_shop AND c.mode='sandbox' AND c.id=p_customer))
  OR (p_payment IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.intents i WHERE i.tenant_id=p_shop AND i.mode='sandbox' AND i.id=p_payment AND i.kind='payment'))
 THEN RAISE EXCEPTION 'no such shop, customer or payment' USING ERRCODE='CF024'; END IF;
 PERFORM cufs.hold_lock(p_shop,true);
 INSERT INTO cufs.legal_holds(shop_id,customer_id,payment_id,reason,set_by) VALUES(p_shop,p_customer,p_payment,p_reason,me) RETURNING legal_holds.id INTO v_id;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(me,'hold.set',p_shop,v_id,p_reason);
 RETURN v_id;
END $$;
CREATE FUNCTION cufs.staff_hold_end(p_session text,p_id uuid,p_reason text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid; h cufs.legal_holds%ROWTYPE;
BEGIN
 me := cufs.staff_check(p_session,ARRAY['compliance'],true);
 SELECT * INTO h FROM cufs.legal_holds x WHERE x.id=p_id FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such hold' USING ERRCODE='CF024'; END IF;
 IF h.ended_at IS NOT NULL THEN RAISE EXCEPTION 'the hold ended already' USING ERRCODE='CF023'; END IF;
 IF h.set_by=me THEN RAISE EXCEPTION 'somebody else must end it' USING ERRCODE='CF022'; END IF;
 UPDATE cufs.legal_holds x SET ended_by=me,end_reason=p_reason,ended_at=now() WHERE x.id=p_id;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(me,'hold.ended',h.shop_id,p_id,p_reason);
END $$;
REVOKE ALL ON FUNCTION cufs.live_customer(uuid,uuid),cufs.guard_customer_use(),cufs.guard_consent(),cufs.card_consent(),cufs.payment_busy(uuid,uuid),cufs.is_held(uuid,uuid,uuid),cufs.hold_lock(uuid,boolean),
 cufs.wipe_checkouts(uuid,uuid[]),cufs.erase_customer(uuid,uuid,text,text),cufs.erase_checkout(uuid,uuid,text,text),cufs.correct_customer(uuid,uuid,text,text,text,text),cufs.forget_old(integer),
 cufs.staff_holds(text,boolean),cufs.staff_hold(text,uuid,uuid,uuid,text),cufs.staff_hold_end(text,uuid,text) FROM PUBLIC;
