-- Webhooks tell a shop's server what happened, as it happens. A shop names https endpoints and the events
-- each wants; every event is sent to them signed, and tried again for about three days until it is taken.
-- The signing secret is never stored: it is calculated from the server's key and a random nonce, so the
-- database alone cannot sign. Rotating keeps the old secret valid for a day, so the shop can switch over.
CREATE TABLE cufs.webhook_endpoints (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 url text NOT NULL CHECK(length(url) BETWEEN 9 AND 2000 AND url ~ '^https://' AND url !~ '[[:space:][:cntrl:]]'),
 description text CHECK(length(description) BETWEEN 1 AND 100 AND description !~ '[[:cntrl:]]'),
 events text[] NOT NULL CHECK(cardinality(events) BETWEEN 1 AND 20 AND events <@ ARRAY['payment.succeeded','payment.failed','refund.succeeded',
  'refund.failed','settlement.paid','settlement.reconciled','dispute.updated','checkout.completed','checkout.expired']::text[]),
 enabled boolean NOT NULL DEFAULT true,
 secret_nonce text NOT NULL CHECK(secret_nonce ~ '^[A-Z2-7]{26}$'),
 previous_nonce text CHECK(previous_nonce ~ '^[A-Z2-7]{26}$'), previous_until timestamptz,
 created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id),
 CONSTRAINT webhook_previous CHECK(num_nonnulls(previous_nonce,previous_until) IN (0,2))
);
CREATE INDEX webhook_endpoints_list ON cufs.webhook_endpoints(tenant_id,mode,created_at DESC);

-- One delivery is one event for one endpoint. Its body is fixed when the event happens and never changes.
CREATE TABLE cufs.webhook_deliveries (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 endpoint_id uuid NOT NULL, event_id uuid, event_type text NOT NULL CHECK(event_type ~ '^[a-z_]+\.[a-z_]+$'), resource_id uuid,
 payload jsonb NOT NULL CHECK(jsonb_typeof(payload)='object'),
 state text NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','retrying','delivered','failed')),
 attempts integer NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 50), last_status integer CHECK(last_status BETWEEN 100 AND 599),
 last_error text CHECK(length(last_error)<=200), next_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,endpoint_id) REFERENCES cufs.webhook_endpoints(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,event_id) REFERENCES cufs.outbox(tenant_id,mode,id),
 -- An event reaches an endpoint once, however often the job that sends it runs.
 CONSTRAINT webhook_once UNIQUE(tenant_id,mode,endpoint_id,event_id),
 CONSTRAINT webhook_finished CHECK((finished_at IS NOT NULL)=(state IN ('delivered','failed')))
);
CREATE INDEX webhook_deliveries_list ON cufs.webhook_deliveries(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX webhook_deliveries_endpoint ON cufs.webhook_deliveries(tenant_id,mode,endpoint_id,created_at DESC);

-- Every try, with what came back: what the delivery logs show.
CREATE TABLE cufs.webhook_attempts (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), delivery_id uuid NOT NULL, n integer NOT NULL CHECK(n BETWEEN 1 AND 50),
 at timestamptz NOT NULL DEFAULT now(), status integer CHECK(status BETWEEN 100 AND 599), error text CHECK(length(error)<=200),
 duration_ms integer NOT NULL CHECK(duration_ms BETWEEN 0 AND 600000),
 PRIMARY KEY(tenant_id,mode,delivery_id,n),
 FOREIGN KEY(tenant_id,mode,delivery_id) REFERENCES cufs.webhook_deliveries(tenant_id,mode,id)
);

DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['webhook_endpoints','webhook_deliveries','webhook_attempts'] LOOP
  EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
  EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
  EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
  EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;
CREATE TRIGGER immutable_row BEFORE UPDATE ON cufs.webhook_attempts FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- An endpoint keeps who made it and when; a shop has at most 10.
CREATE FUNCTION cufs.guard_webhook_endpoint() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE n integer;
BEGIN
 IF TG_OP='INSERT' THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('webhook_endpoints:'||NEW.tenant_id,0));
  SELECT count(*) INTO n FROM cufs.webhook_endpoints e WHERE (e.tenant_id,e.mode)=(NEW.tenant_id,NEW.mode);
  IF n>=10 THEN RAISE EXCEPTION 'too many webhook endpoints' USING ERRCODE='23514'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.created_by,NEW.created_at) IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.created_by,OLD.created_at)
 THEN RAISE EXCEPTION 'immutable webhook endpoint fields'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION cufs.guard_webhook_endpoint();

-- A delivery's event and body never change; it only moves forward, and a finished one stays finished.
CREATE FUNCTION cufs.guard_webhook_delivery() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.endpoint_id,NEW.event_id,NEW.event_type,NEW.resource_id,NEW.payload,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.endpoint_id,OLD.event_id,OLD.event_type,OLD.resource_id,OLD.payload,OLD.created_at)
 THEN RAISE EXCEPTION 'immutable webhook delivery'; END IF;
 IF NEW.attempts<OLD.attempts THEN RAISE EXCEPTION 'attempts only grow'; END IF;
 IF OLD.state IN ('delivered','failed') AND NEW.state IS DISTINCT FROM OLD.state THEN RAISE EXCEPTION 'webhook delivery finished'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION cufs.guard_webhook_delivery();

