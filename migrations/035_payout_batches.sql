-- Payouts that are asked for and approved together, now or for a later moment. One that fails does not stop the others.
-- From the approval on, each is a request of its own, with its money held, and is carried out like every other one.
-- Still sandbox only. Expand step: the previous release keeps working, writes none of this, and cannot send anything too early.
CREATE TABLE cufs.payout_batches (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 reference text NOT NULL CHECK(reference ~ '^[A-Za-z0-9._:-]{1,100}$'), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200),
 state text NOT NULL DEFAULT 'approval_pending' CHECK(state IN ('approval_pending','rejected','approved','finished','cancelled')),
 payouts integer NOT NULL CHECK(payouts BETWEEN 1 AND 200), amount_minor bigint NOT NULL CHECK(amount_minor>0),
 -- Nothing is sent before this moment. Empty: as soon as it is approved.
 send_at timestamptz,
 maker text NOT NULL, maker_role text, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 cancelled_by text, cancel_reason text CHECK(length(cancel_reason) BETWEEN 1 AND 500), cancelled_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT payout_batches_key UNIQUE(tenant_id,mode,maker,request_key), CONSTRAINT payout_batches_reference UNIQUE(tenant_id,mode,reference),
 CONSTRAINT payout_batches_when CHECK(send_at>created_at AND send_at<=created_at+interval '91 days'),
 CONSTRAINT payout_batches_decided CHECK(num_nonnulls(checker,decision_reason,decided_at)=CASE state WHEN 'approval_pending' THEN 0 WHEN 'cancelled' THEN CASE WHEN checker IS NULL THEN 0 ELSE 3 END ELSE 3 END),
 CONSTRAINT payout_batches_cancelled CHECK(num_nonnulls(cancelled_by,cancel_reason,cancelled_at)=CASE state WHEN 'cancelled' THEN 3 ELSE 0 END),
 CONSTRAINT payout_batches_separate CHECK(checker<>maker OR by_owner)
);
CREATE INDEX payout_batches_list ON cufs.payout_batches(tenant_id,mode,created_at DESC,id DESC);
CREATE TABLE cufs.payout_batch_items (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), batch_id uuid NOT NULL, item smallint NOT NULL CHECK(item BETWEEN 1 AND 200),
 recipient_id uuid NOT NULL, amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000), from_shares boolean NOT NULL DEFAULT false,
 reference text CHECK(reference ~ '^[A-Za-z0-9._:-]{1,100}$'),
 -- The request that carries it out, from the approval on.
 intent_id uuid,
 PRIMARY KEY(tenant_id,mode,batch_id,item), FOREIGN KEY(tenant_id,mode,batch_id) REFERENCES cufs.payout_batches(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,recipient_id) REFERENCES cufs.recipients(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id),
 CONSTRAINT payout_batch_items_once UNIQUE(tenant_id,mode,intent_id)
);
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['payout_batches','payout_batch_items'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;
CREATE FUNCTION cufs.guard_payout_batch() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE may text[];
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'approval_pending' OR NEW.created_at<>now() THEN RAISE EXCEPTION 'a new batch waits for approval'; END IF;
  RETURN NEW;
 END IF;
 may:=CASE WHEN OLD.state='approval_pending' AND NEW.state IN ('approved','rejected') AND NEW.decided_at=now() THEN ARRAY['state','updated_at','checker','by_owner','decision_reason','decided_at']
  WHEN OLD.state IN ('approval_pending','approved') AND NEW.state='cancelled' AND NEW.cancelled_at=now() THEN ARRAY['state','updated_at','cancelled_by','cancel_reason','cancelled_at']
  WHEN OLD.state='approved' AND NEW.state='finished' THEN ARRAY['state','updated_at'] END;
 IF may IS NULL OR (to_jsonb(NEW)-may)<>(to_jsonb(OLD)-may) THEN RAISE EXCEPTION 'immutable batch, or invalid transition'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.payout_batches FOR EACH ROW EXECUTE FUNCTION cufs.guard_payout_batch();
CREATE FUNCTION cufs.guard_payout_batch_item() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE b cufs.payout_batches%ROWTYPE;
BEGIN
 SELECT * INTO b FROM cufs.payout_batches x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.batch_id);
 IF TG_OP='INSERT' THEN
  IF NEW.intent_id IS NOT NULL OR b.created_at IS DISTINCT FROM now() THEN RAISE EXCEPTION 'a batch takes no more payouts'; END IF;
 ELSIF (to_jsonb(NEW)-'intent_id')<>(to_jsonb(OLD)-'intent_id') OR OLD.intent_id IS NOT NULL OR b.state<>'approved' OR b.decided_at<>now() THEN RAISE EXCEPTION 'immutable payout of a batch';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.payout_batch_items FOR EACH ROW EXECUTE FUNCTION cufs.guard_payout_batch_item();
