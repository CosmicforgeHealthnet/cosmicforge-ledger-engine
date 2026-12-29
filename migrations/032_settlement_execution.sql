-- A settlement is now sent like a payout: processing -> paid or failed, and paid -> reconciled. The ledger changes, and shops hear
-- "paid", only when the provider has confirmed. Until then the money is held; after a failure its payments join the next batch.
-- Still sandbox only: the provider is a simulator.
-- Expand step: the previous release can still write a settlement that is paid at once, so state keeps its default.
ALTER TABLE cufs.settlements DROP CONSTRAINT settlements_state_check, DROP CONSTRAINT settlements_matched, ALTER COLUMN paid_at DROP NOT NULL,
 -- When its figures were worked out. Empty for settlements from before this release: that was when they were paid.
 ADD COLUMN started_at timestamptz, ADD COLUMN failed_at timestamptz,
 ADD COLUMN attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
 -- Nobody else tries before this moment, so two workers never ask the provider at the same time.
 ADD COLUMN next_try_at timestamptz,
 ADD COLUMN provider text CHECK(length(provider) BETWEEN 1 AND 50), ADD COLUMN provider_reference text CHECK(length(provider_reference) BETWEEN 1 AND 200), ADD COLUMN failure text CHECK(length(failure) BETWEEN 1 AND 200),
 ADD CONSTRAINT settlements_state_check CHECK(state IN ('processing','paid','failed','reconciled')),
 ADD CONSTRAINT settlements_matched CHECK(num_nonnulls(matched_by,matched_at)=CASE state WHEN 'reconciled' THEN 2 ELSE 0 END),
 ADD CONSTRAINT settlements_times CHECK((paid_at IS NOT NULL)=(state IN ('paid','reconciled')) AND (failed_at IS NOT NULL)=(state='failed')),
 ADD CONSTRAINT settlements_evidence CHECK(CASE state WHEN 'processing' THEN num_nonnulls(provider,provider_reference,failure)=0 WHEN 'failed' THEN num_nonnulls(provider,failure)=2
  ELSE failure IS NULL AND (attempts=0 OR num_nonnulls(provider,provider_reference)=2) END);
ALTER TABLE cufs.settlements ALTER COLUMN started_at SET DEFAULT now();
CREATE INDEX settlements_open ON cufs.settlements(tenant_id,mode,next_try_at) WHERE state='processing';

CREATE OR REPLACE FUNCTION cufs.guard_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE may text[];
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.started_at IS DISTINCT FROM now() OR num_nonnulls(NEW.next_try_at,NEW.provider,NEW.provider_reference,NEW.failure)>0 OR NEW.attempts<>0
   OR NOT (NEW.state='processing' OR (NEW.state='paid' AND NEW.paid_at=now())) THEN RAISE EXCEPTION 'a new settlement starts now'; END IF;
  RETURN NEW;
 END IF;
 may:=CASE WHEN OLD.state='paid' AND NEW.state='reconciled' THEN ARRAY['state','matched_by','matched_at']
  WHEN OLD.state='processing' AND NEW.state='processing' AND NEW.attempts>=OLD.attempts THEN ARRAY['attempts','next_try_at']
  WHEN OLD.state='processing' AND NEW.state IN ('paid','failed') AND coalesce(NEW.paid_at,NEW.failed_at)=now() THEN ARRAY['state','paid_at','failed_at','provider','provider_reference','failure'] END;
 IF may IS NULL OR (to_jsonb(NEW)-may)<>(to_jsonb(OLD)-may) THEN RAISE EXCEPTION 'immutable settlement'; END IF;
 RETURN NEW;
END $$;

