-- Accounts that a person, business or agent can have, and the accounts that hold and steer the money: opened, frozen and closed,
-- in a currency of a fixed list. An account's id is its permanent CUFS Account ID: no bank or account number is part of it.
-- They post to the one ledger that is there already. Still sandbox only. Expand step: the previous release writes none of this.

-- approved: may be used. test: only to prove that currencies never mix (XTS is the code that ISO 4217 keeps for tests).
-- not_approved: known, but refused until its rules are agreed. Payments, payouts and settlements stay in naira.
CREATE TABLE cufs.currencies (
 code text PRIMARY KEY CHECK(code ~ '^[A-Z]{3}$'), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 60),
 decimals smallint NOT NULL CHECK(decimals BETWEEN 0 AND 4), state text NOT NULL CHECK(state IN ('approved','test','not_approved'))
);
INSERT INTO cufs.currencies VALUES('NGN','Nigerian naira',2,'approved'),('XTS','Test currency',3,'test'),('EUR','Euro',2,'not_approved'),('GBP','Pound sterling',2,'not_approved'),
 ('GHS','Ghanaian cedi',2,'not_approved'),('KES','Kenyan shilling',2,'not_approved'),('USD','US dollar',2,'not_approved'),('XOF','West African CFA franc',0,'not_approved');
-- Other decimals would change what every amount that is already written down is worth.
CREATE TRIGGER immutable BEFORE DELETE OR UPDATE OF code,decimals ON cufs.currencies FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

CREATE TABLE cufs.financial_accounts (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 type text NOT NULL CHECK(type IN ('personal','business','agent','treasury','settlement')), currency text NOT NULL REFERENCES cufs.currencies(code),
 name text NOT NULL CHECK(length(name) BETWEEN 1 AND 100), reference text CHECK(length(reference) BETWEEN 1 AND 100),
 -- Only for a settlement account: who has the money, and whose it is. Customers' money and the company's are never in the same one.
 institution text CHECK(length(institution) BETWEEN 1 AND 100), holds text CHECK(holds IN ('customer','company')),
 state text NOT NULL DEFAULT 'approval_pending' CHECK(state IN ('approval_pending','active','frozen','closed','rejected')),
 created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,id,currency),
 CONSTRAINT financial_accounts_settlement CHECK(num_nonnulls(institution,holds)=CASE type WHEN 'settlement' THEN 2 ELSE 0 END)
);
CREATE UNIQUE INDEX financial_accounts_reference ON cufs.financial_accounts(tenant_id,mode,type,currency,reference) WHERE state<>'rejected';
CREATE INDEX financial_accounts_list ON cufs.financial_accounts(tenant_id,mode,created_at DESC,id DESC);

