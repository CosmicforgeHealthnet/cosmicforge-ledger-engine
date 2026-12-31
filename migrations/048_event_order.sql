-- Every event of one record gets its number: 1, 2, 3 and so on. Webhooks carry it, so a receiver knows which is newer, and what went wrong
-- can be handled again: an event by staff, a message of a provider that was set aside, and webhooks by the shop itself.
-- Handling something again moves no money by itself: whoever carries out a request still looks at the state of that request first.
-- Expand step: the previous release writes events without a number, and the database gives them one.
ALTER TABLE cufs.outbox ADD COLUMN sequence bigint CHECK(sequence>0);
-- What happened before gets its numbers in the order of time.
ALTER TABLE cufs.outbox DISABLE TRIGGER USER;
DO $$ DECLARE t uuid; BEGIN
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT id FROM cufs.tenants LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  UPDATE cufs.outbox o SET sequence=n.n FROM (SELECT x.id,row_number() OVER (PARTITION BY x.aggregate_id ORDER BY x.created_at,x.id) AS n FROM cufs.outbox x WHERE x.tenant_id=t AND x.mode='sandbox') n
   WHERE o.tenant_id=t AND o.mode='sandbox' AND o.id=n.id;
 END LOOP;
 PERFORM set_config('cufs.tenant_id','',true),set_config('cufs.mode','',true);
END $$;
ALTER TABLE cufs.outbox ENABLE TRIGGER USER;
ALTER TABLE cufs.outbox ALTER COLUMN sequence SET NOT NULL, ADD CONSTRAINT outbox_sequence UNIQUE(tenant_id,mode,aggregate_id,sequence);
-- Only the database gives numbers. Two changes of one record wait for each other, so a higher number was also saved later.
CREATE FUNCTION cufs.number_event() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('outbox:'||NEW.aggregate_id,0));
 SELECT coalesce(max(o.sequence),0)+1 INTO NEW.sequence FROM cufs.outbox o WHERE o.tenant_id=NEW.tenant_id AND o.mode=NEW.mode AND o.aggregate_id=NEW.aggregate_id;
 RETURN NEW;
END $$;
CREATE TRIGGER number BEFORE INSERT ON cufs.outbox FOR EACH ROW EXECUTE FUNCTION cufs.number_event();

-- The body of a webhook, as in 036, and with the number of the event.
CREATE FUNCTION cufs.webhook_body(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,payload jsonb)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE ev record; o cufs.outbox%ROWTYPE; closed jsonb;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO ev FROM cufs.webhook_event(p_tenant,p_event);
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.plan_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.batch_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 closed:=coalesce((SELECT jsonb_strip_nulls(jsonb_build_object('closed',c.kind,'closed_reason',c.reason,'replaced_by',c.replaced_by,'failure_reason',cufs.closing_text(c.kind))) FROM cufs.request_closings c
  WHERE c.tenant_id=p_tenant AND c.mode='sandbox' AND c.intent_id=ev.resource_id),'{}');
 RETURN QUERY SELECT ev.event_type::text,ev.resource_id::uuid,jsonb_build_object('id','evt_'||replace(p_event::text,'-',''),'type',ev.event_type,'created_at',o.created_at,'sequence',o.sequence,'livemode',false,'data',ev.data||closed);
END $$;
CREATE OR REPLACE FUNCTION cufs.queue_webhooks(p_tenant uuid,p_event uuid) RETURNS SETOF uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE b record;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO b FROM cufs.webhook_body(p_tenant,p_event);
 IF NOT FOUND THEN RETURN; END IF;
 RETURN QUERY INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_id,event_type,resource_id,payload)
  SELECT e.tenant_id,e.mode,e.id,p_event,b.event_type,b.resource_id,b.payload
  FROM cufs.webhook_endpoints e WHERE e.tenant_id=p_tenant AND e.mode='sandbox' AND e.enabled AND b.event_type=ANY(e.events)
  ON CONFLICT ON CONSTRAINT webhook_once DO NOTHING RETURNING id;