-- At the end of the transaction: a batch is what was approved, no payout more or less, and says what really happened.
CREATE FUNCTION cufs.validate_payout_batch() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE b cufs.payout_batches%ROWTYPE; n record;
BEGIN
 SELECT * INTO b FROM cufs.payout_batches x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.id);
 SELECT count(*) AS payouts,max(s.item) AS last,sum(s.amount_minor) AS amount,count(s.intent_id) AS made,count(*) FILTER (WHERE i.state='approved') AS unsent,count(*) FILTER (WHERE i.state NOT IN ('succeeded','failed')) AS open,
  count(*) FILTER (WHERE i.kind='transfer' AND i.created_by=b.maker AND (i.recipient_id,i.amount_minor,i.from_shares)=(s.recipient_id,s.amount_minor,s.from_shares) AND (s.reference IS NULL OR i.reference=s.reference)
   AND EXISTS(SELECT 1 FROM cufs.approvals a WHERE (a.tenant_id,a.mode,a.intent_id)=(i.tenant_id,i.mode,i.id) AND a.checker=b.checker AND a.decision='approved')) AS good INTO n
  FROM cufs.payout_batch_items s LEFT JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) WHERE (s.tenant_id,s.mode,s.batch_id)=(b.tenant_id,b.mode,b.id);
 IF (n.payouts,n.last::bigint,n.amount) IS DISTINCT FROM (b.payouts::bigint,b.payouts::bigint,b.amount_minor::numeric) THEN RAISE EXCEPTION 'the batch does not add up'; END IF;
 IF b.state IN ('approval_pending','rejected') OR (b.state='cancelled' AND b.checker IS NULL) THEN
  IF n.made>0 THEN RAISE EXCEPTION 'a batch needs approval before its payouts'; END IF;
 ELSIF n.good<>n.payouts OR (b.state='finished' AND n.open>0) OR (b.state='cancelled' AND n.unsent>0) THEN RAISE EXCEPTION 'batch does not match its payouts'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate_payout_batch AFTER INSERT OR UPDATE ON cufs.payout_batches DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_payout_batch();

-- The moment before which a request is not sent; null for one that is not in a batch, or in one without a time.
CREATE FUNCTION cufs.sent_later(p_tenant uuid,p_intent uuid) RETURNS timestamptz LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT b.send_at FROM cufs.payout_batch_items s JOIN cufs.payout_batches b ON (b.tenant_id,b.mode,b.id)=(s.tenant_id,s.mode,s.batch_id) WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent
$$;
-- Nothing is sent before its time, whatever a job asks for. Cancelling writes down that it was never sent.
CREATE FUNCTION cufs.guard_time() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM cufs.payout_batch_items s JOIN cufs.payout_batches b ON (b.tenant_id,b.mode,b.id)=(s.tenant_id,s.mode,s.batch_id) WHERE (s.tenant_id,s.mode,s.intent_id)=(NEW.tenant_id,NEW.mode,NEW.intent_id) AND b.send_at>now() AND b.state<>'cancelled')
 THEN RAISE EXCEPTION 'it is too early to send this payout'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER not_too_early BEFORE INSERT ON cufs.executions FOR EACH ROW EXECUTE FUNCTION cufs.guard_time();