-- Why an account has its state: every opening, freeze and closing with its reason and who decided.
CREATE TABLE cufs.account_changes (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(), account_id uuid NOT NULL,
 kind text NOT NULL CHECK(kind IN ('open','freeze','unfreeze','close')), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200),
 state text NOT NULL CHECK(state IN ('approval_pending','approved','rejected')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,account_id) REFERENCES cufs.financial_accounts(tenant_id,mode,id),
 CONSTRAINT account_changes_key UNIQUE(tenant_id,mode,maker,request_key),
 -- Approved without a checker: one that needs nobody else.
 CONSTRAINT account_changes_decided CHECK(CASE state WHEN 'approval_pending' THEN num_nonnulls(checker,decision_reason,decided_at)=0 AND NOT by_owner
  WHEN 'rejected' THEN num_nonnulls(checker,decision_reason,decided_at)=3 ELSE decided_at IS NOT NULL AND num_nonnulls(checker,decision_reason) IN (0,2) AND (checker IS NOT NULL OR NOT by_owner) END)
);
CREATE UNIQUE INDEX account_changes_waiting ON cufs.account_changes(tenant_id,mode,account_id) WHERE state='approval_pending';
CREATE INDEX account_changes_list ON cufs.account_changes(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX account_changes_account ON cufs.account_changes(tenant_id,mode,account_id);

-- The economic intent of money that moves between accounts: what for, from where, to where, who asked and who approved.
-- funding: money that arrived at the institution. Both accounts have the currency of the move, so currencies cannot mix.
CREATE TABLE cufs.account_moves (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(), kind text NOT NULL CHECK(kind IN ('transfer','funding')),
 from_account uuid NOT NULL, to_account uuid NOT NULL CHECK(to_account<>from_account), amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 100000000000), currency text NOT NULL,
 -- For a funding: the institution's own number of the credit, so that it never counts twice.
 reference text CHECK(length(reference) BETWEEN 1 AND 100), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200),
 -- Asked by an app's server for its customer, not by a person of the team.
 by_app boolean NOT NULL, state text NOT NULL CHECK(state IN ('approval_pending','succeeded','rejected')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 checker text, by_owner boolean NOT NULL DEFAULT false, decision_reason text CHECK(length(decision_reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT account_moves_key UNIQUE(tenant_id,mode,maker,request_key), CONSTRAINT account_moves_reference CHECK(kind<>'funding' OR reference IS NOT NULL),
 FOREIGN KEY(tenant_id,mode,from_account,currency) REFERENCES cufs.financial_accounts(tenant_id,mode,id,currency),
 FOREIGN KEY(tenant_id,mode,to_account,currency) REFERENCES cufs.financial_accounts(tenant_id,mode,id,currency),
 CONSTRAINT account_moves_decided CHECK(CASE state WHEN 'approval_pending' THEN num_nonnulls(checker,decision_reason,decided_at)=0 AND NOT by_owner
  WHEN 'rejected' THEN num_nonnulls(checker,decision_reason,decided_at)=3 ELSE decided_at IS NOT NULL AND num_nonnulls(checker,decision_reason) IN (0,2) AND (checker IS NOT NULL OR NOT by_owner) END)
);
CREATE UNIQUE INDEX account_moves_credit_once ON cufs.account_moves(tenant_id,mode,from_account,reference) WHERE kind='funding' AND state<>'rejected';
CREATE INDEX account_moves_list ON cufs.account_moves(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX account_moves_from ON cufs.account_moves(tenant_id,mode,from_account,created_at DESC);
CREATE INDEX account_moves_to ON cufs.account_moves(tenant_id,mode,to_account,created_at DESC);

DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['financial_accounts','account_changes','account_moves'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;

-- The ledger side. A code for each type keeps customers' money, agents' money and the company's money apart in the books.
-- The accounts of a shop itself stay in naira and stay one of each kind.
ALTER TABLE cufs.ledger_accounts ADD COLUMN account_id uuid,
 DROP CONSTRAINT ledger_accounts_currency_check, DROP CONSTRAINT ledger_accounts_code_check, DROP CONSTRAINT ledger_accounts_side, DROP CONSTRAINT ledger_accounts_once,
 ADD CONSTRAINT ledger_accounts_code_check CHECK(code IN ('SIM_CLEARING','SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME','SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE','SIM_PROVIDER_FEES','SIM_UNEXPLAINED',
  'SIM_PERSONAL_ACCOUNT','SIM_BUSINESS_ACCOUNT','SIM_AGENT_ACCOUNT','SIM_TREASURY_ACCOUNT','SIM_SETTLEMENT_ACCOUNT')),
 ADD CONSTRAINT ledger_accounts_side CHECK(normal_side=CASE WHEN code IN ('SIM_CLEARING','SIM_PROVIDER_FEES','SIM_SETTLEMENT_ACCOUNT') THEN 'debit' ELSE 'credit' END),
 ADD CONSTRAINT ledger_accounts_account CHECK((code LIKE 'SIM\_%\_ACCOUNT')=(account_id IS NOT NULL) AND (account_id IS NOT NULL OR currency='NGN')),
 ADD CONSTRAINT ledger_accounts_currency_fk FOREIGN KEY(currency) REFERENCES cufs.currencies(code),
 ADD CONSTRAINT ledger_accounts_account_fk FOREIGN KEY(tenant_id,mode,account_id,currency) REFERENCES cufs.financial_accounts(tenant_id,mode,id,currency),
 ADD CONSTRAINT ledger_accounts_once UNIQUE NULLS NOT DISTINCT (tenant_id,mode,code,currency,recipient_id,account_id);
CREATE UNIQUE INDEX ledger_accounts_of_account ON cufs.ledger_accounts(tenant_id,mode,account_id) WHERE account_id IS NOT NULL;
ALTER TABLE cufs.ledger_requests DROP CONSTRAINT ledger_requests_currency_check, ADD CONSTRAINT ledger_requests_currency_check CHECK(kind='reversal' OR currency='NGN'),
 ADD CONSTRAINT ledger_requests_currency_fk FOREIGN KEY(currency) REFERENCES cufs.currencies(code);
ALTER TABLE cufs.posting_lines DROP CONSTRAINT posting_lines_currency_check; -- its account says the currency
ALTER TABLE cufs.postings ADD COLUMN move_id uuid, DROP CONSTRAINT postings_currency_check, DROP CONSTRAINT postings_kind_check, DROP CONSTRAINT postings_source,
 ADD CONSTRAINT postings_kind_check CHECK(kind IN ('split','reversal','move','account_transfer','account_funding')),
 ADD CONSTRAINT postings_currency_fk FOREIGN KEY(currency) REFERENCES cufs.currencies(code),
 ADD CONSTRAINT postings_move_fk FOREIGN KEY(tenant_id,mode,move_id) REFERENCES cufs.account_moves(tenant_id,mode,id), ADD CONSTRAINT postings_move_once UNIQUE(tenant_id,mode,move_id),
 ADD CONSTRAINT postings_source CHECK((kind LIKE 'account\_%')=(move_id IS NOT NULL) AND CASE WHEN kind='split' THEN payment_id IS NOT NULL AND request_id IS NULL AND reverses IS NULL AND num_nonnulls(request_key,request_hash)=2
  WHEN kind='reversal' THEN request_id IS NOT NULL AND reverses IS NOT NULL AND num_nonnulls(request_key,request_hash)=0
  WHEN kind='move' THEN payment_id IS NULL AND request_id IS NOT NULL AND reverses IS NULL AND num_nonnulls(request_key,request_hash)=0
  ELSE num_nonnulls(payment_id,request_id,reverses,request_key,request_hash)=0 END);
CREATE OR REPLACE VIEW cufs.ledger_lines WITH (security_invoker=true) AS
 SELECT j.tenant_id,j.mode,j.id AS entry_id,j.entry AS kind,1::smallint AS line,j.debit_account AS account_id,'debit'::text AS side,j.amount_minor,j.currency,j.created_at,
  coalesce(j.intent_id,j.settlement_id,j.dispute_id) AS source_id,NULL::uuid AS reverses,NULL::uuid AS split_payment FROM cufs.journal j
 UNION ALL SELECT j.tenant_id,j.mode,j.id,j.entry,2::smallint,j.credit_account,'credit',j.amount_minor,j.currency,j.created_at,coalesce(j.intent_id,j.settlement_id,j.dispute_id),NULL::uuid,NULL::uuid FROM cufs.journal j
 UNION ALL SELECT p.tenant_id,p.mode,p.id,p.kind,l.line,l.account_id,l.side,l.amount_minor,l.currency,p.created_at,coalesce(p.payment_id,p.request_id,p.move_id),p.reverses,p.payment_id
  FROM cufs.postings p JOIN cufs.posting_lines l ON (l.tenant_id,l.mode,l.posting_id)=(p.tenant_id,p.mode,p.id);

-- What an account has, on its normal side. Only postings touch these accounts.
CREATE FUNCTION cufs.account_balance(p_tenant uuid,p_mode text,p_account uuid) RETURNS bigint LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce(sum(CASE WHEN l.side=a.normal_side THEN l.amount_minor ELSE -l.amount_minor END),0)::bigint FROM cufs.ledger_accounts a JOIN cufs.posting_lines l ON (l.tenant_id,l.mode,l.account_id)=(a.tenant_id,a.mode,a.id)
  WHERE a.tenant_id=p_tenant AND a.mode=p_mode AND a.account_id=p_account
$$;
-- What the institutions have, next to what is owed from it. For customers' money and for the company's, in each currency.
CREATE VIEW cufs.account_positions WITH (security_invoker=true) AS
 SELECT a.tenant_id,a.mode,a.currency,CASE WHEN a.type='treasury' OR a.holds='company' THEN 'company' ELSE 'customer' END AS money,
  coalesce(sum(CASE l.side WHEN 'debit' THEN l.amount_minor ELSE -l.amount_minor END) FILTER (WHERE a.type='settlement'),0)::bigint AS held_minor,
  coalesce(sum(CASE l.side WHEN 'credit' THEN l.amount_minor ELSE -l.amount_minor END) FILTER (WHERE a.type<>'settlement'),0)::bigint AS owed_minor
  FROM cufs.financial_accounts a JOIN cufs.ledger_accounts x ON (x.tenant_id,x.mode,x.account_id)=(a.tenant_id,a.mode,a.id) LEFT JOIN cufs.posting_lines l ON (l.tenant_id,l.mode,l.account_id)=(x.tenant_id,x.mode,x.id)
  GROUP BY 1,2,3,4;

-- Two people decide about the company's money, about who holds money, and about letting a frozen account go. Stopping one is always possible at once.
CREATE FUNCTION cufs.change_needs_approval(p_type text,p_kind text) RETURNS boolean LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$ SELECT p_kind='unfreeze' OR (p_kind<>'freeze' AND p_type IN ('treasury','settlement')) $$;
-- The same for treasury money, and for a customer's money that a person of the team moves instead of the customer.
CREATE FUNCTION cufs.move_needs_approval(p_kind text,p_to_type text,p_by_app boolean) RETURNS boolean LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$ SELECT p_to_type='treasury' OR (p_kind='transfer' AND NOT p_by_app) $$;

CREATE FUNCTION cufs.guard_account_change() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE a cufs.financial_accounts%ROWTYPE;
BEGIN
 SELECT * INTO a FROM cufs.financial_accounts x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.account_id);
 IF TG_OP='UPDATE' THEN
  IF (to_jsonb(NEW)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])<>(to_jsonb(OLD)-ARRAY['state','checker','by_owner','decision_reason','decided_at']) OR OLD.state<>'approval_pending' OR NEW.state='approval_pending' OR NEW.checker IS NULL
  THEN RAISE EXCEPTION 'invalid account decision'; END IF;
 ELSIF NEW.state='rejected' OR NEW.checker IS NOT NULL OR (NEW.state='approval_pending')<>cufs.change_needs_approval(a.type,NEW.kind) THEN RAISE EXCEPTION 'invalid account change'; END IF;
 IF NEW.decided_at<>now() OR (NEW.checker=NEW.maker AND NOT NEW.by_owner) THEN RAISE EXCEPTION 'invalid account decision'; END IF;
 IF NEW.state<>'rejected' AND a.state IS DISTINCT FROM (CASE NEW.kind WHEN 'open' THEN 'approval_pending' WHEN 'unfreeze' THEN 'frozen' ELSE 'active' END) THEN RAISE EXCEPTION 'the account has another state'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.account_changes FOR EACH ROW EXECUTE FUNCTION cufs.guard_account_change();
CREATE FUNCTION cufs.guard_financial_account() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE v_kind text;
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'approval_pending' OR NOT EXISTS(SELECT 1 FROM cufs.currencies c WHERE c.code=NEW.currency AND c.state IN ('approved','test')) THEN RAISE EXCEPTION 'invalid new account'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['state','updated_at'])<>(to_jsonb(OLD)-ARRAY['state','updated_at']) THEN RAISE EXCEPTION 'immutable account'; END IF;
 v_kind:=CASE OLD.state||' '||NEW.state WHEN 'approval_pending active' THEN 'open' WHEN 'approval_pending rejected' THEN 'open' WHEN 'active frozen' THEN 'freeze' WHEN 'frozen active' THEN 'unfreeze' WHEN 'active closed' THEN 'close' END;
 IF NOT EXISTS(SELECT 1 FROM cufs.account_changes c WHERE (c.tenant_id,c.mode,c.account_id)=(NEW.tenant_id,NEW.mode,NEW.id) AND c.kind=v_kind AND c.decided_at=now() AND c.state=CASE NEW.state WHEN 'rejected' THEN 'rejected' ELSE 'approved' END)
 THEN RAISE EXCEPTION 'an account changes only with its reason'; END IF;
 IF NEW.state='closed' AND (cufs.account_balance(NEW.tenant_id,NEW.mode,NEW.id)<>0 OR EXISTS(SELECT 1 FROM cufs.account_moves m WHERE m.tenant_id=NEW.tenant_id AND m.mode=NEW.mode AND NEW.id IN (m.from_account,m.to_account) AND m.state='approval_pending'))
 THEN RAISE EXCEPTION 'an account with money is not closed'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.financial_accounts FOR EACH ROW EXECUTE FUNCTION cufs.guard_financial_account();
-- The other direction, at the end of the transaction: what was decided is also what the account shows, and an open account is in the books.
CREATE FUNCTION cufs.validate_account_change() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NEW.decided_at IS NOT NULL AND (NEW.state='approved' OR NEW.kind='open') AND NOT EXISTS(SELECT 1 FROM cufs.financial_accounts a WHERE (a.tenant_id,a.mode,a.id)=(NEW.tenant_id,NEW.mode,NEW.account_id)
  AND a.state=CASE WHEN NEW.state='rejected' THEN 'rejected' WHEN NEW.kind='freeze' THEN 'frozen' WHEN NEW.kind='close' THEN 'closed' ELSE 'active' END
  AND (a.state='rejected' OR EXISTS(SELECT 1 FROM cufs.ledger_accounts x WHERE (x.tenant_id,x.mode,x.account_id)=(a.tenant_id,a.mode,a.id) AND x.code='SIM_'||upper(a.type)||'_ACCOUNT')))
 THEN RAISE EXCEPTION 'account does not match its change'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE ON cufs.account_changes DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_account_change();
CREATE FUNCTION cufs.validate_new_account() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.account_changes c WHERE (c.tenant_id,c.mode,c.account_id)=(NEW.tenant_id,NEW.mode,NEW.id) AND c.kind='open') THEN RAISE EXCEPTION 'an account is opened with a reason'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT ON cufs.financial_accounts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_new_account();

