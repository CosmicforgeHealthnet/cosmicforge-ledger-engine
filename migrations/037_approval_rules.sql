-- Large amounts need two or more people. A shop sets from which amount, for refunds and for payouts, and how many.
-- Still sandbox only. Expand step: a shop without a rule notices nothing. The previous release cannot approve with too few people:
-- the database refuses it.
CREATE FUNCTION cufs.valid_levels(p jsonb) RETURNS boolean LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE WHEN jsonb_typeof(p)<>'array' OR jsonb_array_length(p)>3 THEN false ELSE coalesce((SELECT bool_and(coalesce((SELECT count(*) FROM jsonb_object_keys(x.v))=2 AND x.f BETWEEN 1 AND 1000000000000000 AND x.n BETWEEN 2 AND 5 AND coalesce(x.f>x.pf AND x.n>x.pn,x.o=1),false))
  FROM (SELECT l.v,l.o,(l.v->>'from_minor')::bigint AS f,(l.v->>'approvers')::integer AS n,lag((l.v->>'from_minor')::bigint) OVER w AS pf,lag((l.v->>'approvers')::integer) OVER w AS pn FROM jsonb_array_elements(p) WITH ORDINALITY l(v,o) WINDOW w AS (ORDER BY l.o)) x),true) END
$$;
CREATE TABLE cufs.approval_rules (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK(kind IN ('refund','transfer')),
 -- [{"from_minor":100000000,"approvers":2}], growing. Empty: one person is enough for every amount.
 levels jsonb NOT NULL CHECK(cufs.valid_levels(levels)),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200), state text NOT NULL DEFAULT 'approval_pending' CHECK(state IN ('approval_pending','approved','rejected')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT approval_rules_key UNIQUE(tenant_id,mode,maker,request_key),
 CONSTRAINT approval_rules_decided CHECK(CASE state WHEN 'approval_pending' THEN num_nonnulls(checker,decision_reason,decided_at)=0 AND NOT by_owner ELSE num_nonnulls(checker,decision_reason,decided_at)=3 END),
 CONSTRAINT approval_rules_separate CHECK(checker<>maker OR by_owner)
);
CREATE UNIQUE INDEX approval_rules_open ON cufs.approval_rules(tenant_id,mode,kind) WHERE state='approval_pending';
CREATE INDEX approval_rules_used ON cufs.approval_rules(tenant_id,mode,kind,decided_at DESC,id DESC) WHERE state='approved';
CREATE INDEX approval_rules_list ON cufs.approval_rules(tenant_id,mode,created_at DESC,id DESC);
-- Everybody who approved before the last one. The last one is written where a single approver always was.
CREATE TABLE cufs.approval_votes (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), what text NOT NULL CHECK(what IN ('request','plan','batch','rule')), subject_id uuid NOT NULL,
 checker text NOT NULL, by_owner boolean NOT NULL, reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,what,subject_id,checker)
);
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['approval_rules','approval_votes'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 END LOOP;
END $$;
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.approval_rules FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON cufs.approval_votes FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- How many people had to approve when it was decided.
ALTER TABLE cufs.approvals ADD COLUMN approvers smallint NOT NULL DEFAULT 1 CHECK(approvers BETWEEN 1 AND 5);

-- Whoever leaves a team keeps a membership that is not active. Nobody without any can approve, except the test people of a
-- sandbox scenario.
CREATE FUNCTION cufs.may_approve(p_tenant uuid,p_checker text) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT NOT EXISTS(SELECT 1 FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND cufs.actor_of(m.issuer,m.subject)=p_checker AND NOT (m.active AND m.role IN ('owner','checker')
  AND (m.issuer<>'cosmicforge-pay' OR EXISTS(SELECT 1 FROM cufs.accounts u WHERE u.id::text=m.subject AND u.active))))
$$;
-- How many people of a shop could approve now.
CREATE FUNCTION cufs.possible_approvers(p_tenant uuid) RETURNS integer LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT count(*)::integer FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND m.active AND m.role IN ('owner','checker')
  AND (m.issuer<>'cosmicforge-pay' OR EXISTS(SELECT 1 FROM cufs.accounts u WHERE u.id::text=m.subject AND u.active))
$$;
-- How many people an amount needs. Without an amount: the most that the rule asks for anything.
CREATE FUNCTION cufs.approvers_needed(p_tenant uuid,p_kind text,p_amount numeric) RETURNS integer LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce((SELECT max((l->>'approvers')::integer) FROM (SELECT q.levels FROM cufs.approval_rules q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.kind=p_kind AND q.state='approved' ORDER BY q.decided_at DESC,q.id DESC LIMIT 1) r,jsonb_array_elements(r.levels) l
  WHERE p_amount IS NULL OR p_amount>=(l->>'from_minor')::bigint),1)
$$;
-- The same for something that waits. A plan and a batch count with all their money together. A new rule needs as many people as the
-- one that it replaces, so that nobody takes it away alone.
CREATE FUNCTION cufs.approvers_for(p_tenant uuid,p_what text,p_id uuid) RETURNS integer LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 RETURN CASE p_what
  WHEN 'request' THEN (SELECT cufs.approvers_needed(p_tenant,i.kind,i.amount_minor) FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=p_id)
  WHEN 'batch' THEN (SELECT cufs.approvers_needed(p_tenant,'transfer',b.amount_minor) FROM cufs.payout_batches b WHERE b.tenant_id=p_tenant AND b.mode='sandbox' AND b.id=p_id)
  WHEN 'plan' THEN (SELECT greatest(cufs.approvers_needed(p_tenant,'transfer',coalesce(sum(s.amount_minor) FILTER (WHERE s.kind='payout'),0)),cufs.approvers_needed(p_tenant,'refund',coalesce(sum(s.amount_minor) FILTER (WHERE s.kind='refund'),0)))
   FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.plan_id=p_id)
  WHEN 'rule' THEN (SELECT cufs.approvers_needed(p_tenant,q.kind,NULL) FROM cufs.approval_rules q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_id) END;
END $$;
-- What a request was approved with: on its own, or with its plan or batch.
CREATE TYPE cufs.approval_subject AS (what text,id uuid);
CREATE FUNCTION cufs.approved_with(p_tenant uuid,p_intent uuid) RETURNS cufs.approval_subject LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce((SELECT ROW('plan',s.plan_id)::cufs.approval_subject FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent),
  (SELECT ROW('batch',s.batch_id)::cufs.approval_subject FROM cufs.payout_batch_items s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent),ROW('request',p_intent)::cufs.approval_subject)
$$;
-- How many others approved it and still may.
CREATE FUNCTION cufs.votes_for(p_tenant uuid,p_subject cufs.approval_subject,p_except text) RETURNS integer LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT count(*)::integer FROM cufs.approval_votes v WHERE v.tenant_id=p_tenant AND v.mode='sandbox' AND v.what=p_subject.what AND v.subject_id=p_subject.id AND v.checker IS DISTINCT FROM p_except AND cufs.may_approve(p_tenant,v.checker)
$$;
-- For the lists: nothing when one person is enough.
CREATE FUNCTION cufs.approvals_of(p_tenant uuid,p_what text,p_id uuid) RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE n integer:=cufs.approvers_for(p_tenant,p_what,p_id);
BEGIN
 RETURN CASE WHEN n>1 THEN jsonb_build_object('needed',n,'given',cufs.votes_for(p_tenant,ROW(p_what,p_id)::cufs.approval_subject,NULL)) END;
END $$;

CREATE FUNCTION cufs.guard_vote() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_maker text;
BEGIN
 -- The lock keeps a decision and a vote from passing each other.
 CASE NEW.what
  WHEN 'request' THEN SELECT i.created_by INTO v_maker FROM cufs.intents i WHERE (i.tenant_id,i.mode,i.id)=(NEW.tenant_id,NEW.mode,NEW.subject_id) AND i.state='approval_pending' FOR UPDATE;
  WHEN 'plan' THEN SELECT p.maker INTO v_maker FROM cufs.plans p WHERE (p.tenant_id,p.mode,p.id)=(NEW.tenant_id,NEW.mode,NEW.subject_id) AND p.state='approval_pending' FOR UPDATE;
  WHEN 'batch' THEN SELECT b.maker INTO v_maker FROM cufs.payout_batches b WHERE (b.tenant_id,b.mode,b.id)=(NEW.tenant_id,NEW.mode,NEW.subject_id) AND b.state='approval_pending' FOR UPDATE;
  ELSE SELECT q.maker INTO v_maker FROM cufs.approval_rules q WHERE (q.tenant_id,q.mode,q.id)=(NEW.tenant_id,NEW.mode,NEW.subject_id) AND q.state='approval_pending' FOR UPDATE;
 END CASE;
 IF v_maker IS NULL OR (v_maker=NEW.checker AND NOT NEW.by_owner) OR NEW.created_at<>now() THEN RAISE EXCEPTION 'invalid approval'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT ON cufs.approval_votes FOR EACH ROW EXECUTE FUNCTION cufs.guard_vote();
CREATE FUNCTION cufs.guard_approval_rule() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'approval_pending' THEN RAISE EXCEPTION 'a new rule waits for approval'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])<>(to_jsonb(OLD)-ARRAY['state','checker','by_owner','decision_reason','decided_at']) THEN RAISE EXCEPTION 'immutable approval rule'; END IF;
 IF OLD.state<>'approval_pending' OR NEW.state='approval_pending' OR NEW.decided_at<>now() THEN RAISE EXCEPTION 'invalid rule decision'; END IF;
 IF NEW.state='approved' AND cufs.approvers_for(NEW.tenant_id,'rule',NEW.id)>1+cufs.votes_for(NEW.tenant_id,ROW('rule',NEW.id)::cufs.approval_subject,NEW.checker) THEN RAISE EXCEPTION 'more people must approve'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.approval_rules FOR EACH ROW EXECUTE FUNCTION cufs.guard_approval_rule();