-- A payment is in one settlement at a time. A failed settlement keeps its list, but lets its payments go.
ALTER TABLE cufs.settlement_payments ADD COLUMN released_at timestamptz, DROP CONSTRAINT settlement_payments_pkey, ADD PRIMARY KEY(tenant_id,mode,payment_id,settlement_id);
CREATE UNIQUE INDEX settlement_payments_once ON cufs.settlement_payments(tenant_id,mode,payment_id) WHERE released_at IS NULL;
CREATE VIEW cufs.settled_payments WITH (security_invoker=true) AS SELECT tenant_id,mode,payment_id,settlement_id FROM cufs.settlement_payments WHERE released_at IS NULL;
CREATE OR REPLACE FUNCTION cufs.guard_settlement_payment() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (to_jsonb(NEW)-'released_at')<>(to_jsonb(OLD)-'released_at') OR OLD.released_at IS NOT NULL OR NEW.released_at IS DISTINCT FROM now()
   OR NOT EXISTS(SELECT 1 FROM cufs.settlements s WHERE (s.tenant_id,s.mode,s.id)=(NEW.tenant_id,NEW.mode,NEW.settlement_id) AND s.state='failed') THEN RAISE EXCEPTION 'only a failed settlement lets its payments go'; END IF;
  RETURN NEW;
 END IF;
 IF NEW.released_at IS NOT NULL OR NOT EXISTS(SELECT 1 FROM cufs.settlements s WHERE (s.tenant_id,s.mode,s.id)=(NEW.tenant_id,NEW.mode,NEW.settlement_id) AND s.started_at=now())
 THEN RAISE EXCEPTION 'a settlement takes no more payments'; END IF;
 RETURN NEW;
END $$;
DROP TRIGGER immutable_row ON cufs.settlement_payments;
DROP TRIGGER guard ON cufs.settlement_payments;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.settlement_payments FOR EACH ROW EXECUTE FUNCTION cufs.guard_settlement_payment();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.settlement_payments FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Same rules as 028 when a settlement starts, and other settlements that are on their way hold money too. Afterwards: only a paid one is in the
-- ledger, and only a failed one let its payments go. What is held is not checked again then: a bank that paid cannot be told no.
CREATE OR REPLACE FUNCTION cufs.validate_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE s cufs.settlements%ROWTYPE; found record; held numeric; payable bigint;
BEGIN
 SELECT * INTO s FROM cufs.settlements x WHERE x.tenant_id=NEW.tenant_id AND x.mode=NEW.mode AND x.id=NEW.id;
 SELECT count(*) AS n,coalesce(sum(i.amount_minor),0) AS gross,coalesce(sum(i.fee_minor),0) AS fees,coalesce(bool_and(i.kind='payment' AND i.state='sandbox_confirmed'),false) AS good,
  coalesce(bool_and((p.released_at IS NOT NULL)=(s.state='failed')),false) AS kept INTO found
  FROM cufs.settlement_payments p JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(p.tenant_id,p.mode,p.payment_id)
  WHERE p.tenant_id=s.tenant_id AND p.mode=s.mode AND p.settlement_id=s.id;
 IF NOT found.good OR NOT found.kept OR (found.n,found.gross,found.fees) IS DISTINCT FROM (s.payments::bigint,s.gross_minor::numeric,s.fees_minor::numeric) THEN RAISE EXCEPTION 'settlement does not match its payments'; END IF;
 IF EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=s.tenant_id AND j.mode=s.mode AND j.settlement_id=s.id)<>(s.state IN ('paid','reconciled')) THEN RAISE EXCEPTION 'settlement does not match the ledger'; END IF;
 IF TG_OP='UPDATE' THEN RETURN NULL; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_accounts b WHERE b.tenant_id=s.tenant_id AND b.mode=s.mode AND b.id=s.bank_account_id AND b.state='approved') THEN RAISE EXCEPTION 'settlement needs an approved bank account'; END IF;
 SELECT (SELECT coalesce(sum(amount_minor),0) FROM cufs.intents WHERE tenant_id=s.tenant_id AND mode=s.mode AND kind IN ('refund','transfer') AND NOT from_shares AND state IN ('approval_pending','approved','processing'))
  +(SELECT coalesce(sum(amount_minor),0) FROM cufs.disputes WHERE tenant_id=s.tenant_id AND mode=s.mode AND closed_at IS NULL)
  +(SELECT coalesce(sum(amount_minor),0) FROM cufs.settlements WHERE tenant_id=s.tenant_id AND mode=s.mode AND state='processing') INTO held;
 SELECT cufs.credit_of(a.tenant_id,a.mode,a.id) INTO payable FROM cufs.ledger_accounts a WHERE a.tenant_id=s.tenant_id AND a.mode=s.mode AND a.code='SIM_MERCHANT_PAYABLE';
 IF payable IS NULL OR payable<held THEN RAISE EXCEPTION 'settlement pays out money that is held'; END IF;
 RETURN NULL;