CREATE FUNCTION cufs.guard_account_move() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE f cufs.financial_accounts%ROWTYPE; t cufs.financial_accounts%ROWTYPE;
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (to_jsonb(NEW)-ARRAY['state','checker','by_owner','decision_reason','decided_at'])<>(to_jsonb(OLD)-ARRAY['state','checker','by_owner','decision_reason','decided_at']) OR OLD.state<>'approval_pending' OR NEW.state='approval_pending' OR NEW.checker IS NULL
   OR NEW.decided_at<>now() OR (NEW.checker=NEW.maker AND NOT NEW.by_owner) THEN RAISE EXCEPTION 'invalid move decision'; END IF;
  RETURN NEW;
 END IF;
 SELECT * INTO f FROM cufs.financial_accounts x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.from_account);
 SELECT * INTO t FROM cufs.financial_accounts x WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.to_account);
 IF t.type='settlement' OR (NEW.kind='funding')<>(f.type='settlement') OR (coalesce(f.holds,CASE f.type WHEN 'treasury' THEN 'company' ELSE 'customer' END)='company')<>(t.type='treasury')
 THEN RAISE EXCEPTION 'these accounts do not go together'; END IF;
 IF NEW.state='rejected' OR NEW.checker IS NOT NULL OR (NEW.state='approval_pending')<>cufs.move_needs_approval(NEW.kind,t.type,NEW.by_app) OR NEW.decided_at<>now() THEN RAISE EXCEPTION 'invalid new move'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.account_moves FOR EACH ROW EXECUTE FUNCTION cufs.guard_account_move();
