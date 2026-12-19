-- Owners manage who works in their shop. The API's database account still cannot change members by itself:
-- every change needs the session of an active owner who did a second step within the last five minutes.
CREATE TABLE cufs.invitations (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant_id uuid NOT NULL REFERENCES cufs.tenants(id),
 email text NOT NULL CHECK(email=lower(btrim(email)) AND length(email) BETWEEN 3 AND 254),
 role text NOT NULL CHECK(role IN ('owner','maker','checker','developer','auditor','sandbox_operator')),
 invited_by uuid NOT NULL REFERENCES cufs.accounts(id),
 -- More than one when an email had to be tried again.
 code_hashes text[] NOT NULL DEFAULT '{}',
 created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL DEFAULT now()+interval '7 days',
 closed_at timestamptz
);
CREATE UNIQUE INDEX invitations_open ON cufs.invitations(tenant_id,email) WHERE closed_at IS NULL;
CREATE INDEX invitations_codes ON cufs.invitations USING gin(code_hashes);
CREATE TABLE cufs.team_events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant_id uuid NOT NULL REFERENCES cufs.tenants(id),
 account_id uuid NOT NULL REFERENCES cufs.accounts(id), actor_id uuid NOT NULL REFERENCES cufs.accounts(id),
 action text NOT NULL CHECK(action IN ('joined','role_changed','removed')), role text NOT NULL,
 happened_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.team_events FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
ALTER TABLE cufs.notifications DROP CONSTRAINT notifications_topic_check,
 ADD CONSTRAINT notifications_topic_check CHECK(topic IN ('security','approvals','decisions','payments','team'));
ALTER TABLE cufs.notification_settings DROP CONSTRAINT notification_settings_topic_check,
 ADD CONSTRAINT notification_settings_topic_check CHECK(topic IN ('approvals','decisions','payments','team'));
CREATE OR REPLACE FUNCTION cufs.my_settings(p_account uuid) RETURNS TABLE(topic text,email boolean)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT t.topic,cufs.wants_email(p_account,t.topic) FROM unnest(ARRAY['approvals','decisions','payments','team']) WITH ORDINALITY t(topic,n) ORDER BY t.n
$$;

CREATE FUNCTION cufs.is_owner(p_tenant uuid,p_account uuid) RETURNS boolean
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.memberships m JOIN cufs.tenants t ON t.id=m.tenant_id AND t.active JOIN cufs.accounts a ON a.id=p_account AND a.active
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.subject=p_account::text AND m.role='owner' AND m.active)
$$;
-- The owner who makes a change. Locks the shop, so two simultaneous changes cannot both remove an owner.
CREATE FUNCTION cufs.team_owner(p_session text,p_tenant uuid) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.session_holder(p_session,true);
BEGIN
 PERFORM 1 FROM cufs.tenants t WHERE t.id=p_tenant AND t.active FOR UPDATE;
 IF NOT FOUND OR who IS NULL OR NOT cufs.is_owner(p_tenant,who) THEN RETURN NULL; END IF;
 RETURN who;
END $$;
CREATE FUNCTION cufs.team_audit(p_tenant uuid,p_actor uuid,p_action text) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox',cufs.actor_of('cosmicforge-pay',p_actor::text),p_action,p_tenant);
END $$;
CREATE FUNCTION cufs.role_name(p_role text) RETURNS text
 LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE p_role WHEN 'owner' THEN 'Owner' WHEN 'maker' THEN 'Finance maker' WHEN 'checker' THEN 'Finance approver'
 WHEN 'developer' THEN 'Developer' WHEN 'auditor' THEN 'Auditor' ELSE 'Sandbox operator' END
$$;

