-- One posting with many lines, shares of a payment for several receivers, corrections that are asked for and approved,
-- and closed periods. The two-line entries in cufs.journal stay as they are; cufs.ledger_lines shows both kinds together.
-- Still sandbox only. Expand step: the previous release keeps working and writes none of this.

-- What each account is for. A receiver (a recipient who gets a share) has an account of their own.
ALTER TABLE cufs.ledger_accounts ADD COLUMN recipient_id uuid,
 DROP CONSTRAINT ledger_accounts_code_check, DROP CONSTRAINT ledger_accounts_side,
 ADD CONSTRAINT ledger_accounts_code_check CHECK(code IN ('SIM_CLEARING','SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME','SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE','SIM_PROVIDER_FEES','SIM_UNEXPLAINED')),
 ADD CONSTRAINT ledger_accounts_side CHECK(normal_side=CASE WHEN code IN ('SIM_CLEARING','SIM_PROVIDER_FEES') THEN 'debit' ELSE 'credit' END),
 ADD CONSTRAINT ledger_accounts_receiver CHECK((code='SIM_RECEIVER_PAYABLE')=(recipient_id IS NOT NULL)),
 ADD CONSTRAINT ledger_accounts_recipient_fk FOREIGN KEY(tenant_id,mode,recipient_id) REFERENCES cufs.recipients(tenant_id,mode,id),
 DROP CONSTRAINT ledger_accounts_tenant_id_mode_code_currency_key,
 ADD CONSTRAINT ledger_accounts_once UNIQUE NULLS NOT DISTINCT (tenant_id,mode,code,currency,recipient_id);

-- A payout that is paid from the shares its recipient got, instead of the shop's own money.
ALTER TABLE cufs.intents ADD COLUMN from_shares boolean NOT NULL DEFAULT false,
 ADD CONSTRAINT intents_from_shares CHECK(NOT from_shares OR (kind='transfer' AND recipient_id IS NOT NULL));

-- A correction or a move of money between accounts. It changes the ledger only when somebody approved it.
CREATE TABLE cufs.ledger_requests (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK(kind IN ('reversal','set_aside_tax','release_tax','pay_tax','set_aside_reserve','release_reserve','provider_fee','money_found','money_matched','money_returned')),
 reverses uuid, amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'),
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500),
 state text NOT NULL DEFAULT 'approval_pending' CHECK(state IN ('approval_pending','approved','rejected')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT ledger_requests_key UNIQUE(tenant_id,mode,maker,request_key),
 CONSTRAINT ledger_requests_reversal CHECK((kind='reversal')=(reverses IS NOT NULL)),
 CONSTRAINT ledger_requests_decided CHECK(CASE state WHEN 'approval_pending' THEN num_nonnulls(checker,decision_reason,decided_at)=0 AND NOT by_owner ELSE num_nonnulls(checker,decision_reason,decided_at)=3 END),
 CONSTRAINT ledger_requests_separate CHECK(checker<>maker OR by_owner)
);
-- Nobody asks twice to reverse the same entry, unless the first request was turned down.
CREATE UNIQUE INDEX ledger_requests_once ON cufs.ledger_requests(tenant_id,mode,reverses) WHERE state<>'rejected';
CREATE INDEX ledger_requests_list ON cufs.ledger_requests(tenant_id,mode,created_at DESC,id DESC);