CREATE FUNCTION cufs.validate_account_move() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (SELECT m.state='succeeded' FROM cufs.account_moves m WHERE (m.tenant_id,m.mode,m.id)=(NEW.tenant_id,NEW.mode,NEW.id))<>EXISTS(SELECT 1 FROM cufs.postings p WHERE (p.tenant_id,p.mode,p.move_id)=(NEW.tenant_id,NEW.mode,NEW.id))
 THEN RAISE EXCEPTION 'account move does not match the ledger'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE ON cufs.account_moves DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_account_move();

-- Same as 028. A frozen account takes only money that really arrived, and a closed one takes nothing: not even with a correction.
CREATE OR REPLACE FUNCTION cufs.guard_posting_line() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE v_kind text; v_state text;
BEGIN
 SELECT p.kind INTO v_kind FROM cufs.postings p WHERE (p.tenant_id,p.mode,p.id)=(NEW.tenant_id,NEW.mode,NEW.posting_id) AND p.created_at=now();
 IF NOT FOUND THEN RAISE EXCEPTION 'a posting takes no more lines'; END IF;
 SELECT a.state INTO v_state FROM cufs.ledger_accounts x JOIN cufs.financial_accounts a ON (a.tenant_id,a.mode,a.id)=(x.tenant_id,x.mode,x.account_id) WHERE (x.tenant_id,x.mode,x.id)=(NEW.tenant_id,NEW.mode,NEW.account_id);
 IF v_state<>'active' AND NOT (v_state='frozen' AND v_kind='account_funding' AND NEW.side='credit') THEN RAISE EXCEPTION 'the account is not active'; END IF;
 RETURN NEW;
