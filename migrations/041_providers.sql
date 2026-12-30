-- Who carries out what: a list of providers, what each may do, how it is doing, and which one holds each request.
-- The choice is written down before anything is sent. A request stays with its provider until that provider says it never came.
-- Expand step: the previous release knows one provider, the simulator, which stays the first choice. Still sandbox only.
CREATE TABLE cufs.providers (
 code text PRIMARY KEY CHECK(code ~ '^[a-z][a-z0-9_]{1,29}$'), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 60),
 -- draining: finishes what it holds and what belongs to its payments, and gets nothing new. stopped: is asked nothing at all.
 state text NOT NULL DEFAULT 'active' CHECK(state IN ('active','draining','stopped')),
 rank integer NOT NULL UNIQUE CHECK(rank BETWEEN 1 AND 1000), country text NOT NULL DEFAULT 'NG' CHECK(country ~ '^[A-Z]{2}$'),
 answers_within_seconds integer CHECK(answers_within_seconds>0), settles_after_days integer CHECK(settles_after_days BETWEEN 0 AND 60),
 updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE cufs.provider_capabilities (
 provider text NOT NULL REFERENCES cufs.providers(code), capability text NOT NULL CHECK(capability IN ('card','receive','refund','transfer','settlement','return','account_name')),
 currency text NOT NULL REFERENCES cufs.currencies(code), max_minor bigint CHECK(max_minor>0),
 cost_minor bigint NOT NULL DEFAULT 0 CHECK(cost_minor>=0), cost_bps integer NOT NULL DEFAULT 0 CHECK(cost_bps BETWEEN 0 AND 10000),
 PRIMARY KEY(provider,capability,currency)
);
-- Failures in a row of one capability. From five on it rests, and then gets one request at a time until one is answered.
CREATE TABLE cufs.provider_health (
 provider text NOT NULL REFERENCES cufs.providers(code), capability text NOT NULL, failures integer NOT NULL DEFAULT 0 CHECK(failures>=0),
 rests_until timestamptz, last_ok_at timestamptz, last_problem_at timestamptz, PRIMARY KEY(provider,capability)
);
CREATE FUNCTION cufs.provider_patience() RETURNS integer LANGUAGE sql IMMUTABLE AS $$ SELECT 5 $$;
-- Every change of the list, with a reason. It only grows.
CREATE TABLE cufs.provider_events (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, provider text NOT NULL REFERENCES cufs.providers(code), change jsonb NOT NULL,
 reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500), at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.provider_events FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- One request at one provider. A digest shows what was sent and what came back, without keeping either.
CREATE TABLE cufs.provider_requests (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), shop_id uuid NOT NULL REFERENCES cufs.tenants(id), key text NOT NULL CHECK(length(key) BETWEEN 1 AND 100),
 capability text NOT NULL, currency text NOT NULL, amount_minor bigint NOT NULL CHECK(amount_minor>0), payment_id uuid,
 -- waiting: no provider could take it, so nothing was sent. code: the customer's bank asks for a code. moved: the provider never got it, another one has it.
 state text NOT NULL CHECK(state IN ('waiting','open','code','succeeded','failed','moved','abandoned')),
 provider text REFERENCES cufs.providers(code), sends integer NOT NULL DEFAULT 0, asks integer NOT NULL DEFAULT 0,
 started_at timestamptz NOT NULL DEFAULT now(), sent_at timestamptz, not_found_at timestamptz, next_ask_at timestamptz, ended_at timestamptz,
 reference text CHECK(length(reference) BETWEEN 1 AND 200), failure text CHECK(length(failure) BETWEEN 1 AND 200),
 request_digest text NOT NULL CHECK(length(request_digest)=64), answer_digest text CHECK(length(answer_digest)=64),
 details jsonb NOT NULL DEFAULT '{}', -- what finishing a card payment later needs: brand, last four, expiry and the customer's choice
 CHECK((state='waiting')=(provider IS NULL)), CHECK((state IN ('succeeded','failed','moved','abandoned'))=(ended_at IS NOT NULL)),
 CHECK(state<>'succeeded' OR reference IS NOT NULL)
);
-- Never two providers for one request, and never two card tries for one payment at the same time.
CREATE UNIQUE INDEX provider_requests_one ON cufs.provider_requests(key) WHERE state<>'moved';
CREATE UNIQUE INDEX provider_requests_one_try ON cufs.provider_requests(payment_id) WHERE capability='card' AND state IN ('open','code');
CREATE INDEX provider_requests_payment ON cufs.provider_requests(payment_id) WHERE capability IN ('card','receive');
CREATE INDEX provider_requests_open ON cufs.provider_requests(provider) WHERE state IN ('open','code');
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.provider_requests FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.guard_provider_request() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF OLD.ended_at IS NOT NULL THEN RAISE EXCEPTION 'this provider request is over'; END IF;
 IF (NEW.id,NEW.shop_id,NEW.key,NEW.capability,NEW.currency,NEW.amount_minor,NEW.payment_id,NEW.request_digest,NEW.started_at) IS DISTINCT FROM
  (OLD.id,OLD.shop_id,OLD.key,OLD.capability,OLD.currency,OLD.amount_minor,OLD.payment_id,OLD.request_digest,OLD.started_at)
  OR (OLD.provider IS NOT NULL AND NEW.provider IS DISTINCT FROM OLD.provider) THEN RAISE EXCEPTION 'immutable provider request'; END IF;
 IF NEW.state='moved' AND OLD.not_found_at IS NULL THEN RAISE EXCEPTION 'only what never arrived can move'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.provider_requests FOR EACH ROW EXECUTE FUNCTION cufs.guard_provider_request();
