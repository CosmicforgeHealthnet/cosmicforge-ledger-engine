-- A customer's bank takes back a payment, and the shop can answer with evidence. While a dispute is open its amount
-- is held. A lost one takes the money, through the ledger. In the sandbox a person plays the bank.
CREATE TABLE cufs.disputes (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 payment_id uuid NOT NULL, amount_minor bigint NOT NULL CHECK(amount_minor>0), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'),
 reason text NOT NULL CHECK(reason IN ('not_received','not_as_described','duplicate','not_recognised')),
 state text NOT NULL DEFAULT 'evidence_required' CHECK(state IN ('evidence_required','submitted','under_review','won','lost','withdrawn')),
 respond_by date NOT NULL, statement text CHECK(length(statement) BETWEEN 1 AND 2000),
 opened_by text NOT NULL, opened_at timestamptz NOT NULL DEFAULT now(), submitted_by text, submitted_at timestamptz, accepted_by text, closed_at timestamptz,
 -- A payment can be disputed once.
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT disputes_once UNIQUE(tenant_id,mode,payment_id),
 FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id),
 CONSTRAINT disputes_submitted CHECK((submitted_by IS NULL)=(submitted_at IS NULL) AND (state NOT IN ('submitted','under_review','won') OR submitted_at IS NOT NULL) AND (state<>'evidence_required' OR submitted_at IS NULL)),
 CONSTRAINT disputes_closed CHECK((closed_at IS NOT NULL)=(state IN ('won','lost','withdrawn'))),
 CONSTRAINT disputes_accepted CHECK(accepted_by IS NULL OR (state='lost' AND submitted_at IS NULL))
);
CREATE INDEX disputes_list ON cufs.disputes(tenant_id,mode,respond_by,id);
-- One file for each kind of evidence. It can be replaced until the evidence is submitted.
CREATE TABLE cufs.dispute_files (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), dispute_id uuid NOT NULL,
 kind text NOT NULL CHECK(kind IN ('order','delivery','correspondence')), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 100),
 type text NOT NULL CHECK(type IN ('application/pdf','image/png','image/jpeg')), content bytea NOT NULL CHECK(octet_length(content) BETWEEN 1 AND 1000000),
 uploaded_by text NOT NULL, uploaded_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,dispute_id,kind), FOREIGN KEY(tenant_id,mode,dispute_id) REFERENCES cufs.disputes(tenant_id,mode,id)
);
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['disputes','dispute_files'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;

CREATE FUNCTION cufs.guard_dispute() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'evidence_required' OR NEW.statement IS NOT NULL THEN RAISE EXCEPTION 'a new dispute waits for evidence'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['state','statement','submitted_by','submitted_at','accepted_by','closed_at'])<>(to_jsonb(OLD)-ARRAY['state','statement','submitted_by','submitted_at','accepted_by','closed_at'])
 THEN RAISE EXCEPTION 'immutable dispute fields'; END IF;
 IF OLD.state<>'evidence_required' AND (NEW.statement,NEW.submitted_by,NEW.submitted_at) IS DISTINCT FROM (OLD.statement,OLD.submitted_by,OLD.submitted_at)
 THEN RAISE EXCEPTION 'evidence was already submitted'; END IF;
 IF NOT ((OLD.state='evidence_required' AND NEW.state IN ('evidence_required','submitted','lost','withdrawn')) OR
  (OLD.state='submitted' AND NEW.state IN ('under_review','won','lost','withdrawn')) OR (OLD.state='under_review' AND NEW.state IN ('won','lost','withdrawn')))
 THEN RAISE EXCEPTION 'invalid dispute transition'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.disputes FOR EACH ROW EXECUTE FUNCTION cufs.guard_dispute();
CREATE FUNCTION cufs.guard_dispute_file() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='UPDATE' AND (NEW.tenant_id,NEW.mode,NEW.dispute_id,NEW.kind) IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.dispute_id,OLD.kind) THEN RAISE EXCEPTION 'immutable dispute file'; END IF;
 PERFORM 1 FROM cufs.disputes d WHERE (d.tenant_id,d.mode,d.id)=(NEW.tenant_id,NEW.mode,NEW.dispute_id) AND d.state='evidence_required' FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'this dispute takes no more evidence'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.dispute_files FOR EACH ROW EXECUTE FUNCTION cufs.guard_dispute_file();

-- A lost dispute has its own ledger entry.
ALTER TABLE cufs.journal ADD COLUMN dispute_id uuid, DROP CONSTRAINT journal_entry_check, DROP CONSTRAINT journal_source,
 ADD CONSTRAINT journal_entry_check CHECK(entry IN ('payment','fee','settlement','dispute')),
 ADD CONSTRAINT journal_source CHECK(num_nonnulls(intent_id,settlement_id,dispute_id)=1 AND (entry='settlement')=(settlement_id IS NOT NULL) AND (entry='dispute')=(dispute_id IS NOT NULL)),
 ADD CONSTRAINT journal_dispute_once UNIQUE(tenant_id,mode,dispute_id),
 ADD CONSTRAINT journal_dispute_fk FOREIGN KEY(tenant_id,mode,dispute_id) REFERENCES cufs.disputes(tenant_id,mode,id);
