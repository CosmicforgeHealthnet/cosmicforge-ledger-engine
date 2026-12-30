-- A refund or transfer can be cancelled or changed until it is sent, and closes by itself when its time is over.
-- It then has the state that it always had without money leaving: rejected when nobody had approved it, failed when somebody
-- had. A closing says what really happened. Still sandbox only. Expand step: the previous release reads those states already.
ALTER TABLE cufs.intents ADD COLUMN expires_at timestamptz,
 ADD CONSTRAINT intents_expires CHECK(expires_at IS NULL OR (kind<>'payment' AND expires_at>created_at AND expires_at<=created_at+interval '91 days'));
CREATE TRIGGER expires_at BEFORE UPDATE OF expires_at ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE INDEX intents_expiring ON cufs.intents(tenant_id,mode,expires_at) WHERE state IN ('approval_pending','approved');

CREATE TABLE cufs.request_closings (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), intent_id uuid NOT NULL, kind text NOT NULL CHECK(kind IN ('cancelled','expired','changed')),
 -- Nobody closes what expired. A changed request names the one that took its place.
 actor text, reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), replaced_by uuid, closed_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,intent_id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,replaced_by) REFERENCES cufs.intents(tenant_id,mode,id) DEFERRABLE INITIALLY DEFERRED,
 CONSTRAINT request_closings_replaced UNIQUE(tenant_id,mode,replaced_by),
 CONSTRAINT request_closings_kind CHECK((actor IS NULL)=(kind='expired') AND (replaced_by IS NOT NULL)=(kind='changed'))
);
ALTER TABLE cufs.request_closings ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.request_closings FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.request_closings USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)) WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON cufs.request_closings FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.validate_closing() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; n cufs.intents%ROWTYPE;
BEGIN
 SELECT * INTO i FROM cufs.intents x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.intent_id);
 IF i.kind='payment' OR i.state NOT IN ('rejected','failed') OR (i.state='rejected')=EXISTS(SELECT 1 FROM cufs.approvals a WHERE (a.tenant_id,a.mode,a.intent_id)=(NEW.tenant_id,NEW.mode,NEW.intent_id)) THEN RAISE EXCEPTION 'the request is not closed'; END IF;
 IF NEW.kind='expired' AND (i.expires_at>NEW.closed_at OR i.expires_at IS NULL) THEN RAISE EXCEPTION 'the request has not expired'; END IF;
 IF NEW.kind='changed' THEN
  SELECT * INTO n FROM cufs.intents x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.replaced_by);
  IF (n.kind,n.payment_id,n.from_shares,n.created_by,n.created_at) IS DISTINCT FROM (i.kind,i.payment_id,i.from_shares,NEW.actor,NEW.closed_at) THEN RAISE EXCEPTION 'the new request does not match the old one'; END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate_closing AFTER INSERT ON cufs.request_closings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_closing();