ALTER TABLE cufs.saved_cards ADD COLUMN provider text NOT NULL DEFAULT 'simulator' REFERENCES cufs.providers(code); -- only it can charge the card again

INSERT INTO cufs.providers(code,name,rank,answers_within_seconds,settles_after_days) VALUES('simulator','Test bank',10,20,1),('standby','Second test bank',20,20,1);
INSERT INTO cufs.provider_capabilities(provider,capability,currency) SELECT p,c,'NGN' FROM unnest(ARRAY['simulator','standby']) p, unnest(ARRAY['card','receive','refund','transfer','settlement','return','account_name']) c;
INSERT INTO cufs.provider_events(provider,change,reason) SELECT p,'{"state":"active"}','First list' FROM unnest(ARRAY['simulator','standby']) p;

-- Who may get a new request now, the best first. known: what this program can speak to. bound: only this one will do.
CREATE FUNCTION cufs.usable_providers(p_capability text,p_currency text,p_amount bigint,p_known text[],p_bound text) RETURNS SETOF text
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT p.code FROM cufs.providers p JOIN cufs.provider_capabilities c ON c.provider=p.code AND c.capability=p_capability AND c.currency=p_currency
  LEFT JOIN cufs.provider_health h ON h.provider=p.code AND h.capability=p_capability
 WHERE p.code=ANY(p_known) AND (p.code=p_bound OR p_bound IS NULL) AND (p.state='active' OR (p.state='draining' AND p.code=p_bound))
  AND coalesce(c.max_minor>=p_amount,true) AND coalesce(h.rests_until<=now(),true) ORDER BY p.rank
$$;
-- The provider that took the payment gives the refund, and the one that paid out brings the money back. Null: any.
CREATE FUNCTION cufs.bound_provider(p_shop uuid,p_capability text,p_payment uuid,p_intent text) RETURNS text
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_shop::text,true),set_config('cufs.mode','sandbox',true);
 IF p_capability='refund' THEN
  SELECT r.provider INTO v FROM cufs.provider_requests r JOIN cufs.intents i ON i.tenant_id=p_shop AND i.mode='sandbox' AND i.id=r.payment_id
   WHERE r.payment_id=p_payment AND r.shop_id=p_shop AND r.state='succeeded' AND r.capability=CASE i.channel WHEN 'card' THEN 'card' ELSE 'receive' END ORDER BY r.ended_at DESC LIMIT 1;
 ELSIF p_capability='return' THEN
  SELECT x.provider INTO v FROM cufs.executions x JOIN cufs.providers p ON p.code=x.provider WHERE x.tenant_id=p_shop AND x.mode='sandbox' AND x.intent_id::text=p_intent AND x.state='succeeded';
 END IF;
 RETURN v;
