-- What CosmicForge holds about a person with a login: given to them, their email corrected, and the account closed. And proofs: what was checked
-- about a person or a shop, by whom, until when. Records of money and of who approved it stay; they name an account that no longer says who it was.
-- Expand step: the previous release calls none of the new functions, and the replaced ones do for it what they did.

-- Emails about an account that cannot be a notification, because they go to an address that is not, or no longer, the account's.
CREATE TABLE cufs.account_mails (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid NOT NULL REFERENCES cufs.accounts(id),
 kind text NOT NULL CHECK(kind IN ('confirm_email','email_in_use','email_changed','account_closed')),
 email text NOT NULL CHECK(email=lower(btrim(email)) AND length(email) BETWEEN 3 AND 254),
 -- More than one when an email had to be tried again.
 code_hashes text[] NOT NULL DEFAULT '{}', created_at timestamptz NOT NULL DEFAULT now(), used_at timestamptz
);
CREATE INDEX account_mails_account ON cufs.account_mails(account_id);
CREATE INDEX account_mails_codes ON cufs.account_mails USING gin(code_hashes);
-- Whose account a closed one was, only for somebody who was in a shop: who approved money must stay provable. No API reads it.
CREATE TABLE cufs.closed_accounts (account_id uuid PRIMARY KEY REFERENCES cufs.accounts(id), email text NOT NULL, closed_at timestamptz NOT NULL DEFAULT now());
ALTER TABLE cufs.retention_rules DROP CONSTRAINT retention_rules_what_check, ADD CONSTRAINT retention_rules_what_check CHECK(what IN ('checkout_details','closed_accounts'));
INSERT INTO cufs.retention_rules(what,reason) VALUES('closed_accounts','Nobody has decided yet');
ALTER TABLE cufs.account_events DROP CONSTRAINT account_events_action_check,
 ADD CONSTRAINT account_events_action_check CHECK(action IN ('account_created','account_invited','account_disabled','password_requested','password_set','signed_in','new_device','sign_in_failed','signed_out',
 'second_step_failed','authenticator_added','authenticator_removed','backup_code_used','second_step_reset','data_given','email_changed','account_closed'));

-- What somebody checked about a person or a shop, and until when that counts. The paper itself is never here: only who has it, its number there and a digest.
CREATE TABLE cufs.proofs (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), shop_id uuid REFERENCES cufs.tenants(id), person_id uuid REFERENCES cufs.people(id), kind text NOT NULL,
 source text NOT NULL CHECK(length(source) BETWEEN 1 AND 100 AND source=btrim(source) AND source !~ '[[:cntrl:]]'), source_ref text NOT NULL CHECK(source_ref ~ '^[A-Za-z0-9._:/-]{1,100}$'),
 digest text CHECK(digest ~ '^[0-9a-f]{64}$'), issued_on date NOT NULL, ends_on date NOT NULL,
 recorded_by uuid NOT NULL REFERENCES cufs.staff(id), recorded_at timestamptz NOT NULL DEFAULT now(),
 confirmed_by uuid REFERENCES cufs.staff(id), confirmed_at timestamptz,
 withdrawn_by uuid REFERENCES cufs.staff(id), withdraw_reason text CHECK(length(withdraw_reason) BETWEEN 1 AND 500), withdrawn_at timestamptz,
 CHECK(num_nonnulls(shop_id,person_id)=1), CHECK(kind=ANY(CASE WHEN shop_id IS NULL THEN ARRAY['identity','address','face','licence'] ELSE ARRAY['company','owners','address','licence','bank_account'] END)),
 CHECK(ends_on>=issued_on AND ends_on<=issued_on+3660), CHECK(num_nonnulls(confirmed_by,confirmed_at) IN (0,2)), CHECK(confirmed_by<>recorded_by),
 CHECK(num_nonnulls(withdrawn_by,withdraw_reason,withdrawn_at) IN (0,3))
);
CREATE INDEX proofs_shop ON cufs.proofs(shop_id) WHERE shop_id IS NOT NULL;
CREATE INDEX proofs_person ON cufs.proofs(person_id) WHERE person_id IS NOT NULL;
CREATE FUNCTION cufs.guard_proof() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE later text[] := CASE WHEN OLD.confirmed_at IS NULL AND NEW.withdrawn_at IS NULL THEN ARRAY['confirmed_by','confirmed_at'] ELSE ARRAY['withdrawn_by','withdraw_reason','withdrawn_at'] END;
BEGIN
 IF OLD.withdrawn_at IS NOT NULL OR to_jsonb(NEW)-later<>to_jsonb(OLD)-later THEN RAISE EXCEPTION 'a proof can only be confirmed and then withdrawn'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.proofs FOR EACH ROW EXECUTE FUNCTION cufs.guard_proof();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.proofs FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.proof_state(p cufs.proofs) RETURNS text LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT CASE WHEN p.withdrawn_at IS NOT NULL THEN 'withdrawn' WHEN p.ends_on<(now() AT TIME ZONE 'Africa/Lagos')::date THEN 'ended' WHEN p.confirmed_at IS NULL THEN 'waiting' ELSE 'valid' END