-- At the end of the transaction, when it is known to which plan or batch a request belongs.
CREATE FUNCTION cufs.validate_approvers() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE s cufs.approval_subject;
BEGIN
 s:=cufs.approved_with(NEW.tenant_id,NEW.intent_id);
 IF NEW.approvers<>cufs.approvers_for(NEW.tenant_id,s.what,s.id) OR NEW.approvers>1+cufs.votes_for(NEW.tenant_id,s,NEW.checker) THEN RAISE EXCEPTION 'more people must approve'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate_approvers AFTER INSERT ON cufs.approvals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.decision='approved') EXECUTE FUNCTION cufs.validate_approvers();
-- Same as 036, and everybody who approved must still be allowed to when it is sent.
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
  WHEN a.approvers>1+cufs.votes_for(p_tenant,cufs.approved_with(p_tenant,p_intent),a.checker) THEN 'A person who approved it may not approve any more'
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
REVOKE ALL ON FUNCTION cufs.may_approve(uuid,text),cufs.possible_approvers(uuid),cufs.approvers_for(uuid,text,uuid),cufs.approved_with(uuid,uuid),cufs.votes_for(uuid,cufs.approval_subject,text),cufs.approvals_of(uuid,text,uuid),
 cufs.guard_vote(),cufs.guard_approval_rule(),cufs.validate_approvers() FROM PUBLIC;