-- The head of a posting: why it exists. Its lines add up to zero.
CREATE TABLE cufs.postings (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK(kind IN ('split','reversal','move')), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'),
 payment_id uuid, request_id uuid, reverses uuid,
 evidence_type text NOT NULL DEFAULT 'sandbox_simulation' CHECK(evidence_type='sandbox_simulation'),
 created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), request_key text CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text CHECK(length(request_hash)=64),
 PRIMARY KEY(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,request_id) REFERENCES cufs.ledger_requests(tenant_id,mode,id),
 CONSTRAINT postings_request_once UNIQUE(tenant_id,mode,request_id), CONSTRAINT postings_reverses_once UNIQUE(tenant_id,mode,reverses),
 CONSTRAINT postings_key UNIQUE(tenant_id,mode,created_by,request_key),
 -- payment_id is the split payment: also on the reversal of a split, so that the shares of a payment can be added up.
 CONSTRAINT postings_source CHECK(CASE kind WHEN 'split' THEN payment_id IS NOT NULL AND request_id IS NULL AND reverses IS NULL AND num_nonnulls(request_key,request_hash)=2
  WHEN 'reversal' THEN request_id IS NOT NULL AND reverses IS NOT NULL AND num_nonnulls(request_key,request_hash)=0
  ELSE payment_id IS NULL AND request_id IS NOT NULL AND reverses IS NULL AND num_nonnulls(request_key,request_hash)=0 END)
);
CREATE INDEX postings_payment ON cufs.postings(tenant_id,mode,payment_id);
CREATE INDEX postings_list ON cufs.postings(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX journal_list ON cufs.journal(tenant_id,mode,created_at DESC,id DESC);
CREATE TABLE cufs.posting_lines (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), posting_id uuid NOT NULL, line smallint NOT NULL CHECK(line BETWEEN 1 AND 50),
 account_id uuid NOT NULL, side text NOT NULL CHECK(side IN ('debit','credit')),
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'),
 PRIMARY KEY(tenant_id,mode,posting_id,line), CONSTRAINT posting_lines_account_once UNIQUE(tenant_id,mode,posting_id,account_id),
 FOREIGN KEY(tenant_id,mode,posting_id) REFERENCES cufs.postings(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,account_id,currency) REFERENCES cufs.ledger_accounts(tenant_id,mode,id,currency)
);
CREATE INDEX posting_lines_account ON cufs.posting_lines(tenant_id,mode,account_id);

-- A closed period: nothing can be posted on its days any more, and what every account had is written down.
CREATE TABLE cufs.ledger_periods (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 from_day date NOT NULL, to_day date NOT NULL CHECK(to_day>=from_day), entries integer NOT NULL CHECK(entries>=0),
 closed_by text NOT NULL, closed_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,to_day), UNIQUE(tenant_id,mode,from_day)
);
CREATE TABLE cufs.ledger_period_balances (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), period_id uuid NOT NULL, account_id uuid NOT NULL,
 -- Debits less credits.
 opening_minor bigint NOT NULL, debits_minor bigint NOT NULL CHECK(debits_minor>=0), credits_minor bigint NOT NULL CHECK(credits_minor>=0),
 closing_minor bigint NOT NULL CHECK(closing_minor=opening_minor+debits_minor-credits_minor),
 PRIMARY KEY(tenant_id,mode,period_id,account_id), FOREIGN KEY(tenant_id,mode,period_id) REFERENCES cufs.ledger_periods(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,account_id) REFERENCES cufs.ledger_accounts(tenant_id,mode,id)
);

DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['ledger_requests','postings','posting_lines','ledger_periods','ledger_period_balances'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 END LOOP;
 FOREACH t IN ARRAY ARRAY['postings','posting_lines','ledger_periods','ledger_period_balances'] LOOP
 EXECUTE format('CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.ledger_requests FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Every line of the ledger, old and new. security_invoker: who reads it sees only what they may see in the tables.
CREATE VIEW cufs.ledger_lines WITH (security_invoker=true) AS
 SELECT j.tenant_id,j.mode,j.id AS entry_id,j.entry AS kind,1::smallint AS line,j.debit_account AS account_id,'debit'::text AS side,j.amount_minor,j.currency,j.created_at,
  coalesce(j.intent_id,j.settlement_id,j.dispute_id) AS source_id,NULL::uuid AS reverses,NULL::uuid AS split_payment FROM cufs.journal j
 UNION ALL SELECT j.tenant_id,j.mode,j.id,j.entry,2::smallint,j.credit_account,'credit',j.amount_minor,j.currency,j.created_at,coalesce(j.intent_id,j.settlement_id,j.dispute_id),NULL::uuid,NULL::uuid FROM cufs.journal j
 UNION ALL SELECT p.tenant_id,p.mode,p.id,p.kind,l.line,l.account_id,l.side,l.amount_minor,l.currency,p.created_at,coalesce(p.payment_id,p.request_id),p.reverses,p.payment_id
  FROM cufs.postings p JOIN cufs.posting_lines l ON (l.tenant_id,l.mode,l.posting_id)=(p.tenant_id,p.mode,p.id);

-- What an account holds, on its credit side. The caller's own rights apply.
CREATE FUNCTION cufs.credit_of(p_tenant uuid,p_mode text,p_account uuid) RETURNS bigint LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce(sum(CASE l.side WHEN 'credit' THEN l.amount_minor ELSE -l.amount_minor END),0)::bigint FROM cufs.ledger_lines l WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.account_id=p_account
$$;

CREATE FUNCTION cufs.guard_ledger_request() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'approval_pending' THEN RAISE EXCEPTION 'a new ledger request waits for approval'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])<>(to_jsonb(OLD)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])
 THEN RAISE EXCEPTION 'immutable ledger request'; END IF;
 IF OLD.state<>'approval_pending' OR NEW.state='approval_pending' OR NEW.decided_at<>now() THEN RAISE EXCEPTION 'invalid ledger request decision'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.ledger_requests FOR EACH ROW EXECUTE FUNCTION cufs.guard_ledger_request();