$$;
-- Somebody an app told us about, who signed in later, is one person with two records.
CREATE FUNCTION cufs.same_person(p_person uuid) RETURNS uuid LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT coalesce(p.same_as,p.id) FROM cufs.people p WHERE p.id=p_person $$;

-- Every function for a person's own account starts here. They need the second step within the last five minutes.
CREATE FUNCTION cufs.person_check(p_session text,p_staff boolean) RETURNS uuid LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.session_holder(p_session,false);
BEGIN
 IF me IS NULL THEN RAISE EXCEPTION 'not signed in' USING ERRCODE='CF013'; END IF;
 -- What staff did must stay tied to a name, so their account changes only through a security admin.
 IF NOT p_staff AND EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id=me) THEN RAISE EXCEPTION 'an account of staff' USING ERRCODE='CF010'; END IF;
 IF cufs.session_holder(p_session,true) IS NULL THEN RAISE EXCEPTION 'second step needed' USING ERRCODE='CF011'; END IF;
 RETURN me;
END $$;
-- Everything about the person themselves, without secrets or their digests. What they did in a shop belongs to the shop's records.
CREATE FUNCTION cufs.my_data(p_session text) RETURNS TABLE(data jsonb,event uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.person_check(p_session,true);
BEGIN
 SELECT jsonb_build_object(
  'account',(SELECT jsonb_build_object('actor',cufs.actor_of('cosmicforge-pay',a.id::text),'email',a.email,'created_at',a.created_at,'second_step',cufs.second_step_method(a.id),
   'backup_codes_left',(SELECT count(*) FROM cufs.backup_codes b WHERE b.account_id=me AND b.used_at IS NULL)) FROM cufs.accounts a WHERE a.id=me),
  'shops',(SELECT coalesce(jsonb_agg(jsonb_build_object('merchant_id',t.id,'name',t.name,'role',m.role,'member',m.active) ORDER BY t.name,t.id),'[]') FROM cufs.memberships m JOIN cufs.tenants t ON t.id=m.tenant_id
   WHERE m.issuer='cosmicforge-pay' AND m.subject=me::text),
  'team_changes',(SELECT coalesce(jsonb_agg(jsonb_build_object('at',v.happened_at,'shop',t.name,'action',v.action,'role',v.role,'about_you',v.account_id=me,'by_you',v.actor_id=me) ORDER BY v.happened_at DESC),'[]')
   FROM cufs.team_events v JOIN cufs.tenants t ON t.id=v.tenant_id WHERE me IN (v.account_id,v.actor_id)),
  'apps',(SELECT coalesce(jsonb_agg(jsonb_build_object('app',c.code,'name',c.name,'your_id_there',l.id,'roles',l.roles,'shares',l.shares,'connected_at',l.connected_at,'known_since',l.created_at) ORDER BY c.code),'[]')
   FROM cufs.people p JOIN cufs.app_people l ON l.person_id=p.id JOIN cufs.connected_apps c ON c.id=l.app_id WHERE p.account_id=me),
  'proofs',(SELECT coalesce(jsonb_agg(jsonb_build_object('kind',x.kind,'source',x.source,'issued_on',x.issued_on,'ends_on',x.ends_on,'state',cufs.proof_state(x)) ORDER BY x.recorded_at DESC),'[]')
   FROM cufs.proofs x JOIN cufs.people p ON p.id=cufs.same_person(x.person_id) WHERE p.account_id=me),
  'sessions',(SELECT coalesce(jsonb_agg(jsonb_build_object('browser',s.browser,'opened_at',s.created_at,'seen_at',s.seen_at,'ended_at',coalesce(s.revoked_at,CASE WHEN s.expires_at<now() THEN s.expires_at END)) ORDER BY s.created_at DESC),'[]')
   FROM cufs.sessions s WHERE s.account_id=me),
  'devices',(SELECT coalesce(jsonb_agg(jsonb_build_object('first_seen',d.first_seen,'last_seen',d.last_seen,'trusted_until',d.trusted_until) ORDER BY d.last_seen DESC),'[]') FROM cufs.devices d WHERE d.account_id=me),
  'events',(SELECT coalesce(jsonb_agg(jsonb_build_object('at',v.happened_at,'action',v.action,'detail',v.detail) ORDER BY v.happened_at DESC),'[]')
   FROM (SELECT * FROM cufs.account_events x WHERE x.account_id=me ORDER BY x.happened_at DESC LIMIT 5000) v),
  'notifications',(SELECT coalesce(jsonb_agg(jsonb_build_object('at',n.created_at,'title',n.title,'body',n.body,'read_at',n.read_at) ORDER BY n.created_at DESC),'[]')
   FROM (SELECT * FROM cufs.visible_notifications(me) x ORDER BY x.created_at DESC LIMIT 5000) n),
  'notification_settings',(SELECT jsonb_object_agg(s.topic,s.email) FROM cufs.my_settings(me) s)) INTO data;
 INSERT INTO cufs.account_events(account_id,action) VALUES(me,'data_given') RETURNING id INTO event;
 RETURN NEXT;
END $$;

-- The new address is told, and nothing changes until its owner opens the link in the same account. The answer is the same when the address has an account already.
CREATE FUNCTION cufs.request_email_change(p_session text,p_email text) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.person_check(p_session,false); v_id uuid;
BEGIN
 PERFORM 1 FROM cufs.accounts a WHERE a.id=me FOR UPDATE; -- one request counts at a time
 IF EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.id=me AND a.email=p_email) OR p_email LIKE '%@closed.invalid' THEN RAISE EXCEPTION 'not a new address' USING ERRCODE='CF025'; END IF;
 UPDATE cufs.account_mails m SET used_at=now() WHERE m.account_id=me AND m.kind='confirm_email' AND m.used_at IS NULL;
 INSERT INTO cufs.account_mails(account_id,kind,email) VALUES(me,CASE WHEN EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.email=p_email) THEN 'email_in_use' ELSE 'confirm_email' END,p_email) RETURNING id INTO v_id;
 RETURN v_id;