-- Same as 027, but too early means to wait.
CREATE OR REPLACE FUNCTION cufs.begin_execution(p_tenant uuid,p_intent uuid,p_lease interval)
 RETURNS TABLE(kind text,amount_minor bigint,currency text,payment_id uuid,recipient_id uuid,attempts integer,wait_seconds integer,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; x cufs.executions%ROWTYPE; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.state NOT IN ('approved','processing') THEN RETURN; END IF;
 IF i.state='approved' AND cufs.sent_later(p_tenant,p_intent)>now() THEN
  RETURN QUERY SELECT i.kind,i.amount_minor,i.currency,i.payment_id,i.recipient_id,0,ceil(extract(epoch FROM cufs.sent_later(p_tenant,p_intent)-now()))::integer,NULL::uuid;
  RETURN;
 END IF;
 IF i.state='approved' THEN
  INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',p_intent,now()+p_lease) RETURNING * INTO x;
  UPDATE cufs.intents q SET state='processing',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:execution','intent.processing',p_intent);
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.processing',p_intent,1) RETURNING id INTO v_event;
 ELSE
  SELECT * INTO x FROM cufs.executions q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.intent_id=p_intent FOR UPDATE;
  IF x.next_try_at>now() THEN
   RETURN QUERY SELECT i.kind,i.amount_minor,i.currency,i.payment_id,i.recipient_id,x.attempts,ceil(extract(epoch FROM x.next_try_at-now()))::integer,NULL::uuid;
   RETURN;
  END IF;
  UPDATE cufs.executions q SET attempts=q.attempts+1,next_try_at=now()+p_lease WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.intent_id=p_intent RETURNING * INTO x;
 END IF;
 -- Checked here and not at the end of the transaction, where only the worker's own rights are left: it cannot read these tables.
 SET CONSTRAINTS cufs.validate_intent,cufs.validate_journal IMMEDIATE;
 SET CONSTRAINTS cufs.validate_intent,cufs.validate_journal DEFERRED;
 RETURN QUERY SELECT i.kind,i.amount_minor,i.currency,i.payment_id,i.recipient_id,x.attempts,0,v_event;
END $$;
-- Same as 030, but nothing is checked before its time.
CREATE OR REPLACE FUNCTION cufs.recheck_execution(p_tenant uuid,p_intent uuid) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; a cufs.approvals%ROWTYPE; why text; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.state<>'approved' THEN RETURN NULL; END IF;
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
-- Same as 031, but nothing is checked before its time.
CREATE OR REPLACE FUNCTION cufs.check_risk(p_tenant uuid,p_intent uuid) RETURNS TABLE(outcome text,wait_seconds integer,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; c cufs.risk_checks%ROWTYPE; r cufs.risk_rules%ROWTYPE; said text:='allowed'; v_why text; v_until timestamptz; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 -- Sent already, too early, or not its turn in its plan: begin_execution knows what to do.
 IF NOT FOUND OR i.state<>'approved' OR cufs.sent_later(p_tenant,p_intent)>now() OR EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent AND s.state='waiting') THEN
  RETURN QUERY SELECT 'allow',0,NULL::uuid; RETURN;
 END IF;
 SELECT * INTO c FROM cufs.risk_checks x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent FOR UPDATE;
 IF c.state IN ('allowed','stopped') THEN said:=c.state;
 ELSIF c.state='in_review' THEN
  UPDATE cufs.risk_checks x SET checked_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
  said:='in_review';
 ELSE
  SELECT * INTO r FROM cufs.risk_rule(p_tenant,i.kind);
  IF i.amount_minor>r.stop_over_minor THEN said:='stopped'; v_why:='The amount is above the one that is always stopped';
  ELSIF i.amount_minor>r.review_over_minor THEN said:='in_review'; v_why:='Large amount';
  ELSIF r.review_count IS NOT NULL AND r.review_count<(SELECT count(*) FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.kind=i.kind AND q.kind IN ('refund','transfer')
   AND q.created_at>i.created_at-interval '24 hours' AND (q.created_at,q.id)<=(i.created_at,i.id) AND q.state<>'rejected') THEN said:='in_review'; v_why:='Many requests in 24 hours';
  ELSE
   SELECT p.created_at+make_interval(hours=>r.wait_hours) INTO v_until FROM cufs.recipients p WHERE p.tenant_id=p_tenant AND p.mode='sandbox' AND p.id=i.recipient_id;
   IF v_until>now() THEN said:='waiting'; v_why:='The recipient is new'; ELSE v_until:=NULL; END IF;
  END IF;
  INSERT INTO cufs.risk_checks(tenant_id,mode,intent_id,state,why,wait_until) VALUES(p_tenant,'sandbox',p_intent,said,v_why,v_until)
   ON CONFLICT(tenant_id,mode,intent_id) DO UPDATE SET state=excluded.state,why=excluded.why,wait_until=excluded.wait_until,checked_at=now();
 END IF;
 IF said='stopped' THEN
  INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',p_intent,now());
  UPDATE cufs.intents q SET state='processing',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
  UPDATE cufs.executions x SET state='failed',provider='cufs',failure='Stopped by a risk check',finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
  UPDATE cufs.intents q SET state='failed',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:risk','intent.stopped',p_intent);
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.failed',p_intent,1) RETURNING id INTO v_event;
  -- Checked here for the same reason as in begin_execution.
  SET CONSTRAINTS ALL IMMEDIATE;
  SET CONSTRAINTS ALL DEFERRED;
 END IF;
 RETURN QUERY SELECT CASE said WHEN 'allowed' THEN 'allow' WHEN 'waiting' THEN 'wait' WHEN 'in_review' THEN 'review' ELSE 'stop' END,
  CASE said WHEN 'waiting' THEN greatest(1,least(900,ceil(extract(epoch FROM v_until-now()))))::integer WHEN 'in_review' THEN 300 ELSE 0 END,v_event;
END $$;
-- Same as 031, but a payout that waits for its time is not stalled.
CREATE OR REPLACE FUNCTION cufs.stalled_executions(p_age interval,p_limit integer) RETURNS TABLE(tenant uuid,intent uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n integer; found_now integer;
BEGIN
 n:=p_limit;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN n<=0;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT i.tenant_id,i.id FROM cufs.intents i WHERE i.tenant_id=t AND i.mode='sandbox' AND i.state='approved' AND i.updated_at<now()-p_age
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE (s.tenant_id,s.mode,s.intent_id)=(i.tenant_id,i.mode,i.id) AND s.state='waiting') AND NOT cufs.held_by_risk(t,i.id) AND coalesce(cufs.sent_later(t,i.id)<now()-p_age,true)
   UNION ALL SELECT x.tenant_id,x.intent_id FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.next_try_at<now()-p_age LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;
-- Same as 034, but a payout that waits for its time stands still on purpose.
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

-- For the worker: what an approved batch still has to send. The caller has set the shop.
CREATE FUNCTION cufs.batch_to_send(p_tenant uuid,p_batch uuid) RETURNS TABLE(intent uuid,send_at timestamptz) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT i.id,b.send_at FROM cufs.payout_batches b JOIN cufs.payout_batch_items s ON (s.tenant_id,s.mode,s.batch_id)=(b.tenant_id,b.mode,b.id)
  JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) WHERE b.tenant_id=p_tenant AND b.mode='sandbox' AND b.id=p_batch AND i.state='approved' ORDER BY s.item