-- Nobody approves or sends what is over.
CREATE FUNCTION cufs.guard_expiry() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.request_closings c WHERE (c.tenant_id,c.mode,c.intent_id)=(NEW.tenant_id,NEW.mode,NEW.id)) THEN RAISE EXCEPTION 'the request has expired'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER expired BEFORE UPDATE ON cufs.intents FOR EACH ROW WHEN (NEW.expires_at<=now() AND NEW.state<>OLD.state AND NEW.state IN ('approved','processing')) EXECUTE FUNCTION cufs.guard_expiry();
-- Same as 027, and what was closed without a decision needs none.
CREATE OR REPLACE FUNCTION cufs.validate_intent() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; j cufs.journal%ROWTYPE; a cufs.approvals%ROWTYPE; booked bigint; due bigint; sent text;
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
 IF r.state IN ('approved','rejected','processing','succeeded','failed') THEN
  SELECT * INTO a FROM cufs.approvals WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id;
  -- What nobody decided on, but was cancelled, changed or too old, has that as its evidence.
  IF r.state='rejected' AND a.intent_id IS NULL AND EXISTS(SELECT 1 FROM cufs.request_closings c WHERE c.tenant_id=r.tenant_id AND c.mode=r.mode AND c.intent_id=r.id) THEN NULL;
  ELSIF a.intent_id IS NULL OR a.maker<>r.created_by OR a.decision<>(CASE r.state WHEN 'rejected' THEN 'rejected' ELSE 'approved' END) THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
 END IF;
 IF r.kind IN ('refund','transfer') THEN
  -- The money left exactly when the provider said so: never for less, never before, never twice.
  SELECT coalesce(sum(amount_minor),0) INTO booked FROM cufs.journal WHERE tenant_id=r.tenant_id AND mode=r.mode AND intent_id=r.id;
  IF booked<>(CASE r.state WHEN 'succeeded' THEN r.amount_minor ELSE 0 END) THEN RAISE EXCEPTION 'execution does not match the ledger'; END IF;
  SELECT x.state INTO sent FROM cufs.executions x WHERE x.tenant_id=r.tenant_id AND x.mode=r.mode AND x.intent_id=r.id;
  IF sent IS DISTINCT FROM (CASE WHEN r.state IN ('processing','succeeded','failed') THEN r.state END) THEN RAISE EXCEPTION 'missing execution evidence'; END IF;
 END IF;
 RETURN NULL;
END $$;
-- Same as 035, but what is closed may be written down before its time.
CREATE OR REPLACE FUNCTION cufs.guard_time() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM cufs.payout_batch_items s JOIN cufs.payout_batches b ON (b.tenant_id,b.mode,b.id)=(s.tenant_id,s.mode,s.batch_id) WHERE (s.tenant_id,s.mode,s.intent_id)=(NEW.tenant_id,NEW.mode,NEW.intent_id) AND b.send_at>now() AND b.state<>'cancelled')
  AND NOT EXISTS(SELECT 1 FROM cufs.request_closings c WHERE (c.tenant_id,c.mode,c.intent_id)=(NEW.tenant_id,NEW.mode,NEW.intent_id))
 THEN RAISE EXCEPTION 'it is too early to send this payout'; END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION cufs.closing_text(p_kind text) RETURNS text LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE p_kind WHEN 'cancelled' THEN 'Cancelled before it was sent' WHEN 'expired' THEN 'Expired before it was sent' ELSE 'Replaced by a changed request' END
$$;
-- Closes a request that was not sent yet; its money is free again. False: there is nothing to close. Steps of a plan end with
-- their plan. The worker takes the same row lock before it sends, so a request is either closed or sent, never both.
CREATE FUNCTION cufs.close_intent(p_tenant uuid,p_intent uuid,p_kind text,p_actor text,p_reason text,p_new uuid) RETURNS boolean LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE;
BEGIN
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.kind='payment' OR i.state NOT IN ('approval_pending','approved') OR (p_kind='expired' AND (i.expires_at IS NULL OR i.expires_at>now()))
  OR EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent) THEN RETURN false; END IF;
 INSERT INTO cufs.request_closings(tenant_id,mode,intent_id,kind,actor,reason,replaced_by) VALUES(p_tenant,'sandbox',p_intent,p_kind,p_actor,p_reason,p_new);
 IF i.state='approval_pending' THEN
  UPDATE cufs.intents q SET state='rejected',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 ELSE
  INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',p_intent,now());
  UPDATE cufs.intents q SET state='processing',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
  UPDATE cufs.executions x SET state='failed',provider='cufs',failure=cufs.closing_text(p_kind),finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
  UPDATE cufs.intents q SET state='failed',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 END IF;
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox',coalesce(p_actor,'system:expiry'),'intent.'||p_kind,p_intent);
 RETURN true;
