-- A plan: several steps that belong together, approved once. Splits first, then payouts, then at most one refund. When a
-- step fails, the steps before it are undone in reverse order: a split with a reversing entry, a payout by asking the
-- provider to bring the money back. A refund cannot be undone, which is why it is the last step.
-- Still sandbox only. Expand step: the previous release keeps working and writes none of this.
CREATE TABLE cufs.plans (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 reference text NOT NULL CHECK(reference ~ '^[A-Za-z0-9._:-]{1,100}$'), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200),
 state text NOT NULL DEFAULT 'approval_pending' CHECK(state IN ('approval_pending','rejected','running','undoing','succeeded','undone','needs_attention')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT plans_key UNIQUE(tenant_id,mode,maker,request_key), CONSTRAINT plans_reference UNIQUE(tenant_id,mode,reference),
 CONSTRAINT plans_decided CHECK(CASE state WHEN 'approval_pending' THEN num_nonnulls(checker,decision_reason,decided_at)=0 AND NOT by_owner ELSE num_nonnulls(checker,decision_reason,decided_at)=3 END),
 CONSTRAINT plans_separate CHECK(checker<>maker OR by_owner)
);
CREATE INDEX plans_list ON cufs.plans(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX plans_open ON cufs.plans(tenant_id,mode,updated_at) WHERE state IN ('running','undoing');
CREATE TABLE cufs.plan_steps (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), plan_id uuid NOT NULL, step smallint NOT NULL CHECK(step BETWEEN 1 AND 20),
 kind text NOT NULL CHECK(kind IN ('split','payout','refund')), amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000),
 payment_id uuid, recipient_id uuid, from_shares boolean NOT NULL DEFAULT false, shares jsonb,
 state text NOT NULL DEFAULT 'waiting' CHECK(state IN ('waiting','running','done','failed','skipped','undoing','undone','undo_failed')),
 -- What carried the step out: a ledger entry for a split, a request of its own for a payout or refund.
 posting_id uuid, intent_id uuid,
 -- How a payout was asked back, and the evidence of the answer. undo_failure also says why a split could not be undone.
 undo_attempts integer NOT NULL DEFAULT 0, undo_next_at timestamptz, undo_provider text CHECK(length(undo_provider) BETWEEN 1 AND 50),
 undo_reference text CHECK(length(undo_reference) BETWEEN 1 AND 200), undo_failure text CHECK(length(undo_failure) BETWEEN 1 AND 200),
 PRIMARY KEY(tenant_id,mode,plan_id,step), FOREIGN KEY(tenant_id,mode,plan_id) REFERENCES cufs.plans(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,recipient_id) REFERENCES cufs.recipients(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,posting_id) REFERENCES cufs.postings(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id),
 CONSTRAINT plan_steps_intent_once UNIQUE(tenant_id,mode,intent_id), CONSTRAINT plan_steps_posting_once UNIQUE(tenant_id,mode,posting_id),
 CONSTRAINT plan_steps_shape CHECK(CASE kind WHEN 'split' THEN payment_id IS NOT NULL AND recipient_id IS NULL AND shares IS NOT NULL AND NOT from_shares AND intent_id IS NULL
  WHEN 'payout' THEN payment_id IS NULL AND recipient_id IS NOT NULL AND shares IS NULL AND posting_id IS NULL
  ELSE payment_id IS NOT NULL AND recipient_id IS NULL AND shares IS NULL AND NOT from_shares AND posting_id IS NULL END),
 CONSTRAINT plan_steps_undo CHECK((state='undo_failed')=(undo_failure IS NOT NULL))
);

DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['plans','plan_steps'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;

CREATE FUNCTION cufs.guard_plan() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'approval_pending' THEN RAISE EXCEPTION 'a new plan waits for approval'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['state','updated_at','checker','by_owner','decision_reason','decided_at'])<>(to_jsonb(OLD)-ARRAY['state','updated_at','checker','by_owner','decision_reason','decided_at'])
  OR (OLD.state<>'approval_pending' AND (NEW.checker,NEW.by_owner,NEW.decision_reason,NEW.decided_at) IS DISTINCT FROM (OLD.checker,OLD.by_owner,OLD.decision_reason,OLD.decided_at))
 THEN RAISE EXCEPTION 'immutable plan'; END IF;
 IF NOT ((OLD.state='approval_pending' AND NEW.state IN ('running','rejected') AND NEW.decided_at=now()) OR (OLD.state='running' AND NEW.state IN ('running','succeeded','undoing'))
  OR (OLD.state='undoing' AND NEW.state IN ('undoing','undone','needs_attention')))
 THEN RAISE EXCEPTION 'invalid plan transition'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.plans FOR EACH ROW EXECUTE FUNCTION cufs.guard_plan();
