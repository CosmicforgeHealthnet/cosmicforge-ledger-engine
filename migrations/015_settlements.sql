-- A settlement pays out what a shop can use: confirmed payments that are due, after fees, less what open refunds
-- and transfers hold, plus what earlier settlements left behind. In the sandbox a person says that it was paid and
-- that the bank statement matches; nothing is sent. Batches that are not paid yet are worked out, not stored.
CREATE TABLE cufs.settlements (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 reference text NOT NULL CHECK(reference ~ '^STL-[0-9]{8}$'), due date NOT NULL,
 state text NOT NULL DEFAULT 'paid' CHECK(state IN ('paid','reconciled')),
 gross_minor bigint NOT NULL CHECK(gross_minor>0), fees_minor bigint NOT NULL CHECK(fees_minor>=0),
 refunds_minor bigint NOT NULL CHECK(refunds_minor>=0), transfers_minor bigint NOT NULL CHECK(transfers_minor>=0), earlier_minor bigint NOT NULL CHECK(earlier_minor>=0),
 amount_minor bigint NOT NULL CHECK(amount_minor>0), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'), payments integer NOT NULL CHECK(payments>0),
 bank_account_id uuid NOT NULL, paid_by text NOT NULL, paid_at timestamptz NOT NULL DEFAULT now(), matched_by text, matched_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,bank_account_id) REFERENCES cufs.bank_accounts(tenant_id,mode,id),
 CONSTRAINT settlements_sum CHECK(amount_minor=gross_minor-fees_minor-refunds_minor-transfers_minor+earlier_minor),
 CONSTRAINT settlements_matched CHECK(num_nonnulls(matched_by,matched_at)=CASE state WHEN 'paid' THEN 0 ELSE 2 END)
);
CREATE INDEX settlements_list ON cufs.settlements(tenant_id,mode,paid_at DESC,id DESC);
-- A payment is paid out once.
CREATE TABLE cufs.settlement_payments (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), payment_id uuid NOT NULL, settlement_id uuid NOT NULL,
 PRIMARY KEY(tenant_id,mode,payment_id), FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,settlement_id) REFERENCES cufs.settlements(tenant_id,mode,id)
);
CREATE INDEX settlement_payments_list ON cufs.settlement_payments(tenant_id,mode,settlement_id);
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['settlements','settlement_payments'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 END LOOP;
END $$;
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.settlements FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.settlement_payments FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- The ledger entry of a settlement belongs to no single payment.
ALTER TABLE cufs.journal ALTER COLUMN intent_id DROP NOT NULL, ADD COLUMN settlement_id uuid, DROP CONSTRAINT journal_entry_check,
 ADD CONSTRAINT journal_entry_check CHECK(entry IN ('payment','fee','settlement')),
 ADD CONSTRAINT journal_source CHECK(num_nonnulls(intent_id,settlement_id)=1 AND (entry='settlement')=(settlement_id IS NOT NULL)),
 ADD CONSTRAINT journal_settlement_once UNIQUE(tenant_id,mode,settlement_id),
 ADD CONSTRAINT journal_settlement_fk FOREIGN KEY(tenant_id,mode,settlement_id) REFERENCES cufs.settlements(tenant_id,mode,id);

CREATE FUNCTION cufs.guard_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'paid' OR NEW.paid_at<>now() THEN RAISE EXCEPTION 'a new settlement was just paid'; END IF;
  RETURN NEW;
 END IF;
 IF OLD.state<>'paid' OR NEW.state<>'reconciled' OR (to_jsonb(NEW)-ARRAY['state','matched_by','matched_at'])<>(to_jsonb(OLD)-ARRAY['state','matched_by','matched_at'])
 THEN RAISE EXCEPTION 'immutable settlement'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.settlements FOR EACH ROW EXECUTE FUNCTION cufs.guard_settlement();
CREATE FUNCTION cufs.guard_settlement_payment() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.settlements s WHERE (s.tenant_id,s.mode,s.id)=(NEW.tenant_id,NEW.mode,NEW.settlement_id) AND s.paid_at=now())
 THEN RAISE EXCEPTION 'a paid settlement takes no more payments'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT ON cufs.settlement_payments FOR EACH ROW EXECUTE FUNCTION cufs.guard_settlement_payment();