END $$;
DROP TRIGGER validate ON cufs.settlements;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE OF state ON cufs.settlements DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_settlement();
CREATE FUNCTION cufs.validate_settlement_entry() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.settlements s WHERE s.tenant_id=NEW.tenant_id AND s.mode=NEW.mode AND s.id=NEW.settlement_id AND s.state IN ('paid','reconciled')) THEN RAISE EXCEPTION 'this settlement was not paid'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate_settlement_entry AFTER INSERT ON cufs.journal DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.settlement_id IS NOT NULL) EXECUTE FUNCTION cufs.validate_settlement_entry();

-- Writes down a final result, once: state, evidence, ledger, audit and event together. Gives the event, or null when it was final already.
CREATE FUNCTION cufs.finish_settlement(p_tenant uuid,p_id uuid,p_state text,p_provider text,p_reference text,p_failure text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE s cufs.settlements%ROWTYPE; v_state text:=CASE p_state WHEN 'succeeded' THEN 'paid' WHEN 'failed' THEN 'failed' END; v_event uuid;
BEGIN
 IF v_state IS NULL THEN RAISE EXCEPTION 'not a final result'; END IF;
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 -- The same lock as everything else that takes money from a shop's balance (payoutLock in the store).
 PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,15));
 SELECT * INTO s FROM cufs.settlements x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'nothing to finish'; END IF;
 IF s.state<>'processing' THEN RETURN NULL; END IF;
 UPDATE cufs.settlements x SET state=v_state,provider=p_provider,provider_reference=nullif(p_reference,''),failure=CASE v_state WHEN 'failed' THEN p_failure END,
  paid_at=CASE v_state WHEN 'paid' THEN now() END,failed_at=CASE v_state WHEN 'failed' THEN now() END WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id;
 IF v_state='paid' THEN
  INSERT INTO cufs.journal(tenant_id,mode,settlement_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
   SELECT p_tenant,'sandbox',p_id,d.id,c.id,s.amount_minor,s.currency,'sandbox_simulation','settlement' FROM cufs.ledger_accounts d CROSS JOIN cufs.ledger_accounts c
   WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.code='SIM_MERCHANT_PAYABLE' AND c.tenant_id=p_tenant AND c.mode='sandbox' AND c.code='SIM_CLEARING';
 ELSE UPDATE cufs.settlement_payments p SET released_at=now() WHERE p.tenant_id=p_tenant AND p.mode='sandbox' AND p.settlement_id=p_id;
 END IF;
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:execution','settlement.'||v_state,p_id);
 INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','settlement.'||v_state,p_id,1) RETURNING id INTO v_event;
 -- Checked here and not at the end of the transaction, where only the worker's own rights are left: it cannot read these tables.
 SET CONSTRAINTS ALL IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;
 RETURN v_event;
END $$;

-- Takes a settlement for one try. No row: there is nothing left to do. wait_seconds above zero: somebody else is at it, or it is too early.
-- Before the first try, as for payouts, permission is checked once more; stopped is then the event of its failure.
CREATE FUNCTION cufs.begin_settlement(p_tenant uuid,p_id uuid,p_lease interval) RETURNS TABLE(amount_minor bigint,currency text,bank_account_id uuid,attempts integer,wait_seconds integer,stopped uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE s cufs.settlements%ROWTYPE; why text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text,15));
 SELECT * INTO s FROM cufs.settlements x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id FOR UPDATE;
 IF NOT FOUND OR s.state<>'processing' THEN RETURN; END IF;
 IF s.next_try_at>now() THEN RETURN QUERY SELECT s.amount_minor,s.currency,s.bank_account_id,s.attempts,ceil(extract(epoch FROM s.next_try_at-now()))::integer,NULL::uuid; RETURN; END IF;
 IF s.attempts=0 THEN
  why:=CASE WHEN NOT EXISTS(SELECT 1 FROM cufs.tenants t WHERE t.id=p_tenant AND t.active) THEN 'The shop is closed'
   WHEN EXISTS(SELECT 1 FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND cufs.actor_of(m.issuer,m.subject)=s.paid_by AND NOT (m.active AND m.role IN ('owner','sandbox_operator')
    AND (m.issuer<>'cosmicforge-pay' OR EXISTS(SELECT 1 FROM cufs.accounts u WHERE u.id::text=m.subject AND u.active)))) THEN 'The person who started it may not do so any more' END;
  IF why IS NOT NULL THEN
   RETURN QUERY SELECT s.amount_minor,s.currency,s.bank_account_id,0,0,cufs.finish_settlement(p_tenant,p_id,'failed','cufs',NULL,why); RETURN;
  END IF;
 END IF;
 UPDATE cufs.settlements x SET attempts=x.attempts+1,next_try_at=now()+p_lease WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id;
 RETURN QUERY SELECT s.amount_minor,s.currency,s.bank_account_id,s.attempts+1,0,NULL::uuid;
