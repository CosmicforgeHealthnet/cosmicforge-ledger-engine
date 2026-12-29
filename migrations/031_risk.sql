-- One risk check of every payment, refund, transfer and settlement before it runs: allow, wait, let a person of CosmicForge look,
-- or stop. Only the operator command writes the rules and decides cases.
-- Still sandbox only. Expand step: without rules everything is allowed as before, and the previous release keeps working.
CREATE TABLE cufs.risk_rules (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, tenant_id uuid REFERENCES cufs.tenants(id), mode text NOT NULL DEFAULT 'sandbox' CHECK(mode='sandbox'),
 kind text NOT NULL CHECK(kind IN ('payment','refund','transfer','settlement')),
 -- Empty: no rule of this sort. Above stop_over nothing runs; above review_over, or after review_count requests in 24 hours, a person looks.
 stop_over_minor bigint CHECK(stop_over_minor BETWEEN 1 AND 1000000000000000), review_over_minor bigint CHECK(review_over_minor BETWEEN 1 AND 1000000000000000), review_count integer CHECK(review_count BETWEEN 1 AND 1000000),
 -- How long a new recipient, or a changed settlement account, waits for its first money.
 wait_hours integer CHECK(wait_hours BETWEEN 1 AND 720),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200), created_at timestamptz NOT NULL DEFAULT now(),
 CONSTRAINT risk_rules_order CHECK(review_over_minor<=stop_over_minor),
 CONSTRAINT risk_rules_fit CHECK(CASE kind WHEN 'payment' THEN num_nonnulls(review_over_minor,review_count,wait_hours)=0 WHEN 'refund' THEN wait_hours IS NULL
  WHEN 'settlement' THEN num_nonnulls(stop_over_minor,review_over_minor,review_count)=0 ELSE true END)
);
CREATE INDEX risk_rules_used ON cufs.risk_rules(kind,tenant_id,id DESC);
ALTER TABLE cufs.risk_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.risk_rules FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.risk_rules USING (tenant_id IS NULL OR (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))) WITH CHECK (tenant_id IS NULL OR (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)));
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON cufs.risk_rules FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- The last rule counts: that of the shop if it has one, otherwise the one for every shop.
CREATE FUNCTION cufs.risk_rule(p_tenant uuid,p_kind text) RETURNS SETOF cufs.risk_rules LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT * FROM cufs.risk_rules r WHERE r.kind=p_kind AND (r.tenant_id=p_tenant OR r.tenant_id IS NULL) ORDER BY r.tenant_id NULLS LAST,r.id DESC LIMIT 1
$$;

-- What the check said about an approved refund or transfer. One that a person looks at is a case.
CREATE TABLE cufs.risk_checks (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), intent_id uuid NOT NULL,
 state text NOT NULL CHECK(state IN ('allowed','waiting','in_review','stopped')), why text CHECK(length(why) BETWEEN 1 AND 200), wait_until timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), checked_at timestamptz NOT NULL DEFAULT now(),
 decided_by text CHECK(length(decided_by) BETWEEN 1 AND 100), decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,intent_id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id),
 CONSTRAINT risk_checks_why CHECK(state='allowed' OR why IS NOT NULL), CONSTRAINT risk_checks_wait CHECK((state='waiting')=(wait_until IS NOT NULL)),
 CONSTRAINT risk_checks_decided CHECK(num_nonnulls(decided_by,decision_reason,decided_at)=0 OR (num_nonnulls(decided_by,decision_reason,decided_at)=3 AND state IN ('allowed','stopped')))
);
CREATE INDEX risk_checks_cases ON cufs.risk_checks(tenant_id,mode,created_at) WHERE state='in_review';
ALTER TABLE cufs.risk_checks ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.risk_checks FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.risk_checks USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)) WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.risk_checks FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.guard_risk_check() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.decided_by IS NOT NULL THEN RAISE EXCEPTION 'a person decides only what was checked'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.intent_id,NEW.created_at) IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.intent_id,OLD.created_at) OR OLD.state IN ('allowed','stopped') THEN RAISE EXCEPTION 'immutable risk check'; END IF;
 -- What waits for a person ends only with a person's decision, and keeps the reason why it was held.
 IF OLD.state='in_review' AND (NEW.why<>OLD.why OR (NEW.state<>'in_review' AND NEW.decided_by IS NULL)) THEN RAISE EXCEPTION 'a person must decide this'; END IF;
 IF OLD.state='waiting' AND NEW.decided_by IS NOT NULL THEN RAISE EXCEPTION 'nothing to decide'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.risk_checks FOR EACH ROW EXECUTE FUNCTION cufs.guard_risk_check();