-- A settlement keeps back what open disputes hold. A dispute that was lost after its payment was paid out leaves
-- less than nothing, so the next settlement can start below zero.
ALTER TABLE cufs.settlements ADD COLUMN disputes_minor bigint NOT NULL DEFAULT 0 CHECK(disputes_minor>=0),
 DROP CONSTRAINT settlements_earlier_minor_check, DROP CONSTRAINT settlements_sum,
 ADD CONSTRAINT settlements_sum CHECK(amount_minor=gross_minor-fees_minor-refunds_minor-transfers_minor-disputes_minor+earlier_minor);

-- At the end of the transaction: refunds and the dispute together do not exceed the payment, and only a lost dispute took money.
CREATE FUNCTION cufs.validate_dispute() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE d cufs.disputes%ROWTYPE; p cufs.intents%ROWTYPE; refunds numeric;
BEGIN
 SELECT * INTO d FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.id;
 IF TG_OP='INSERT' THEN
  SELECT * INTO p FROM cufs.intents WHERE tenant_id=d.tenant_id AND mode=d.mode AND id=d.payment_id;
  IF p.kind<>'payment' OR p.state<>'sandbox_confirmed' THEN RAISE EXCEPTION 'only a confirmed payment can be disputed'; END IF;
  SELECT coalesce(sum(amount_minor),0) INTO refunds FROM cufs.intents WHERE tenant_id=d.tenant_id AND mode=d.mode AND payment_id=d.payment_id AND state IN ('approval_pending','approved');
  IF refunds+d.amount_minor>p.amount_minor THEN RAISE EXCEPTION 'refunds and dispute exceed payment'; END IF;
 END IF;
 IF (d.state='lost')<>EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=d.tenant_id AND j.mode=d.mode AND j.dispute_id=d.id) THEN RAISE EXCEPTION 'dispute does not match the ledger'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE ON cufs.disputes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_dispute();
-- Same rules as 003, and money that a dispute holds or took cannot also be refunded.
CREATE OR REPLACE FUNCTION cufs.guard_refund() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.intents%ROWTYPE; reserved numeric; disputed numeric;
BEGIN
 IF NEW.payment_id IS NULL THEN RETURN NEW; END IF;
 -- The row lock serialises refunds and disputes of one payment; the sums below then see every committed one.
 SELECT * INTO p FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.payment_id FOR UPDATE;
 IF NOT FOUND OR p.kind<>'payment' OR p.state<>'sandbox_confirmed' OR p.currency<>NEW.currency THEN RAISE EXCEPTION 'payment is not refundable'; END IF;
 SELECT coalesce(sum(amount_minor),0) INTO reserved FROM cufs.intents
 WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND payment_id=NEW.payment_id AND state IN ('approval_pending','approved');
 SELECT coalesce(sum(amount_minor),0) INTO disputed FROM cufs.disputes
 WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND payment_id=NEW.payment_id AND state NOT IN ('won','withdrawn');
 IF reserved+disputed+NEW.amount_minor>p.amount_minor THEN RAISE EXCEPTION 'refunds exceed payment'; END IF;
 RETURN NEW;