END $$;
-- For the API, which has checked who asks: a person or a shop's server cancels or changes. Time alone makes a request expire.
CREATE FUNCTION cufs.close_request(p_tenant uuid,p_intent uuid,p_actor text,p_reason text,p_new uuid) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF p_tenant::text IS DISTINCT FROM current_setting('cufs.tenant_id',true) OR current_setting('cufs.mode',true) IS DISTINCT FROM 'sandbox' THEN RAISE EXCEPTION 'not this shop'; END IF;
 RETURN cufs.close_intent(p_tenant,p_intent,CASE WHEN p_new IS NULL THEN 'cancelled' ELSE 'changed' END,p_actor,p_reason,p_new);
END $$;
-- For the worker: closes what is over in every shop, and gives back the events.
CREATE FUNCTION cufs.expire_requests(p_limit integer) RETURNS TABLE(tenant uuid,intent uuid,event uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; v_id uuid; n integer:=p_limit;
BEGIN
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN n<=0;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  FOR v_id IN SELECT i.id FROM cufs.intents i WHERE i.tenant_id=t AND i.mode='sandbox' AND i.state IN ('approval_pending','approved') AND i.expires_at<=now() ORDER BY i.expires_at,i.id LIMIT n FOR UPDATE SKIP LOCKED LOOP
   CONTINUE WHEN NOT cufs.close_intent(t,v_id,'expired',NULL,'It was not approved and sent in time',NULL);
   INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(t,'sandbox','intent.failed',v_id,1) RETURNING id INTO event;
   tenant:=t; intent:=v_id; n:=n-1;
   RETURN NEXT;
  END LOOP;
  -- Checked while this shop is the current one.
  SET CONSTRAINTS ALL IMMEDIATE;
  SET CONSTRAINTS ALL DEFERRED;
 END LOOP;
END $$;
-- Same as 035, and what is over is closed instead of sent.
CREATE OR REPLACE FUNCTION cufs.recheck_execution(p_tenant uuid,p_intent uuid) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; a cufs.approvals%ROWTYPE; why text; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.state<>'approved' THEN RETURN NULL; END IF;
 IF cufs.close_intent(p_tenant,p_intent,'expired',NULL,'It was not sent in time',NULL) THEN
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.failed',p_intent,1) RETURNING id INTO v_event;
  SET CONSTRAINTS ALL IMMEDIATE;
  SET CONSTRAINTS ALL DEFERRED;
  RETURN v_event;
 END IF;
 -- Not its turn in its plan, or too early: begin_execution refuses it, and it is checked when its time comes.
 IF cufs.sent_later(p_tenant,p_intent)>now() OR EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent AND s.state='waiting') THEN RETURN NULL; END IF;
 SELECT * INTO a FROM cufs.approvals x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
 -- Whoever leaves a team keeps a membership that is not active. Nobody without any can approve, except the second test
 -- person of a sandbox scenario.
 why:=CASE WHEN NOT EXISTS(SELECT 1 FROM cufs.tenants t WHERE t.id=p_tenant AND t.active) THEN 'The shop is closed'
  WHEN EXISTS(SELECT 1 FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND cufs.actor_of(m.issuer,m.subject)=a.checker AND NOT (m.active AND (m.role='owner' OR (m.role='checker' AND a.checker<>a.maker))
   AND (m.issuer<>'cosmicforge-pay' OR EXISTS(SELECT 1 FROM cufs.accounts u WHERE u.id::text=m.subject AND u.active)))) THEN 'The person who approved it may not approve any more'
  WHEN EXISTS(SELECT 1 FROM cufs.recipients r WHERE r.tenant_id=p_tenant AND r.mode='sandbox' AND r.id=i.recipient_id AND r.state<>'active') THEN 'The recipient was disabled'
  WHEN cufs.request_over_limit(p_tenant,p_intent) IS NOT NULL THEN 'It is over a limit that was set after the approval' END;
 IF why IS NULL THEN RETURN NULL; END IF;
 INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',p_intent,now());
 UPDATE cufs.intents q SET state='processing',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 UPDATE cufs.executions x SET state='failed',provider='cufs',failure=why,finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
 UPDATE cufs.intents q SET state='failed',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:execution','intent.stopped',p_intent);
 INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.failed',p_intent,1) RETURNING id INTO v_event;
 -- Checked here for the same reason as in begin_execution.
 SET CONSTRAINTS ALL IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;
 RETURN v_event;
