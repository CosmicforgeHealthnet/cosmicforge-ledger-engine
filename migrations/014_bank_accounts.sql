-- The bank accounts that may receive a shop's settlements. Test details only, and of the number
-- only the last four digits are kept. An account counts after somebody approved it.
CREATE TABLE cufs.bank_accounts (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 bank text NOT NULL CHECK(length(bank) BETWEEN 2 AND 60 AND bank !~ '[0-9]{5}'), holder text NOT NULL CHECK(length(holder) BETWEEN 2 AND 100 AND holder !~ '[0-9]{5}'),
 last4 text NOT NULL CHECK(last4 ~ '^[0-9]{4}$'), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'),
 state text NOT NULL DEFAULT 'in_review' CHECK(state IN ('in_review','approved','rejected')),
 is_default boolean NOT NULL DEFAULT false CHECK(state='approved' OR NOT is_default),
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(tenant_id,mode,id)
);
-- People only ever see the bank and four digits, so two accounts must not look the same.
CREATE UNIQUE INDEX bank_accounts_once ON cufs.bank_accounts(tenant_id,mode,lower(bank),last4) WHERE state<>'rejected';
CREATE UNIQUE INDEX bank_accounts_default ON cufs.bank_accounts(tenant_id,mode) WHERE is_default;

-- Every addition and every change of the default is asked for, and decided once.
CREATE TABLE cufs.bank_requests (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(), account_id uuid NOT NULL,
 kind text NOT NULL CHECK(kind IN ('add','default')), state text NOT NULL DEFAULT 'in_review' CHECK(state IN ('in_review','approved','rejected')),
 maker text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 checker text, by_owner boolean NOT NULL DEFAULT false, reason text CHECK(length(reason) BETWEEN 1 AND 500), decided_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,account_id) REFERENCES cufs.bank_accounts(tenant_id,mode,id),
 CONSTRAINT bank_requests_decided CHECK(CASE state WHEN 'in_review' THEN num_nonnulls(checker,reason,decided_at)=0 AND NOT by_owner ELSE num_nonnulls(checker,reason,decided_at)=3 END),
 CONSTRAINT bank_requests_separate CHECK(checker<>maker OR by_owner)
);
CREATE UNIQUE INDEX bank_requests_add ON cufs.bank_requests(tenant_id,mode,account_id) WHERE kind='add';
CREATE UNIQUE INDEX bank_requests_default ON cufs.bank_requests(tenant_id,mode) WHERE kind='default' AND state='in_review';
CREATE INDEX bank_requests_list ON cufs.bank_requests(tenant_id,mode,created_at DESC,id DESC);

DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['bank_accounts','bank_requests'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;

CREATE FUNCTION cufs.guard_bank_account() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'in_review' THEN RAISE EXCEPTION 'a new bank account waits for approval'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.bank,NEW.holder,NEW.last4,NEW.currency,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.bank,OLD.holder,OLD.last4,OLD.currency,OLD.created_at) THEN RAISE EXCEPTION 'immutable bank account'; END IF;
 IF NEW.state<>OLD.state AND OLD.state<>'in_review' THEN RAISE EXCEPTION 'bank account already decided'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.bank_accounts FOR EACH ROW EXECUTE FUNCTION cufs.guard_bank_account();
CREATE FUNCTION cufs.guard_bank_request() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'in_review' THEN RAISE EXCEPTION 'a new request waits for approval'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.account_id,NEW.kind,NEW.maker,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.account_id,OLD.kind,OLD.maker,OLD.created_at) THEN RAISE EXCEPTION 'immutable bank request'; END IF;
 IF OLD.state<>'in_review' OR NEW.state='in_review' OR NEW.decided_at<>now() THEN RAISE EXCEPTION 'invalid bank request decision'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.bank_requests FOR EACH ROW EXECUTE FUNCTION cufs.guard_bank_request();

-- At the end of a transaction: an account has the state that its request got, a shop with approved accounts has
-- one default, and an account only becomes the default by an approval in this same transaction.
CREATE FUNCTION cufs.validate_bank_account() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE a cufs.bank_accounts%ROWTYPE; approved integer; defaults integer;
BEGIN
 SELECT * INTO a FROM cufs.bank_accounts WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.id;
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_requests q WHERE (q.tenant_id,q.mode,q.account_id)=(a.tenant_id,a.mode,a.id) AND q.kind='add' AND q.state=a.state)
 THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
 SELECT count(*),count(*) FILTER (WHERE is_default) INTO approved,defaults FROM cufs.bank_accounts b WHERE b.tenant_id=a.tenant_id AND b.mode=a.mode AND b.state='approved';
 IF approved>0 AND defaults<>1 THEN RAISE EXCEPTION 'a shop needs one default bank account'; END IF;
 IF a.is_default AND (TG_OP='INSERT' OR NOT OLD.is_default) AND NOT EXISTS(SELECT 1 FROM cufs.bank_requests q
  WHERE (q.tenant_id,q.mode,q.account_id)=(a.tenant_id,a.mode,a.id) AND q.state='approved' AND q.decided_at=now() AND (q.kind='default' OR approved=1))
 THEN RAISE EXCEPTION 'the default bank account needs approval'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE ON cufs.bank_accounts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_bank_account();