CREATE FUNCTION cufs.guard_plan_step() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE changing text[]:=ARRAY['state','posting_id','intent_id','undo_attempts','undo_next_at','undo_provider','undo_reference','undo_failure'];
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'waiting' OR num_nonnulls(NEW.posting_id,NEW.intent_id)>0 OR NOT EXISTS(SELECT 1 FROM cufs.plans p WHERE (p.tenant_id,p.mode,p.id)=(NEW.tenant_id,NEW.mode,NEW.plan_id) AND p.created_at=now())
  THEN RAISE EXCEPTION 'a plan takes no more steps'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-changing)<>(to_jsonb(OLD)-changing) OR (OLD.posting_id IS NOT NULL AND NEW.posting_id IS DISTINCT FROM OLD.posting_id) OR (OLD.intent_id IS NOT NULL AND NEW.intent_id IS DISTINCT FROM OLD.intent_id)
 THEN RAISE EXCEPTION 'immutable plan step'; END IF;
 IF NEW.state<>OLD.state AND NOT ((OLD.state='waiting' AND (NEW.state IN ('running','skipped') OR (NEW.state='done' AND NEW.kind='split'))) OR (OLD.state='running' AND NEW.state IN ('done','failed'))
  OR (OLD.state='done' AND (NEW.state='undoing' OR (NEW.kind='split' AND NEW.state IN ('undone','undo_failed')))) OR (OLD.state='undoing' AND NEW.state IN ('undone','undo_failed')))
 THEN RAISE EXCEPTION 'invalid plan step transition'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.plan_steps FOR EACH ROW EXECUTE FUNCTION cufs.guard_plan_step();