CREATE FUNCTION cufs.guard_posting_line() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.postings p WHERE (p.tenant_id,p.mode,p.id)=(NEW.tenant_id,NEW.mode,NEW.posting_id) AND p.created_at=now())
 THEN RAISE EXCEPTION 'a posting takes no more lines'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT ON cufs.posting_lines FOR EACH ROW EXECUTE FUNCTION cufs.guard_posting_line();
-- SECURITY DEFINER, so that the API and the worker need no rights of their own for this check.
CREATE FUNCTION cufs.guard_closed_period() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM cufs.ledger_periods p WHERE p.tenant_id=NEW.tenant_id AND p.mode=NEW.mode AND p.to_day>=(NEW.created_at AT TIME ZONE 'Africa/Lagos')::date)
 THEN RAISE EXCEPTION 'this period is closed'; END IF;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION cufs.guard_closed_period() FROM PUBLIC;
CREATE TRIGGER closed_period BEFORE INSERT ON cufs.journal FOR EACH ROW EXECUTE FUNCTION cufs.guard_closed_period();
CREATE TRIGGER closed_period BEFORE INSERT ON cufs.postings FOR EACH ROW EXECUTE FUNCTION cufs.guard_closed_period();

-- At the end of the transaction: the lines add up to zero, they are the ones that this kind of posting may have, and
-- no account that holds money for somebody went below zero.
CREATE FUNCTION cufs.validate_posting(p_tenant uuid,p_mode text,p_posting uuid) RETURNS void LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.postings%ROWTYPE; q cufs.ledger_requests%ROWTYPE; i cufs.intents%ROWTYPE; total record; taken numeric; expected text[]; shape text[];
BEGIN
 SELECT * INTO p FROM cufs.postings x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p_posting;
 SELECT count(*) AS n,coalesce(sum(l.amount_minor) FILTER (WHERE l.side='debit'),0) AS debits,coalesce(sum(l.amount_minor) FILTER (WHERE l.side='credit'),0) AS credits,
  count(*) FILTER (WHERE l.side='debit') AS froms,bool_and(CASE l.side WHEN 'debit' THEN a.code='SIM_MERCHANT_PAYABLE' ELSE a.code IN ('SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE') END) AS shares INTO total
  FROM cufs.posting_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting;
 IF total.n<2 OR total.debits<>total.credits THEN RAISE EXCEPTION 'unbalanced posting'; END IF;
 IF p.kind='split' THEN
  SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p.payment_id;
  IF i.kind IS DISTINCT FROM 'payment' OR i.state<>'sandbox_confirmed' OR total.froms<>1 OR NOT total.shares THEN RAISE EXCEPTION 'invalid split'; END IF;
  SELECT coalesce(sum(CASE l.side WHEN 'debit' THEN l.amount_minor ELSE -l.amount_minor END),0) INTO taken FROM cufs.postings x JOIN cufs.posting_lines l ON (l.tenant_id,l.mode,l.posting_id)=(x.tenant_id,x.mode,x.id)
   JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.payment_id=i.id AND a.code='SIM_MERCHANT_PAYABLE';
  taken:=taken+coalesce(i.fee_minor,0)+(SELECT coalesce(sum(r.amount_minor),0) FROM cufs.intents r WHERE r.tenant_id=p_tenant AND r.mode=p_mode AND r.payment_id=i.id AND r.state IN ('approval_pending','approved','processing','succeeded'))
   +(SELECT coalesce(sum(d.amount_minor),0) FROM cufs.disputes d WHERE d.tenant_id=p_tenant AND d.mode=p_mode AND d.payment_id=i.id AND d.state NOT IN ('won','withdrawn'));
  IF taken>i.amount_minor THEN RAISE EXCEPTION 'shares exceed payment'; END IF;
 ELSE
  SELECT * INTO q FROM cufs.ledger_requests x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p.request_id;
  IF q.state<>'approved' OR (p.kind='reversal')<>(q.kind='reversal') OR q.reverses IS DISTINCT FROM p.reverses OR q.amount_minor<>total.debits THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
 END IF;
 IF p.kind='reversal' THEN
  -- The same lines with the sides changed, and nothing else. A payment goes back with a refund, never like this.
  IF NOT EXISTS(SELECT 1 FROM cufs.ledger_lines o WHERE o.tenant_id=p_tenant AND o.mode=p_mode AND o.entry_id=p.reverses AND o.kind NOT IN ('payment','reversal'))
   OR p.payment_id IS DISTINCT FROM (SELECT x.payment_id FROM cufs.postings x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p.reverses)
   OR EXISTS(SELECT 1 FROM (SELECT o.account_id,CASE o.side WHEN 'debit' THEN 'credit' ELSE 'debit' END AS side,o.amount_minor FROM cufs.ledger_lines o WHERE o.tenant_id=p_tenant AND o.mode=p_mode AND o.entry_id=p.reverses) a
    FULL JOIN (SELECT l.account_id,l.side,l.amount_minor FROM cufs.posting_lines l WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting) b USING(account_id,side,amount_minor) WHERE a IS NULL OR b IS NULL)
  THEN RAISE EXCEPTION 'a reversal mirrors the entry it corrects'; END IF;
 ELSIF p.kind='move' THEN
  expected:=CASE q.kind WHEN 'set_aside_tax' THEN ARRAY['SIM_MERCHANT_PAYABLE','SIM_TAX_PAYABLE'] WHEN 'release_tax' THEN ARRAY['SIM_TAX_PAYABLE','SIM_MERCHANT_PAYABLE'] WHEN 'pay_tax' THEN ARRAY['SIM_TAX_PAYABLE','SIM_CLEARING']
   WHEN 'set_aside_reserve' THEN ARRAY['SIM_MERCHANT_PAYABLE','SIM_RESERVE'] WHEN 'release_reserve' THEN ARRAY['SIM_RESERVE','SIM_MERCHANT_PAYABLE'] WHEN 'provider_fee' THEN ARRAY['SIM_PROVIDER_FEES','SIM_CLEARING']
   WHEN 'money_found' THEN ARRAY['SIM_CLEARING','SIM_UNEXPLAINED'] WHEN 'money_matched' THEN ARRAY['SIM_UNEXPLAINED','SIM_MERCHANT_PAYABLE'] WHEN 'money_returned' THEN ARRAY['SIM_UNEXPLAINED','SIM_CLEARING'] END;
  SELECT array_agg(a.code ORDER BY l.side DESC) INTO shape FROM cufs.posting_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting;
  IF shape IS DISTINCT FROM expected THEN RAISE EXCEPTION 'invalid move'; END IF;
 END IF;
 IF EXISTS(SELECT 1 FROM cufs.posting_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id)
  WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting AND l.side='debit' AND a.code IN ('SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE','SIM_UNEXPLAINED') AND cufs.credit_of(p_tenant,p_mode,a.id)<0)
 THEN RAISE EXCEPTION 'not enough in the account'; END IF;
