-- An approved refund or transfer is now carried out: approved -> processing -> succeeded or failed. The ledger changes,
-- and shops hear "succeeded", only when the provider has confirmed. While nobody knows the result, the money stays held.
-- Still sandbox only: the provider is a simulator.
ALTER TABLE cufs.intents DROP CONSTRAINT intents_state_check,
 ADD CONSTRAINT intents_state_check CHECK(state IN ('created','approval_pending','approved','rejected','processing','succeeded','failed','sandbox_confirmed','sandbox_failed'));

-- What was done to carry out one approved request, and the evidence of its result. Only the functions below write it.
CREATE TABLE cufs.executions (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), intent_id uuid NOT NULL,
 state text NOT NULL DEFAULT 'processing' CHECK(state IN ('processing','succeeded','failed')),
 attempts integer NOT NULL DEFAULT 1 CHECK(attempts>0),
 -- Nobody else tries before this moment, so two workers never ask the provider at the same time.
 next_try_at timestamptz NOT NULL,
 provider text CHECK(length(provider) BETWEEN 1 AND 50), provider_reference text CHECK(length(provider_reference) BETWEEN 1 AND 200),
 failure text CHECK(length(failure) BETWEEN 1 AND 200),
 started_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
 PRIMARY KEY(tenant_id,mode,intent_id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id),
 CONSTRAINT executions_finished CHECK((state='processing')=(finished_at IS NULL)),
 CONSTRAINT executions_evidence CHECK(state='processing' OR provider IS NOT NULL),
 CONSTRAINT executions_succeeded CHECK(state<>'succeeded' OR provider_reference IS NOT NULL),
 CONSTRAINT executions_failed CHECK((state='failed')=(failure IS NOT NULL))
);
CREATE INDEX executions_open ON cufs.executions(tenant_id,mode,next_try_at) WHERE state='processing';
CREATE INDEX intents_approved ON cufs.intents(tenant_id,mode,updated_at) WHERE state='approved';
ALTER TABLE cufs.executions ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.executions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.executions USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)) WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.executions FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.guard_execution() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'processing' THEN RAISE EXCEPTION 'a new execution is processing'; END IF;
  RETURN NEW;
 END IF;
 IF OLD.state<>'processing' THEN RAISE EXCEPTION 'this execution is finished'; END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.intent_id,NEW.started_at) IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.intent_id,OLD.started_at) OR NEW.attempts<OLD.attempts
 THEN RAISE EXCEPTION 'immutable execution fields'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.executions FOR EACH ROW EXECUTE FUNCTION cufs.guard_execution();

-- A refund and a transfer that were carried out have their own ledger entry; journal_once allows one for each.
ALTER TABLE cufs.journal DROP CONSTRAINT journal_entry_check,
 ADD CONSTRAINT journal_entry_check CHECK(entry IN ('payment','fee','settlement','dispute','refund','transfer'));