-- At the end of the transaction: the plan and its steps say what really happened in the ledger and at the provider.
CREATE FUNCTION cufs.validate_plan(p_tenant uuid,p_mode text,p_plan uuid) RETURNS void LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.plans%ROWTYPE; n record;
BEGIN
 SELECT * INTO p FROM cufs.plans x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p_plan;
 SELECT count(*) AS all_steps,max(s.step) AS last,count(*) FILTER (WHERE s.kind='refund') AS refunds,
  count(*) FILTER (WHERE s.state='waiting') AS waiting,count(*) FILTER (WHERE s.state='running') AS running,count(*) FILTER (WHERE s.state='done') AS done,
  count(*) FILTER (WHERE s.state='undoing') AS undoing,count(*) FILTER (WHERE s.state='undo_failed') AS stuck,count(*) FILTER (WHERE s.state='failed') AS failed,
  count(*) FILTER (WHERE num_nonnulls(s.posting_id,s.intent_id)=0) AS bare INTO n FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode=p_mode AND s.plan_id=p_plan;
 IF n.all_steps=0 OR n.last<>n.all_steps OR n.refunds>1 OR EXISTS(SELECT 1 FROM cufs.plan_steps a JOIN cufs.plan_steps b ON (b.tenant_id,b.mode,b.plan_id,b.step)=(a.tenant_id,a.mode,a.plan_id,a.step+1)
  WHERE a.tenant_id=p_tenant AND a.mode=p_mode AND a.plan_id=p_plan AND ((b.kind='split' AND a.kind<>'split') OR a.kind='refund')) THEN RAISE EXCEPTION 'splits, then payouts, then one refund'; END IF;
 IF p.state IN ('approval_pending','rejected') THEN
  IF n.waiting<>n.all_steps OR n.bare<>n.all_steps THEN RAISE EXCEPTION 'a plan needs approval before its steps'; END IF;
  RETURN;
 END IF;
 IF n.bare>0 OR NOT (CASE p.state WHEN 'running' THEN n.running=1 AND n.failed+n.undoing+n.stuck=0 WHEN 'succeeded' THEN n.done=n.all_steps
  WHEN 'undoing' THEN n.running+n.waiting=0 AND n.failed=1 AND n.undoing=1 WHEN 'undone' THEN n.running+n.waiting+n.done+n.undoing+n.stuck=0 AND n.failed=1
  ELSE n.running+n.waiting+n.done+n.undoing=0 AND n.failed=1 AND n.stuck>0 END) THEN RAISE EXCEPTION 'plan does not match its steps'; END IF;
 IF EXISTS(SELECT 1 FROM cufs.plan_steps s LEFT JOIN cufs.postings g ON (g.tenant_id,g.mode,g.id)=(s.tenant_id,s.mode,s.posting_id) LEFT JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id)
  WHERE s.tenant_id=p_tenant AND s.mode=p_mode AND s.plan_id=p_plan AND (CASE s.kind
   WHEN 'split' THEN g.kind='split' AND g.created_by=p.maker AND g.payment_id=s.payment_id AND s.state IN ('done','undone','undo_failed')
    AND s.amount_minor=(SELECT sum(l.amount_minor) FROM cufs.posting_lines l WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=g.id AND l.side='credit')
   ELSE i.kind=(CASE s.kind WHEN 'payout' THEN 'transfer' ELSE 'refund' END) AND i.created_by=p.maker AND i.amount_minor=s.amount_minor AND i.from_shares=s.from_shares
    AND i.payment_id IS NOT DISTINCT FROM s.payment_id AND i.recipient_id IS NOT DISTINCT FROM s.recipient_id
    AND CASE s.state WHEN 'waiting' THEN i.state='approved' WHEN 'running' THEN i.state IN ('approved','processing','succeeded','failed') WHEN 'failed' THEN i.state='failed' WHEN 'skipped' THEN i.state='failed' ELSE i.state='succeeded' END END) IS NOT TRUE)
 THEN RAISE EXCEPTION 'plan step does not match what happened'; END IF;
 IF EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode=p_mode AND s.plan_id=p_plan AND s.state='undone' AND ((s.kind='payout' AND num_nonnulls(s.undo_provider,s.undo_reference)<2)
  OR NOT EXISTS(SELECT 1 FROM cufs.postings v WHERE v.tenant_id=p_tenant AND v.mode=p_mode AND v.reverses=coalesce(s.posting_id,(SELECT j.id FROM cufs.journal j WHERE j.tenant_id=p_tenant AND j.mode=p_mode AND j.intent_id=s.intent_id AND j.entry='transfer')))))
 THEN RAISE EXCEPTION 'plan step was not undone'; END IF;
END $$;
CREATE FUNCTION cufs.check_plan() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$ BEGIN PERFORM cufs.validate_plan(NEW.tenant_id,NEW.mode,NEW.id); RETURN NULL; END $$;
CREATE FUNCTION cufs.check_plan_step() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$ BEGIN PERFORM cufs.validate_plan(NEW.tenant_id,NEW.mode,NEW.plan_id); RETURN NULL; END $$;
CREATE CONSTRAINT TRIGGER validate_plan AFTER INSERT OR UPDATE OF state ON cufs.plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.check_plan();
CREATE CONSTRAINT TRIGGER validate_plan_step AFTER INSERT OR UPDATE OF state,posting_id,intent_id ON cufs.plan_steps DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.check_plan_step();

-- Nothing of a plan is sent before its turn, whatever a job asks for.
CREATE FUNCTION cufs.guard_turn() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=NEW.tenant_id AND s.mode=NEW.mode AND s.intent_id=NEW.intent_id AND s.state='waiting') THEN RAISE EXCEPTION 'it is not the turn of this step'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER turn BEFORE INSERT ON cufs.executions FOR EACH ROW EXECUTE FUNCTION cufs.guard_turn();

