-- The main key is a setting of the API and the worker. Everything they seal, sign or calculate comes from it. Until now it could
-- never change. From now on a new key can take over while older ones still open what they made: what can be sealed again moves to the
-- new key by itself, and an old key is retired only when nothing important depends on it. No key is ever stored here, only its name,
-- which is calculated from it and tells nothing about it.
CREATE TABLE cufs.main_keys (
 id text PRIMARY KEY CHECK(id ~ '^[0-9a-f]{16}$'), started_at timestamptz NOT NULL DEFAULT clock_timestamp(), seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 leaked_at timestamptz, leak_reason text CHECK(length(leak_reason) BETWEEN 1 AND 500),
 retired_at timestamptz, retire_reason text CHECK(length(retire_reason) BETWEEN 1 AND 500), codes_ended integer,
 CHECK((leaked_at IS NULL)=(leak_reason IS NULL)), CHECK((retired_at IS NULL)=(retire_reason IS NULL))
);
CREATE FUNCTION cufs.guard_main_key() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.id,NEW.started_at) IS DISTINCT FROM (OLD.id,OLD.started_at) OR OLD.retired_at IS NOT NULL
  OR (OLD.leaked_at IS NOT NULL AND (NEW.leaked_at,NEW.leak_reason) IS DISTINCT FROM (OLD.leaked_at,OLD.leak_reason)) THEN RAISE EXCEPTION 'the record of a key does not change'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.main_keys FOR EACH ROW EXECUTE FUNCTION cufs.guard_main_key();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.main_keys FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Which key made it. Empty: made before this was written down, so by the first key.
ALTER TABLE cufs.authenticators ADD COLUMN key_id text;
ALTER TABLE cufs.backup_codes ADD COLUMN key_id text;
ALTER TABLE cufs.checkout_sessions ADD COLUMN key_id text;
-- A webhook secret is calculated from its key. When that key goes, the secret itself is kept instead, sealed with the new key, so no shop has to change anything.
ALTER TABLE cufs.webhook_endpoints ADD COLUMN key_id text,ADD COLUMN sealed_secret bytea CHECK(length(sealed_secret)=86),ADD COLUMN sealed_previous bytea CHECK(length(sealed_previous)=86);

CREATE FUNCTION cufs.first_key() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT id FROM cufs.main_keys ORDER BY started_at,id LIMIT 1 $$;
CREATE FUNCTION cufs.key_of(p_key text) RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT coalesce(p_key,cufs.first_key()) $$;
-- The one that a running API or worker last said it uses.
CREATE FUNCTION cufs.key_in_use() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT id FROM cufs.main_keys WHERE retired_at IS NULL ORDER BY seen_at DESC,id LIMIT 1 $$;

-- The API and the worker say at the start which keys they have. With a wrong one they must not run: people would be locked out.
CREATE FUNCTION cufs.main_key_used(p_id text,p_others text[]) RETURNS TABLE(id text,leaked boolean,retired boolean) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE missing text;
BEGIN
 LOCK TABLE cufs.main_keys IN SHARE ROW EXCLUSIVE MODE;
 IF EXISTS(SELECT 1 FROM cufs.main_keys k WHERE k.id=p_id AND k.retired_at IS NOT NULL) THEN RAISE EXCEPTION '%',p_id USING ERRCODE='CF023'; END IF;
 SELECT string_agg(k.id,', ' ORDER BY k.started_at) INTO missing FROM cufs.main_keys k WHERE k.retired_at IS NULL AND k.id<>p_id AND NOT k.id=ANY(p_others);
 IF missing IS NOT NULL THEN RAISE EXCEPTION '%',missing USING ERRCODE='CF024'; END IF;
 -- What exists already was made by one key. With two on the first day nobody could tell by which.
 IF cardinality(p_others)>0 AND NOT EXISTS(SELECT 1 FROM cufs.main_keys) THEN RAISE EXCEPTION 'more than one key' USING ERRCODE='CF025'; END IF;
 INSERT INTO cufs.main_keys AS k(id) VALUES(p_id) ON CONFLICT ON CONSTRAINT main_keys_pkey DO UPDATE SET seen_at=clock_timestamp();
 RETURN QUERY SELECT k.id,k.leaked_at IS NOT NULL,k.retired_at IS NOT NULL FROM cufs.main_keys k;