-- Same rules as 024, plus the steps after an approval.
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id,NEW.application_id,NEW.customer_id,NEW.reason,NEW.recipient_id,NEW.card_id)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id,OLD.application_id,OLD.customer_id,OLD.reason,OLD.recipient_id,OLD.card_id)
 OR (NEW.channel IS DISTINCT FROM OLD.channel AND NOT (OLD.channel IS NULL AND OLD.state='created' AND NEW.state='sandbox_confirmed'))
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state IN ('sandbox_confirmed','sandbox_failed')) OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')) OR
 (OLD.state='approved' AND NEW.state='processing') OR (OLD.state='processing' AND NEW.state IN ('succeeded','failed')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;
-- Same rules as 013, plus the ledger entry and the evidence of what was carried out.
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
  IF NOT FOUND OR a.maker<>r.created_by OR a.decision<>(CASE r.state WHEN 'rejected' THEN 'rejected' ELSE 'approved' END) THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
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
-- Same rules as 016, plus the entries of refunds and transfers.
CREATE OR REPLACE FUNCTION cufs.validate_journal() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; d text; c text; due bigint;
BEGIN
 SELECT code INTO d FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.debit_account;
 SELECT code INTO c FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.credit_account;
 IF NEW.entry IN ('settlement','dispute') THEN
  IF NEW.entry='settlement' THEN SELECT amount_minor INTO due FROM cufs.settlements WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.settlement_id;
  ELSE SELECT amount_minor INTO due FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.dispute_id AND state='lost'; END IF;
  IF (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_CLEARING',due) THEN RAISE EXCEPTION 'invalid journal'; END IF;
  RETURN NULL;
 END IF;
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.intent_id;
 IF NEW.entry IN ('refund','transfer') THEN
  IF r.kind IS DISTINCT FROM NEW.entry OR r.state IS DISTINCT FROM 'succeeded' OR (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_CLEARING',r.amount_minor)
  THEN RAISE EXCEPTION 'invalid journal'; END IF;
  RETURN NULL;
 END IF;
 IF r.state IS DISTINCT FROM 'sandbox_confirmed' OR (NEW.entry='payment' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_CLEARING','SIM_MERCHANT_PAYABLE',r.amount_minor))
  OR (NEW.entry='fee' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME',r.fee_minor))
 THEN RAISE EXCEPTION 'invalid journal'; END IF;
 RETURN NULL;
END $$;
-- Same rules as 016: money still counts as held while a request is processing, and as given back once it succeeded.
CREATE OR REPLACE FUNCTION cufs.validate_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE found record; held numeric; payable bigint;
BEGIN
 SELECT count(*) AS n,coalesce(sum(i.amount_minor),0) AS gross,coalesce(sum(i.fee_minor),0) AS fees,coalesce(bool_and(i.kind='payment' AND i.state='sandbox_confirmed'),false) AS good INTO found
  FROM cufs.settlement_payments p JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(p.tenant_id,p.mode,p.payment_id)
  WHERE p.tenant_id=NEW.tenant_id AND p.mode=NEW.mode AND p.settlement_id=NEW.id;
 IF NOT found.good OR (found.n,found.gross,found.fees) IS DISTINCT FROM (NEW.payments::bigint,NEW.gross_minor::numeric,NEW.fees_minor::numeric) THEN RAISE EXCEPTION 'settlement does not match its payments'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=NEW.tenant_id AND j.mode=NEW.mode AND j.settlement_id=NEW.id) THEN RAISE EXCEPTION 'settlement is not in the ledger'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_accounts b WHERE b.tenant_id=NEW.tenant_id AND b.mode=NEW.mode AND b.id=NEW.bank_account_id AND b.state='approved') THEN RAISE EXCEPTION 'settlement needs an approved bank account'; END IF;
 SELECT (SELECT coalesce(sum(amount_minor),0) FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND kind IN ('refund','transfer') AND state IN ('approval_pending','approved','processing'))
  +(SELECT coalesce(sum(amount_minor),0) FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND closed_at IS NULL) INTO held;
 SELECT coalesce(sum(CASE WHEN a.id=j.credit_account THEN j.amount_minor ELSE -j.amount_minor END),0) INTO payable
  FROM cufs.ledger_accounts a JOIN cufs.journal j ON j.tenant_id=a.tenant_id AND j.mode=a.mode AND a.id IN (j.credit_account,j.debit_account)
  WHERE a.tenant_id=NEW.tenant_id AND a.mode=NEW.mode AND a.code='SIM_MERCHANT_PAYABLE';
 IF payable<held THEN RAISE EXCEPTION 'settlement pays out money that is held'; END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION cufs.validate_dispute() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE d cufs.disputes%ROWTYPE; p cufs.intents%ROWTYPE; refunds numeric;
BEGIN
 SELECT * INTO d FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.id;
 IF TG_OP='INSERT' THEN
  SELECT * INTO p FROM cufs.intents WHERE tenant_id=d.tenant_id AND mode=d.mode AND id=d.payment_id;
  IF p.kind<>'payment' OR p.state<>'sandbox_confirmed' THEN RAISE EXCEPTION 'only a confirmed payment can be disputed'; END IF;
  SELECT coalesce(sum(amount_minor),0) INTO refunds FROM cufs.intents WHERE tenant_id=d.tenant_id AND mode=d.mode AND payment_id=d.payment_id AND state IN ('approval_pending','approved','processing','succeeded');
  IF refunds+d.amount_minor>p.amount_minor THEN RAISE EXCEPTION 'refunds and dispute exceed payment'; END IF;
 END IF;
 IF (d.state='lost')<>EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=d.tenant_id AND j.mode=d.mode AND j.dispute_id=d.id) THEN RAISE EXCEPTION 'dispute does not match the ledger'; END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION cufs.guard_refund() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.intents%ROWTYPE; reserved numeric; disputed numeric;
BEGIN
 IF NEW.payment_id IS NULL THEN RETURN NEW; END IF;
 -- The row lock serialises refunds and disputes of one payment; the sums below then see every committed one.
 SELECT * INTO p FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.payment_id FOR UPDATE;
 IF NOT FOUND OR p.kind<>'payment' OR p.state<>'sandbox_confirmed' OR p.currency<>NEW.currency THEN RAISE EXCEPTION 'payment is not refundable'; END IF;
 SELECT coalesce(sum(amount_minor),0) INTO reserved FROM cufs.intents
 WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND payment_id=NEW.payment_id AND state IN ('approval_pending','approved','processing','succeeded');
 SELECT coalesce(sum(amount_minor),0) INTO disputed FROM cufs.disputes
 WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND payment_id=NEW.payment_id AND state NOT IN ('won','withdrawn');
 IF reserved+disputed+NEW.amount_minor>p.amount_minor THEN RAISE EXCEPTION 'refunds exceed payment'; END IF;
 RETURN NEW;
END $$;

-- For the worker: takes an approved request, or one whose result is still unknown, for one try. No row: there is nothing
-- left to do. wait_seconds above zero: somebody else is at it, or it is too early. event is set when processing began.
CREATE FUNCTION cufs.begin_execution(p_tenant uuid,p_intent uuid,p_lease interval)
 RETURNS TABLE(kind text,amount_minor bigint,currency text,payment_id uuid,recipient_id uuid,attempts integer,wait_seconds integer,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; x cufs.executions%ROWTYPE; v_event uuid;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.state NOT IN ('approved','processing') THEN RETURN; END IF;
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

-- The provider does not know yet: the money stays held, and it is asked again after the wait.
CREATE FUNCTION cufs.delay_execution(p_tenant uuid,p_intent uuid,p_wait interval) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 UPDATE cufs.executions x SET next_try_at=now()+p_wait WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent AND x.state='processing';
END $$;

-- Writes down a final result, once: state, evidence, ledger, audit and event together. Gives the event, or null when it was final already.
CREATE FUNCTION cufs.finish_execution(p_tenant uuid,p_intent uuid,p_state text,p_provider text,p_reference text,p_failure text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; v_event uuid;
BEGIN
 IF p_state IS NULL OR p_state NOT IN ('succeeded','failed') THEN RAISE EXCEPTION 'not a final result'; END IF;
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 -- The same lock as everything else that takes money from a shop's balance (payoutLock in the store).
 PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,15));
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'nothing to finish'; END IF;
 IF i.state IN ('succeeded','failed') THEN RETURN NULL; END IF;
 IF p_state='succeeded' THEN
  INSERT INTO cufs.ledger_accounts(tenant_id,mode,code,currency,normal_side)
   VALUES(p_tenant,'sandbox','SIM_CLEARING','NGN','debit'),(p_tenant,'sandbox','SIM_MERCHANT_PAYABLE','NGN','credit') ON CONFLICT DO NOTHING;
  INSERT INTO cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
   SELECT p_tenant,'sandbox',p_intent,d.id,c.id,i.amount_minor,i.currency,'sandbox_simulation',i.kind FROM cufs.ledger_accounts d CROSS JOIN cufs.ledger_accounts c
   WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.code='SIM_MERCHANT_PAYABLE' AND c.tenant_id=p_tenant AND c.mode='sandbox' AND c.code='SIM_CLEARING';
 END IF;
 UPDATE cufs.executions x SET state=p_state,provider=p_provider,provider_reference=nullif(p_reference,''),failure=CASE p_state WHEN 'failed' THEN p_failure END,finished_at=now()
  WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
 UPDATE cufs.intents q SET state=p_state,updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:execution','intent.'||p_state,p_intent);
 INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.'||p_state,p_intent,1) RETURNING id INTO v_event;
 -- Checked here for the same reason as in begin_execution.
 SET CONSTRAINTS cufs.validate_intent,cufs.validate_journal IMMEDIATE;
 SET CONSTRAINTS cufs.validate_intent,cufs.validate_journal DEFERRED;
 RETURN v_event;
END $$;

-- Requests that no job seems to be working on: approved before this release, or their job was lost. The worker picks them up again.
CREATE FUNCTION cufs.stalled_executions(p_age interval,p_limit integer) RETURNS TABLE(tenant uuid,intent uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n integer; found_now integer;
BEGIN
 n:=p_limit;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN n<=0;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT i.tenant_id,i.id FROM cufs.intents i WHERE i.tenant_id=t AND i.mode='sandbox' AND i.state='approved' AND i.updated_at<now()-p_age
   UNION ALL SELECT x.tenant_id,x.intent_id FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.next_try_at<now()-p_age LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;
REVOKE ALL ON FUNCTION cufs.begin_execution(uuid,uuid,interval),cufs.delay_execution(uuid,uuid,interval),
 cufs.finish_execution(uuid,uuid,text,text,text,text),cufs.stalled_executions(interval,integer) FROM PUBLIC;

-- Same as 012, and a request that was approved but could not be sent is news for the owners and for the person who asked.
CREATE OR REPLACE FUNCTION cufs.notify_event(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; shop text; amount text; what text; v_topic text; v_title text; v_body text; v_intro text; v_tag text; v_tone text; problem text;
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
  WHEN 'decisions' THEN CASE WHEN o.event_type='intent.failed' THEN m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=i.created_by ELSE cufs.actor_of(m.issuer,m.subject)=i.created_by AND NOT EXISTS(SELECT 1 FROM cufs.approvals v
   WHERE v.tenant_id=p_tenant AND v.mode='sandbox' AND v.intent_id=i.id AND v.checker=i.created_by) END
  ELSE m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=i.created_by END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
-- Same as 026, but a refund or payout has succeeded when it was carried out, not when it was approved.
CREATE OR REPLACE FUNCTION cufs.webhook_event(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,data jsonb)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; p cufs.intents%ROWTYPE; r cufs.recipients%ROWTYPE; v_type text; v_decision text; v_failure text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN; END IF;
 IF o.event_type IN ('intent.sandbox_confirmed','intent.sandbox_failed','intent.rejected','intent.succeeded','intent.failed') THEN
  SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
  v_type := CASE
   WHEN i.kind='payment' AND o.event_type='intent.sandbox_confirmed' THEN 'payment.succeeded'
   WHEN i.kind='payment' AND o.event_type='intent.sandbox_failed' THEN 'payment.failed'
   WHEN i.kind='refund' AND o.event_type='intent.succeeded' THEN 'refund.succeeded'
   WHEN i.kind='refund' AND o.event_type IN ('intent.rejected','intent.failed') THEN 'refund.failed'
   WHEN i.kind='transfer' AND i.recipient_id IS NOT NULL AND o.event_type='intent.succeeded' THEN 'payout.succeeded'
   WHEN i.kind='transfer' AND i.recipient_id IS NOT NULL AND o.event_type IN ('intent.rejected','intent.failed') THEN 'payout.failed' END;
  IF v_type IS NULL THEN RETURN; END IF;
  SELECT a.reason INTO v_decision FROM cufs.approvals a WHERE a.tenant_id=p_tenant AND a.mode='sandbox' AND a.intent_id=i.id;
  SELECT x.failure INTO v_failure FROM cufs.executions x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=i.id;
  IF i.payment_id IS NOT NULL THEN
   SELECT * INTO p FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=i.payment_id;
  END IF;
  IF i.recipient_id IS NOT NULL THEN
   SELECT * INTO r FROM cufs.recipients x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=i.recipient_id;
   RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object','payout','id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
    'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'reason',i.reason,'decision_reason',v_decision,'failure_reason',v_failure,
    'recipient',jsonb_build_object('id',r.id,'reference',r.reference,'bank_code',r.bank_code,'bank',r.bank,'account_name',r.holder,'last4',r.last4),
    'created_at',i.created_at,'updated_at',i.updated_at);
   RETURN;
  END IF;
  RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object',i.kind,'id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
   'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'channel',i.channel,
   'fee_minor',i.fee_minor,'payment_id',i.payment_id,'payment_reference',p.reference,
   'application_id',coalesce(i.application_id,p.application_id),'customer_id',coalesce(i.customer_id,p.customer_id),'card_id',i.card_id,
   'reason',i.reason,'decision_reason',v_decision,'failure_reason',v_failure,
   'metadata',(SELECT cs.metadata FROM cufs.checkout_sessions cs WHERE cs.tenant_id=p_tenant AND cs.mode='sandbox' AND cs.payment_id=coalesce(i.payment_id,i.id)),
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
   'amount_minor',x.amount_minor,'currency',x.currency,'customer_email',s.customer_email,'customer_id',x.customer_id,'paid_with',s.method,
   'paid_at',s.paid_at,'returned_minor',s.returned_minor,'expires_at',s.expires_at,'saved_card_id',s.saved_card_id,'metadata',s.metadata)
   FROM cufs.checkout_sessions s JOIN cufs.intents x ON (x.tenant_id,x.mode,x.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 END IF;
END $$;
REVOKE ALL ON FUNCTION cufs.webhook_event(uuid,uuid) FROM PUBLIC;