-- Reverses one entry of a plan. The approval of the plan is also the approval for this: the request names the same people.
-- Gives null when it is reversed, or the reason why it cannot be. Only for the functions below.
CREATE FUNCTION cufs.undo_entry(p cufs.plans,p_entry uuid) RETURNS text LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE v_request uuid; v_posting uuid; total bigint;
BEGIN
 IF EXISTS(SELECT 1 FROM cufs.postings x WHERE x.tenant_id=p.tenant_id AND x.mode=p.mode AND x.reverses=p_entry) THEN RETURN NULL; END IF;
 IF EXISTS(SELECT 1 FROM cufs.ledger_requests q WHERE q.tenant_id=p.tenant_id AND q.mode=p.mode AND q.reverses=p_entry AND q.state<>'rejected') THEN RETURN 'Somebody already asked to reverse this entry'; END IF;
 IF EXISTS(SELECT 1 FROM cufs.ledger_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE l.tenant_id=p.tenant_id AND l.mode=p.mode AND l.entry_id=p_entry AND l.side='credit'
  AND a.code IN ('SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE') AND l.amount_minor>cufs.credit_of(p.tenant_id,p.mode,a.id)-(SELECT coalesce(sum(i.amount_minor),0) FROM cufs.intents i
   WHERE i.tenant_id=p.tenant_id AND i.mode=p.mode AND i.from_shares AND i.recipient_id=a.recipient_id AND i.state IN ('approval_pending','approved','processing')))
 THEN RETURN 'The money of this share is not there any more'; END IF;
 SELECT sum(l.amount_minor) INTO total FROM cufs.ledger_lines l WHERE l.tenant_id=p.tenant_id AND l.mode=p.mode AND l.entry_id=p_entry AND l.side='debit';
 INSERT INTO cufs.ledger_requests(tenant_id,mode,kind,reverses,amount_minor,reason,maker,request_key,request_hash)
  VALUES(p.tenant_id,p.mode,'reversal',p_entry,total,'Plan '||p.reference||' was undone',p.maker,'plan-undo-'||p_entry,encode(sha256(convert_to(p.id::text||p_entry::text,'UTF8')),'hex')) RETURNING id INTO v_request;
 UPDATE cufs.ledger_requests q SET state='approved',checker=p.checker,by_owner=p.by_owner,decision_reason=p.decision_reason,decided_at=now() WHERE q.tenant_id=p.tenant_id AND q.mode=p.mode AND q.id=v_request;
 INSERT INTO cufs.postings(tenant_id,mode,kind,payment_id,request_id,reverses,created_by)
  VALUES(p.tenant_id,p.mode,'reversal',(SELECT x.payment_id FROM cufs.postings x WHERE x.tenant_id=p.tenant_id AND x.mode=p.mode AND x.id=p_entry),v_request,p_entry,p.maker) RETURNING id INTO v_posting;
 INSERT INTO cufs.posting_lines(tenant_id,mode,posting_id,line,account_id,side,amount_minor)
  SELECT l.tenant_id,l.mode,v_posting,l.line,l.account_id,CASE l.side WHEN 'debit' THEN 'credit' ELSE 'debit' END,l.amount_minor FROM cufs.ledger_lines l WHERE l.tenant_id=p.tenant_id AND l.mode=p.mode AND l.entry_id=p_entry;
 RETURN NULL;
END $$;