END $$;

-- Same as 028, with one currency for a whole posting, and moves between accounts.
CREATE OR REPLACE FUNCTION cufs.validate_posting(p_tenant uuid,p_mode text,p_posting uuid) RETURNS void LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE p cufs.postings%ROWTYPE; q cufs.ledger_requests%ROWTYPE; i cufs.intents%ROWTYPE; m cufs.account_moves%ROWTYPE; total record; taken numeric; expected text[]; shape text[];
BEGIN
 SELECT * INTO p FROM cufs.postings x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p_posting;
 SELECT count(*) AS n,coalesce(sum(l.amount_minor) FILTER (WHERE l.side='debit'),0) AS debits,coalesce(sum(l.amount_minor) FILTER (WHERE l.side='credit'),0) AS credits,
  count(*) FILTER (WHERE l.side='debit') AS froms,bool_and(CASE l.side WHEN 'debit' THEN a.code='SIM_MERCHANT_PAYABLE' ELSE a.code IN ('SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE') END) AS shares INTO total
  FROM cufs.posting_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting;
 IF total.n<2 OR total.debits<>total.credits THEN RAISE EXCEPTION 'unbalanced posting'; END IF;
 IF EXISTS(SELECT 1 FROM cufs.posting_lines l WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting AND l.currency<>p.currency) THEN RAISE EXCEPTION 'a posting has one currency'; END IF;
 IF p.kind='split' THEN
  SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p.payment_id;
  IF i.kind IS DISTINCT FROM 'payment' OR i.state<>'sandbox_confirmed' OR total.froms<>1 OR NOT total.shares THEN RAISE EXCEPTION 'invalid split'; END IF;
  SELECT coalesce(sum(CASE l.side WHEN 'debit' THEN l.amount_minor ELSE -l.amount_minor END),0) INTO taken FROM cufs.postings x JOIN cufs.posting_lines l ON (l.tenant_id,l.mode,l.posting_id)=(x.tenant_id,x.mode,x.id)
   JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.payment_id=i.id AND a.code='SIM_MERCHANT_PAYABLE';
  taken:=taken+coalesce(i.fee_minor,0)+(SELECT coalesce(sum(r.amount_minor),0) FROM cufs.intents r WHERE r.tenant_id=p_tenant AND r.mode=p_mode AND r.payment_id=i.id AND r.state IN ('approval_pending','approved','processing','succeeded'))
   +(SELECT coalesce(sum(d.amount_minor),0) FROM cufs.disputes d WHERE d.tenant_id=p_tenant AND d.mode=p_mode AND d.payment_id=i.id AND d.state NOT IN ('won','withdrawn'));
  IF taken>i.amount_minor THEN RAISE EXCEPTION 'shares exceed payment'; END IF;
 ELSIF p.move_id IS NOT NULL THEN
  -- From the one account to the other, exactly as it was asked for.
  SELECT * INTO m FROM cufs.account_moves x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p.move_id;
  IF m.state<>'succeeded' OR p.kind<>'account_'||m.kind OR p.currency<>m.currency OR total.n<>2 OR total.debits<>m.amount_minor
   OR EXISTS(SELECT 1 FROM cufs.posting_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting
    AND a.account_id IS DISTINCT FROM CASE l.side WHEN 'debit' THEN m.from_account ELSE m.to_account END) THEN RAISE EXCEPTION 'invalid account move'; END IF;
 ELSE
  SELECT * INTO q FROM cufs.ledger_requests x WHERE x.tenant_id=p_tenant AND x.mode=p_mode AND x.id=p.request_id;
  IF q.state<>'approved' OR (p.kind='reversal')<>(q.kind='reversal') OR q.reverses IS DISTINCT FROM p.reverses OR q.amount_minor<>total.debits OR q.currency<>p.currency THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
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
  WHERE l.tenant_id=p_tenant AND l.mode=p_mode AND l.posting_id=p_posting AND l.side='debit' AND a.code IN ('SIM_RECEIVER_PAYABLE','SIM_TAX_PAYABLE','SIM_RESERVE','SIM_UNEXPLAINED','SIM_PERSONAL_ACCOUNT','SIM_BUSINESS_ACCOUNT','SIM_AGENT_ACCOUNT','SIM_TREASURY_ACCOUNT') AND cufs.credit_of(p_tenant,p_mode,a.id)<0)
 THEN RAISE EXCEPTION 'not enough in the account'; END IF;