$$;
-- For the worker, after the result of a request. No row: it is in no batch. When it was the last one of its batch, the batch
-- is finished and the event is given back.
CREATE FUNCTION cufs.finish_batch(p_tenant uuid,p_intent uuid) RETURNS TABLE(batch uuid,event uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_batch uuid; v_event uuid; v_state text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT s.batch_id INTO v_batch FROM cufs.payout_batch_items s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent;
 IF NOT FOUND THEN RETURN; END IF;
 -- The lock lets the last two results take turns, so that one of them sees that all are there.
 SELECT b.state INTO v_state FROM cufs.payout_batches b WHERE b.tenant_id=p_tenant AND b.mode='sandbox' AND b.id=v_batch FOR UPDATE;
 IF v_state='approved' AND NOT EXISTS(SELECT 1 FROM cufs.payout_batch_items s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.batch_id=v_batch AND i.state NOT IN ('succeeded','failed')) THEN
  UPDATE cufs.payout_batches b SET state='finished',updated_at=now() WHERE b.tenant_id=p_tenant AND b.mode='sandbox' AND b.id=v_batch;
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:execution','batch.finished',v_batch);
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','batch.finished',v_batch,1) RETURNING id INTO v_event;
  -- Checked here for the same reason as in begin_execution.
  SET CONSTRAINTS cufs.validate_payout_batch IMMEDIATE;
  SET CONSTRAINTS cufs.validate_payout_batch DEFERRED;
 END IF;
 RETURN QUERY SELECT v_batch,v_event;
END $$;
-- For the API: stops what was not sent yet and gives back those requests; their money is free again. What the provider was
-- already asked for goes on. The caller has checked who asks.
CREATE FUNCTION cufs.cancel_batch(p_tenant uuid,p_batch uuid,p_actor text,p_reason text) RETURNS SETOF uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE stopped uuid[];
BEGIN
 IF p_tenant::text IS DISTINCT FROM current_setting('cufs.tenant_id',true) OR current_setting('cufs.mode',true) IS DISTINCT FROM 'sandbox' THEN RAISE EXCEPTION 'not this shop'; END IF;
 -- The same lock as everything else that takes money from a shop's balance (payoutLock in the store).
 PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,15));
 UPDATE cufs.payout_batches b SET state='cancelled',updated_at=now(),cancelled_by=p_actor,cancel_reason=p_reason,cancelled_at=now() WHERE b.tenant_id=p_tenant AND b.mode='sandbox' AND b.id=p_batch;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such batch'; END IF;
 -- The worker takes the same row locks before it sends, so each payout is either stopped here or sent, never both.
 stopped:=ARRAY(SELECT i.id FROM cufs.payout_batch_items s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id)
  WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.batch_id=p_batch AND i.state='approved' ORDER BY i.id FOR UPDATE OF i);
 INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) SELECT p_tenant,'sandbox',x,now() FROM unnest(stopped) x;
 UPDATE cufs.intents i SET state='processing',updated_at=now() WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=ANY(stopped);
 UPDATE cufs.executions x SET state='failed',provider='cufs',failure='Cancelled before it was sent',finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=ANY(stopped);
 UPDATE cufs.intents i SET state='failed',updated_at=now() WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=ANY(stopped);
 RETURN QUERY SELECT unnest(stopped);