END $$;
-- Same rules as 015, plus the entry of a lost dispute.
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
 IF r.state IS DISTINCT FROM 'sandbox_confirmed' OR (NEW.entry='payment' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_CLEARING','SIM_MERCHANT_PAYABLE',r.amount_minor))
  OR (NEW.entry='fee' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME',r.fee_minor))
 THEN RAISE EXCEPTION 'invalid journal'; END IF;
 RETURN NULL;
END $$;
-- Same rules as 015, and open disputes also hold money.
CREATE OR REPLACE FUNCTION cufs.validate_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE found record; held numeric; payable bigint;
BEGIN
 SELECT count(*) AS n,coalesce(sum(i.amount_minor),0) AS gross,coalesce(sum(i.fee_minor),0) AS fees,coalesce(bool_and(i.kind='payment' AND i.state='sandbox_confirmed'),false) AS good INTO found
  FROM cufs.settlement_payments p JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(p.tenant_id,p.mode,p.payment_id)
  WHERE p.tenant_id=NEW.tenant_id AND p.mode=NEW.mode AND p.settlement_id=NEW.id;
 IF NOT found.good OR (found.n,found.gross,found.fees) IS DISTINCT FROM (NEW.payments::bigint,NEW.gross_minor::numeric,NEW.fees_minor::numeric) THEN RAISE EXCEPTION 'settlement does not match its payments'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=NEW.tenant_id AND j.mode=NEW.mode AND j.settlement_id=NEW.id) THEN RAISE EXCEPTION 'settlement is not in the ledger'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_accounts b WHERE b.tenant_id=NEW.tenant_id AND b.mode=NEW.mode AND b.id=NEW.bank_account_id AND b.state='approved') THEN RAISE EXCEPTION 'settlement needs an approved bank account'; END IF;
 SELECT (SELECT coalesce(sum(amount_minor),0) FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND kind IN ('refund','transfer') AND state IN ('approval_pending','approved'))
  +(SELECT coalesce(sum(amount_minor),0) FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND closed_at IS NULL) INTO held;
 SELECT coalesce(sum(CASE WHEN a.id=j.credit_account THEN j.amount_minor ELSE -j.amount_minor END),0) INTO payable
  FROM cufs.ledger_accounts a JOIN cufs.journal j ON j.tenant_id=a.tenant_id AND j.mode=a.mode AND a.id IN (j.credit_account,j.debit_account)
  WHERE a.tenant_id=NEW.tenant_id AND a.mode=NEW.mode AND a.code='SIM_MERCHANT_PAYABLE';
 IF payable<held THEN RAISE EXCEPTION 'settlement pays out money that is held'; END IF;
 RETURN NULL;
END $$;

-- A missed deadline costs money, so these emails cannot be switched off: the topic is not among the settings.
ALTER TABLE cufs.notifications DROP CONSTRAINT notifications_topic_check,
 ADD CONSTRAINT notifications_topic_check CHECK(topic IN ('security','approvals','decisions','payments','team','disputes'));
-- For the worker: tells the owners and finance makers, who can answer. What the bank does is news for everybody,
-- also for the person who played the bank.
CREATE FUNCTION cufs.notify_dispute(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; d cufs.disputes%ROWTYPE; shop text; amount text; what text; v_title text; v_body text; v_tag text; v_tone text;
BEGIN
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 SELECT * INTO d FROM cufs.disputes x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
 SELECT t.name INTO shop FROM cufs.tenants t WHERE t.id=p_tenant AND t.active;
 IF d.id IS NULL OR shop IS NULL THEN RETURN; END IF;
 amount:='₦'||to_char(d.amount_minor/100.0,'FM999,999,999,990.00'); what:='The dispute about '||amount||' at '||shop;
 CASE o.event_type
 WHEN 'dispute.opened' THEN
  -- Already answered while this job waited.
  IF d.state<>'evidence_required' THEN RETURN; END IF;
  v_title:='A customer disputes a payment'; v_tag:='Evidence required'; v_tone:='waiting';
  v_body:='A customer wants '||amount||' back from '||shop||'. Send your evidence by '||to_char(d.respond_by,'FMDD Mon YYYY')||'. This is a test.';
 WHEN 'dispute.won' THEN v_title:='You won a dispute'; v_tag:='Won'; v_tone:='good'; v_body:=what||' was decided for you. The money is free again.';
 WHEN 'dispute.lost' THEN v_title:='You lost a dispute'; v_tag:='Lost'; v_tone:='bad'; v_body:=what||' was decided for the customer. The amount was taken from your balance.';
 WHEN 'dispute.withdrawn' THEN v_title:='A dispute was withdrawn'; v_tag:='Withdrawn'; v_tone:='good'; v_body:=what||' was withdrawn. The money is free again.';
 WHEN 'dispute.accepted' THEN v_title:='A dispute was accepted'; v_tag:='Accepted'; v_tone:='bad'; v_body:=what||' was accepted by a member of your team. The amount was taken from your balance.';
 ELSE RETURN;
 END CASE;
 RETURN QUERY INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT p.id,p_tenant,p_event,'disputes',v_title,v_body,'/disputes?record='||d.id||'&shop='||p_tenant,
  jsonb_build_object('tag',v_tag,'tone',v_tone,'amount',amount,'button',CASE o.event_type WHEN 'dispute.opened' THEN 'Answer dispute' ELSE 'View dispute' END,
   'facts',jsonb_build_array(jsonb_build_array('Dispute','DSP-'||upper(left(d.id::text,8))),jsonb_build_array('Payment','PAY-'||upper(left(d.payment_id::text,8))),jsonb_build_array('Shop',shop))),'queued'
 FROM cufs.memberships m JOIN cufs.accounts p ON p.id::text=m.subject AND p.active
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND m.role IN ('owner','maker') AND cufs.actor_of(m.issuer,m.subject) IS DISTINCT FROM d.accepted_by
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
REVOKE ALL ON FUNCTION cufs.notify_dispute(uuid,uuid) FROM PUBLIC;