END $$;

-- The provider does not know yet: the money stays held, and it is asked again after the wait.
CREATE FUNCTION cufs.delay_settlement(p_tenant uuid,p_id uuid,p_wait interval) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 UPDATE cufs.settlements x SET next_try_at=now()+p_wait WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id AND x.state='processing';
END $$;
-- Settlements that no job seems to be working on.
CREATE FUNCTION cufs.stalled_settlements(p_age interval,p_limit integer) RETURNS TABLE(tenant uuid,settlement uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n integer; found_now integer;
BEGIN
 n:=p_limit;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  EXIT WHEN n<=0;
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT s.tenant_id,s.id FROM cufs.settlements s WHERE s.tenant_id=t AND s.mode='sandbox' AND s.state='processing' AND coalesce(s.next_try_at,s.started_at)<now()-p_age LIMIT n;
  GET DIAGNOSTICS found_now = ROW_COUNT;
  n:=n-found_now;
 END LOOP;
END $$;

-- Same as 015, and one that failed is news for every owner, also for the one who started it.
CREATE OR REPLACE FUNCTION cufs.notify_settlement(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT p.id,p_tenant,p_event,'payments',y.title,y.body,'/finance/settlements?record='||s.id||'&shop='||p_tenant,
  jsonb_build_object('tag',y.tag,'tone',y.tone,'amount',x.amount,'button','View settlement','facts',jsonb_build_array(jsonb_build_array('Settlement',s.reference),jsonb_build_array('Bank account',x.account),jsonb_build_array('Shop',t.name))),
  CASE WHEN cufs.wants_email(p.id,'payments') THEN 'queued' ELSE 'off' END
 FROM cufs.outbox o JOIN cufs.settlements s ON s.tenant_id=o.tenant_id AND s.mode=o.mode AND s.id=o.aggregate_id
 JOIN cufs.bank_accounts b ON b.tenant_id=s.tenant_id AND b.mode=s.mode AND b.id=s.bank_account_id JOIN cufs.tenants t ON t.id=s.tenant_id AND t.active
 CROSS JOIN LATERAL (SELECT '₦'||to_char(s.amount_minor/100.0,'FM999,999,999,999,990.00'),b.bank||' ···· '||b.last4) x(amount,account)
 CROSS JOIN LATERAL (SELECT 'Settlement paid',x.amount||' was paid out to '||x.account||' for '||t.name||'. This is a test, so no real money moved.','Paid','good' WHERE o.event_type='settlement.paid'
  UNION ALL SELECT 'Settlement not paid',x.amount||' could not be paid out to '||x.account||' for '||t.name||': '||s.failure||'. The money joins the next settlement.','Failed','bad' WHERE o.event_type='settlement.failed') y(title,body,tag,tone)
 JOIN cufs.memberships m ON m.tenant_id=s.tenant_id AND m.issuer='cosmicforge-pay' AND m.active AND m.role='owner' AND (o.event_type='settlement.failed' OR cufs.actor_of(m.issuer,m.subject)<>s.paid_by)
 JOIN cufs.accounts p ON p.id::text=m.subject AND p.active
 WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued'
$$;
REVOKE ALL ON FUNCTION cufs.finish_settlement(uuid,uuid,text,text,text,text),cufs.begin_settlement(uuid,uuid,interval),cufs.delay_settlement(uuid,uuid,interval),cufs.stalled_settlements(interval,integer) FROM PUBLIC;