END $$;
CREATE FUNCTION cufs.check_posting() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$ BEGIN PERFORM cufs.validate_posting(NEW.tenant_id,NEW.mode,NEW.id); RETURN NULL; END $$;
CREATE FUNCTION cufs.check_posting_line() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$ BEGIN PERFORM cufs.validate_posting(NEW.tenant_id,NEW.mode,NEW.posting_id); RETURN NULL; END $$;
CREATE CONSTRAINT TRIGGER validate_posting AFTER INSERT ON cufs.postings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.check_posting();
CREATE CONSTRAINT TRIGGER validate_posting_line AFTER INSERT ON cufs.posting_lines DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.check_posting_line();
-- The other direction: an approved request was also carried out, and no other one was.
CREATE FUNCTION cufs.validate_ledger_request() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE q cufs.ledger_requests%ROWTYPE;
BEGIN
 SELECT * INTO q FROM cufs.ledger_requests x WHERE x.tenant_id=NEW.tenant_id AND x.mode=NEW.mode AND x.id=NEW.id;
 IF (q.state='approved')<>EXISTS(SELECT 1 FROM cufs.postings p WHERE p.tenant_id=q.tenant_id AND p.mode=q.mode AND p.request_id=q.id) THEN RAISE EXCEPTION 'ledger request does not match the ledger'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE ON cufs.ledger_requests DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_ledger_request();

