-- What providers tell us. A message is checked and saved once before it is answered, and handled afterwards.
-- It is never proof: about a request it only makes us ask the provider sooner, and money that came in is booked from the provider's own answer.
-- Expand step: the previous release receives nothing and is not changed. Still sandbox only.
CREATE TABLE cufs.provider_messages (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), provider text NOT NULL REFERENCES cufs.providers(code), event_id text NOT NULL CHECK(length(event_id) BETWEEN 1 AND 200),
 -- request: about something we asked for, by our key. credit: money came in, by the provider's reference. other: nothing we use.
 kind text NOT NULL CHECK(kind IN ('request','credit','other')), about text NOT NULL CHECK(length(about)<=200 AND (about<>'' OR kind='other')),
 status text NOT NULL CHECK(status IN ('succeeded','failed','unknown')), amount_minor bigint CHECK(amount_minor>0), currency text CHECK(currency ~ '^[A-Z]{3}$'),
 happened_at timestamptz, signed_at timestamptz NOT NULL,
 digest text NOT NULL CHECK(digest ~ '^[0-9a-f]{64}$'), -- of the message as it came; the message itself may hold a customer's details, so it is not kept
 copies integer NOT NULL DEFAULT 1 CHECK(copies>0), received_at timestamptz NOT NULL DEFAULT now(), next_try_at timestamptz NOT NULL DEFAULT now(), tries integer NOT NULL DEFAULT 0,
 -- set_aside: it fits nothing, and why. A person looks at it.
 state text NOT NULL DEFAULT 'received' CHECK(state IN ('received','done','set_aside')), why text, shop_id uuid REFERENCES cufs.tenants(id), handled_at timestamptz,
 UNIQUE(provider,event_id), CHECK((state='received')=(handled_at IS NULL)), CHECK((state='set_aside')=(why IS NOT NULL)),
 CHECK(why IN ('unknown_request','moved_request','contradiction','wrong_amount','wrong_currency','unknown_account','not_confirmed','provider_stopped'))
);
CREATE INDEX provider_messages_open ON cufs.provider_messages(next_try_at) WHERE state='received';
CREATE INDEX provider_messages_time ON cufs.provider_messages(received_at DESC);
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.provider_messages FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.guard_provider_message() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.id,NEW.provider,NEW.event_id,NEW.kind,NEW.about,NEW.status,NEW.amount_minor,NEW.currency,NEW.happened_at,NEW.signed_at,NEW.digest,NEW.received_at) IS DISTINCT FROM
  (OLD.id,OLD.provider,OLD.event_id,OLD.kind,OLD.about,OLD.status,OLD.amount_minor,OLD.currency,OLD.happened_at,OLD.signed_at,OLD.digest,OLD.received_at) THEN RAISE EXCEPTION 'immutable provider message'; END IF;
 IF OLD.state<>'received' AND (NEW.state,NEW.why,NEW.shop_id,NEW.handled_at) IS DISTINCT FROM (OLD.state,OLD.why,OLD.shop_id,OLD.handled_at) THEN RAISE EXCEPTION 'this provider message was handled'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.provider_messages FOR EACH ROW EXECUTE FUNCTION cufs.guard_provider_message();
-- Money that came in, once for each reference of the provider, however many messages tell of it.
CREATE TABLE cufs.provider_credits (
 provider text NOT NULL REFERENCES cufs.providers(code), reference text NOT NULL CHECK(length(reference) BETWEEN 1 AND 200), message_id uuid NOT NULL REFERENCES cufs.provider_messages(id),
 shop_id uuid NOT NULL REFERENCES cufs.tenants(id), session_id uuid NOT NULL, amount_minor bigint NOT NULL CHECK(amount_minor>0), currency text NOT NULL REFERENCES cufs.currencies(code),
 booked_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(provider,reference)
);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.provider_credits FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Saves a message whose signature is right. The same one again changes nothing but the count; the same number with other words is refused.
CREATE FUNCTION cufs.receive_message(p_provider text,p_event text,p_kind text,p_about text,p_status text,p_amount bigint,p_currency text,p_happened timestamptz,p_signed timestamptz,p_digest text)
 RETURNS TABLE(id uuid,news boolean) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE m cufs.provider_messages%ROWTYPE;
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.providers p WHERE p.code=p_provider) THEN RAISE EXCEPTION 'no such provider' USING ERRCODE='CF024'; END IF;
 INSERT INTO cufs.provider_messages AS g(provider,event_id,kind,about,status,amount_minor,currency,happened_at,signed_at,digest,state,handled_at)
  VALUES(p_provider,p_event,p_kind,p_about,p_status,p_amount,p_currency,p_happened,p_signed,p_digest,CASE p_kind WHEN 'other' THEN 'done' ELSE 'received' END,CASE p_kind WHEN 'other' THEN now() END)
  ON CONFLICT(provider,event_id) DO UPDATE SET copies=g.copies+1 RETURNING g.* INTO m;
 IF m.digest<>p_digest THEN RAISE EXCEPTION 'another message had this number' USING ERRCODE='CF023'; END IF;
 RETURN QUERY SELECT m.id,m.copies=1;