-- Takes a plan as far as it can go without the provider, and says what comes next: 'execute' the request of a step, 'undo'
-- a step, or an event to tell when the plan is over. p_id is the plan, or the request of one of its steps. Calling it again changes nothing.
CREATE FUNCTION cufs.advance_plan(p_tenant uuid,p_id uuid) RETURNS TABLE(job text,plan_id uuid,step smallint,intent_id uuid,event uuid,event_type text)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE p cufs.plans%ROWTYPE; s cufs.plan_steps%ROWTYPE; w cufs.plan_steps%ROWTYPE; v_state text; v_next smallint; why text; ending text; v_event uuid; moved boolean:=false; todo text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 IF NOT EXISTS(SELECT 1 FROM cufs.plans x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id) THEN
  SELECT x.plan_id INTO p_id FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_id;
  IF NOT FOUND THEN RETURN; END IF;
 END IF;
 -- The same lock as everything else that takes money from a shop's balance (payoutLock in the store).
 PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,15));
 SELECT * INTO p FROM cufs.plans x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id FOR UPDATE;
 IF p.state NOT IN ('running','undoing') THEN RETURN; END IF;
 LOOP
  IF p.state='running' THEN
   SELECT * INTO s FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.state='running';
   SELECT i.state INTO v_state FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=s.intent_id;
   IF v_state='approved' THEN todo:='execute'; END IF;
   EXIT WHEN v_state NOT IN ('succeeded','failed');
   moved:=true;
   IF v_state='succeeded' THEN
    UPDATE cufs.plan_steps x SET state='done' WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.step=s.step;
    SELECT min(x.step) INTO v_next FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.state='waiting';
    IF v_next IS NULL THEN ending:='succeeded'; EXIT; END IF;
    UPDATE cufs.plan_steps x SET state='running' WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.step=v_next;
    CONTINUE;
   END IF;
   UPDATE cufs.plan_steps x SET state='failed' WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.step=s.step;
   -- What was not sent yet never will be, and its money is free again.
   FOR w IN SELECT * FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.state='waiting' ORDER BY x.step LOOP
    UPDATE cufs.plan_steps x SET state='skipped' WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.step=w.step;
    INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',w.intent_id,now());
    UPDATE cufs.intents i SET state='processing',updated_at=now() WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=w.intent_id;
    UPDATE cufs.executions x SET state='failed',provider='cufs',failure='Not sent: an earlier step of its plan failed',finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=w.intent_id;
    UPDATE cufs.intents i SET state='failed',updated_at=now() WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=w.intent_id;
    INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:plan','intent.failed',w.intent_id);
   END LOOP;
   UPDATE cufs.plans x SET state='undoing',updated_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p.id RETURNING * INTO p;
  END IF;
  SELECT * INTO s FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.state IN ('done','undoing') ORDER BY x.state='undoing' DESC,x.step DESC LIMIT 1;
  IF NOT FOUND THEN
   ending:=CASE WHEN EXISTS(SELECT 1 FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.state='undo_failed') THEN 'needs_attention' ELSE 'undone' END;
   EXIT;
  END IF;
  IF s.kind='split' THEN
   moved:=true; why:=cufs.undo_entry(p,s.posting_id);
   UPDATE cufs.plan_steps x SET state=CASE WHEN why IS NULL THEN 'undone' ELSE 'undo_failed' END,undo_failure=why WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.step=s.step;
   CONTINUE;
  END IF;
  IF s.state='done' THEN
   moved:=true;
   UPDATE cufs.plan_steps x SET state='undoing',undo_next_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.step=s.step;
  END IF;
  todo:='undo'; EXIT;
 END LOOP;
 IF ending IS NOT NULL THEN
  UPDATE cufs.plans x SET state=ending,updated_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p.id;
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:plan','plan.'||ending,p.id);
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','plan.'||ending,p.id,1) RETURNING id INTO v_event;
 ELSIF moved THEN
  UPDATE cufs.plans x SET updated_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p.id;
 END IF;
 -- Checked here and not at the end of the transaction, where only the worker's own rights are left.
 SET CONSTRAINTS ALL IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;
 IF ending IS NOT NULL THEN RETURN QUERY SELECT NULL::text,p.id,NULL::smallint,NULL::uuid,v_event,'plan.'||ending;
 ELSIF todo='execute' THEN RETURN QUERY SELECT todo,p.id,x.step,x.intent_id,NULL::uuid,NULL::text FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p.id AND x.state='running';
 ELSIF todo='undo' THEN RETURN QUERY SELECT todo,p.id,s.step,s.intent_id,NULL::uuid,NULL::text;
 END IF;
END $$;

-- Takes a payout that has to come back for one try, as begin_execution does. No row: there is nothing left to do.
CREATE FUNCTION cufs.begin_undo(p_tenant uuid,p_plan uuid,p_step integer,p_lease interval)
 RETURNS TABLE(intent_id uuid,amount_minor bigint,currency text,recipient_id uuid,paid_reference text,attempts integer,wait_seconds integer)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE s cufs.plan_steps%ROWTYPE; wait integer:=0;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO s FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p_plan AND x.step=p_step FOR UPDATE;
 IF NOT FOUND OR s.state<>'undoing' THEN RETURN; END IF;
 IF s.undo_next_at>now() THEN wait:=ceil(extract(epoch FROM s.undo_next_at-now()));
 ELSE UPDATE cufs.plan_steps x SET undo_attempts=x.undo_attempts+1,undo_next_at=now()+p_lease WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p_plan AND x.step=p_step RETURNING * INTO s; END IF;
 RETURN QUERY SELECT i.id,i.amount_minor,i.currency,i.recipient_id,e.provider_reference,s.undo_attempts,wait FROM cufs.intents i JOIN cufs.executions e ON (e.tenant_id,e.mode,e.intent_id)=(i.tenant_id,i.mode,i.id)
  WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.id=s.intent_id;