-- For the API. Reading needs an owner's open session; a recent second step is not needed.
CREATE FUNCTION cufs.team_members(p_session text,p_tenant uuid) RETURNS TABLE(id uuid,email text,role text,second_step text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id,a.email,m.role,cufs.second_step_method(a.id) FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND cufs.is_owner(p_tenant,cufs.session_holder(p_session,false)) ORDER BY a.email
$$;
-- An invitation lasts only as long as the person who sent it is an owner.
CREATE FUNCTION cufs.team_invitations(p_session text,p_tenant uuid) RETURNS TABLE(id uuid,email text,role text,invited_by text,expires_at timestamptz,expired boolean)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT i.id,i.email,i.role,a.email,i.expires_at,i.expires_at<=now() FROM cufs.invitations i JOIN cufs.accounts a ON a.id=i.invited_by
 WHERE i.tenant_id=p_tenant AND i.closed_at IS NULL AND cufs.is_owner(p_tenant,i.invited_by) AND cufs.is_owner(p_tenant,cufs.session_holder(p_session,false)) ORDER BY i.email
$$;
-- Inviting the same person again replaces the first invitation, so its links stop working.
CREATE FUNCTION cufs.invite_member(p_session text,p_tenant uuid,p_email text,p_role text) RETURNS TABLE(status text,id uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.team_owner(p_session,p_tenant);
BEGIN
 IF who IS NULL THEN status:='refused'; RETURN NEXT; RETURN; END IF;
 IF EXISTS(SELECT 1 FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject
  WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND a.email=p_email) THEN status:='member'; RETURN NEXT; RETURN; END IF;
 UPDATE cufs.invitations i SET closed_at=now() WHERE i.tenant_id=p_tenant AND i.email=p_email AND i.closed_at IS NULL;
 INSERT INTO cufs.invitations(tenant_id,email,role,invited_by) VALUES(p_tenant,p_email,p_role,who) RETURNING invitations.id INTO id;
 PERFORM cufs.team_audit(p_tenant,who,'member.invited invitation='||id||' role='||p_role);
 status:='done'; RETURN NEXT;
END $$;
CREATE FUNCTION cufs.cancel_invitation(p_session text,p_tenant uuid,p_id uuid) RETURNS text
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.team_owner(p_session,p_tenant);
BEGIN
 IF who IS NULL THEN RETURN 'refused'; END IF;
 UPDATE cufs.invitations i SET closed_at=now() WHERE i.tenant_id=p_tenant AND i.id=p_id AND i.closed_at IS NULL;
 IF NOT FOUND THEN RETURN 'missing'; END IF;
 PERFORM cufs.team_audit(p_tenant,who,'member.invitation_cancelled invitation='||p_id);
 RETURN 'done';
END $$;
-- Without a role, removes the member. The record is kept, because past actions refer to it.
CREATE FUNCTION cufs.change_member(p_session text,p_tenant uuid,p_account uuid,p_role text) RETURNS TABLE(status text,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who uuid:=cufs.team_owner(p_session,p_tenant); old text;
BEGIN
 IF who IS NULL THEN status:='refused'; RETURN NEXT; RETURN; END IF;
 SELECT m.role INTO old FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.subject=p_account::text AND m.active;
 IF old IS NULL THEN status:='missing'; RETURN NEXT; RETURN; END IF;
 status:='done';
 IF old=p_role THEN RETURN NEXT; RETURN; END IF;
 -- Only owners who can still sign in count.
 IF old='owner' AND NOT EXISTS(SELECT 1 FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject AND a.active AND a.id<>p_account
  WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND m.role='owner') THEN status:='last_owner'; RETURN NEXT; RETURN; END IF;
 UPDATE cufs.memberships m SET role=coalesce(p_role,m.role),active=p_role IS NOT NULL
  WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.subject=p_account::text;
 INSERT INTO cufs.team_events(tenant_id,account_id,actor_id,action,role)
 VALUES(p_tenant,p_account,who,CASE WHEN p_role IS NULL THEN 'removed' ELSE 'role_changed' END,coalesce(p_role,old)) RETURNING id INTO event;
 PERFORM cufs.team_audit(p_tenant,who,CASE WHEN p_role IS NULL THEN 'member.removed user='||p_account ELSE 'member.set user='||p_account||' role='||p_role END);
 RETURN NEXT;
END $$;

-- For anyone with the emailed code. Empty for a disabled account: an owner cannot switch it on again.
CREATE FUNCTION cufs.open_invitation(p_code_hash text) RETURNS TABLE(id uuid,tenant uuid,shop text,role text,email text,known boolean)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT i.id,t.id,t.name,i.role,i.email,a.password_hash IS NOT NULL FROM cufs.invitations i JOIN cufs.tenants t ON t.id=i.tenant_id AND t.active
 LEFT JOIN cufs.accounts a ON a.email=i.email WHERE i.code_hashes @> ARRAY[p_code_hash] AND i.closed_at IS NULL AND i.expires_at>now()
 AND coalesce(a.active,true) AND cufs.is_owner(i.tenant_id,i.invited_by)
$$;
-- The password is used only when the person has none yet. Empty when the link no longer works.
CREATE FUNCTION cufs.accept_invitation(p_code_hash text,p_password_hash text) RETURNS TABLE(account uuid,tenant uuid,created boolean,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i record;
BEGIN
 -- The same lock as for confirming a sign-up: both can create the account of this email.
 PERFORM pg_advisory_xact_lock(hashtextextended(v.email,7)) FROM cufs.invitations v WHERE v.code_hashes @> ARRAY[p_code_hash];
 PERFORM 1 FROM cufs.tenants t WHERE t.id IN (SELECT v.tenant_id FROM cufs.invitations v WHERE v.code_hashes @> ARRAY[p_code_hash]) FOR UPDATE;
 SELECT * INTO i FROM cufs.open_invitation(p_code_hash);
 IF NOT FOUND THEN RETURN; END IF;
 created:=NOT i.known;
 IF created THEN
  IF p_password_hash IS NULL THEN RETURN; END IF;
  INSERT INTO cufs.accounts(email,password_hash) VALUES(i.email,p_password_hash) ON CONFLICT(email) DO NOTHING RETURNING id INTO account;
  IF account IS NOT NULL THEN
   INSERT INTO cufs.account_events(account_id,action) VALUES(account,'account_created');
  ELSE
   -- An account that was made for the person, who never chose a password.
   UPDATE cufs.accounts a SET password_hash=p_password_hash WHERE a.email=i.email AND a.active AND a.password_hash IS NULL RETURNING a.id INTO account;
   IF account IS NULL THEN RETURN; END IF;
   UPDATE cufs.password_codes c SET used_at=now() WHERE c.account_id=account AND c.used_at IS NULL;
   INSERT INTO cufs.account_events(account_id,action) VALUES(account,'password_set');
  END IF;
  UPDATE cufs.sign_ups u SET password_hash=NULL WHERE u.email=i.email;
 ELSE
  SELECT a.id INTO account FROM cufs.accounts a WHERE a.email=i.email;
 END IF;
 tenant:=i.tenant;
 UPDATE cufs.invitations v SET closed_at=now() WHERE v.id=i.id;
 -- Somebody who became a member in another way meanwhile keeps that role.
 INSERT INTO cufs.memberships(tenant_id,issuer,subject,role) VALUES(tenant,'cosmicforge-pay',account::text,i.role)
 ON CONFLICT(tenant_id,issuer,subject) DO UPDATE SET role=excluded.role,active=true WHERE NOT memberships.active;
 IF FOUND THEN
  INSERT INTO cufs.team_events(tenant_id,account_id,actor_id,action,role) VALUES(tenant,account,account,'joined',i.role) RETURNING id INTO event;
  PERFORM cufs.team_audit(tenant,account,'member.joined invitation='||i.id||' role='||i.role);
 END IF;
 RETURN NEXT;
END $$;

-- For the worker.
CREATE FUNCTION cufs.invitation_notice(p_id uuid) RETURNS TABLE(email text,shop text,role text,invited_by text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT i.email,t.name,cufs.role_name(i.role),b.email FROM cufs.invitations i JOIN cufs.tenants t ON t.id=i.tenant_id AND t.active
 JOIN cufs.accounts b ON b.id=i.invited_by LEFT JOIN cufs.accounts a ON a.email=i.email
 WHERE i.id=p_id AND i.closed_at IS NULL AND i.expires_at>now() AND coalesce(a.active,true) AND cufs.is_owner(i.tenant_id,i.invited_by)
$$;
CREATE FUNCTION cufs.email_invitation_code(p_id uuid,p_code_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 UPDATE cufs.invitations SET code_hashes=array_append(code_hashes,p_code_hash)
 WHERE id=p_id AND closed_at IS NULL AND expires_at>now() AND length(p_code_hash)=64;
 RETURN FOUND;
END $$;
-- Tells the person, unless they did it themselves, and the other owners.
CREATE FUNCTION cufs.notify_team(p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH e AS (SELECT v.*,t.name AS shop,w.email AS who,b.email AS actor FROM cufs.team_events v JOIN cufs.tenants t ON t.id=v.tenant_id
   JOIN cufs.accounts w ON w.id=v.account_id JOIN cufs.accounts b ON b.id=v.actor_id WHERE v.id=p_event),
 r AS (SELECT a.id AS person,a.id=e.account_id AS own,e.* FROM e JOIN cufs.accounts a ON a.active AND a.id<>e.actor_id AND (a.id=e.account_id OR cufs.is_owner(e.tenant_id,a.id))),
 x(account_id,tenant_id,topic,title,body,link,tone,facts) AS (SELECT r.person,
   -- Somebody who left the shop can no longer see its notifications, so this one belongs to the account.
   CASE WHEN r.own AND r.action='removed' THEN NULL ELSE r.tenant_id END,CASE WHEN r.own AND r.action='removed' THEN 'security' ELSE 'team' END,
   CASE WHEN r.own AND r.action='removed' THEN 'You were removed from a shop' WHEN r.own THEN 'Your role has changed'
    WHEN r.action='joined' THEN 'Someone joined your shop' WHEN r.action='removed' THEN 'Someone was removed from your shop' ELSE 'A role in your shop has changed' END,
   CASE WHEN r.own AND r.action='removed' THEN 'You can no longer open '||r.shop||'.' WHEN r.own THEN 'Your role at '||r.shop||' is now '||cufs.role_name(r.role)||'.'
    WHEN r.action='joined' THEN r.who||' joined '||r.shop||' as '||cufs.role_name(r.role)||'.' WHEN r.action='removed' THEN r.actor||' removed '||r.who||' from '||r.shop||'.'
    ELSE r.actor||' made '||r.who||' '||cufs.role_name(r.role)||' at '||r.shop||'.' END,
   CASE WHEN r.own THEN '/overview' ELSE '/team' END,CASE WHEN r.action='removed' THEN 'waiting' WHEN r.action='joined' THEN 'good' ELSE '' END,
   jsonb_build_array(jsonb_build_array('Shop',r.shop))||CASE WHEN r.own THEN '[]'::jsonb ELSE jsonb_build_array(jsonb_build_array('Person',r.who)) END
   ||CASE WHEN r.action='removed' THEN '[]'::jsonb ELSE jsonb_build_array(jsonb_build_array('Role',cufs.role_name(r.role))) END FROM r)
 INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT x.account_id,x.tenant_id,p_event,x.topic,x.title,x.body,x.link,jsonb_build_object('tag','Team','tone',x.tone,'button',CASE WHEN x.link='/team' THEN 'See the team' ELSE 'Open CosmicForge Pay' END,'facts',x.facts),
  CASE WHEN cufs.wants_email(x.account_id,x.topic) THEN 'queued' ELSE 'off' END FROM x ON CONFLICT DO NOTHING RETURNING id,email_state='queued'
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
 DELETE FROM cufs.invitations WHERE expires_at<now()-interval '30 days';
$$;
REVOKE ALL ON FUNCTION cufs.is_owner(uuid,uuid),cufs.team_owner(text,uuid),cufs.team_audit(uuid,uuid,text),cufs.role_name(text),cufs.team_members(text,uuid),
 cufs.team_invitations(text,uuid),cufs.invite_member(text,uuid,text,text),cufs.cancel_invitation(text,uuid,uuid),cufs.change_member(text,uuid,uuid,text),
 cufs.open_invitation(text),cufs.accept_invitation(text,text),cufs.invitation_notice(uuid),cufs.email_invitation_code(uuid,text),cufs.notify_team(uuid) FROM PUBLIC;