END $$;
-- Before anything is sent: says which provider gets this request and writes it down. No row means that nobody can take it now.
-- p_later: it may wait for a provider; a customer who pays by card may not.
CREATE FUNCTION cufs.take_provider(p_shop uuid,p_key text,p_capability text,p_currency text,p_amount bigint,p_payment uuid,p_bound text,p_known text[],p_later boolean,p_digest text,p_details jsonb)
 RETURNS TABLE(provider text) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE r cufs.provider_requests%ROWTYPE; v text; b text;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended(p_key,12));
 SELECT * INTO r FROM cufs.provider_requests q WHERE q.key=p_key AND q.state<>'moved' FOR UPDATE;
 IF FOUND AND (r.shop_id<>p_shop OR r.request_digest<>p_digest OR r.capability<>p_capability) THEN RAISE EXCEPTION 'a key belongs to one request' USING ERRCODE='CF023'; END IF;
 b := CASE WHEN p_capability IN ('refund','return') THEN cufs.bound_provider(p_shop,p_capability,p_payment,split_part(p_key,'-return',1)) ELSE p_bound END;
 IF r.id IS NOT NULL AND r.state<>'waiting' THEN
  -- It was sent. Sending again needs the provider's own word that it never came.
  IF r.state<>'open' OR r.not_found_at IS NULL THEN RAISE EXCEPTION 'nobody knows yet what became of this request' USING ERRCODE='CF023'; END IF;
  IF EXISTS(SELECT 1 FROM cufs.usable_providers(p_capability,p_currency,p_amount,p_known,r.provider) u WHERE EXISTS(SELECT 1 FROM cufs.providers p WHERE p.code=u AND (p.state='active' OR b=u))) THEN v:=r.provider;
  -- What was sent a moment ago may still be on its way.
  ELSIF b IS NOT NULL OR r.sent_at>now()-interval '10 minutes' THEN RETURN;
  ELSE
   SELECT u INTO v FROM cufs.usable_providers(p_capability,p_currency,p_amount,p_known,NULL) u WHERE u<>r.provider LIMIT 1;
   IF v IS NULL THEN RETURN; END IF;
   UPDATE cufs.provider_requests q SET state='moved',ended_at=now() WHERE q.id=r.id;
   r:=NULL;
  END IF;
 ELSE
  SELECT u INTO v FROM cufs.usable_providers(p_capability,p_currency,p_amount,p_known,b) u LIMIT 1;
 END IF;
 IF v IS NULL THEN
  IF p_later AND r.id IS NULL THEN INSERT INTO cufs.provider_requests(shop_id,key,capability,currency,amount_minor,payment_id,state,request_digest,details)
   VALUES(p_shop,p_key,p_capability,p_currency,p_amount,p_payment,'waiting',p_digest,p_details); END IF;
  RETURN;
 END IF;
 -- After a rest only one request goes out until it is answered.
 UPDATE cufs.provider_health h SET rests_until=now()+interval '1 minute' WHERE h.provider=v AND h.capability=p_capability AND h.failures>=cufs.provider_patience();
 IF r.id IS NULL THEN INSERT INTO cufs.provider_requests(shop_id,key,capability,currency,amount_minor,payment_id,state,provider,sends,sent_at,next_ask_at,request_digest,details)
  VALUES(p_shop,p_key,p_capability,p_currency,p_amount,p_payment,'open',v,1,now(),now()+interval '30 seconds',p_digest,p_details);
 ELSE UPDATE cufs.provider_requests q SET state='open',provider=v,sends=q.sends+1,sent_at=now(),not_found_at=NULL WHERE q.id=r.id; END IF;
 RETURN QUERY SELECT v;
END $$;
-- Who has this request. No row: it was never sent. What the previous release sent has no record, and went to the simulator.
CREATE FUNCTION cufs.provider_of(p_shop uuid,p_key text,p_capability text,p_currency text,p_amount bigint,p_payment uuid,p_digest text) RETURNS TABLE(provider text)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE r cufs.provider_requests%ROWTYPE;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended(p_key,12));
 SELECT * INTO r FROM cufs.provider_requests q WHERE q.key=p_key AND q.state<>'moved';
 IF NOT FOUND THEN
  INSERT INTO cufs.provider_requests(shop_id,key,capability,currency,amount_minor,payment_id,state,provider,sends,sent_at,request_digest)
   VALUES(p_shop,p_key,p_capability,p_currency,p_amount,p_payment,'open','simulator',1,now(),p_digest) RETURNING * INTO r;
 ELSIF r.shop_id<>p_shop THEN RAISE EXCEPTION 'a key belongs to one request' USING ERRCODE='CF023'; END IF;
 IF r.provider IS NOT NULL THEN RETURN QUERY SELECT r.provider; END IF;