END $$;
CREATE FUNCTION cufs.end_message(p_id uuid,p_why text,p_shop uuid) RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.provider_messages m SET state=CASE WHEN p_why IS NULL THEN 'done' ELSE 'set_aside' END,why=p_why,shop_id=p_shop,handled_at=now() WHERE m.id=p_id AND m.state='received'
$$;
-- A message about one of our requests. It decides nothing: a request that is still open is made due, so that its provider is asked now.
-- The row says what the worker does next. wait above zero: somebody may be asking at this moment, so look again then.
CREATE FUNCTION cufs.handle_message(p_id uuid) RETURNS TABLE(job text,shop uuid,id uuid,step integer,wait integer) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE m cufs.provider_messages%ROWTYPE; r cufs.provider_requests%ROWTYPE; s cufs.plan_steps%ROWTYPE; at timestamptz; why text; v_job text; v_id uuid; v_step integer;
 -- Whoever takes a request has it for a minute, so a later time means that nobody has it.
 taken constant interval := interval '1 minute';
BEGIN
 SELECT * INTO m FROM cufs.provider_messages g WHERE g.id=p_id AND g.state='received' AND g.kind='request' FOR UPDATE;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT * INTO r FROM cufs.provider_requests q WHERE q.key=m.about AND q.provider=m.provider ORDER BY (q.state<>'moved') DESC,q.started_at DESC LIMIT 1;
 why:=CASE WHEN r.id IS NULL THEN 'unknown_request'
  WHEN m.amount_minor<>r.amount_minor THEN 'wrong_amount' WHEN m.currency<>r.currency THEN 'wrong_currency'
  -- It said that the request never came, or the customer gave up; now it says that it was carried out.
  WHEN r.state IN ('moved','abandoned') AND m.status='succeeded' THEN 'moved_request'
  WHEN r.state IN ('succeeded','failed') AND m.status IN ('succeeded','failed') AND m.status<>r.state THEN 'contradiction' END;
 IF why IS NOT NULL OR r.state<>'open' THEN PERFORM cufs.end_message(m.id,why,r.shop_id); RETURN; END IF;
 IF r.capability='card' THEN -- the API asks about these
  UPDATE cufs.provider_requests q SET next_ask_at=now() WHERE q.id=r.id AND q.next_ask_at>now()+taken;
  PERFORM cufs.end_message(m.id,NULL,r.shop_id); RETURN;
 END IF;
 PERFORM set_config('cufs.tenant_id',r.shop_id::text,true),set_config('cufs.mode','sandbox',true);
 IF r.capability='settlement' THEN
  v_job:='settle'; v_id:=r.key::uuid;
  SELECT x.next_try_at INTO at FROM cufs.settlements x WHERE x.tenant_id=r.shop_id AND x.mode='sandbox' AND x.id=v_id AND x.state='processing' FOR UPDATE;
  IF at>now()+taken THEN UPDATE cufs.settlements x SET next_try_at=now() WHERE x.tenant_id=r.shop_id AND x.mode='sandbox' AND x.id=v_id; END IF;
 ELSIF r.capability='return' THEN
  v_job:='undo';
  SELECT * INTO s FROM cufs.plan_steps x WHERE x.tenant_id=r.shop_id AND x.mode='sandbox' AND x.intent_id=split_part(r.key,'-return',1)::uuid AND x.state='undoing' FOR UPDATE;
  at:=s.undo_next_at; v_id:=s.plan_id; v_step:=s.step;
  IF at>now()+taken THEN UPDATE cufs.plan_steps x SET undo_next_at=now() WHERE x.tenant_id=r.shop_id AND x.mode='sandbox' AND x.plan_id=s.plan_id AND x.step=s.step; END IF;
 ELSE
  v_job:='execute'; v_id:=r.key::uuid;
  SELECT x.next_try_at INTO at FROM cufs.executions x WHERE x.tenant_id=r.shop_id AND x.mode='sandbox' AND x.intent_id=v_id AND x.state='processing' FOR UPDATE;
  IF at>now()+taken THEN UPDATE cufs.executions x SET next_try_at=now() WHERE x.tenant_id=r.shop_id AND x.mode='sandbox' AND x.intent_id=v_id; END IF;
 END IF;
 IF at>now() AND at<=now()+taken THEN RETURN QUERY SELECT v_job,r.shop_id,v_id,v_step,ceil(extract(epoch FROM at-now()))::integer; RETURN; END IF;
 PERFORM cufs.end_message(m.id,NULL,r.shop_id);
 IF at IS NOT NULL THEN RETURN QUERY SELECT v_job,r.shop_id,v_id,v_step,0; END IF;