END $$;

-- The API says which key it used, in the transaction that made the thing.
CREATE FUNCTION cufs.mark_authenticator(p_session text,p_key text) RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.authenticators x SET key_id=p_key WHERE x.session_hash=p_session AND x.confirmed_at IS NULL AND x.account_id=cufs.session_holder(p_session,false) $$;
CREATE FUNCTION cufs.mark_backup_codes(p_session text,p_key text) RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.backup_codes b SET key_id=p_key WHERE b.used_at IS NULL AND b.account_id=cufs.session_holder(p_session,false) $$;
CREATE FUNCTION cufs.old_backup_codes(p_account uuid,p_key text) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.backup_codes b WHERE b.account_id=p_account AND b.used_at IS NULL AND cufs.key_of(b.key_id)<>p_key) $$;

-- For the worker, which moves everything to its key. Each change counts only if nothing changed meanwhile.
CREATE FUNCTION cufs.authenticators_to_move(p_key text,p_after uuid,p_limit integer) RETURNS TABLE(id uuid,account uuid,secret bytea) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT x.id,x.account_id,x.secret FROM cufs.authenticators x WHERE coalesce(x.key_id,(SELECT cufs.first_key()))<>p_key AND x.id>p_after ORDER BY x.id LIMIT p_limit $$;
CREATE FUNCTION cufs.authenticator_moved(p_id uuid,p_old bytea,p_new bytea,p_key text) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 UPDATE cufs.authenticators x SET secret=p_new,key_id=p_key WHERE x.id=p_id AND x.secret=p_old;
 RETURN FOUND;
END $$;
CREATE FUNCTION cufs.endpoints_to_move(p_key text) RETURNS TABLE(tenant uuid,id uuid,key_id text,nonce text,previous_nonce text,sealed bytea,sealed_previous bytea) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE t uuid; v_first text := cufs.first_key();
BEGIN
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  RETURN QUERY SELECT t,e.id,coalesce(e.key_id,v_first),e.secret_nonce,CASE WHEN e.previous_until>now() THEN e.previous_nonce END,e.sealed_secret,CASE WHEN e.previous_until>now() THEN e.sealed_previous END
   FROM cufs.webhook_endpoints e WHERE e.tenant_id=t AND e.mode='sandbox' AND coalesce(e.key_id,v_first)<>p_key;
 END LOOP;
END $$;
-- The random values that the old key needs are replaced, so whoever has the old key cannot calculate the secret from this database any more.
CREATE FUNCTION cufs.endpoint_moved(p_tenant uuid,p_id uuid,p_nonce text,p_key text,p_sealed bytea,p_sealed_previous bytea,p_new_nonce text) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 UPDATE cufs.webhook_endpoints e SET key_id=p_key,sealed_secret=p_sealed,sealed_previous=p_sealed_previous,secret_nonce=p_new_nonce,
  previous_nonce=CASE WHEN p_sealed_previous IS NOT NULL THEN p_new_nonce END,previous_until=CASE WHEN p_sealed_previous IS NOT NULL THEN e.previous_until END
  WHERE e.tenant_id=p_tenant AND e.mode='sandbox' AND e.id=p_id AND e.secret_nonce=p_nonce AND p_sealed IS NOT NULL;
 RETURN FOUND;