END $$;
CREATE FUNCTION cufs.delay_undo(p_tenant uuid,p_plan uuid,p_step integer,p_wait interval) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 UPDATE cufs.plan_steps x SET undo_next_at=now()+p_wait WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p_plan AND x.step=p_step AND x.state='undoing';
END $$;
-- Writes down whether the money of a payout came back, once, with its entry in the ledger. advance_plan goes on from here,
-- in the same transaction: alone, this leaves a plan that the checks refuse.
CREATE FUNCTION cufs.finish_undo(p_tenant uuid,p_plan uuid,p_step integer,p_state text,p_provider text,p_reference text,p_failure text) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.plans%ROWTYPE; s cufs.plan_steps%ROWTYPE; why text;
BEGIN
 IF p_state IS NULL OR p_state NOT IN ('succeeded','failed') THEN RAISE EXCEPTION 'not a final result'; END IF;
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,15));
 SELECT * INTO p FROM cufs.plans x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_plan FOR UPDATE;
 SELECT * INTO s FROM cufs.plan_steps x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p_plan AND x.step=p_step FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'nothing to finish'; END IF;
 IF s.state<>'undoing' THEN RETURN; END IF;
 IF p_state='failed' THEN why:=coalesce(nullif(p_failure,''),'The provider gave no reason');
 ELSE why:=cufs.undo_entry(p,(SELECT j.id FROM cufs.journal j WHERE j.tenant_id=p_tenant AND j.mode='sandbox' AND j.intent_id=s.intent_id AND j.entry='transfer')); END IF;
 UPDATE cufs.plan_steps x SET state=CASE WHEN why IS NULL THEN 'undone' ELSE 'undo_failed' END,undo_failure=why,undo_provider=p_provider,undo_reference=nullif(p_reference,'')
  WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.plan_id=p_plan AND x.step=p_step;
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:plan','plan.payout_'||CASE WHEN why IS NULL THEN 'returned' ELSE 'not_returned' END,s.intent_id);
END $$;
-- Plans that nobody moved for a while: their job may be lost.
CREATE FUNCTION cufs.stalled_plans(p_age interval,p_limit integer) RETURNS TABLE(tenant uuid,plan uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n integer; found_now integer;
BEGIN
 n:=p_limit;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN n<=0;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT p.tenant_id,p.id FROM cufs.plans p WHERE p.tenant_id=t AND p.mode='sandbox' AND p.state IN ('running','undoing') AND p.updated_at<now()-p_age LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;
-- Same as 027, but a step of a plan that waits for its turn is not stalled.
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
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE (s.tenant_id,s.mode,s.intent_id)=(i.tenant_id,i.mode,i.id) AND s.state='waiting')
   UNION ALL SELECT x.tenant_id,x.intent_id FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.next_try_at<now()-p_age LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;

-- A plan that did not work out is news for the owners and for the person who asked.
CREATE FUNCTION cufs.notify_plan(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean) LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT a.id,p_tenant,p_event,'decisions',x.title,x.body,'/finance/transfers?shop='||p_tenant,
  jsonb_build_object('intro',x.body,'tag',x.tag,'tone','bad','button','View transfers','facts',jsonb_build_array(jsonb_build_array('Plan',p.reference),jsonb_build_array('Shop',t.name))),
  CASE WHEN cufs.wants_email(a.id,'decisions') THEN 'queued' ELSE 'off' END
 FROM cufs.outbox o JOIN cufs.plans p ON (p.tenant_id,p.mode,p.id)=(o.tenant_id,o.mode,o.aggregate_id) JOIN cufs.tenants t ON t.id=p.tenant_id AND t.active
 CROSS JOIN LATERAL (SELECT CASE o.event_type WHEN 'plan.undone' THEN 'A plan was undone' ELSE 'A plan needs your attention' END,CASE o.event_type WHEN 'plan.undone' THEN 'Undone' ELSE 'Needs attention' END,
  'A step of plan '||p.reference||' at '||t.name||' failed. '||CASE o.event_type WHEN 'plan.undone' THEN 'The steps before it were undone.' ELSE 'Not every step before it could be undone, so a person must sort out the rest.' END) x(title,tag,body)
 JOIN cufs.memberships m ON m.tenant_id=p.tenant_id AND m.issuer='cosmicforge-pay' AND m.active AND (m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=p.maker) JOIN cufs.accounts a ON a.id::text=m.subject AND a.active
 WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event AND o.event_type IN ('plan.undone','plan.needs_attention')
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued'
$$;

