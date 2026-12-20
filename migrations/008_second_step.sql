-- The second step of signing in: a code from an authenticator app, or an emailed one for people without it.
-- Authenticator secrets are encrypted by the API with a key that the database never sees. Emailed codes are
-- calculated from that key, so they are stored nowhere. Backup codes are stored as keyed hashes.
CREATE TABLE cufs.authenticators (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid NOT NULL REFERENCES cufs.accounts(id),
 secret bytea NOT NULL CHECK(length(secret)=48), session_hash text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), confirmed_at timestamptz,
 -- A code works once: only a later time step is accepted.
 last_step bigint NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX authenticators_one ON cufs.authenticators(account_id) WHERE confirmed_at IS NOT NULL;
CREATE TABLE cufs.backup_codes (
 code_hash text PRIMARY KEY CHECK(length(code_hash)=64), account_id uuid NOT NULL REFERENCES cufs.accounts(id), used_at timestamptz
);
CREATE INDEX backup_codes_account ON cufs.backup_codes(account_id);
CREATE TABLE cufs.challenges (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), token_hash text NOT NULL UNIQUE CHECK(length(token_hash)=64),
 account_id uuid NOT NULL REFERENCES cufs.accounts(id), method text NOT NULL CHECK(method IN ('app','email')),
 -- Set when somebody who is signed in confirms an action; empty for signing in.
 session_hash text, mark text NOT NULL, tries integer NOT NULL DEFAULT 0,
 created_at timestamptz NOT NULL DEFAULT now(), used_at timestamptz
);
ALTER TABLE cufs.sessions ADD COLUMN verified_at timestamptz;
ALTER TABLE cufs.devices ADD COLUMN trusted_until timestamptz, ADD COLUMN trusted_mark text;
ALTER TABLE cufs.account_events DROP CONSTRAINT account_events_action_check,
 ADD CONSTRAINT account_events_action_check CHECK(action IN ('account_created','account_invited','account_disabled','password_requested','password_set','signed_in','new_device','sign_in_failed','signed_out',
 'second_step_failed','authenticator_added','authenticator_removed','backup_code_used','second_step_reset'));

-- Changes with the password and the authenticator, which ends open challenges and trusted devices by itself.
CREATE FUNCTION cufs.login_mark(p_account uuid) RETURNS text
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT encode(sha256(convert_to(a.password_hash||'|'||coalesce((SELECT x.id::text FROM cufs.authenticators x WHERE x.account_id=a.id AND x.confirmed_at IS NOT NULL),''),'UTF8')),'hex')
 FROM cufs.accounts a WHERE a.id=p_account AND a.active AND a.password_hash IS NOT NULL
$$;
CREATE FUNCTION cufs.second_step_method(p_account uuid) RETURNS text
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT CASE WHEN EXISTS(SELECT 1 FROM cufs.authenticators x WHERE x.account_id=p_account AND x.confirmed_at IS NOT NULL) THEN 'app' ELSE 'email' END
$$;
-- The account of a session that may go on. Fresh also needs a second step within the last five minutes.
CREATE FUNCTION cufs.session_holder(p_session text,p_fresh boolean) RETURNS uuid
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id FROM cufs.sessions s JOIN cufs.accounts a ON a.id=s.account_id WHERE s.token_hash=p_session AND a.active
 AND s.revoked_at IS NULL AND s.expires_at>now() AND s.seen_at>now()-interval '30 minutes' AND (NOT p_fresh OR s.verified_at>now()-interval '5 minutes')
$$;