END $$;
-- No row when the link does not work, or not for this account. The old address hears of it too.
CREATE FUNCTION cufs.confirm_email_change(p_session text,p_code_hash text) RETURNS TABLE(email text,event uuid,mail uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE me uuid := cufs.session_holder(p_session,false); v_old text; v_new text; v_mail uuid; v_event uuid;
BEGIN
 SELECT a.email INTO v_old FROM cufs.accounts a WHERE a.id=me;
 SELECT m.email INTO v_new FROM cufs.account_mails m WHERE m.account_id=me AND m.code_hashes @> ARRAY[p_code_hash];
 IF v_new IS NULL THEN RETURN; END IF;
 -- The locks of signing up and of joining a shop: they find an account by its address.
 PERFORM pg_advisory_xact_lock(k) FROM (SELECT hashtextextended(x,7) AS k FROM unnest(ARRAY[v_old,v_new]) x ORDER BY 1) q;
 PERFORM 1 FROM cufs.accounts a WHERE a.id=me AND a.active AND a.email=v_old FOR UPDATE;
 IF NOT FOUND OR EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.email=v_new) OR EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id=me) THEN RETURN; END IF;
 UPDATE cufs.account_mails m SET used_at=now() WHERE m.account_id=me AND m.code_hashes @> ARRAY[p_code_hash] AND m.used_at IS NULL AND m.created_at>now()-interval '1 hour';
 IF NOT FOUND THEN RETURN; END IF;
 UPDATE cufs.accounts a SET email=v_new WHERE a.id=me;
 UPDATE cufs.sessions s SET revoked_at=now() WHERE s.account_id=me AND s.token_hash<>p_session AND s.revoked_at IS NULL;
 UPDATE cufs.password_codes c SET used_at=now() WHERE c.account_id=me AND c.used_at IS NULL; -- they were sent to the old address
 INSERT INTO cufs.account_events(account_id,action) VALUES(me,'email_changed') RETURNING id INTO v_event;
 INSERT INTO cufs.account_mails(account_id,kind,email) VALUES(me,'email_changed',v_old) RETURNING id INTO v_mail;
 RETURN QUERY SELECT v_new,v_event,v_mail;