END $$;
CREATE FUNCTION cufs.note_health(p_provider text,p_capability text,p_sent boolean,p_problem boolean) RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 -- A question that is answered does not prove that new requests are taken, so only what was sent ends the count.
 INSERT INTO cufs.provider_health AS h(provider,capability,failures,last_ok_at,last_problem_at) SELECT p_provider,p_capability,p_problem::integer,CASE WHEN NOT p_problem THEN now() END,CASE WHEN p_problem THEN now() END WHERE p_problem OR p_sent
 ON CONFLICT(provider,capability) DO UPDATE SET failures=CASE WHEN p_problem THEN h.failures+1 ELSE 0 END,
  rests_until=CASE WHEN p_problem AND h.failures+1>=cufs.provider_patience() THEN now()+interval '2 minutes' END,
  last_ok_at=coalesce(EXCLUDED.last_ok_at,h.last_ok_at),last_problem_at=coalesce(EXCLUDED.last_problem_at,h.last_problem_at)
$$;
-- What the provider said. outcome: succeeded, failed, code, not_found or unknown. False: the request was over already, and nothing changed.
CREATE FUNCTION cufs.note_answer(p_shop uuid,p_key text,p_provider text,p_sent boolean,p_problem boolean,p_outcome text,p_reference text,p_failure text,p_digest text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE r cufs.provider_requests%ROWTYPE;
BEGIN
 SELECT * INTO r FROM cufs.provider_requests q WHERE q.key=p_key AND q.shop_id=p_shop AND q.provider=p_provider AND q.state<>'moved' FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'this provider does not have the request' USING ERRCODE='CF023'; END IF;
 PERFORM cufs.note_health(p_provider,r.capability,p_sent,p_problem);
 IF r.state<>'open' THEN RETURN false; END IF;
 UPDATE cufs.provider_requests q SET asks=q.asks+1,answer_digest=coalesce(p_digest,q.answer_digest),
  state=CASE p_outcome WHEN 'succeeded' THEN 'succeeded' WHEN 'failed' THEN 'failed' WHEN 'code' THEN 'code' ELSE q.state END,
  ended_at=CASE WHEN p_outcome IN ('succeeded','failed') THEN now() END,not_found_at=CASE WHEN p_outcome='not_found' THEN now() END,
  reference=nullif(p_reference,''),failure=CASE p_outcome WHEN 'failed' THEN nullif(p_failure,'') END,
  next_ask_at=now()+least(interval '10 seconds'*power(2,least(q.asks,12)),interval '1 hour') WHERE q.id=r.id;
 RETURN true;
END $$;
-- The customer's bank asked for a code, and here it comes: the same request goes on.
CREATE FUNCTION cufs.resume_charge(p_shop uuid,p_payment uuid) RETURNS TABLE(key text,provider text,details jsonb) LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.provider_requests q SET state='open',sends=q.sends+1,sent_at=now(),not_found_at=NULL,next_ask_at=now()+interval '30 seconds'
 WHERE q.shop_id=p_shop AND q.payment_id=p_payment AND q.capability='card' AND q.state='code' RETURNING q.key,q.provider,q.details
$$;
-- The customer went another way before giving the code, so the bank never took the money.
CREATE FUNCTION cufs.abandon_charge(p_shop uuid,p_payment uuid) RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.provider_requests q SET state='abandoned',ended_at=now() WHERE q.shop_id=p_shop AND q.payment_id=p_payment AND q.capability='card' AND q.state='code'
$$;
CREATE FUNCTION cufs.payment_pending(p_shop uuid,p_payment uuid) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.provider_requests q WHERE q.payment_id=p_payment AND q.shop_id=p_shop AND q.capability='card' AND q.state='open')
$$;
-- Card payments without an answer that are due to be asked about. Whoever gets one has a minute for it.
CREATE FUNCTION cufs.due_charges(p_limit integer) RETURNS TABLE(shop uuid,payment uuid,key text,provider text,amount_minor bigint,currency text,details jsonb,sent_at timestamptz)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.provider_requests q SET next_ask_at=now()+interval '1 minute' WHERE q.id IN (SELECT x.id FROM cufs.provider_requests x
  WHERE x.capability='card' AND x.state='open' AND x.next_ask_at<=now() ORDER BY x.next_ask_at LIMIT least(p_limit,100) FOR UPDATE SKIP LOCKED)
 RETURNING q.shop_id,q.payment_id,q.key,q.provider,q.amount_minor,q.currency,q.details,q.sent_at