-- The public body of an event: what a shop's server is told. Built from the records, never from a request.
CREATE FUNCTION cufs.webhook_event(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,data jsonb)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; v_type text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN; END IF;
 IF o.event_type IN ('intent.sandbox_confirmed','intent.sandbox_failed','intent.approved','intent.rejected') THEN
  SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
  v_type := CASE
   WHEN i.kind='payment' AND o.event_type='intent.sandbox_confirmed' THEN 'payment.succeeded'
   WHEN i.kind='payment' AND o.event_type='intent.sandbox_failed' THEN 'payment.failed'
   WHEN i.kind='refund' AND o.event_type='intent.approved' THEN 'refund.succeeded'
   WHEN i.kind='refund' AND o.event_type='intent.rejected' THEN 'refund.failed' END;
  IF v_type IS NULL THEN RETURN; END IF;
  RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object',i.kind,'id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
   'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'channel',i.channel,
   'fee_minor',i.fee_minor,'payment_id',i.payment_id,'application_id',i.application_id,'customer_id',i.customer_id,
   'created_at',i.created_at,'updated_at',i.updated_at);
 ELSIF o.event_type IN ('settlement.paid','settlement.reconciled') THEN
  RETURN QUERY SELECT o.event_type,s.id,jsonb_build_object('object','settlement','id',s.id,'reference',s.reference,'status',s.state,
   'amount_minor',s.amount_minor,'currency',s.currency,'gross_minor',s.gross_minor,'fees_minor',s.fees_minor,'refunds_minor',s.refunds_minor,
   'payments',s.payments,'due',s.due,'paid_at',s.paid_at,'reconciled_at',s.matched_at)
   FROM cufs.settlements s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 ELSIF o.event_type LIKE 'dispute.%' THEN
  RETURN QUERY SELECT 'dispute.updated'::text,d.id,jsonb_build_object('object','dispute','id',d.id,'payment_id',d.payment_id,'status',d.state,
   'reason',d.reason,'amount_minor',d.amount_minor,'currency',d.currency,'respond_by',d.respond_by,'opened_at',d.opened_at,'closed_at',d.closed_at)
   FROM cufs.disputes d WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.id=o.aggregate_id;
 ELSIF o.event_type IN ('checkout.paid','checkout.expired') THEN
  RETURN QUERY SELECT CASE o.event_type WHEN 'checkout.paid' THEN 'checkout.completed' ELSE 'checkout.expired' END,s.id,
   jsonb_build_object('object','checkout_session','id',s.id,'payment_id',s.payment_id,'status',s.state,'reference',x.reference,
   'amount_minor',x.amount_minor,'currency',x.currency,'customer_email',s.customer_email,'paid_with',s.method,'paid_at',s.paid_at,
   'returned_minor',s.returned_minor,'expires_at',s.expires_at)
   FROM cufs.checkout_sessions s JOIN cufs.intents x ON (x.tenant_id,x.mode,x.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 END IF;
END $$;

-- Makes a delivery for each enabled endpoint that wants the event, and gives their IDs to queue.
CREATE FUNCTION cufs.queue_webhooks(p_tenant uuid,p_event uuid) RETURNS SETOF uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE ev record; created timestamptz;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO ev FROM cufs.webhook_event(p_tenant,p_event);
 IF NOT FOUND THEN RETURN; END IF;
 SELECT o.created_at INTO created FROM cufs.outbox o WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event;
 RETURN QUERY INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_id,event_type,resource_id,payload)
  SELECT e.tenant_id,e.mode,e.id,p_event,ev.event_type,ev.resource_id,
   jsonb_build_object('id','evt_'||replace(p_event::text,'-',''),'type',ev.event_type,'created_at',created,'livemode',false,'data',ev.data)
  FROM cufs.webhook_endpoints e WHERE e.tenant_id=p_tenant AND e.mode='sandbox' AND e.enabled AND ev.event_type=ANY(e.events)
  ON CONFLICT ON CONSTRAINT webhook_once DO NOTHING RETURNING id;
END $$;

-- What the sender needs for one try. Nothing comes back for a finished delivery or a disabled endpoint.
CREATE FUNCTION cufs.webhook_to_send(p_tenant uuid,p_delivery uuid)
 RETURNS TABLE(endpoint_id uuid,url text,secret_nonce text,previous_nonce text,payload text,attempts integer,enabled boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 RETURN QUERY SELECT e.id,e.url,e.secret_nonce,CASE WHEN e.previous_until>now() THEN e.previous_nonce END,d.payload::text,d.attempts,e.enabled
  FROM cufs.webhook_deliveries d JOIN cufs.webhook_endpoints e ON (e.tenant_id,e.mode,e.id)=(d.tenant_id,d.mode,d.endpoint_id)
  WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.id=p_delivery AND d.state IN ('pending','retrying');
END $$;

-- Writes down one try and where the delivery stands after it.
CREATE FUNCTION cufs.webhook_attempted(p_tenant uuid,p_delivery uuid,p_status integer,p_error text,p_ms integer,p_state text,p_next timestamptz)
 RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE n integer;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 IF p_state NOT IN ('retrying','delivered','failed') THEN RAISE EXCEPTION 'invalid delivery state'; END IF;
 UPDATE cufs.webhook_deliveries d SET attempts=d.attempts+1,last_status=p_status,last_error=left(p_error,200),state=p_state,
  next_at=CASE WHEN p_state='retrying' THEN p_next END,finished_at=CASE WHEN p_state IN ('delivered','failed') THEN now() END
  WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.id=p_delivery AND d.state IN ('pending','retrying') RETURNING d.attempts INTO n;
 IF NOT FOUND THEN RETURN; END IF;
 INSERT INTO cufs.webhook_attempts(tenant_id,mode,delivery_id,n,status,error,duration_ms) VALUES(p_tenant,'sandbox',p_delivery,n,p_status,left(p_error,200),p_ms);
END $$;
REVOKE ALL ON FUNCTION cufs.webhook_event(uuid,uuid),cufs.queue_webhooks(uuid,uuid),cufs.webhook_to_send(uuid,uuid),
 cufs.webhook_attempted(uuid,uuid,integer,text,integer,text,timestamptz) FROM PUBLIC;