END $$;
-- For good. Records that point at the account stay, and it no longer says whose it was.
CREATE FUNCTION cufs.close_account(p_session text,p_email text) RETURNS TABLE(mail uuid,team uuid[]) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE me uuid := cufs.person_check(p_session,false); v_mail uuid; v_team uuid[] := '{}'; v_event uuid; m record; r record;
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.id=me AND a.email=p_email) THEN RAISE EXCEPTION 'not the address of this account' USING ERRCODE='CF025'; END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended(p_email,7)); -- nobody joins a shop with this address meanwhile
 PERFORM 1 FROM cufs.tenants t WHERE t.id IN (SELECT x.tenant_id FROM cufs.memberships x WHERE x.issuer='cosmicforge-pay' AND x.subject=me::text AND x.active) ORDER BY t.id FOR UPDATE;
 PERFORM 1 FROM cufs.accounts a WHERE a.id=me AND a.active AND a.email=p_email FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'changed meanwhile' USING ERRCODE='CF023'; END IF;
 -- As in change_member: a shop never loses the last owner who can sign in.
 IF EXISTS(SELECT 1 FROM cufs.memberships x JOIN cufs.tenants t ON t.id=x.tenant_id AND t.active WHERE x.issuer='cosmicforge-pay' AND x.subject=me::text AND x.active AND x.role='owner'
  AND NOT EXISTS(SELECT 1 FROM cufs.memberships o JOIN cufs.accounts a ON a.id::text=o.subject AND a.active AND a.id<>me WHERE o.tenant_id=x.tenant_id AND o.issuer='cosmicforge-pay' AND o.active AND o.role='owner'))
 THEN RAISE EXCEPTION 'the last owner of a shop' USING ERRCODE='CF028'; END IF;
 FOR r IN SELECT x.code FROM cufs.my_apps(p_session) x LOOP PERFORM cufs.disconnect_app(p_session,r.code); END LOOP;
 IF EXISTS(SELECT 1 FROM cufs.memberships x WHERE x.issuer='cosmicforge-pay' AND x.subject=me::text) THEN INSERT INTO cufs.closed_accounts(account_id,email) VALUES(me,p_email); END IF;
 FOR m IN SELECT x.tenant_id,x.role FROM cufs.memberships x WHERE x.issuer='cosmicforge-pay' AND x.subject=me::text AND x.active ORDER BY x.tenant_id LOOP
  UPDATE cufs.memberships x SET active=false WHERE x.tenant_id=m.tenant_id AND x.issuer='cosmicforge-pay' AND x.subject=me::text;
  INSERT INTO cufs.team_events(tenant_id,account_id,actor_id,action,role) VALUES(m.tenant_id,me,me,'removed',m.role) RETURNING id INTO v_event;
  PERFORM cufs.team_audit(m.tenant_id,me,'member.removed user='||me);
  v_team := v_team||v_event;
 END LOOP;
 DELETE FROM cufs.notifications x WHERE x.account_id=me;
 DELETE FROM cufs.notification_settings x WHERE x.account_id=me;
 DELETE FROM cufs.challenges x WHERE x.account_id=me;
 DELETE FROM cufs.backup_codes x WHERE x.account_id=me;
 DELETE FROM cufs.authenticators x WHERE x.account_id=me;
 DELETE FROM cufs.password_codes x WHERE x.account_id=me;
 DELETE FROM cufs.devices x WHERE x.account_id=me;
 DELETE FROM cufs.sessions x WHERE x.account_id=me;
 DELETE FROM cufs.account_mails x WHERE x.account_id=me;
 DELETE FROM cufs.sign_ups x WHERE x.email=p_email;
 DELETE FROM cufs.invitations x WHERE x.email=p_email;
 UPDATE cufs.accounts a SET email='closed-'||me||'@closed.invalid',password_hash=NULL,active=false WHERE a.id=me;
 INSERT INTO cufs.account_events(account_id,action) VALUES(me,'account_closed');
 INSERT INTO cufs.account_mails(account_id,kind,email) VALUES(me,'account_closed',p_email) RETURNING id INTO v_mail;
 RETURN QUERY SELECT v_mail,v_team;