END $$;
-- Messages about money that came in, that are due. Whoever gets one has a minute for it, and after each try it waits longer.
CREATE FUNCTION cufs.due_credits(p_limit integer) RETURNS TABLE(id uuid,provider text,reference text,status text,amount_minor bigint,currency text,received_at timestamptz,stopped boolean)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.provider_messages m SET tries=m.tries+1,next_try_at=now()+least(interval '1 minute'*power(2,least(m.tries,6)),interval '1 hour')
 WHERE m.id IN (SELECT x.id FROM cufs.provider_messages x WHERE x.kind='credit' AND x.state='received' AND x.next_try_at<=now() ORDER BY x.next_try_at LIMIT least(p_limit,100) FOR UPDATE SKIP LOCKED)
 RETURNING m.id,m.provider,m.about,m.status,m.amount_minor,m.currency,m.received_at,(SELECT p.state='stopped' FROM cufs.providers p WHERE p.code=m.provider)
$$;
-- Whose account it is: the checkout that this provider gave the number to. No row: nobody's, or not clear.
CREATE FUNCTION cufs.credit_target(p_provider text,p_account text) RETURNS TABLE(shop uuid,session uuid) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT (array_agg(q.shop_id))[1],(array_agg(q.key))[1]::uuid FROM cufs.provider_requests q WHERE q.provider=p_provider AND q.capability='receive' AND q.state='succeeded' AND q.reference=p_account HAVING count(*)=1
$$;
CREATE INDEX provider_requests_account ON cufs.provider_requests(provider,reference) WHERE capability='receive';
-- In the same transaction as the money itself. False: this money was booked before, so the caller books nothing.
CREATE FUNCTION cufs.book_credit(p_message uuid,p_shop uuid,p_session uuid,p_amount bigint,p_currency text) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE m cufs.provider_messages%ROWTYPE; news boolean;
BEGIN
 SELECT * INTO m FROM cufs.provider_messages g WHERE g.id=p_message AND g.kind='credit' AND g.state='received' FOR UPDATE;
 IF NOT FOUND THEN RETURN false; END IF;
 INSERT INTO cufs.provider_credits(provider,reference,message_id,shop_id,session_id,amount_minor,currency) VALUES(m.provider,m.about,m.id,p_shop,p_session,p_amount,p_currency) ON CONFLICT DO NOTHING;
 news:=FOUND;
 PERFORM cufs.end_message(m.id,NULL,p_shop);
 RETURN news;
END $$;
-- The newest messages, for the operator and for staff. An empty state means all.
CREATE FUNCTION cufs.message_report(p_state text) RETURNS TABLE(id uuid,provider text,event_id text,kind text,about text,status text,amount_minor bigint,currency text,state text,why text,copies integer,shop_id uuid,digest text,happened_at timestamptz,received_at timestamptz,handled_at timestamptz)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT m.id,m.provider,m.event_id,m.kind,m.about,m.status,m.amount_minor,m.currency,m.state,m.why,m.copies,m.shop_id,m.digest,m.happened_at,m.received_at,m.handled_at
 FROM cufs.provider_messages m WHERE p_state='' OR m.state=p_state ORDER BY m.received_at DESC,m.id LIMIT 100
$$;
CREATE FUNCTION cufs.staff_messages(p_session text,p_state text) RETURNS TABLE(id uuid,provider text,event_id text,kind text,about text,status text,amount_minor bigint,currency text,state text,why text,copies integer,shop_id uuid,digest text,happened_at timestamptz,received_at timestamptz,handled_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['treasury_maker','treasury_checker','compliance','auditor','security_admin'],false);
 RETURN QUERY SELECT * FROM cufs.message_report(p_state);