END $$;
-- Same as 035, but a held request that was closed needs nobody any more.
CREATE OR REPLACE FUNCTION cufs.due_alerts(p_tries integer,p_age interval,p_backup_age interval) RETURNS TABLE(kind text,how_many bigint,since timestamptz,examples text[])
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE t uuid; last_told timestamptz;
BEGIN
 LOCK TABLE cufs.alerts IN SHARE ROW EXCLUSIVE MODE; -- one look at a time
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  INSERT INTO cufs.alerts(kind,subject)
   -- The provider was asked again and again and gave no final answer.
   SELECT 'unanswered_payout',x.intent_id::text FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.attempts>=p_tries
   UNION SELECT 'unanswered_settlement',s.id::text FROM cufs.settlements s WHERE s.tenant_id=t AND s.mode='sandbox' AND s.state='processing' AND s.attempts>=p_tries
   UNION SELECT 'unanswered_return',s.plan_id||'/'||s.step FROM cufs.plan_steps s JOIN cufs.plans p ON (p.tenant_id,p.mode,p.id)=(s.tenant_id,s.mode,s.plan_id)
    WHERE s.tenant_id=t AND s.mode='sandbox' AND p.state='undoing' AND s.state='undoing' AND s.undo_attempts>=p_tries
   -- Nobody works on it, although lost jobs are picked up again within minutes.
   UNION SELECT 'not_moving',i.id::text FROM cufs.intents i WHERE i.tenant_id=t AND i.mode='sandbox' AND i.state='approved' AND i.updated_at<now()-p_age AND coalesce(cufs.sent_later(t,i.id)<now()-p_age,true)
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE (s.tenant_id,s.mode,s.intent_id)=(i.tenant_id,i.mode,i.id) AND s.state='waiting')
    AND NOT EXISTS(SELECT 1 FROM cufs.risk_checks c WHERE (c.tenant_id,c.mode,c.intent_id)=(i.tenant_id,i.mode,i.id) AND (c.state='in_review' OR (c.state<>'allowed' AND c.checked_at>now()-p_age-interval '1 hour')))
   UNION SELECT 'not_moving',x.intent_id::text FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.next_try_at<now()-p_age
   UNION SELECT 'not_moving',s.id::text FROM cufs.settlements s WHERE s.tenant_id=t AND s.mode='sandbox' AND s.state='processing' AND coalesce(s.next_try_at,s.started_at)<now()-p_age
   -- A plan whose step waits for an answer or a decision is told about by that step.
   UNION SELECT 'not_moving',p.id::text FROM cufs.plans p WHERE p.tenant_id=t AND p.mode='sandbox' AND p.state IN ('running','undoing') AND p.updated_at<now()-p_age
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s LEFT JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id)
     WHERE (s.tenant_id,s.mode,s.plan_id)=(p.tenant_id,p.mode,p.id) AND ((s.state='undoing' AND s.undo_next_at>now()-p_age) OR (s.state='running' AND i.state IN ('approved','processing'))))
   -- Part of the money could not be brought back. That state is final, so it is news for one day.
   UNION SELECT 'plan_needs_attention',p.id::text FROM cufs.plans p WHERE p.tenant_id=t AND p.mode='sandbox' AND p.state='needs_attention' AND p.updated_at>now()-interval '1 day'
   UNION SELECT 'held_payment',c.intent_id::text FROM cufs.risk_checks c WHERE c.tenant_id=t AND c.mode='sandbox' AND c.state='in_review'
    AND EXISTS(SELECT 1 FROM cufs.intents i WHERE (i.tenant_id,i.mode,i.id)=(c.tenant_id,c.mode,c.intent_id) AND i.state='approved')
  ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 END LOOP;
 INSERT INTO cufs.alerts(kind,subject)
  SELECT 'failed_job',j.kind||' '||j.id FROM public.river_job j WHERE j.state='discarded' AND j.finalized_at>now()-interval '1 day'
  -- Before the first backup, the clock starts when this layout was made.
  UNION SELECT 'backup_old','backup' WHERE coalesce((SELECT max(b.tested_at) FROM cufs.backups b),(SELECT m.applied_at FROM cufs.schema_migrations m WHERE m.version=34))<now()-p_backup_age
 ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 -- What was solved stays for a day, so something that comes and goes does not send a message every time.
 DELETE FROM cufs.alerts a WHERE a.seen_at<now()-interval '1 day';
 SELECT max(a.told_at) INTO last_told FROM cufs.alerts a;
 IF last_told>now()-interval '1 hour' OR (last_told>now()-interval '1 day' AND NOT EXISTS(SELECT 1 FROM cufs.alerts a WHERE a.seen_at=now() AND a.told_at IS NULL)) THEN RETURN; END IF;
 RETURN QUERY SELECT a.kind,count(*),min(a.since),(array_agg(a.subject ORDER BY a.since,a.subject))[1:3] FROM cufs.alerts a WHERE a.seen_at=now() GROUP BY a.kind ORDER BY a.kind;