$$;
-- Nothing else decides a payment while a provider still has it.
CREATE FUNCTION cufs.guard_pending_payment() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF cufs.payment_pending(NEW.tenant_id,NEW.id) THEN RAISE EXCEPTION 'the provider has not answered about this payment yet' USING ERRCODE='CF027'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER pending BEFORE UPDATE ON cufs.intents FOR EACH ROW WHEN (OLD.kind='payment' AND OLD.state='created' AND NEW.state<>'created') EXECUTE FUNCTION cufs.guard_pending_payment();
-- The answer about money comes from the provider that has the request, also when an older release asked the wrong one.
CREATE FUNCTION cufs.guard_answer() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_key text := CASE TG_TABLE_NAME WHEN 'executions' THEN to_jsonb(NEW)->>'intent_id' WHEN 'settlements' THEN to_jsonb(NEW)->>'id' ELSE (to_jsonb(NEW)->>'intent_id')||'-return' END;
 v_by text := to_jsonb(NEW)->>CASE TG_TABLE_NAME WHEN 'plan_steps' THEN 'undo_provider' ELSE 'provider' END; v_holder text;
BEGIN
 IF v_by IS NULL OR v_by='cufs' THEN RETURN NEW; END IF;
 SELECT q.provider INTO v_holder FROM cufs.provider_requests q WHERE q.key=v_key AND q.state<>'moved';
 IF FOUND AND v_holder IS DISTINCT FROM v_by THEN RAISE EXCEPTION 'another provider has this request'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER answer BEFORE UPDATE ON cufs.executions FOR EACH ROW WHEN (NEW.provider IS DISTINCT FROM OLD.provider) EXECUTE FUNCTION cufs.guard_answer();
CREATE TRIGGER answer BEFORE UPDATE ON cufs.settlements FOR EACH ROW WHEN (NEW.provider IS DISTINCT FROM OLD.provider) EXECUTE FUNCTION cufs.guard_answer();
CREATE TRIGGER answer BEFORE UPDATE ON cufs.plan_steps FOR EACH ROW WHEN (NEW.undo_provider IS DISTINCT FROM OLD.undo_provider) EXECUTE FUNCTION cufs.guard_answer();