END $$;

-- Same as 041, but a message that waits also ties us to its provider.
CREATE OR REPLACE FUNCTION cufs.provider_ties(p_provider text) RETURNS TABLE(in_flight bigint,unsettled bigint,disputed bigint) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n bigint; m bigint;
BEGIN
 SELECT count(*) INTO in_flight FROM cufs.provider_requests q WHERE q.provider=p_provider AND q.state IN ('open','code');
 in_flight:=in_flight+(SELECT count(*) FROM cufs.provider_messages g WHERE g.provider=p_provider AND g.state='received');
 unsettled:=0; disputed:=0;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT DISTINCT q.shop_id FROM cufs.provider_requests q WHERE q.provider=p_provider AND q.state='succeeded' AND q.capability IN ('card','receive') LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  SELECT count(*) FILTER (WHERE NOT EXISTS(SELECT 1 FROM cufs.settlement_payments sp JOIN cufs.settlements s ON (s.tenant_id,s.mode,s.id)=(sp.tenant_id,sp.mode,sp.settlement_id) AND s.state IN ('paid','reconciled')
     WHERE (sp.tenant_id,sp.mode,sp.payment_id)=(i.tenant_id,i.mode,i.id))),
   count(*) FILTER (WHERE EXISTS(SELECT 1 FROM cufs.disputes d WHERE (d.tenant_id,d.mode,d.payment_id)=(i.tenant_id,i.mode,i.id) AND d.closed_at IS NULL)) INTO n,m
   FROM cufs.intents i WHERE i.tenant_id=t AND i.mode='sandbox' AND i.state='sandbox_confirmed'
   AND i.id IN (SELECT q.payment_id FROM cufs.provider_requests q WHERE q.shop_id=t AND q.provider=p_provider AND q.state='succeeded' AND q.capability=CASE i.channel WHEN 'card' THEN 'card' ELSE 'receive' END);
  unsettled:=unsettled+n; disputed:=disputed+m;
 END LOOP;
 RETURN NEXT;
END $$;
ALTER TABLE cufs.alerts DROP CONSTRAINT alerts_kind_check, ADD CONSTRAINT alerts_kind_check CHECK(kind IN
 ('unanswered_payout','unanswered_settlement','unanswered_return','not_moving','plan_needs_attention','held_payment','failed_job','backup_old','unanswered_payment','provider_down','provider_message'));