END $$;
-- For a shop: its events of a time, or of one record, once more to one of its endpoints, the oldest first. What was sent goes out again word for
-- word; what the endpoint never got, because it was off or not there yet, is sent now. What is still being tried is left alone.
CREATE FUNCTION cufs.replay_webhooks(p_tenant uuid,p_endpoint uuid,p_from timestamptz,p_to timestamptz,p_record uuid) RETURNS SETOF uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE e cufs.webhook_endpoints%ROWTYPE; o record; b record; d cufs.webhook_deliveries%ROWTYPE; v_id uuid; made integer := 0; seen integer := 0;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO e FROM cufs.webhook_endpoints x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_endpoint FOR UPDATE; -- one replay at a time
 IF NOT FOUND THEN RAISE EXCEPTION 'no such endpoint' USING ERRCODE='CF024'; END IF;
 IF NOT e.enabled THEN RAISE EXCEPTION 'the endpoint is off' USING ERRCODE='CF023'; END IF;
 FOR o IN SELECT x.id FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND (p_record IS NULL OR x.aggregate_id=p_record) AND (p_from IS NULL OR x.created_at>=p_from) AND (p_to IS NULL OR x.created_at<p_to)
   AND (x.event_type LIKE 'dispute.%' OR x.event_type IN ('intent.sandbox_confirmed','intent.sandbox_failed','intent.rejected','intent.succeeded','intent.failed','settlement.paid','settlement.reconciled','checkout.paid','checkout.expired',
    'plan.rejected','plan.succeeded','plan.undone','plan.needs_attention','batch.rejected','batch.finished','batch.cancelled'))
  ORDER BY x.created_at,x.aggregate_id,x.sequence LIMIT 2001 LOOP
  seen:=seen+1; v_id:=NULL;
  SELECT * INTO d FROM cufs.webhook_deliveries x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.endpoint_id=p_endpoint AND x.event_id=o.id;
  IF FOUND THEN
   IF d.event_type=ANY(e.events) AND NOT EXISTS(SELECT 1 FROM cufs.webhook_deliveries x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.endpoint_id=p_endpoint AND x.resource_id=d.resource_id AND x.state IN ('pending','retrying') AND x.payload->>'id'=d.payload->>'id') THEN
    INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_type,resource_id,payload,retry_of) VALUES(d.tenant_id,d.mode,d.endpoint_id,d.event_type,d.resource_id,d.payload,d.id) RETURNING id INTO v_id;
   END IF;
  ELSE
   SELECT * INTO b FROM cufs.webhook_body(p_tenant,o.id);
   IF FOUND AND b.event_type=ANY(e.events) THEN
    INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_id,event_type,resource_id,payload) VALUES(p_tenant,'sandbox',p_endpoint,o.id,b.event_type,b.resource_id,b.payload)
     ON CONFLICT ON CONSTRAINT webhook_once DO NOTHING RETURNING id INTO v_id;
   END IF;
  END IF;
  IF v_id IS NOT NULL THEN made:=made+1; RETURN NEXT v_id; END IF;
  IF made>500 OR seen>2000 THEN RAISE EXCEPTION 'too many events' USING ERRCODE='CF029'; END IF;
 END LOOP;
END $$;

-- The events of one record in their order, and when each was handled. Empty: not yet, or never.
CREATE FUNCTION cufs.record_events(p_tenant uuid,p_record uuid) RETURNS TABLE(id uuid,event_type text,sequence bigint,happened_at timestamptz,handled_at timestamptz,webhooks bigint)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 RETURN QUERY SELECT o.id,o.event_type,o.sequence,o.created_at,r.observed_at,(SELECT count(*) FROM cufs.webhook_deliveries d WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.event_id=o.id)
  FROM cufs.outbox o LEFT JOIN cufs.event_receipts r ON (r.tenant_id,r.mode,r.event_id)=(o.tenant_id,o.mode,o.id) AND r.consumer='sandbox_observer_v1'
  WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.aggregate_id=p_record ORDER BY o.sequence;