-- The other direction: an approved or rejected request was also carried out.
CREATE FUNCTION cufs.validate_bank_request() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE q cufs.bank_requests%ROWTYPE; a cufs.bank_accounts%ROWTYPE;
BEGIN
 SELECT * INTO q FROM cufs.bank_requests WHERE tenant_id=NEW.tenant_id AND mode=NEW.mode AND id=NEW.id;
 SELECT * INTO a FROM cufs.bank_accounts WHERE tenant_id=q.tenant_id AND mode=q.mode AND id=q.account_id;
 IF (q.kind='add' AND a.state<>q.state) OR (q.kind='default' AND (a.state<>'approved' OR (q.state='approved' AND q.decided_at=now() AND NOT a.is_default)))
 THEN RAISE EXCEPTION 'bank request does not match its account'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT OR UPDATE ON cufs.bank_requests DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_bank_request();

-- For the worker. Asks everybody who can decide. A decision goes to the person who asked and to every owner,
-- because it says where the shop's money will go. Nobody is told what they did themselves.
CREATE FUNCTION cufs.notify_bank(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; q cufs.bank_requests%ROWTYPE; a cufs.bank_accounts%ROWTYPE; shop text; account text; asking boolean; v_title text; v_body text;
BEGIN
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event AND x.event_type IN ('bank.requested','bank.approved','bank.rejected');
 SELECT * INTO q FROM cufs.bank_requests x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
 SELECT * INTO a FROM cufs.bank_accounts x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=q.account_id;
 SELECT t.name INTO shop FROM cufs.tenants t WHERE t.id=p_tenant AND t.active;
 IF a.id IS NULL OR shop IS NULL THEN RETURN; END IF;
 asking:=o.event_type='bank.requested';
 -- Already decided while this job waited.
 IF asking AND q.state<>'in_review' THEN RETURN; END IF;
 account:=a.bank||' ···· '||a.last4;
 IF asking THEN
  v_title:=CASE q.kind WHEN 'add' THEN 'A bank account needs your approval' ELSE 'A new settlement account needs your approval' END;
  v_body:=CASE q.kind WHEN 'add' THEN 'Someone wants to add '||account||' to '||shop||'.' ELSE 'Someone wants '||shop||' to receive its settlements in '||account||'.' END;
 ELSIF q.kind='add' THEN
  v_title:='Bank account '||q.state; v_body:='The bank account '||account||' at '||shop||' was '||q.state||'.';
 ELSE
  v_title:=CASE q.state WHEN 'approved' THEN 'Settlement account changed' ELSE 'Settlement account not changed' END;
  v_body:=CASE q.state WHEN 'approved' THEN shop||' will receive its settlements in '||account||'.' ELSE 'The request to receive settlements of '||shop||' in '||account||' was rejected.' END;
 END IF;
 RETURN QUERY INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT p.id,p_tenant,p_event,v.topic,v_title,v_body,'/finance/settlement-accounts?record='||a.id||'&shop='||p_tenant,
  jsonb_build_object('tag',CASE WHEN asking THEN 'Waiting for you' ELSE initcap(q.state) END,'tone',CASE WHEN asking THEN 'waiting' WHEN q.state='approved' THEN 'good' ELSE 'bad' END,
   'button',CASE WHEN asking THEN 'Review request' ELSE 'View settlement accounts' END,
   'facts',jsonb_build_array(jsonb_build_array('Bank account',account),jsonb_build_array('Account name',a.holder),jsonb_build_array('Shop',shop))),
  CASE WHEN cufs.wants_email(p.id,v.topic) THEN 'queued' ELSE 'off' END
 FROM (SELECT CASE WHEN asking THEN 'approvals' ELSE 'decisions' END) v(topic) CROSS JOIN cufs.memberships m JOIN cufs.accounts p ON p.id::text=m.subject AND p.active
 CROSS JOIN LATERAL (SELECT cufs.actor_of(m.issuer,m.subject)) w(actor)
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND CASE WHEN asking THEN m.role IN ('owner','checker') AND w.actor<>q.maker
  ELSE (m.role='owner' OR w.actor=q.maker) AND w.actor<>q.checker END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
REVOKE ALL ON FUNCTION cufs.notify_bank(uuid,uuid) FROM PUBLIC;
