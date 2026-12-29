-- Limits on the money that leaves a shop: for one refund or transfer, for a day and for a month (both in Lagos). A limit counts
-- after somebody approved it. And just before money leaves, permission is checked once more.
-- Still sandbox only. Expand step: a shop that sets no limit notices nothing, and the previous release keeps working.
CREATE TABLE cufs.limit_requests (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 -- shop: everything together. A role: each person, or each secret key, on their own.
 applies_to text NOT NULL CHECK(applies_to IN ('shop','owner','maker','api_key')), kind text NOT NULL CHECK(kind IN ('refund','transfer')),
 -- Empty: no limit of this sort.
 per_payment_minor bigint CHECK(per_payment_minor BETWEEN 1 AND 1000000000000000), per_day_minor bigint CHECK(per_day_minor BETWEEN 1 AND 1000000000000000), per_month_minor bigint CHECK(per_month_minor BETWEEN 1 AND 1000000000000000),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200), state text NOT NULL DEFAULT 'approval_pending' CHECK(state IN ('approval_pending','approved','rejected')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT limit_requests_key UNIQUE(tenant_id,mode,maker,request_key),
 CONSTRAINT limit_requests_order CHECK(per_payment_minor<=per_day_minor AND per_day_minor<=per_month_minor AND per_payment_minor<=per_month_minor),
 CONSTRAINT limit_requests_decided CHECK(CASE state WHEN 'approval_pending' THEN num_nonnulls(checker,decision_reason,decided_at)=0 AND NOT by_owner ELSE num_nonnulls(checker,decision_reason,decided_at)=3 END),
 CONSTRAINT limit_requests_separate CHECK(checker<>maker OR by_owner)
);
CREATE UNIQUE INDEX limit_requests_open ON cufs.limit_requests(tenant_id,mode,applies_to,kind) WHERE state='approval_pending';
CREATE INDEX limit_requests_used ON cufs.limit_requests(tenant_id,mode,kind,applies_to,decided_at DESC,id DESC) WHERE state='approved';
CREATE INDEX limit_requests_list ON cufs.limit_requests(tenant_id,mode,created_at DESC,id DESC);
ALTER TABLE cufs.limit_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.limit_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.limit_requests USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)) WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.limit_requests FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.guard_limit_request() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'approval_pending' THEN RAISE EXCEPTION 'a new limit waits for approval'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])<>(to_jsonb(OLD)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])
 THEN RAISE EXCEPTION 'immutable limit request'; END IF;
 IF OLD.state<>'approval_pending' OR NEW.state='approval_pending' OR NEW.decided_at<>now() THEN RAISE EXCEPTION 'invalid limit decision'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.limit_requests FOR EACH ROW EXECUTE FUNCTION cufs.guard_limit_request();

-- The most that CosmicForge lets leave a shop, whatever the shop decides itself. Only the operator command writes here. The last
-- row counts: that of the shop if it has one, otherwise the one for every shop (without a tenant).
CREATE TABLE cufs.limit_maximums (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, tenant_id uuid REFERENCES cufs.tenants(id), mode text NOT NULL DEFAULT 'sandbox' CHECK(mode='sandbox'), kind text NOT NULL CHECK(kind IN ('refund','transfer')),
 per_payment_minor bigint CHECK(per_payment_minor BETWEEN 1 AND 1000000000000000), per_day_minor bigint CHECK(per_day_minor BETWEEN 1 AND 1000000000000000), per_month_minor bigint CHECK(per_month_minor BETWEEN 1 AND 1000000000000000),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200), created_at timestamptz NOT NULL DEFAULT now(),
 CONSTRAINT limit_maximums_order CHECK(per_payment_minor<=per_day_minor AND per_day_minor<=per_month_minor AND per_payment_minor<=per_month_minor)
);
CREATE INDEX limit_maximums_used ON cufs.limit_maximums(kind,tenant_id,id DESC);
ALTER TABLE cufs.limit_maximums ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.limit_maximums FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.limit_maximums USING (tenant_id IS NULL OR (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))) WITH CHECK (tenant_id IS NULL OR (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)));
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON cufs.limit_maximums FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- With what role somebody asked. Empty for requests from before this release: only the limits of the shop count for them.
ALTER TABLE cufs.intents ADD COLUMN maker_role text CHECK(length(maker_role) BETWEEN 1 AND 40);
ALTER TABLE cufs.plans ADD COLUMN maker_role text CHECK(length(maker_role) BETWEEN 1 AND 40);
CREATE TRIGGER maker_role BEFORE UPDATE OF maker_role ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE INDEX intents_leaving ON cufs.intents(tenant_id,mode,kind,created_at) WHERE kind IN ('refund','transfer');