-- Closes every day up to p_to that is not closed yet, for the shop of this transaction, and writes down its balances.
-- A day can be closed ten minutes after it ended: by then no transaction that began on it is still open.
CREATE FUNCTION cufs.close_period(p_to date,p_actor text) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; v_from date; v_id uuid; n integer;
BEGIN
 t:=current_setting('cufs.tenant_id')::uuid;
 PERFORM pg_advisory_xact_lock(hashtextextended(t::text,28));
 IF p_to>=((now()-interval '10 minutes') AT TIME ZONE 'Africa/Lagos')::date THEN RETURN NULL; END IF;
 SELECT max(p.to_day)+1 INTO v_from FROM cufs.ledger_periods p WHERE p.tenant_id=t AND p.mode='sandbox';
 IF v_from IS NULL THEN SELECT min((l.created_at AT TIME ZONE 'Africa/Lagos')::date) INTO v_from FROM cufs.ledger_lines l WHERE l.tenant_id=t AND l.mode='sandbox'; END IF;
 IF v_from IS NULL OR v_from>p_to THEN RETURN NULL; END IF;
 SELECT count(DISTINCT l.entry_id) INTO n FROM cufs.ledger_lines l WHERE l.tenant_id=t AND l.mode='sandbox' AND (l.created_at AT TIME ZONE 'Africa/Lagos')::date BETWEEN v_from AND p_to;
 INSERT INTO cufs.ledger_periods(tenant_id,mode,from_day,to_day,entries,closed_by) VALUES(t,'sandbox',v_from,p_to,n,p_actor) RETURNING id INTO v_id;
 INSERT INTO cufs.ledger_period_balances(tenant_id,mode,period_id,account_id,opening_minor,debits_minor,credits_minor,closing_minor)
  SELECT t,'sandbox',v_id,x.account_id,x.opening,x.debits,x.credits,x.opening+x.debits-x.credits FROM (SELECT l.account_id,
   coalesce(sum(CASE l.side WHEN 'debit' THEN l.amount_minor ELSE -l.amount_minor END) FILTER (WHERE d.day<v_from),0)::bigint AS opening,
   coalesce(sum(l.amount_minor) FILTER (WHERE d.day>=v_from AND l.side='debit'),0)::bigint AS debits,coalesce(sum(l.amount_minor) FILTER (WHERE d.day>=v_from AND l.side='credit'),0)::bigint AS credits
   FROM cufs.ledger_lines l CROSS JOIN LATERAL (SELECT (l.created_at AT TIME ZONE 'Africa/Lagos')::date AS day) d WHERE l.tenant_id=t AND l.mode='sandbox' AND d.day<=p_to GROUP BY 1) x;
 RETURN v_id;
END $$;
REVOKE ALL ON FUNCTION cufs.close_period(date,text) FROM PUBLIC;

-- A settlement also counts shares, money set aside and corrections. Below zero: they took money away.
ALTER TABLE cufs.settlements ADD COLUMN adjustments_minor bigint NOT NULL DEFAULT 0, DROP CONSTRAINT settlements_sum,
 ADD CONSTRAINT settlements_sum CHECK(amount_minor=gross_minor-fees_minor-refunds_minor-transfers_minor-disputes_minor+adjustments_minor+earlier_minor);