END $$;

-- For the worker. No row when the email would not help any more.
CREATE FUNCTION cufs.account_mail(p_id uuid) RETURNS TABLE(kind text,email text) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT m.kind,m.email FROM cufs.account_mails m WHERE m.id=p_id AND m.used_at IS NULL AND m.created_at>now()-CASE m.kind WHEN 'confirm_email' THEN interval '1 hour' ELSE interval '1 day' END
 AND (m.kind<>'email_in_use' OR EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.email=m.email AND a.active))
$$;
CREATE FUNCTION cufs.email_change_code(p_id uuid,p_code_hash text) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 UPDATE cufs.account_mails SET code_hashes=array_append(code_hashes,p_code_hash) WHERE id=p_id AND kind='confirm_email' AND used_at IS NULL AND length(p_code_hash)=64 AND created_at>now()-interval '1 hour';
 RETURN FOUND;
END $$;
-- As in 008, plus the two new events.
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
 WHERE v.id=p_event ON CONFLICT DO NOTHING RETURNING id
$$;
-- As in 009, but somebody who closed their account left by themselves.
CREATE OR REPLACE FUNCTION cufs.notify_team(p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH e AS (SELECT v.*,t.name AS shop,coalesce(c.email,w.email) AS who,b.email AS actor FROM cufs.team_events v JOIN cufs.tenants t ON t.id=v.tenant_id
   JOIN cufs.accounts w ON w.id=v.account_id JOIN cufs.accounts b ON b.id=v.actor_id
   LEFT JOIN cufs.closed_accounts c ON c.account_id=v.account_id WHERE v.id=p_event),
 r AS (SELECT a.id AS person,a.id=e.account_id AS own,e.* FROM e JOIN cufs.accounts a ON a.active AND a.id<>e.actor_id AND (a.id=e.account_id OR cufs.is_owner(e.tenant_id,a.id))),
 x(account_id,tenant_id,topic,title,body,link,tone,facts) AS (SELECT r.person,
   -- Somebody who left the shop can no longer see its notifications, so this one belongs to the account.
   CASE WHEN r.own AND r.action='removed' THEN NULL ELSE r.tenant_id END,CASE WHEN r.own AND r.action='removed' THEN 'security' ELSE 'team' END,
   CASE WHEN r.own AND r.action='removed' THEN 'You were removed from a shop' WHEN r.own THEN 'Your role has changed'
    WHEN r.action='joined' THEN 'Someone joined your shop' WHEN r.action='removed' AND r.account_id=r.actor_id THEN 'Someone left your shop' WHEN r.action='removed' THEN 'Someone was removed from your shop' ELSE 'A role in your shop has changed' END,
   CASE WHEN r.own AND r.action='removed' THEN 'You can no longer open '||r.shop||'.' WHEN r.own THEN 'Your role at '||r.shop||' is now '||cufs.role_name(r.role)||'.'
    WHEN r.action='joined' THEN r.who||' joined '||r.shop||' as '||cufs.role_name(r.role)||'.' WHEN r.action='removed' AND r.account_id=r.actor_id THEN r.who||' closed their account and left '||r.shop||'.'
    WHEN r.action='removed' THEN r.actor||' removed '||r.who||' from '||r.shop||'.'
    ELSE r.actor||' made '||r.who||' '||cufs.role_name(r.role)||' at '||r.shop||'.' END,
   CASE WHEN r.own THEN '/overview' ELSE '/team' END,CASE WHEN r.action='removed' THEN 'waiting' WHEN r.action='joined' THEN 'good' ELSE '' END,
   jsonb_build_array(jsonb_build_array('Shop',r.shop))||CASE WHEN r.own THEN '[]'::jsonb ELSE jsonb_build_array(jsonb_build_array('Person',r.who)) END
   ||CASE WHEN r.action='removed' THEN '[]'::jsonb ELSE jsonb_build_array(jsonb_build_array('Role',cufs.role_name(r.role))) END FROM r)
 INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT x.account_id,x.tenant_id,p_event,x.topic,x.title,x.body,x.link,jsonb_build_object('tag','Team','tone',x.tone,'button',CASE WHEN x.link='/team' THEN 'See the team' ELSE 'Open CosmicForge Pay' END,'facts',x.facts),
  CASE WHEN cufs.wants_email(x.account_id,x.topic) THEN 'queued' ELSE 'off' END FROM x ON CONFLICT DO NOTHING RETURNING id,email_state='queued'
$$;
-- As in 039, plus the emails above and the closed accounts.
CREATE OR REPLACE FUNCTION cufs.clean_up() RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 DELETE FROM cufs.notifications WHERE created_at<now()-interval '180 days';
 DELETE FROM cufs.sessions WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.password_codes WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.devices WHERE last_seen<now()-interval '1 year';
 DELETE FROM cufs.sign_ups WHERE created_at<now()-interval '2 days';
 DELETE FROM cufs.challenges WHERE created_at<now()-interval '1 day';
 DELETE FROM cufs.authenticators WHERE confirmed_at IS NULL AND created_at<now()-interval '1 day';
 DELETE FROM cufs.invitations WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.app_tokens WHERE expires_at<now()-interval '1 day';
 DELETE FROM cufs.app_codes WHERE expires_at<now()-interval '1 day';
 DELETE FROM cufs.account_mails WHERE created_at<now()-interval '2 days';
 -- Whose account it was, once the rule for it is over and no hold needs a shop they were in.
 DELETE FROM cufs.closed_accounts c USING cufs.retention_rules r WHERE r.what='closed_accounts' AND c.closed_at<now()-make_interval(days=>r.days)
  AND NOT EXISTS(SELECT 1 FROM cufs.legal_holds h JOIN cufs.memberships m ON m.tenant_id=h.shop_id WHERE h.ended_at IS NULL AND m.issuer='cosmicforge-pay' AND m.subject=c.account_id::text);
$$;

-- Staff of compliance record a proof, and somebody else of compliance confirms it. Either may withdraw it at once.
CREATE FUNCTION cufs.staff_proofs(p_session text,p_shop uuid,p_state text) RETURNS TABLE(id uuid,shop_id uuid,app_person_id uuid,about text,kind text,source text,source_ref text,digest text,issued_on text,ends_on text,state text,
 recorded_by text,recorded_at timestamptz,confirmed_by text,confirmed_at timestamptz,withdrawn_by text,withdraw_reason text,withdrawn_at timestamptz) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['compliance','auditor'],false);
 RETURN QUERY SELECT p.id,p.shop_id,l.id,coalesce(t.name,a.email,c.name||' '||l.subject_ref,'Somebody'),p.kind,p.source,p.source_ref,p.digest,p.issued_on::text,p.ends_on::text,cufs.proof_state(p),
  x.name,p.recorded_at,y.name,p.confirmed_at,z.name,p.withdraw_reason,p.withdrawn_at
  FROM cufs.proofs p LEFT JOIN cufs.tenants t ON t.id=p.shop_id LEFT JOIN cufs.people q ON q.id=cufs.same_person(p.person_id) LEFT JOIN cufs.accounts a ON a.id=q.account_id
  LEFT JOIN LATERAL (SELECT * FROM cufs.app_people k WHERE k.person_id=q.id ORDER BY k.created_at LIMIT 1) l ON true LEFT JOIN cufs.connected_apps c ON c.id=l.app_id
  JOIN cufs.staff x ON x.id=p.recorded_by LEFT JOIN cufs.staff y ON y.id=p.confirmed_by LEFT JOIN cufs.staff z ON z.id=p.withdrawn_by
  WHERE (p_shop IS NULL OR p.shop_id=p_shop) AND (p_state='' OR cufs.proof_state(p)=p_state) ORDER BY p.recorded_at DESC,p.id LIMIT 500;