-- For the API. After the password: no row when it changed meanwhile, 'trusted' when this device needs no code.
CREATE FUNCTION cufs.begin_sign_in(p_token_hash text,p_account uuid,p_password_hash text,p_device_hash text) RETURNS TABLE(method text,challenge uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE m text;
BEGIN
 PERFORM 1 FROM cufs.accounts a WHERE a.id=p_account AND a.active AND a.password_hash=p_password_hash;
 IF NOT FOUND THEN RETURN; END IF;
 m:=cufs.login_mark(p_account);
 IF EXISTS(SELECT 1 FROM cufs.devices d WHERE d.account_id=p_account AND d.device_hash=p_device_hash AND d.trusted_until>now() AND d.trusted_mark=m) THEN
  method:='trusted'; RETURN NEXT; RETURN;
 END IF;
 method:=cufs.second_step_method(p_account);
 INSERT INTO cufs.challenges(token_hash,account_id,method,mark) VALUES(p_token_hash,p_account,method,m) RETURNING id INTO challenge;
 RETURN NEXT;
END $$;
CREATE FUNCTION cufs.begin_confirm(p_token_hash text,p_session text) RETURNS TABLE(method text,challenge uuid)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.challenges(token_hash,account_id,method,session_hash,mark)
 SELECT p_token_hash,h,cufs.second_step_method(h),p_session,cufs.login_mark(h) FROM cufs.session_holder(p_session,false) h WHERE h IS NOT NULL RETURNING method,id
$$;
-- Counts the try before it is checked, so simultaneous guesses cannot get past the limit of five.
CREATE FUNCTION cufs.try_challenge(p_token_hash text) RETURNS TABLE(id uuid,account uuid,method text,secret bytea,last_step bigint)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH c AS (UPDATE cufs.challenges SET tries=tries+1 WHERE token_hash=p_token_hash AND used_at IS NULL AND tries<5
  AND created_at>now()-interval '10 minutes' AND mark=cufs.login_mark(account_id) RETURNING *)
 SELECT c.id,c.account_id,c.method,x.secret,x.last_step FROM c LEFT JOIN cufs.authenticators x ON x.account_id=c.account_id AND x.confirmed_at IS NOT NULL
$$;
-- The caller must undo everything when ok is false.
CREATE FUNCTION cufs.finish_challenge(p_token_hash text,p_step bigint,p_backup text,p_session text,p_device_hash text,p_detail text,p_trust boolean)
 RETURNS TABLE(ok boolean,account uuid,email text,alerts uuid[])
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE c cufs.challenges%ROWTYPE; hash text; event uuid; opened record;
BEGIN
 ok:=false; alerts:='{}';
 SELECT * INTO c FROM cufs.challenges x WHERE x.token_hash=p_token_hash AND x.used_at IS NULL AND x.tries BETWEEN 1 AND 5
 AND x.created_at>now()-interval '10 minutes' FOR UPDATE;
 IF NOT FOUND THEN RETURN NEXT; RETURN; END IF;
 SELECT a.password_hash,a.email INTO hash,email FROM cufs.accounts a WHERE a.id=c.account_id AND a.active FOR UPDATE;
 IF NOT FOUND OR c.mark IS DISTINCT FROM cufs.login_mark(c.account_id) THEN RETURN NEXT; RETURN; END IF;
 IF p_backup IS NOT NULL THEN
  UPDATE cufs.backup_codes b SET used_at=now() WHERE b.account_id=c.account_id AND b.code_hash=p_backup AND b.used_at IS NULL;
  IF NOT FOUND OR c.method<>'app' THEN RETURN NEXT; RETURN; END IF;
  INSERT INTO cufs.account_events(account_id,action,detail) VALUES(c.account_id,'backup_code_used',p_detail) RETURNING id INTO event;
  alerts:=array_append(alerts,event);
 ELSIF c.method='app' THEN
  UPDATE cufs.authenticators x SET last_step=p_step WHERE x.account_id=c.account_id AND x.confirmed_at IS NOT NULL AND x.last_step<p_step;
  IF NOT FOUND THEN RETURN NEXT; RETURN; END IF;
 END IF;
 UPDATE cufs.challenges x SET used_at=now() WHERE x.id=c.id;
 account:=c.account_id;
 IF c.session_hash IS NOT NULL THEN
  IF p_session IS DISTINCT FROM c.session_hash OR cufs.session_holder(p_session,false) IS DISTINCT FROM c.account_id THEN RETURN NEXT; RETURN; END IF;
 -- A challenge for signing in opens a new session; it never confirms one that exists.
 ELSIF EXISTS(SELECT 1 FROM cufs.sessions s WHERE s.token_hash=p_session) THEN RETURN NEXT; RETURN;
 ELSE
  SELECT * INTO opened FROM cufs.open_session(c.account_id,hash,p_session,p_device_hash,p_detail);
  IF NOT opened.opened THEN RETURN NEXT; RETURN; END IF;
  IF opened.alert IS NOT NULL THEN alerts:=array_append(alerts,opened.alert); END IF;
  IF p_trust THEN
   UPDATE cufs.devices d SET trusted_until=now()+interval '30 days',trusted_mark=c.mark WHERE d.account_id=c.account_id AND d.device_hash=p_device_hash;
  END IF;
 END IF;
 UPDATE cufs.sessions s SET verified_at=now() WHERE s.token_hash=p_session;
 ok:=true; RETURN NEXT;
END $$;
-- After the fifth wrong code, closes the challenge and returns the event that warns the person.
CREATE FUNCTION cufs.fail_challenge(p_token_hash text,p_detail text) RETURNS uuid
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH c AS (UPDATE cufs.challenges SET used_at=now() WHERE token_hash=p_token_hash AND used_at IS NULL AND tries>=5 RETURNING account_id)
 INSERT INTO cufs.account_events(account_id,action,detail) SELECT account_id,'second_step_failed',p_detail FROM c RETURNING id
$$;
CREATE FUNCTION cufs.challenge_again(p_token_hash text) RETURNS uuid
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT c.id FROM cufs.challenges c WHERE c.token_hash=p_token_hash AND c.method='email' AND c.used_at IS NULL AND c.tries<5 AND c.created_at>now()-interval '10 minutes'
$$;
CREATE FUNCTION cufs.session_fresh(p_session text) RETURNS boolean
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT cufs.session_holder(p_session,true) IS NOT NULL $$;
CREATE FUNCTION cufs.second_step_state(p_account uuid) RETURNS TABLE(method text,since timestamptz,backup_codes integer)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT cufs.second_step_method(p_account),(SELECT x.confirmed_at FROM cufs.authenticators x WHERE x.account_id=p_account AND x.confirmed_at IS NOT NULL),
 (SELECT count(*)::integer FROM cufs.backup_codes b WHERE b.account_id=p_account AND b.used_at IS NULL)
$$;
-- Setting up and removing an authenticator needs a fresh session, so an unattended computer is not enough.
CREATE FUNCTION cufs.start_authenticator(p_session text,p_secret bytea) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.session_holder(p_session,true);
BEGIN
 IF who IS NULL THEN RETURN false; END IF;
 DELETE FROM cufs.authenticators x WHERE x.account_id=who AND x.confirmed_at IS NULL;
 INSERT INTO cufs.authenticators(account_id,secret,session_hash) VALUES(who,p_secret,p_session);
 RETURN true;
END $$;
CREATE FUNCTION cufs.pending_authenticator(p_session text) RETURNS TABLE(id uuid,secret bytea)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT x.id,x.secret FROM cufs.authenticators x WHERE x.session_hash=p_session AND x.confirmed_at IS NULL
 AND x.created_at>now()-interval '30 minutes' AND x.account_id=cufs.session_holder(p_session,false)
$$;
CREATE FUNCTION cufs.put_backup_codes(p_account uuid,p_codes text[]) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 DELETE FROM cufs.backup_codes WHERE account_id=p_account;
 INSERT INTO cufs.backup_codes(code_hash,account_id) SELECT x,p_account FROM unnest(p_codes) x
$$;
CREATE FUNCTION cufs.confirm_authenticator(p_session text,p_id uuid,p_step bigint,p_codes text[]) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid; event uuid;
BEGIN
 SELECT x.account_id INTO who FROM cufs.pending_authenticator(p_session) p JOIN cufs.authenticators x ON x.id=p.id WHERE p.id=p_id;
 IF who IS NULL THEN RETURN NULL; END IF;
 PERFORM 1 FROM cufs.accounts a WHERE a.id=who FOR UPDATE;
 DELETE FROM cufs.authenticators x WHERE x.account_id=who AND x.confirmed_at IS NOT NULL AND x.id<>p_id;
 UPDATE cufs.authenticators x SET confirmed_at=now(),last_step=p_step WHERE x.id=p_id AND x.confirmed_at IS NULL;
 IF NOT FOUND THEN RETURN NULL; END IF;
 PERFORM cufs.put_backup_codes(who,p_codes);
 UPDATE cufs.sessions s SET verified_at=now() WHERE s.token_hash=p_session;
 INSERT INTO cufs.account_events(account_id,action) VALUES(who,'authenticator_added') RETURNING id INTO event;
 RETURN event;
END $$;
CREATE FUNCTION cufs.remove_authenticator(p_session text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.session_holder(p_session,true); event uuid;
BEGIN
 DELETE FROM cufs.authenticators x WHERE x.account_id=who AND x.confirmed_at IS NOT NULL;
 IF NOT FOUND THEN RETURN NULL; END IF;
 PERFORM cufs.put_backup_codes(who,'{}');
 INSERT INTO cufs.account_events(account_id,action) VALUES(who,'authenticator_removed') RETURNING id INTO event;
 RETURN event;
END $$;
CREATE FUNCTION cufs.new_backup_codes(p_session text,p_codes text[]) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.session_holder(p_session,true);
BEGIN
 IF who IS NULL OR cufs.second_step_method(who)<>'app' THEN RETURN false; END IF;
 PERFORM cufs.put_backup_codes(who,p_codes);
 RETURN true;
END $$;
-- As before, and: whoever just created the account proved both the email and the password, so that counts as a second step.
CREATE OR REPLACE FUNCTION cufs.open_session(p_account uuid,p_password_hash text,p_token_hash text,p_device_hash text,p_detail text) RETURNS TABLE(opened boolean,alert uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE known boolean; others boolean;
BEGIN
 opened:=false;
 PERFORM 1 FROM cufs.accounts a WHERE a.id=p_account AND a.active AND a.password_hash=p_password_hash FOR UPDATE;
 IF NOT FOUND THEN RETURN NEXT; RETURN; END IF;
 SELECT coalesce(bool_or(d.device_hash=p_device_hash),false),count(*)>0 INTO known,others FROM cufs.devices d WHERE d.account_id=p_account;
 INSERT INTO cufs.devices(account_id,device_hash) VALUES(p_account,p_device_hash) ON CONFLICT(account_id,device_hash) DO UPDATE SET last_seen=now();
 -- now() is the time this transaction started, so this is true only for an account made in the same transaction.
 INSERT INTO cufs.sessions(token_hash,account_id,expires_at,verified_at) VALUES(p_token_hash,p_account,now()+interval '12 hours',
  CASE WHEN EXISTS(SELECT 1 FROM cufs.account_events v WHERE v.account_id=p_account AND v.action='account_created' AND v.happened_at=now()) THEN now() END);
 INSERT INTO cufs.account_events(account_id,action,detail) VALUES(p_account,'signed_in',p_detail);
 IF others AND NOT known THEN
  INSERT INTO cufs.account_events(account_id,action,detail) VALUES(p_account,'new_device',p_detail) RETURNING id INTO alert;
 END IF;
 opened:=true; RETURN NEXT;
END $$;

-- For the worker.
CREATE FUNCTION cufs.challenge_mail(p_id uuid) RETURNS text
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.email FROM cufs.challenges c JOIN cufs.accounts a ON a.id=c.account_id AND a.active
 WHERE c.id=p_id AND c.method='email' AND c.used_at IS NULL AND c.tries<5 AND c.created_at>now()-interval '10 minutes'
$$;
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
  ('backup_code_used','A backup code was used','One of your backup codes was used in place of your authenticator app.','waiting')
 ) t(action,title,body,tone) ON t.action=v.action
 WHERE v.id=p_event ON CONFLICT DO NOTHING RETURNING id
$$;
CREATE OR REPLACE FUNCTION cufs.clean_up() RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 DELETE FROM cufs.notifications WHERE created_at<now()-interval '180 days';
 DELETE FROM cufs.sessions WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.password_codes WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.devices WHERE last_seen<now()-interval '1 year';
 DELETE FROM cufs.sign_ups WHERE created_at<now()-interval '2 days';
 DELETE FROM cufs.challenges WHERE created_at<now()-interval '1 day';
 DELETE FROM cufs.authenticators WHERE confirmed_at IS NULL AND created_at<now()-interval '1 day';
$$;
REVOKE ALL ON FUNCTION cufs.login_mark(uuid),cufs.second_step_method(uuid),cufs.session_holder(text,boolean),cufs.begin_sign_in(text,uuid,text,text),
 cufs.begin_confirm(text,text),cufs.try_challenge(text),cufs.finish_challenge(text,bigint,text,text,text,text,boolean),cufs.fail_challenge(text,text),
 cufs.challenge_again(text),cufs.session_fresh(text),cufs.second_step_state(uuid),cufs.start_authenticator(text,bytea),cufs.pending_authenticator(text),
 cufs.put_backup_codes(uuid,text[]),cufs.confirm_authenticator(text,uuid,bigint,text[]),cufs.remove_authenticator(text),cufs.new_backup_codes(text,text[]),
 cufs.challenge_mail(uuid) FROM PUBLIC;