-- Same rules as 027. Where a payout takes its money from never changes.
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id,NEW.application_id,NEW.customer_id,NEW.reason,NEW.recipient_id,NEW.card_id,NEW.from_shares)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id,OLD.application_id,OLD.customer_id,OLD.reason,OLD.recipient_id,OLD.card_id,OLD.from_shares)
 OR (NEW.channel IS DISTINCT FROM OLD.channel AND NOT (OLD.channel IS NULL AND OLD.state='created' AND NEW.state='sandbox_confirmed'))
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state IN ('sandbox_confirmed','sandbox_failed')) OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')) OR
 (OLD.state='approved' AND NEW.state='processing') OR (OLD.state='processing' AND NEW.state IN ('succeeded','failed')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;

-- Same rules as 027. A payout from shares takes them from its own recipient's account, and never more than is there.
CREATE OR REPLACE FUNCTION cufs.validate_journal() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; d text; c text; due bigint; receiver uuid;
BEGIN
 SELECT code,recipient_id INTO d,receiver FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.debit_account;
 SELECT code INTO c FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.credit_account;
 IF NEW.entry IN ('settlement','dispute') THEN
  IF NEW.entry='settlement' THEN SELECT amount_minor INTO due FROM cufs.settlements WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.settlement_id;
  ELSE SELECT amount_minor INTO due FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.dispute_id AND state='lost'; END IF;
  IF (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_CLEARING',due) THEN RAISE EXCEPTION 'invalid journal'; END IF;
  RETURN NULL;
 END IF;
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.intent_id;
 IF NEW.entry IN ('refund','transfer') THEN
  IF r.kind IS DISTINCT FROM NEW.entry OR r.state IS DISTINCT FROM 'succeeded' OR (d,c,NEW.amount_minor) IS DISTINCT FROM (CASE WHEN r.from_shares THEN 'SIM_RECEIVER_PAYABLE' ELSE 'SIM_MERCHANT_PAYABLE' END,'SIM_CLEARING',r.amount_minor)
   OR (r.from_shares AND receiver IS DISTINCT FROM r.recipient_id)
  THEN RAISE EXCEPTION 'invalid journal'; END IF;
  IF r.from_shares AND cufs.credit_of(NEW.tenant_id,NEW.mode,NEW.debit_account)<0 THEN RAISE EXCEPTION 'not enough in the account'; END IF;
  RETURN NULL;
 END IF;
 IF r.state IS DISTINCT FROM 'sandbox_confirmed' OR (NEW.entry='payment' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_CLEARING','SIM_MERCHANT_PAYABLE',r.amount_minor))
  OR (NEW.entry='fee' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME',r.fee_minor))
 THEN RAISE EXCEPTION 'invalid journal'; END IF;
 RETURN NULL;
END $$;

-- Same rules as 027, with every line of the ledger. What a payout from shares holds is not the shop's money.
CREATE OR REPLACE FUNCTION cufs.validate_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE found record; held numeric; payable bigint;
BEGIN
 SELECT count(*) AS n,coalesce(sum(i.amount_minor),0) AS gross,coalesce(sum(i.fee_minor),0) AS fees,coalesce(bool_and(i.kind='payment' AND i.state='sandbox_confirmed'),false) AS good INTO found
  FROM cufs.settlement_payments p JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(p.tenant_id,p.mode,p.payment_id)
  WHERE p.tenant_id=NEW.tenant_id AND p.mode=NEW.mode AND p.settlement_id=NEW.id;
 IF NOT found.good OR (found.n,found.gross,found.fees) IS DISTINCT FROM (NEW.payments::bigint,NEW.gross_minor::numeric,NEW.fees_minor::numeric) THEN RAISE EXCEPTION 'settlement does not match its payments'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=NEW.tenant_id AND j.mode=NEW.mode AND j.settlement_id=NEW.id) THEN RAISE EXCEPTION 'settlement is not in the ledger'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_accounts b WHERE b.tenant_id=NEW.tenant_id AND b.mode=NEW.mode AND b.id=NEW.bank_account_id AND b.state='approved') THEN RAISE EXCEPTION 'settlement needs an approved bank account'; END IF;
 SELECT (SELECT coalesce(sum(amount_minor),0) FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND kind IN ('refund','transfer') AND NOT from_shares AND state IN ('approval_pending','approved','processing'))
  +(SELECT coalesce(sum(amount_minor),0) FROM cufs.disputes WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND closed_at IS NULL) INTO held;
 SELECT cufs.credit_of(a.tenant_id,a.mode,a.id) INTO payable FROM cufs.ledger_accounts a WHERE a.tenant_id=NEW.tenant_id AND a.mode=NEW.mode AND a.code='SIM_MERCHANT_PAYABLE';
 IF payable<held THEN RAISE EXCEPTION 'settlement pays out money that is held'; END IF;
 RETURN NULL;
END $$;

-- Same as 027, but a payout from shares is taken from the account of its recipient.
CREATE OR REPLACE FUNCTION cufs.finish_execution(p_tenant uuid,p_intent uuid,p_state text,p_provider text,p_reference text,p_failure text) RETURNS uuid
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
   WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.code=CASE WHEN i.from_shares THEN 'SIM_RECEIVER_PAYABLE' ELSE 'SIM_MERCHANT_PAYABLE' END
   AND d.recipient_id IS NOT DISTINCT FROM CASE WHEN i.from_shares THEN i.recipient_id END AND c.tenant_id=p_tenant AND c.mode='sandbox' AND c.code='SIM_CLEARING';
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