-- Shops can now hear how a plan ended.
ALTER TABLE cufs.webhook_endpoints DROP CONSTRAINT webhook_endpoints_events, ADD CONSTRAINT webhook_endpoints_events CHECK(cardinality(events) BETWEEN 1 AND 20 AND events <@ ARRAY['payment.succeeded',
 'payment.failed','refund.succeeded','refund.failed','payout.succeeded','payout.failed','plan.succeeded','plan.failed','settlement.paid','settlement.reconciled','dispute.updated',
 'checkout.completed','checkout.expired']::text[]);
CREATE FUNCTION cufs.plan_webhook(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,data jsonb) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT CASE WHEN p.state='succeeded' THEN 'plan.succeeded' ELSE 'plan.failed' END,p.id,jsonb_build_object('object','plan','id',p.id,'reference',p.reference,'status',p.state,'reason',p.reason,'decision_reason',p.decision_reason,
   'steps',(SELECT jsonb_agg(jsonb_build_object('step',s.step,'type',s.kind,'status',s.state,'amount_minor',s.amount_minor,'payment_id',s.payment_id,'recipient_id',s.recipient_id,'intent_id',s.intent_id,
     'failure_reason',coalesce(s.undo_failure,(SELECT x.failure FROM cufs.executions x WHERE (x.tenant_id,x.mode,x.intent_id)=(s.tenant_id,s.mode,s.intent_id)))) ORDER BY s.step)
    FROM cufs.plan_steps s WHERE (s.tenant_id,s.mode,s.plan_id)=(p.tenant_id,p.mode,p.id)),'created_at',p.created_at,'updated_at',p.updated_at)
 FROM cufs.outbox o JOIN cufs.plans p ON (p.tenant_id,p.mode,p.id)=(o.tenant_id,o.mode,o.aggregate_id)
 WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event AND o.event_type IN ('plan.rejected','plan.succeeded','plan.undone','plan.needs_attention')
$$;
-- Same as 019, and plans have their own function.
CREATE OR REPLACE FUNCTION cufs.queue_webhooks(p_tenant uuid,p_event uuid) RETURNS SETOF uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE ev record; created timestamptz;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO ev FROM cufs.webhook_event(p_tenant,p_event);
 IF NOT FOUND THEN SELECT * INTO ev FROM cufs.plan_webhook(p_tenant,p_event); END IF;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT o.created_at INTO created FROM cufs.outbox o WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event;
 RETURN QUERY INSERT INTO cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_id,event_type,resource_id,payload)
  SELECT e.tenant_id,e.mode,e.id,p_event,ev.event_type,ev.resource_id,
   jsonb_build_object('id','evt_'||replace(p_event::text,'-',''),'type',ev.event_type,'created_at',created,'livemode',false,'data',ev.data)
  FROM cufs.webhook_endpoints e WHERE e.tenant_id=p_tenant AND e.mode='sandbox' AND e.enabled AND ev.event_type=ANY(e.events)
  ON CONFLICT ON CONSTRAINT webhook_once DO NOTHING RETURNING id;
END $$;
REVOKE ALL ON FUNCTION cufs.undo_entry(cufs.plans,uuid),cufs.advance_plan(uuid,uuid),cufs.begin_undo(uuid,uuid,integer,interval),cufs.delay_undo(uuid,uuid,integer,interval),
 cufs.finish_undo(uuid,uuid,integer,text,text,text,text),cufs.stalled_plans(interval,integer),cufs.notify_plan(uuid,uuid),cufs.plan_webhook(uuid,uuid) FROM PUBLIC;