-- At the end of the transaction: the figures are those of its payments, the ledger has the same amount, the bank
-- account is approved, and what open refunds and transfers hold was not paid out.
CREATE FUNCTION cufs.validate_settlement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE found record; held bigint; payable bigint;
BEGIN
 SELECT count(*) AS n,coalesce(sum(i.amount_minor),0) AS gross,coalesce(sum(i.fee_minor),0) AS fees,coalesce(bool_and(i.kind='payment' AND i.state='sandbox_confirmed'),false) AS good INTO found
  FROM cufs.settlement_payments p JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(p.tenant_id,p.mode,p.payment_id)
  WHERE p.tenant_id=NEW.tenant_id AND p.mode=NEW.mode AND p.settlement_id=NEW.id;
 IF NOT found.good OR (found.n,found.gross,found.fees) IS DISTINCT FROM (NEW.payments::bigint,NEW.gross_minor::numeric,NEW.fees_minor::numeric) THEN RAISE EXCEPTION 'settlement does not match its payments'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.journal j WHERE j.tenant_id=NEW.tenant_id AND j.mode=NEW.mode AND j.settlement_id=NEW.id) THEN RAISE EXCEPTION 'settlement is not in the ledger'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_accounts b WHERE b.tenant_id=NEW.tenant_id AND b.mode=NEW.mode AND b.id=NEW.bank_account_id AND b.state='approved') THEN RAISE EXCEPTION 'settlement needs an approved bank account'; END IF;
 SELECT coalesce(sum(amount_minor),0) INTO held FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND kind IN ('refund','transfer') AND state IN ('approval_pending','approved');
 SELECT coalesce(sum(CASE WHEN a.id=j.credit_account THEN j.amount_minor ELSE -j.amount_minor END),0) INTO payable
  FROM cufs.ledger_accounts a JOIN cufs.journal j ON j.tenant_id=a.tenant_id AND j.mode=a.mode AND a.id IN (j.credit_account,j.debit_account)
  WHERE a.tenant_id=NEW.tenant_id AND a.mode=NEW.mode AND a.code='SIM_MERCHANT_PAYABLE';
 IF payable<held THEN RAISE EXCEPTION 'settlement pays out money that is held'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT ON cufs.settlements DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_settlement();
-- Same rules as 013, and a settlement takes money from what the merchant has.
CREATE OR REPLACE FUNCTION cufs.validate_journal() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.intents%ROWTYPE; d text; c text; paid bigint;
BEGIN
 SELECT code INTO d FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.debit_account;
 SELECT code INTO c FROM cufs.ledger_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.credit_account;
 IF NEW.entry='settlement' THEN
  SELECT amount_minor INTO paid FROM cufs.settlements WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.settlement_id;
  IF (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_CLEARING',paid) THEN RAISE EXCEPTION 'invalid journal'; END IF;
  RETURN NULL;
 END IF;
 SELECT * INTO r FROM cufs.intents WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.intent_id;
 IF r.state IS DISTINCT FROM 'sandbox_confirmed' OR (NEW.entry='payment' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_CLEARING','SIM_MERCHANT_PAYABLE',r.amount_minor))
  OR (NEW.entry='fee' AND (d,c,NEW.amount_minor) IS DISTINCT FROM ('SIM_MERCHANT_PAYABLE','SIM_FEE_INCOME',r.fee_minor))
 THEN RAISE EXCEPTION 'invalid journal'; END IF;
 RETURN NULL;
END $$;

-- For the worker: tells every owner, except the one who did it.
CREATE FUNCTION cufs.notify_settlement(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT p.id,p_tenant,p_event,'payments','Settlement paid',x.amount||' was paid out to '||x.account||' for '||t.name||'. This is a test, so no real money moved.',
  '/finance/settlements?record='||s.id||'&shop='||p_tenant,
  jsonb_build_object('tag','Paid','tone','good','amount',x.amount,'button','View settlement','facts',jsonb_build_array(jsonb_build_array('Settlement',s.reference),jsonb_build_array('Bank account',x.account),jsonb_build_array('Shop',t.name))),
  CASE WHEN cufs.wants_email(p.id,'payments') THEN 'queued' ELSE 'off' END
 FROM cufs.outbox o JOIN cufs.settlements s ON s.tenant_id=o.tenant_id AND s.mode=o.mode AND s.id=o.aggregate_id
 JOIN cufs.bank_accounts b ON b.tenant_id=s.tenant_id AND b.mode=s.mode AND b.id=s.bank_account_id JOIN cufs.tenants t ON t.id=s.tenant_id AND t.active
 CROSS JOIN LATERAL (SELECT '₦'||to_char(s.amount_minor/100.0,'FM999,999,999,999,990.00'),b.bank||' ···· '||b.last4) x(amount,account)
 JOIN cufs.memberships m ON m.tenant_id=s.tenant_id AND m.issuer='cosmicforge-pay' AND m.active AND m.role='owner' AND cufs.actor_of(m.issuer,m.subject)<>s.paid_by
 JOIN cufs.accounts p ON p.id::text=m.subject AND p.active
 WHERE o.tenant_id=p_tenant AND o.mode='sandbox' AND o.id=p_event AND o.event_type='settlement.paid'
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued'
$$;
REVOKE ALL ON FUNCTION cufs.notify_settlement(uuid,uuid) FROM PUBLIC;