END $$;
CREATE FUNCTION cufs.staff_proof_add(p_session text,p_shop uuid,p_email text,p_app_person uuid,p_kind text,p_source text,p_ref text,p_digest text,p_issued date,p_ends date) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance'],true); v_person uuid; v_account uuid; v_id uuid; today date := (now() AT TIME ZONE 'Africa/Lagos')::date;
BEGIN
 IF num_nonnulls(p_shop,p_email,p_app_person)<>1 OR p_issued>today OR p_ends<today THEN RAISE EXCEPTION 'not a proof that counts' USING ERRCODE='CF025'; END IF;
 IF p_shop IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.tenants t WHERE t.id=p_shop) THEN RAISE EXCEPTION 'no such shop' USING ERRCODE='CF024'; END IF;
 IF p_email IS NOT NULL THEN
  SELECT a.id INTO v_account FROM cufs.accounts a WHERE a.email=p_email AND a.active FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'no such account' USING ERRCODE='CF024'; END IF;
  INSERT INTO cufs.people(account_id) VALUES(v_account) ON CONFLICT(account_id) DO NOTHING;
  SELECT p.id INTO v_person FROM cufs.people p WHERE p.account_id=v_account;
 ELSIF p_app_person IS NOT NULL THEN
  SELECT l.person_id INTO v_person FROM cufs.app_people l WHERE l.id=p_app_person;
  IF NOT FOUND THEN RAISE EXCEPTION 'no such person' USING ERRCODE='CF024'; END IF;
 END IF;
 INSERT INTO cufs.proofs(shop_id,person_id,kind,source,source_ref,digest,issued_on,ends_on,recorded_by) VALUES(p_shop,v_person,p_kind,p_source,p_ref,p_digest,p_issued,p_ends,me) RETURNING id INTO v_id;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(me,'proof.recorded',p_shop,v_id,p_kind||', '||p_source);
 RETURN v_id;