-- Which limit an amount would pass: payment, day or month; null when it passes none. What was asked for counts from that
-- moment, until it is rejected or fails. With p_id, only what was asked for before that request counts.
CREATE FUNCTION cufs.over_limit(p_tenant uuid,p_mode text,p_actor text,p_role text,p_kind text,p_amount bigint,p_at timestamptz,p_id uuid) RETURNS text
 LANGUAGE plpgsql STABLE SET search_path=pg_catalog,cufs AS $$
DECLARE l record; local timestamp:=p_at AT TIME ZONE 'Africa/Lagos'; a_day timestamptz; a_month timestamptz; used record;
BEGIN
 a_day:=date_trunc('day',local) AT TIME ZONE 'Africa/Lagos'; a_month:=date_trunc('month',local) AT TIME ZONE 'Africa/Lagos';
 FOR l IN (SELECT 'shop' AS applies_to,x.per_payment_minor,x.per_day_minor,x.per_month_minor FROM cufs.limit_maximums x WHERE x.kind=p_kind AND (x.tenant_id=p_tenant OR x.tenant_id IS NULL) ORDER BY x.tenant_id NULLS LAST,x.id DESC LIMIT 1)
  UNION ALL (SELECT DISTINCT ON (q.applies_to) q.applies_to,q.per_payment_minor,q.per_day_minor,q.per_month_minor FROM cufs.limit_requests q WHERE q.tenant_id=p_tenant AND q.mode=p_mode AND q.kind=p_kind AND q.state='approved' AND q.applies_to IN ('shop',p_role)
  ORDER BY q.applies_to,q.decided_at DESC,q.id DESC) LOOP
  IF p_amount>l.per_payment_minor THEN RETURN 'payment'; END IF;
  CONTINUE WHEN num_nonnulls(l.per_day_minor,l.per_month_minor)=0;
  SELECT coalesce(sum(i.amount_minor) FILTER (WHERE i.created_at>=a_day),0) AS today,coalesce(sum(i.amount_minor),0) AS month INTO used FROM cufs.intents i
   WHERE i.tenant_id=p_tenant AND i.mode=p_mode AND i.kind=p_kind AND i.kind IN ('refund','transfer') AND i.created_at>=a_month AND i.state NOT IN ('rejected','failed')
    AND (l.applies_to='shop' OR i.created_by=p_actor) AND (p_id IS NULL OR (i.created_at,i.id)<(p_at,p_id));
  IF used.today+p_amount>l.per_day_minor THEN RETURN 'day'; END IF;
  IF used.month+p_amount>l.per_month_minor THEN RETURN 'month'; END IF;
 END LOOP;
 RETURN NULL;
END $$;
-- The same for a request that exists, with the limits of now.
CREATE FUNCTION cufs.request_over_limit(p_tenant uuid,p_intent uuid) RETURNS text LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT cufs.over_limit(i.tenant_id,i.mode,i.created_by,i.maker_role,i.kind,i.amount_minor,i.created_at,i.id) FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=p_intent
$$;
CREATE FUNCTION cufs.guard_limit() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF cufs.over_limit(NEW.tenant_id,NEW.mode,NEW.created_by,NEW.maker_role,NEW.kind,NEW.amount_minor,NEW.created_at,NULL) IS NOT NULL THEN RAISE EXCEPTION 'over a limit'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER over_limit BEFORE INSERT ON cufs.intents FOR EACH ROW WHEN (NEW.kind IN ('refund','transfer')) EXECUTE FUNCTION cufs.guard_limit();

-- For the worker, just before an approved request is sent for the first time: may this money still leave? If not, the request
-- fails with the reason, its money is free again, and the event is given back. Null: go on.
CREATE FUNCTION cufs.recheck_execution(p_tenant uuid,p_intent uuid) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; a cufs.approvals%ROWTYPE; why text; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.state<>'approved' THEN RETURN NULL; END IF;
 -- Not its turn in its plan: begin_execution refuses it, and it is checked when its turn comes.
 IF EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent AND s.state='waiting') THEN RETURN NULL; END IF;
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
REVOKE ALL ON FUNCTION cufs.recheck_execution(uuid,uuid) FROM PUBLIC;