END $$;
CREATE FUNCTION cufs.webhook_keys(p_tenant uuid,p_delivery uuid) RETURNS TABLE(key_id text,sealed bytea,sealed_previous bytea) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 RETURN QUERY SELECT cufs.key_of(e.key_id),e.sealed_secret,CASE WHEN e.previous_until>now() THEN e.sealed_previous END
  FROM cufs.webhook_deliveries d JOIN cufs.webhook_endpoints e ON (e.tenant_id,e.mode,e.id)=(d.tenant_id,d.mode,d.endpoint_id) WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.id=p_delivery;
END $$;
-- Backup codes are kept only as digests, so nobody can move them. Their owners are asked once to make new ones.
CREATE FUNCTION cufs.backup_codes_to_tell(p_key text,p_limit integer) RETURNS SETOF uuid LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.account_events(account_id,action) SELECT DISTINCT b.account_id,'backup_codes_ending' FROM cufs.backup_codes b JOIN cufs.accounts a ON a.id=b.account_id AND a.active
  WHERE b.used_at IS NULL AND coalesce(b.key_id,(SELECT cufs.first_key()))<>p_key
  AND NOT EXISTS(SELECT 1 FROM cufs.account_events v WHERE v.account_id=b.account_id AND v.action='backup_codes_ending' AND v.happened_at>=(SELECT k.started_at FROM cufs.main_keys k WHERE k.id=p_key))
  LIMIT p_limit RETURNING id $$;

-- For the operator: what still depends on a key, and ending one.
CREATE FUNCTION cufs.main_key_left(p_key text,OUT authenticators bigint,OUT endpoints bigint,OUT links bigint,OUT people bigint) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t uuid; n bigint; v_first text := cufs.first_key();
BEGIN
 SELECT count(*) INTO authenticators FROM cufs.authenticators x WHERE coalesce(x.key_id,v_first)=p_key;
 SELECT count(DISTINCT b.account_id) INTO people FROM cufs.backup_codes b WHERE b.used_at IS NULL AND coalesce(b.key_id,v_first)=p_key;
 endpoints:=0; links:=0;
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x LOOP
  PERFORM set_config('cufs.tenant_id',t::text,true);
  SELECT count(*) INTO n FROM cufs.webhook_endpoints e WHERE e.tenant_id=t AND e.mode='sandbox' AND coalesce(e.key_id,v_first)=p_key;
  endpoints:=endpoints+n;
  SELECT count(*) INTO n FROM cufs.checkout_sessions s WHERE s.tenant_id=t AND s.mode='sandbox' AND s.closed_at IS NULL AND s.expires_at>now() AND coalesce(s.key_id,v_first)=p_key;
  links:=links+n;
 END LOOP;
END $$;
CREATE FUNCTION cufs.main_key_leaked(p_id text,p_reason text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.main_keys k WHERE k.id=p_id) THEN RAISE EXCEPTION 'no such key' USING ERRCODE='CF024'; END IF;
 UPDATE cufs.main_keys k SET leaked_at=now(),leak_reason=p_reason WHERE k.id=p_id AND k.leaked_at IS NULL AND k.retired_at IS NULL;
 IF NOT FOUND THEN RAISE EXCEPTION 'already so' USING ERRCODE='CF023'; END IF;