-- Same as 041, plus messages from providers that nobody could use.
CREATE OR REPLACE FUNCTION cufs.due_alerts(p_tries integer,p_age interval,p_backup_age interval) RETURNS TABLE(kind text,how_many bigint,since timestamptz,examples text[])
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE t uuid; last_told timestamptz;
BEGIN
 LOCK TABLE cufs.alerts IN SHARE ROW EXCLUSIVE MODE; -- one look at a time
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  INSERT INTO cufs.alerts(kind,subject)
   -- The provider was asked again and again and gave no final answer.
   SELECT 'unanswered_payout',x.intent_id::text FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.attempts>=p_tries
   UNION SELECT 'unanswered_settlement',s.id::text FROM cufs.settlements s WHERE s.tenant_id=t AND s.mode='sandbox' AND s.state='processing' AND s.attempts>=p_tries
   UNION SELECT 'unanswered_return',s.plan_id||'/'||s.step FROM cufs.plan_steps s JOIN cufs.plans p ON (p.tenant_id,p.mode,p.id)=(s.tenant_id,s.mode,s.plan_id)
    WHERE s.tenant_id=t AND s.mode='sandbox' AND p.state='undoing' AND s.state='undoing' AND s.undo_attempts>=p_tries
   -- Nobody works on it, although lost jobs are picked up again within minutes.
   UNION SELECT 'not_moving',i.id::text FROM cufs.intents i WHERE i.tenant_id=t AND i.mode='sandbox' AND i.state='approved' AND i.updated_at<now()-p_age AND coalesce(cufs.sent_later(t,i.id)<now()-p_age,true)
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE (s.tenant_id,s.mode,s.intent_id)=(i.tenant_id,i.mode,i.id) AND s.state='waiting')
    AND NOT EXISTS(SELECT 1 FROM cufs.risk_checks c WHERE (c.tenant_id,c.mode,c.intent_id)=(i.tenant_id,i.mode,i.id) AND (c.state='in_review' OR (c.state<>'allowed' AND c.checked_at>now()-p_age-interval '1 hour')))
   UNION SELECT 'not_moving',x.intent_id::text FROM cufs.executions x WHERE x.tenant_id=t AND x.mode='sandbox' AND x.state='processing' AND x.next_try_at<now()-p_age
   UNION SELECT 'not_moving',s.id::text FROM cufs.settlements s WHERE s.tenant_id=t AND s.mode='sandbox' AND s.state='processing' AND coalesce(s.next_try_at,s.started_at)<now()-p_age
   -- A plan whose step waits for an answer or a decision is told about by that step.
   UNION SELECT 'not_moving',p.id::text FROM cufs.plans p WHERE p.tenant_id=t AND p.mode='sandbox' AND p.state IN ('running','undoing') AND p.updated_at<now()-p_age
    AND NOT EXISTS(SELECT 1 FROM cufs.plan_steps s LEFT JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id)
     WHERE (s.tenant_id,s.mode,s.plan_id)=(p.tenant_id,p.mode,p.id) AND ((s.state='undoing' AND s.undo_next_at>now()-p_age) OR (s.state='running' AND i.state IN ('approved','processing'))))
   -- Part of the money could not be brought back. That state is final, so it is news for one day.
   UNION SELECT 'plan_needs_attention',p.id::text FROM cufs.plans p WHERE p.tenant_id=t AND p.mode='sandbox' AND p.state='needs_attention' AND p.updated_at>now()-interval '1 day'
   UNION SELECT 'held_payment',c.intent_id::text FROM cufs.risk_checks c WHERE c.tenant_id=t AND c.mode='sandbox' AND c.state='in_review'
    AND EXISTS(SELECT 1 FROM cufs.intents i WHERE (i.tenant_id,i.mode,i.id)=(c.tenant_id,c.mode,c.intent_id) AND i.state='approved')
  ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 END LOOP;
 INSERT INTO cufs.alerts(kind,subject)
  SELECT 'failed_job',j.kind||' '||j.id FROM public.river_job j WHERE j.state='discarded' AND j.finalized_at>now()-interval '1 day'
  -- Before the first backup, the clock starts when this layout was made.
  -- A card payment that nobody can tell the result of, and a provider that keeps failing.
  UNION SELECT 'unanswered_payment',r.payment_id::text FROM cufs.provider_requests r WHERE r.capability='card' AND r.state='open' AND r.started_at<now()-p_age
  UNION SELECT 'provider_down',h.provider||' '||h.capability FROM cufs.provider_health h WHERE h.failures>=cufs.provider_patience() AND h.last_problem_at>now()-interval '1 day'
  -- What a provider said and nobody could use is news for one day; what still waits is told about until it is handled.
  UNION SELECT 'provider_message',g.id::text FROM cufs.provider_messages g WHERE (g.state='set_aside' AND g.handled_at>now()-interval '1 day') OR (g.state='received' AND g.received_at<now()-p_age)
  UNION SELECT 'backup_old','backup' WHERE coalesce((SELECT max(b.tested_at) FROM cufs.backups b),(SELECT m.applied_at FROM cufs.schema_migrations m WHERE m.version=34))<now()-p_backup_age
 ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 -- What was solved stays for a day, so something that comes and goes does not send a message every time.
 DELETE FROM cufs.alerts a WHERE a.seen_at<now()-interval '1 day';
 SELECT max(a.told_at) INTO last_told FROM cufs.alerts a;
 IF last_told>now()-interval '1 hour' OR (last_told>now()-interval '1 day' AND NOT EXISTS(SELECT 1 FROM cufs.alerts a WHERE a.seen_at=now() AND a.told_at IS NULL)) THEN RETURN; END IF;
 RETURN QUERY SELECT a.kind,count(*),min(a.since),(array_agg(a.subject ORDER BY a.since,a.subject))[1:3] FROM cufs.alerts a WHERE a.seen_at=now() GROUP BY a.kind ORDER BY a.kind;
END $$;
REVOKE ALL ON FUNCTION cufs.guard_provider_message(),cufs.receive_message(text,text,text,text,text,bigint,text,timestamptz,timestamptz,text),cufs.end_message(uuid,text,uuid),cufs.handle_message(uuid),
 cufs.due_credits(integer),cufs.credit_target(text,text),cufs.book_credit(uuid,uuid,uuid,bigint,text),cufs.message_report(text),cufs.staff_messages(text,text) FROM PUBLIC;