-- What still ties CosmicForge to a provider: requests without an end, payments not paid out to the shop yet, and open disputes.
CREATE FUNCTION cufs.provider_ties(p_provider text) RETURNS TABLE(in_flight bigint,unsettled bigint,disputed bigint) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n bigint; m bigint;
BEGIN
 SELECT count(*) INTO in_flight FROM cufs.provider_requests q WHERE q.provider=p_provider AND q.state IN ('open','code');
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
-- For the operator command.
CREATE FUNCTION cufs.set_provider(p_code text,p_state text,p_rank integer,p_reason text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE x record;
BEGIN
 PERFORM 1 FROM cufs.providers p WHERE p.code=p_code FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such provider' USING ERRCODE='CF024'; END IF;
 IF p_state='stopped' THEN
  SELECT * INTO x FROM cufs.provider_ties(p_code);
  IF x.in_flight+x.unsettled+x.disputed>0 THEN
   RAISE EXCEPTION '% in flight, % not settled, % disputed',x.in_flight,x.unsettled,x.disputed USING ERRCODE='CF028'; END IF;
 END IF;
 UPDATE cufs.providers p SET state=coalesce(p_state,p.state),rank=coalesce(p_rank,p.rank),updated_at=now() WHERE p.code=p_code;
 INSERT INTO cufs.provider_events(provider,change,reason) VALUES(p_code,jsonb_strip_nulls(jsonb_build_object('state',p_state,'rank',p_rank)),p_reason);
END $$;
-- The list with health, cost and exposure, for the operator and for staff. No shop and no customer is in it.
CREATE FUNCTION cufs.provider_report() RETURNS TABLE(code text,name text,state text,rank integer,country text,answers_within_seconds integer,settles_after_days integer,capabilities jsonb,open bigint,open_minor bigint,taken_minor bigint,sent_minor bigint)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT p.code,p.name,p.state,p.rank,p.country,p.answers_within_seconds,p.settles_after_days,
  coalesce((SELECT jsonb_agg(jsonb_build_object('capability',c.capability,'currency',c.currency,'max_minor',c.max_minor::text,'cost_minor',c.cost_minor::text,'cost_bps',c.cost_bps,
   'health',CASE WHEN coalesce(h.failures,0)<cufs.provider_patience() THEN 'ok' WHEN h.rests_until>now() THEN 'resting' ELSE 'trying_again' END,
   'failures_in_a_row',coalesce(h.failures,0),'last_ok_at',h.last_ok_at,'last_problem_at',h.last_problem_at) ORDER BY c.capability,c.currency)
   FROM cufs.provider_capabilities c LEFT JOIN cufs.provider_health h ON h.provider=c.provider AND h.capability=c.capability WHERE c.provider=p.code),'[]'),
  count(q.id) FILTER (WHERE q.state IN ('open','code')),coalesce(sum(q.amount_minor) FILTER (WHERE q.state IN ('open','code')),0)::bigint,
  coalesce(sum(q.amount_minor) FILTER (WHERE q.state='succeeded' AND q.capability='card'),0)::bigint,
  coalesce(sum(q.amount_minor) FILTER (WHERE q.state='succeeded' AND q.capability IN ('refund','transfer','settlement')),0)::bigint
 FROM cufs.providers p LEFT JOIN cufs.provider_requests q ON q.provider=p.code GROUP BY p.code ORDER BY p.rank
$$;
CREATE FUNCTION cufs.staff_providers(p_session text) RETURNS TABLE(code text,name text,state text,rank integer,country text,answers_within_seconds integer,settles_after_days integer,capabilities jsonb,open bigint,open_minor bigint,taken_minor bigint,sent_minor bigint)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['treasury_maker','treasury_checker','compliance','auditor','security_admin'],false);
 RETURN QUERY SELECT * FROM cufs.provider_report();
END $$;

ALTER TABLE cufs.alerts DROP CONSTRAINT alerts_kind_check, ADD CONSTRAINT alerts_kind_check CHECK(kind IN
 ('unanswered_payout','unanswered_settlement','unanswered_return','not_moving','plan_needs_attention','held_payment','failed_job','backup_old','unanswered_payment','provider_down'));
-- Same as 036, plus payments without an answer and providers that keep failing.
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
  UNION SELECT 'backup_old','backup' WHERE coalesce((SELECT max(b.tested_at) FROM cufs.backups b),(SELECT m.applied_at FROM cufs.schema_migrations m WHERE m.version=34))<now()-p_backup_age
 ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 -- What was solved stays for a day, so something that comes and goes does not send a message every time.
 DELETE FROM cufs.alerts a WHERE a.seen_at<now()-interval '1 day';
 SELECT max(a.told_at) INTO last_told FROM cufs.alerts a;
 IF last_told>now()-interval '1 hour' OR (last_told>now()-interval '1 day' AND NOT EXISTS(SELECT 1 FROM cufs.alerts a WHERE a.seen_at=now() AND a.told_at IS NULL)) THEN RETURN; END IF;
 RETURN QUERY SELECT a.kind,count(*),min(a.since),(array_agg(a.subject ORDER BY a.since,a.subject))[1:3] FROM cufs.alerts a WHERE a.seen_at=now() GROUP BY a.kind ORDER BY a.kind;
END $$;
REVOKE ALL ON FUNCTION cufs.provider_patience(),cufs.guard_provider_request(),cufs.usable_providers(text,text,bigint,text[],text),cufs.bound_provider(uuid,text,uuid,text),
 cufs.take_provider(uuid,text,text,text,bigint,uuid,text,text[],boolean,text,jsonb),cufs.provider_of(uuid,text,text,text,bigint,uuid,text),cufs.note_health(text,text,boolean,boolean),
 cufs.note_answer(uuid,text,text,boolean,boolean,text,text,text,text),cufs.resume_charge(uuid,uuid),cufs.abandon_charge(uuid,uuid),cufs.payment_pending(uuid,uuid),cufs.due_charges(integer),
 cufs.guard_pending_payment(),cufs.guard_answer(),cufs.provider_ties(text),cufs.set_provider(text,text,integer,text),cufs.provider_report(),cufs.staff_providers(text) FROM PUBLIC;