END $$;
-- Same as 027, with messages of their own for what was closed. Whoever closed it is not told.
CREATE OR REPLACE FUNCTION cufs.notify_event(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; shop text; amount text; what text; v_topic text; v_title text; v_body text; v_intro text; v_tag text; v_tone text; problem text; c cufs.request_closings%ROWTYPE;
BEGIN
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
 SELECT t.name INTO shop FROM cufs.tenants t WHERE t.id=p_tenant AND t.active;
 IF i.id IS NULL OR shop IS NULL THEN RETURN; END IF;
 amount:='₦'||to_char(i.amount_minor/100.0,'FM999,999,999,990.00'); what:=' '||i.reference||' for '||amount||' at '||shop;
 IF o.event_type='intent.created' AND i.kind IN ('refund','transfer') THEN
  -- Already decided while this job waited: asking for approval would only confuse.
  IF i.state<>'approval_pending' THEN RETURN; END IF;
  v_topic:='approvals'; v_title:='A '||i.kind||' needs your approval'; v_body:=initcap(i.kind)||what||' is waiting for you to approve or reject it.';
  v_intro:='Someone at '||shop||' asked for this '||i.kind||'. Check it, then approve or reject it.'; v_tag:='Waiting for you'; v_tone:='waiting';
 ELSIF o.event_type IN ('intent.approved','intent.rejected') THEN
  v_topic:='decisions'; v_title:='Your '||i.kind||' was '||i.state; v_body:='Your '||i.kind||what||' was '||i.state||'.';
  v_intro:='Another person checked the '||i.kind||' you asked for and '||i.state||' it.'; v_tag:=initcap(i.state); v_tone:=CASE i.state WHEN 'approved' THEN 'good' ELSE 'bad' END;
 ELSIF o.event_type='intent.failed' AND EXISTS(SELECT 1 FROM cufs.request_closings x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=i.id) THEN
  SELECT * INTO c FROM cufs.request_closings x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=i.id;
  problem:=CASE c.kind WHEN 'expired' THEN 'expired' ELSE 'was '||c.kind END;
  v_topic:='decisions'; v_title:='Your '||i.kind||' '||problem; v_body:='Your '||i.kind||what||' '||problem||CASE c.kind WHEN 'expired' THEN ', because it was not approved and sent in time.' ELSE ': '||rtrim(c.reason,'.')||'.' END||' No money left the balance.';
  v_intro:=CASE c.kind WHEN 'expired' THEN 'Nobody approved it, or it was held, until its time was over. Ask again if it is still needed.' WHEN 'changed' THEN 'Another person changed the '||i.kind||' you asked for. The new one needs an approval of its own.' ELSE 'Another person cancelled the '||i.kind||' you asked for.' END;
  v_tag:=initcap(c.kind); v_tone:='bad';
 ELSIF o.event_type='intent.failed' THEN
  SELECT x.failure INTO problem FROM cufs.executions x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=i.id;
  v_topic:='decisions'; v_title:='A '||i.kind||' could not be sent'; v_body:=initcap(i.kind)||what||' was approved, but it could not be sent: '||problem||'. The money is available again.';
  v_intro:='The '||i.kind||' was approved, but it could not be sent: '||problem||'. No money left the balance.'; v_tag:='Failed'; v_tone:='bad';
 ELSIF o.event_type='intent.sandbox_confirmed' THEN
  v_topic:='payments'; v_title:='Payment confirmed'; v_body:='Payment'||what||' was confirmed. This is a test payment.';
  v_intro:='A payment at '||shop||' was confirmed. This is a test payment, so no real money moved.'; v_tag:='Confirmed'; v_tone:='good';
 ELSE RETURN;
 END IF;
 RETURN QUERY INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT a.id,p_tenant,p_event,v_topic,v_title,v_body,'/'||i.kind||'s?record='||i.id||'&shop='||p_tenant,
  jsonb_build_object('intro',v_intro,'tag',v_tag,'tone',v_tone,'amount',amount,'button',CASE v_topic WHEN 'approvals' THEN 'Review ' ELSE 'View ' END||i.kind,'facts',jsonb_build_array(jsonb_build_array('Type',initcap(i.kind)),
   jsonb_build_array('Reference',i.reference),jsonb_build_array('Shop',shop),
   jsonb_build_array('Created',to_char(i.created_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)'))),
  CASE WHEN cufs.wants_email(a.id,v_topic) THEN 'queued' ELSE 'off' END
 FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject AND a.active
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND CASE v_topic
  WHEN 'approvals' THEN m.role IN ('owner','checker') AND cufs.actor_of(m.issuer,m.subject)<>i.created_by
  WHEN 'decisions' THEN CASE WHEN c.kind IS NOT NULL THEN cufs.actor_of(m.issuer,m.subject)=i.created_by AND c.actor IS DISTINCT FROM i.created_by WHEN o.event_type='intent.failed' THEN m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=i.created_by ELSE cufs.actor_of(m.issuer,m.subject)=i.created_by AND NOT EXISTS(SELECT 1 FROM cufs.approvals v
   WHERE v.tenant_id=p_tenant AND v.mode='sandbox' AND v.intent_id=i.id AND v.checker=i.created_by) END
  ELSE m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=i.created_by END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
-- Same as 035, and says when a request was closed.
CREATE OR REPLACE FUNCTION cufs.queue_webhooks(p_tenant uuid,p_event uuid) RETURNS SETOF uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE ev record; created timestamptz; closed jsonb;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO ev FROM cufs.webhook_event(p_tenant,p_event);
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.plan_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.batch_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT o.created_at INTO created FROM cufs.outbox o WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event;
 closed:=coalesce((SELECT jsonb_strip_nulls(jsonb_build_object('closed',c.kind,'closed_reason',c.reason,'replaced_by',c.replaced_by,'failure_reason',cufs.closing_text(c.kind))) FROM cufs.request_closings c
  WHERE c.tenant_id=p_tenant AND c.mode='sandbox' AND c.intent_id=ev.resource_id),'{}');
 RETURN QUERY INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_id,event_type,resource_id,payload)
  SELECT e.tenant_id,e.mode,e.id,p_event,ev.event_type,ev.resource_id,
   jsonb_build_object('id','evt_'||replace(p_event::text,'-',''),'type',ev.event_type,'created_at',created,'livemode',false,'data',ev.data||closed)
  FROM cufs.webhook_endpoints e WHERE e.tenant_id=p_tenant AND e.mode='sandbox' AND e.enabled AND ev.event_type=ANY(e.events)
  ON CONFLICT ON CONSTRAINT webhook_once DO NOTHING RETURNING id;
END $$;
REVOKE ALL ON FUNCTION cufs.close_intent(uuid,uuid,text,text,text,uuid),cufs.close_request(uuid,uuid,text,text,uuid),cufs.expire_requests(integer) FROM PUBLIC;