END $$;
CREATE FUNCTION cufs.main_key_retire(p_id text,p_reason text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE k cufs.main_keys%ROWTYPE; l record; v_since timestamptz; ended integer;
BEGIN
 LOCK TABLE cufs.main_keys IN SHARE ROW EXCLUSIVE MODE;
 SELECT * INTO k FROM cufs.main_keys x WHERE x.id=p_id;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such key' USING ERRCODE='CF024'; END IF;
 IF k.retired_at IS NOT NULL THEN RAISE EXCEPTION 'already so' USING ERRCODE='CF023'; END IF;
 -- The worker says every hour which key it uses.
 IF p_id=cufs.key_in_use() OR (k.leaked_at IS NULL AND k.seen_at>now()-interval '2 hours') THEN RAISE EXCEPTION 'it is in use, or was within the last two hours' USING ERRCODE='CF028'; END IF;
 SELECT * INTO l FROM cufs.main_key_left(p_id);
 IF l.authenticators+l.endpoints>0 THEN RAISE EXCEPTION '% authenticator apps and % webhook endpoints have not moved yet; the worker moves them every hour',l.authenticators,l.endpoints USING ERRCODE='CF028'; END IF;
 SELECT x.started_at INTO v_since FROM cufs.main_keys x WHERE x.id=cufs.key_in_use();
 IF l.people>0 AND k.leaked_at IS NULL AND greatest(v_since,k.seen_at)>now()-interval '14 days' THEN
  RAISE EXCEPTION '% people still have backup codes made with it and were asked to make new ones; wait until %',l.people,to_char(greatest(v_since,k.seen_at)+interval '14 days','YYYY-MM-DD') USING ERRCODE='CF028'; END IF;
 -- They would not work any more, so the Security page must not count them.
 DELETE FROM cufs.backup_codes b WHERE b.used_at IS NULL AND cufs.key_of(b.key_id)=p_id;
 UPDATE cufs.main_keys x SET retired_at=now(),retire_reason=p_reason,codes_ended=l.people WHERE x.id=p_id;
END $$;

ALTER TABLE cufs.account_events DROP CONSTRAINT account_events_action_check,
 ADD CONSTRAINT account_events_action_check CHECK(action IN ('account_created','account_invited','account_disabled','password_requested','password_set','signed_in','new_device','sign_in_failed','signed_out',
 'second_step_failed','authenticator_added','authenticator_removed','backup_code_used','second_step_reset','data_given','email_changed','account_closed','backup_codes_ending'));
-- As in 044, plus the request to make new backup codes, which is not about something that somebody did.
CREATE OR REPLACE FUNCTION cufs.notify_account(p_event uuid) RETURNS uuid
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notifications(account_id,event_id,topic,title,body,link,details,email_state)
 SELECT v.account_id,v.id,'security',t.title,
  t.body||' It was on '||to_char(v.happened_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY "at" HH24:MI')||' (Lagos time)'||coalesce(', with '||v.detail,'')||'. If this was not you, choose a new password now.',
  '/forgot-password',jsonb_build_object('tag','Security','tone',t.tone,'intro',t.body,
   'facts',CASE WHEN v.detail IS NULL THEN '[]'::jsonb ELSE jsonb_build_array(jsonb_build_array('Device',v.detail)) END
   ||jsonb_build_array(jsonb_build_array('When',to_char(v.happened_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)'))),'queued'
 FROM cufs.account_events v JOIN cufs.accounts a ON a.id=v.account_id AND a.active JOIN (VALUES
  ('password_set','Your password was changed','The password of your account was changed, and every device was signed out.',''),
  ('new_device','New sign-in to your account','Someone signed in to your account from a device we have not seen before.',''),
  ('second_step_failed','Someone may know your password','Someone who got past your password entered a wrong code five times. They were stopped.','bad'),
  ('authenticator_added','Authenticator app added','Signing in to your account now needs a code from an authenticator app.',''),
  ('authenticator_removed','Authenticator app removed','Your account no longer uses an authenticator app. Codes come by email instead.','waiting'),
  ('data_given','A copy of your data was made','Someone who is signed in to your account downloaded what we hold about you.','waiting'),
  ('email_changed','Your email address was changed','Your account now uses this email address, and every other device was signed out.',''),
  ('backup_code_used','A backup code was used','One of your backup codes was used in place of your authenticator app.','waiting')
 ) t(action,title,body,tone) ON t.action=v.action
 WHERE v.id=p_event AND v.action<>'backup_codes_ending'
 UNION ALL SELECT v.account_id,v.id,'security','Make new backup codes','We changed the key that protects backup codes, so the ones you have now will stop working. Make new ones on the Security page and keep them somewhere safe. Your authenticator app keeps working.',
  '/security',jsonb_build_object('tag','Security','tone','waiting','button','Open the Security page'),'queued'
 FROM cufs.account_events v JOIN cufs.accounts a ON a.id=v.account_id AND a.active WHERE v.id=p_event AND v.action='backup_codes_ending'
 ON CONFLICT DO NOTHING RETURNING id
$$;
ALTER TABLE cufs.alerts DROP CONSTRAINT alerts_kind_check, ADD CONSTRAINT alerts_kind_check CHECK(kind IN
 ('unanswered_payout','unanswered_settlement','unanswered_return','not_moving','plan_needs_attention','held_payment','failed_job','backup_old','unanswered_payment','provider_down','provider_message','proof_ending','key_old','key_left'));
-- Same as 044, plus the main key.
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
  -- A proof that ends soon or just ended, while nothing newer of its kind was recorded.
  UNION SELECT 'proof_ending',p.id::text FROM cufs.proofs p WHERE p.confirmed_at IS NOT NULL AND p.withdrawn_at IS NULL AND abs(p.ends_on-(now() AT TIME ZONE 'Africa/Lagos')::date)<=14
   AND NOT EXISTS(SELECT 1 FROM cufs.proofs n WHERE n.kind=p.kind AND n.ends_on>p.ends_on AND n.withdrawn_at IS NULL AND (n.shop_id=p.shop_id OR cufs.same_person(n.person_id)=cufs.same_person(p.person_id)))
   AND NOT EXISTS(SELECT 1 FROM cufs.people q JOIN cufs.accounts a ON a.id=q.account_id AND NOT a.active WHERE q.id=cufs.same_person(p.person_id))
  -- The main key has been in use for a year, or a replaced one is still not retired after a month.
  UNION SELECT 'key_old',k.id FROM cufs.main_keys k WHERE k.id=cufs.key_in_use() AND k.started_at<now()-interval '365 days'
  UNION SELECT 'key_left',k.id FROM cufs.main_keys k WHERE k.retired_at IS NULL AND k.id<>cufs.key_in_use() AND k.seen_at<now()-interval '30 days'
  UNION SELECT 'backup_old','backup' WHERE coalesce((SELECT max(b.tested_at) FROM cufs.backups b),(SELECT m.applied_at FROM cufs.schema_migrations m WHERE m.version=34))<now()-p_backup_age
 ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 -- What was solved stays for a day, so something that comes and goes does not send a message every time.
 DELETE FROM cufs.alerts a WHERE a.seen_at<now()-interval '1 day';
 SELECT max(a.told_at) INTO last_told FROM cufs.alerts a;
 IF last_told>now()-interval '1 hour' OR (last_told>now()-interval '1 day' AND NOT EXISTS(SELECT 1 FROM cufs.alerts a WHERE a.seen_at=now() AND a.told_at IS NULL)) THEN RETURN; END IF;
 RETURN QUERY SELECT a.kind,count(*),min(a.since),(array_agg(a.subject ORDER BY a.since,a.subject))[1:3] FROM cufs.alerts a WHERE a.seen_at=now() GROUP BY a.kind ORDER BY a.kind;
END $$;
REVOKE ALL ON FUNCTION cufs.guard_main_key(),cufs.first_key(),cufs.key_of(text),cufs.key_in_use(),cufs.main_key_used(text,text[]),cufs.mark_authenticator(text,text),cufs.mark_backup_codes(text,text),
 cufs.old_backup_codes(uuid,text),cufs.authenticators_to_move(text,uuid,integer),cufs.authenticator_moved(uuid,bytea,bytea,text),cufs.endpoints_to_move(text),cufs.endpoint_moved(uuid,uuid,text,text,bytea,bytea,text),
 cufs.webhook_keys(uuid,uuid),cufs.backup_codes_to_tell(text,integer),cufs.main_key_left(text),cufs.main_key_leaked(text,text),cufs.main_key_retire(text,text) FROM PUBLIC;