END $$;
-- Events that nobody handled in time, in every shop, for the operator.
CREATE FUNCTION cufs.unhandled_events(p_age interval) RETURNS TABLE(shop_id uuid,record_id uuid,id uuid,event_type text,sequence bigint,happened_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid;
BEGIN
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT t,o.aggregate_id,o.id,o.event_type,o.sequence,o.created_at FROM cufs.outbox o WHERE o.tenant_id=t AND o.mode='sandbox' AND o.created_at<now()-p_age
   AND NOT EXISTS(SELECT 1 FROM cufs.event_receipts r WHERE r.tenant_id=t AND r.mode='sandbox' AND r.event_id=o.id) ORDER BY o.created_at,o.sequence LIMIT 100;
 END LOOP;
END $$;
-- Writes down who handles a record's events again and why, and gives the events to queue. Without p_staff it is the operator command.
CREATE FUNCTION cufs.replay_events(p_staff uuid,p_tenant uuid,p_record uuid,p_reason text) RETURNS TABLE(id uuid,event_type text,version integer)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF p_reason IS NULL THEN RAISE EXCEPTION 'say why' USING ERRCODE='CF025'; END IF;
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 IF NOT EXISTS(SELECT 1 FROM cufs.outbox o WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.aggregate_id=p_record) THEN RAISE EXCEPTION 'no such record' USING ERRCODE='CF024'; END IF;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(p_staff,'event.replayed',p_tenant,p_record,p_reason);
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox',CASE WHEN p_staff IS NULL THEN 'operator-command' ELSE cufs.actor_of('cosmicforge-staff',p_staff::text) END,'events.replayed',p_record);
 RETURN QUERY SELECT o.id,o.event_type,o.version FROM cufs.outbox o WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.aggregate_id=p_record ORDER BY o.sequence;
END $$;
CREATE FUNCTION cufs.staff_record_events(p_session text,p_shop uuid,p_record uuid) RETURNS TABLE(id uuid,event_type text,sequence bigint,happened_at timestamptz,handled_at timestamptz,webhooks bigint)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker','support','auditor'],false);
 RETURN QUERY SELECT * FROM cufs.record_events(p_shop,p_record);
END $$;
CREATE FUNCTION cufs.staff_replay(p_session text,p_shop uuid,p_record uuid,p_reason text) RETURNS TABLE(id uuid,event_type text,version integer)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker'],true);
BEGIN
 RETURN QUERY SELECT * FROM cufs.replay_events(me,p_shop,p_record,p_reason);
END $$;

-- A message of a provider that was set aside can be looked at again, for example after the request it speaks of was found. It is still never
-- believed: the same checks decide, and the provider is asked. What was wrong each time stays in the staff log.
ALTER TABLE cufs.provider_messages ADD COLUMN again smallint NOT NULL DEFAULT 0 CHECK(again BETWEEN 0 AND 20);
CREATE OR REPLACE FUNCTION cufs.guard_provider_message() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE reopened boolean := OLD.state='set_aside' AND NEW.state='received' AND NEW.again=OLD.again+1;
BEGIN
 IF (NEW.id,NEW.provider,NEW.event_id,NEW.kind,NEW.about,NEW.status,NEW.amount_minor,NEW.currency,NEW.happened_at,NEW.signed_at,NEW.digest,NEW.received_at) IS DISTINCT FROM
  (OLD.id,OLD.provider,OLD.event_id,OLD.kind,OLD.about,OLD.status,OLD.amount_minor,OLD.currency,OLD.happened_at,OLD.signed_at,OLD.digest,OLD.received_at) OR (NEW.again<>OLD.again AND NOT reopened) THEN RAISE EXCEPTION 'immutable provider message'; END IF;
 IF OLD.state<>'received' AND NOT reopened AND (NEW.state,NEW.why,NEW.shop_id,NEW.handled_at) IS DISTINCT FROM (OLD.state,OLD.why,OLD.shop_id,OLD.handled_at) THEN RAISE EXCEPTION 'this provider message was handled'; END IF;
 RETURN NEW;
END $$;
CREATE FUNCTION cufs.retry_message(p_staff uuid,p_id uuid,p_reason text) RETURNS TABLE(kind text,again integer)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE m cufs.provider_messages%ROWTYPE;
BEGIN
 IF p_reason IS NULL THEN RAISE EXCEPTION 'say why' USING ERRCODE='CF025'; END IF;
 SELECT * INTO m FROM cufs.provider_messages g WHERE g.id=p_id FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such message' USING ERRCODE='CF024'; END IF;
 IF m.state<>'set_aside' OR m.again>=20 THEN RAISE EXCEPTION 'nothing to look at again' USING ERRCODE='CF023'; END IF;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(p_staff,'message.retried',m.shop_id,m.id,left('Was '||m.why||': '||p_reason,500));
 UPDATE cufs.provider_messages g SET state='received',why=NULL,shop_id=NULL,handled_at=NULL,next_try_at=now(),tries=0,again=g.again+1 WHERE g.id=p_id;
 RETURN QUERY SELECT m.kind,m.again+1;
END $$;
CREATE FUNCTION cufs.staff_retry_message(p_session text,p_id uuid,p_reason text) RETURNS TABLE(kind text,again integer)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker'],true);
BEGIN
 RETURN QUERY SELECT * FROM cufs.retry_message(me,p_id,p_reason);
END $$;
REVOKE ALL ON FUNCTION cufs.number_event(),cufs.webhook_body(uuid,uuid),cufs.replay_webhooks(uuid,uuid,timestamptz,timestamptz,uuid),cufs.record_events(uuid,uuid),cufs.unhandled_events(interval),cufs.replay_events(uuid,uuid,uuid,text),
 cufs.staff_record_events(text,uuid,uuid),cufs.staff_replay(text,uuid,uuid,text),cufs.retry_message(uuid,uuid,text),cufs.staff_retry_message(text,uuid,text) FROM PUBLIC;