END $$;

-- One message for a whole batch, never one for each payout: it waits, it was decided or cancelled by somebody else, or some payouts failed.
CREATE FUNCTION cufs.notify_batch(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean) LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT a.id,p_tenant,p_event,x.topic,x.title,x.body,'/finance/transfers?shop='||p_tenant,
  jsonb_build_object('intro',x.body,'tag',x.tag,'tone',x.tone,'amount',n.amount,'button','View transfers','facts',jsonb_build_array(jsonb_build_array('Batch',b.reference),jsonb_build_array('Payouts',b.payouts::text),jsonb_build_array('Shop',t.name),
   jsonb_build_array('Sent',coalesce(to_char(b.send_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)','once approved')))),
  CASE WHEN cufs.wants_email(a.id,x.topic) THEN 'queued' ELSE 'off' END
 FROM cufs.outbox o JOIN cufs.payout_batches b ON (b.tenant_id,b.mode,b.id)=(o.tenant_id,o.mode,o.aggregate_id) JOIN cufs.tenants t ON t.id=b.tenant_id AND t.active
 CROSS JOIN LATERAL (SELECT '₦'||to_char(b.amount_minor/100.0,'FM999,999,999,999,990.00') AS amount,count(*) FILTER (WHERE i.state='failed') AS failed
  FROM cufs.payout_batch_items s LEFT JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) WHERE (s.tenant_id,s.mode,s.batch_id)=(b.tenant_id,b.mode,b.id)) n
 CROSS JOIN LATERAL (SELECT 'approvals' AS topic,'Payouts need your approval' AS title,'Batch '||b.reference||' at '||t.name||' has '||b.payouts||' payouts, together '||n.amount||'. It is waiting for you to approve or reject it.' AS body,'Waiting for you' AS tag,'waiting' AS tone
   WHERE o.event_type='batch.created' AND b.state='approval_pending'
  UNION ALL SELECT 'decisions','Your payouts were '||split_part(o.event_type,'.',2),'Batch '||b.reference||' at '||t.name||' was '||split_part(o.event_type,'.',2)||'.',initcap(split_part(o.event_type,'.',2)),CASE o.event_type WHEN 'batch.approved' THEN 'good' ELSE 'bad' END
   WHERE o.event_type IN ('batch.approved','batch.rejected','batch.cancelled')
  UNION ALL SELECT 'decisions','Some payouts could not be sent',n.failed||' of '||b.payouts||' payouts of batch '||b.reference||' at '||t.name||' could not be sent. Their money is available again.','Failed','bad'
   WHERE o.event_type='batch.finished' AND n.failed>0) x
 JOIN cufs.memberships m ON m.tenant_id=b.tenant_id AND m.issuer='cosmicforge-pay' AND m.active JOIN cufs.accounts a ON a.id::text=m.subject AND a.active
 WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event AND CASE
  WHEN x.topic='approvals' THEN m.role IN ('owner','checker') AND cufs.actor_of(m.issuer,m.subject)<>b.maker
  WHEN o.event_type='batch.finished' THEN m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=b.maker
  ELSE cufs.actor_of(m.issuer,m.subject)=b.maker AND b.maker<>coalesce(CASE o.event_type WHEN 'batch.cancelled' THEN b.cancelled_by ELSE b.checker END,'') END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued'
$$;

-- Shops can hear when a batch is over. Each payout still has its own event.
ALTER TABLE cufs.webhook_endpoints DROP CONSTRAINT webhook_endpoints_events, ADD CONSTRAINT webhook_endpoints_events CHECK(cardinality(events) BETWEEN 1 AND 20 AND events <@ ARRAY['payment.succeeded',
 'payment.failed','refund.succeeded','refund.failed','payout.succeeded','payout.failed','payout_batch.finished','plan.succeeded','plan.failed','settlement.paid','settlement.reconciled','dispute.updated',
 'checkout.completed','checkout.expired']::text[]);
CREATE FUNCTION cufs.batch_webhook(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,data jsonb) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT 'payout_batch.finished',b.id,jsonb_build_object('object','payout_batch','id',b.id,'reference',b.reference,'status',b.state,'reason',b.reason,'decision_reason',b.decision_reason,'cancel_reason',b.cancel_reason,
   'payouts',b.payouts,'amount_minor',b.amount_minor,'send_at',b.send_at,'succeeded',n.succeeded,'succeeded_minor',n.succeeded_minor,'failed',n.failed,'created_at',b.created_at,'updated_at',b.updated_at)
 FROM cufs.outbox o JOIN cufs.payout_batches b ON (b.tenant_id,b.mode,b.id)=(o.tenant_id,o.mode,o.aggregate_id)
 CROSS JOIN LATERAL (SELECT count(*) FILTER (WHERE i.state='succeeded') AS succeeded,coalesce(sum(i.amount_minor) FILTER (WHERE i.state='succeeded'),0) AS succeeded_minor,count(*) FILTER (WHERE i.state='failed') AS failed
  FROM cufs.payout_batch_items s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) WHERE (s.tenant_id,s.mode,s.batch_id)=(b.tenant_id,b.mode,b.id)) n
 WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event AND o.event_type IN ('batch.rejected','batch.finished','batch.cancelled')
$$;
-- Same as 029, and batches have their own function.
CREATE OR REPLACE FUNCTION cufs.queue_webhooks(p_tenant uuid,p_event uuid) RETURNS SETOF uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE ev record; created timestamptz;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO ev FROM cufs.webhook_event(p_tenant,p_event);
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.plan_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.batch_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT o.created_at INTO created FROM cufs.outbox o WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event;
 RETURN QUERY INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_id,event_type,resource_id,payload)
  SELECT e.tenant_id,e.mode,e.id,p_event,ev.event_type,ev.resource_id,
   jsonb_build_object('id','evt_'||replace(p_event::text,'-',''),'type',ev.event_type,'created_at',created,'livemode',false,'data',ev.data)
  FROM cufs.webhook_endpoints e WHERE e.tenant_id=p_tenant AND e.mode='sandbox' AND e.enabled AND ev.event_type=ANY(e.events)
  ON CONFLICT ON CONSTRAINT webhook_once DO NOTHING RETURNING id;
END $$;
REVOKE ALL ON FUNCTION cufs.batch_to_send(uuid,uuid),cufs.finish_batch(uuid,uuid),cufs.cancel_batch(uuid,uuid,text,text),cufs.notify_batch(uuid,uuid),cufs.batch_webhook(uuid,uuid) FROM PUBLIC;