EXCEPTION WHEN check_violation THEN RAISE EXCEPTION 'not a proof that counts' USING ERRCODE='CF025';
END $$;
CREATE FUNCTION cufs.staff_proof_act(p_session text,p_id uuid,p_action text,p_reason text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance'],true); p cufs.proofs%ROWTYPE;
BEGIN
 SELECT * INTO p FROM cufs.proofs x WHERE x.id=p_id FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such proof' USING ERRCODE='CF024'; END IF;
 IF p_action='confirm' THEN
  IF cufs.proof_state(p)<>'waiting' THEN RAISE EXCEPTION 'nothing to confirm' USING ERRCODE='CF023'; END IF;
  IF p.recorded_by=me THEN RAISE EXCEPTION 'somebody else must confirm it' USING ERRCODE='CF022'; END IF;
  UPDATE cufs.proofs x SET confirmed_by=me,confirmed_at=now() WHERE x.id=p_id;
 ELSIF p_action='withdraw' THEN
  IF p.withdrawn_at IS NOT NULL THEN RAISE EXCEPTION 'withdrawn already' USING ERRCODE='CF023'; END IF;
  UPDATE cufs.proofs x SET withdrawn_by=me,withdraw_reason=p_reason,withdrawn_at=now() WHERE x.id=p_id;
 ELSE RAISE EXCEPTION 'unknown action' USING ERRCODE='CF025'; END IF;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(me,CASE p_action WHEN 'confirm' THEN 'proof.confirmed' ELSE 'proof.withdrawn' END,p.shop_id,p_id,p_reason);
END $$;
-- For the shop itself: what was checked about it, not who did it nor why it was withdrawn.
CREATE FUNCTION cufs.shop_proofs(p_tenant uuid) RETURNS TABLE(kind text,source text,issued_on text,ends_on text,state text) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT p.kind,p.source,p.issued_on::text,p.ends_on::text,cufs.proof_state(p) FROM cufs.proofs p WHERE p.shop_id=p_tenant ORDER BY p.recorded_at DESC,p.id LIMIT 500
$$;
ALTER TABLE cufs.alerts DROP CONSTRAINT alerts_kind_check, ADD CONSTRAINT alerts_kind_check CHECK(kind IN
 ('unanswered_payout','unanswered_settlement','unanswered_return','not_moving','plan_needs_attention','held_payment','failed_job','backup_old','unanswered_payment','provider_down','provider_message','proof_ending'));
-- Same as 042, plus proofs that end.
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
  UNION SELECT 'backup_old','backup' WHERE coalesce((SELECT max(b.tested_at) FROM cufs.backups b),(SELECT m.applied_at FROM cufs.schema_migrations m WHERE m.version=34))<now()-p_backup_age
 ON CONFLICT(kind,subject) DO UPDATE SET seen_at=now();
 -- What was solved stays for a day, so something that comes and goes does not send a message every time.
 DELETE FROM cufs.alerts a WHERE a.seen_at<now()-interval '1 day';
 SELECT max(a.told_at) INTO last_told FROM cufs.alerts a;
 IF last_told>now()-interval '1 hour' OR (last_told>now()-interval '1 day' AND NOT EXISTS(SELECT 1 FROM cufs.alerts a WHERE a.seen_at=now() AND a.told_at IS NULL)) THEN RETURN; END IF;
 RETURN QUERY SELECT a.kind,count(*),min(a.since),(array_agg(a.subject ORDER BY a.since,a.subject))[1:3] FROM cufs.alerts a WHERE a.seen_at=now() GROUP BY a.kind ORDER BY a.kind;
END $$;
REVOKE ALL ON FUNCTION cufs.guard_proof(),cufs.proof_state(cufs.proofs),cufs.same_person(uuid),cufs.person_check(text,boolean),cufs.my_data(text),cufs.request_email_change(text,text),cufs.confirm_email_change(text,text),
 cufs.close_account(text,text),cufs.account_mail(uuid),cufs.email_change_code(uuid,text),cufs.staff_proofs(text,uuid,text),cufs.staff_proof_add(text,uuid,text,uuid,text,text,text,text,date,date),
 cufs.staff_proof_act(text,uuid,text,text),cufs.shop_proofs(uuid) FROM PUBLIC;