-- Payments are checked when they are made, so a customer never starts to pay one that is stopped.
CREATE FUNCTION cufs.payment_stopped(p_tenant uuid,p_amount bigint) RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce((SELECT p_amount>r.stop_over_minor FROM cufs.risk_rule(p_tenant,'payment') r),false)
$$;
CREATE FUNCTION cufs.guard_payment_risk() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF cufs.payment_stopped(NEW.tenant_id,NEW.amount_minor) THEN RAISE EXCEPTION 'stopped by a risk check'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER risk BEFORE INSERT ON cufs.intents FOR EACH ROW WHEN (NEW.kind='payment') EXECUTE FUNCTION cufs.guard_payment_risk();

-- Until when settlements wait because the shop changed its default account. Null: they do not wait. A first account is no change.
CREATE FUNCTION cufs.settlement_waits(p_tenant uuid) RETURNS timestamptz LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT x.until FROM (SELECT max(q.decided_at)+make_interval(hours=>(SELECT r.wait_hours FROM cufs.risk_rule(p_tenant,'settlement') r)) AS until
  FROM cufs.bank_requests q JOIN cufs.bank_accounts b ON (b.tenant_id,b.mode,b.id)=(q.tenant_id,q.mode,q.account_id) AND b.is_default
  WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.kind='default' AND q.state='approved') x WHERE x.until>now()
$$;

-- For the worker, after recheck_execution and before begin_execution. outcome is allow, wait, review or stop. Whatever is held is
-- looked at again after wait_seconds. A stopped request fails and its money is free again; event is then given back.
CREATE FUNCTION cufs.check_risk(p_tenant uuid,p_intent uuid) RETURNS TABLE(outcome text,wait_seconds integer,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; c cufs.risk_checks%ROWTYPE; r cufs.risk_rules%ROWTYPE; said text:='allowed'; v_why text; v_until timestamptz; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 -- Sent already, or not its turn in its plan: begin_execution knows what to do.
 IF NOT FOUND OR i.state<>'approved' OR EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent AND s.state='waiting') THEN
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
REVOKE ALL ON FUNCTION cufs.check_risk(uuid,uuid) FROM PUBLIC;

-- Same as 029, but what a risk check holds is not stalled while its job still looks at it.
CREATE FUNCTION cufs.held_by_risk(p_tenant uuid,p_intent uuid) RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.risk_checks c WHERE c.tenant_id=p_tenant AND c.mode='sandbox' AND c.intent_id=p_intent AND c.state<>'allowed' AND c.checked_at>now()-interval '1 hour')
$$;
CREATE OR REPLACE FUNCTION cufs.stalled_plans(p_age interval,p_limit integer) RETURNS TABLE(tenant uuid,plan uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n integer; found_now integer;
BEGIN
 n:=p_limit;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN n<=0;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT p.tenant_id,p.id FROM cufs.plans p WHERE p.tenant_id=t AND p.mode='sandbox' AND p.state IN ('running','undoing') AND p.updated_at<now()-p_age
   AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) AND i.state='approved'
    WHERE (s.tenant_id,s.mode,s.plan_id)=(p.tenant_id,p.mode,p.id) AND s.state='running' AND cufs.held_by_risk(t,i.id)) LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;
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
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE (s.tenant_id,s.mode,s.intent_id)=(i.tenant_id,i.mode,i.id) AND s.state='waiting') AND NOT cufs.held_by_risk(t,i.id)
   UNION ALL SELECT x.tenant_id,x.intent_id FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.next_try_at<now()-p_age LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;