END $$;

-- Same as 028. The books are not closed while the money at the institutions is not the money that is owed.
CREATE OR REPLACE FUNCTION cufs.close_period(p_to date,p_actor text) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; v_from date; v_id uuid; n integer;
BEGIN
 t:=current_setting('cufs.tenant_id')::uuid;
 PERFORM pg_advisory_xact_lock(hashtextextended(t::text,28));
 IF p_to>=((now()-interval '10 minutes') AT TIME ZONE 'Africa/Lagos')::date THEN RETURN NULL; END IF;
 SELECT max(p.to_day)+1 INTO v_from FROM cufs.ledger_periods p WHERE p.tenant_id=t AND p.mode='sandbox';
 IF v_from IS NULL THEN SELECT min((l.created_at AT TIME ZONE 'Africa/Lagos')::date) INTO v_from FROM cufs.ledger_lines l WHERE l.tenant_id=t AND l.mode='sandbox'; END IF;
 IF v_from IS NULL OR v_from>p_to THEN RETURN NULL; END IF;
 SELECT count(DISTINCT l.entry_id) INTO n FROM cufs.ledger_lines l WHERE l.tenant_id=t AND l.mode='sandbox' AND (l.created_at AT TIME ZONE 'Africa/Lagos')::date BETWEEN v_from AND p_to;
 IF EXISTS(SELECT 1 FROM cufs.account_positions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.held_minor<>x.owed_minor) THEN RAISE EXCEPTION 'money held and money owed differ'; END IF;
 INSERT INTO cufs.ledger_periods(tenant_id,mode,from_day,to_day,entries,closed_by) VALUES(t,'sandbox',v_from,p_to,n,p_actor) RETURNING id INTO v_id;
 INSERT INTO cufs.ledger_period_balances(tenant_id,mode,period_id,account_id,opening_minor,debits_minor,credits_minor,closing_minor)
  SELECT t,'sandbox',v_id,x.account_id,x.opening,x.debits,x.credits,x.opening+x.debits-x.credits FROM (SELECT l.account_id,
   coalesce(sum(CASE l.side WHEN 'debit' THEN l.amount_minor ELSE -l.amount_minor END) FILTER (WHERE d.day<v_from),0)::bigint AS opening,
   coalesce(sum(l.amount_minor) FILTER (WHERE d.day>=v_from AND l.side='debit'),0)::bigint AS debits,coalesce(sum(l.amount_minor) FILTER (WHERE d.day>=v_from AND l.side='credit'),0)::bigint AS credits
   FROM cufs.ledger_lines l CROSS JOIN LATERAL (SELECT (l.created_at AT TIME ZONE 'Africa/Lagos')::date AS day) d WHERE l.tenant_id=t AND l.mode='sandbox' AND d.day<=p_to GROUP BY 1) x;
 RETURN v_id;
END $$;
