-- Notifications in the app and by email. An event is recorded first; the worker then turns it into notifications.
-- Queued jobs hold only IDs: never an email address, a code or an amount.
ALTER TABLE cufs.account_events ADD COLUMN detail text CHECK(length(detail)<=100),
 DROP CONSTRAINT account_events_action_check, DROP CONSTRAINT account_events_check,
 ADD CONSTRAINT account_events_action_check CHECK(action IN ('account_invited','account_disabled','password_requested','password_set','signed_in','new_device','sign_in_failed','signed_out')),
 ADD CONSTRAINT account_events_account_check CHECK(account_id IS NOT NULL OR action IN ('sign_in_failed','password_requested'));
CREATE TABLE cufs.devices (
 account_id uuid NOT NULL REFERENCES cufs.accounts(id), device_hash text NOT NULL CHECK(length(device_hash)=64),
 first_seen timestamptz NOT NULL DEFAULT now(), last_seen timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(account_id,device_hash)
);
CREATE TABLE cufs.notifications (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid NOT NULL REFERENCES cufs.accounts(id),
 tenant_id uuid REFERENCES cufs.tenants(id), event_id uuid NOT NULL,
 topic text NOT NULL CHECK(topic IN ('security','approvals','decisions','payments')),
 title text NOT NULL, body text NOT NULL, link text NOT NULL CHECK(link ~ '^/[a-z]'),
 -- What only the email shows: intro, tag, tone, amount, button and facts as pairs of label and value.
 details jsonb NOT NULL DEFAULT '{}',
 email_state text NOT NULL CHECK(email_state IN ('off','queued','sent','failed')),
 created_at timestamptz NOT NULL DEFAULT now(), read_at timestamptz,
 UNIQUE(account_id,event_id), CHECK((topic='security')=(tenant_id IS NULL))
);
CREATE INDEX notifications_list ON cufs.notifications(account_id,created_at DESC,id DESC);
CREATE INDEX notifications_unread ON cufs.notifications(account_id) WHERE read_at IS NULL;
-- Holds only choices that differ from the default. Security emails cannot be switched off.
CREATE TABLE cufs.notification_settings (
 account_id uuid NOT NULL REFERENCES cufs.accounts(id), topic text NOT NULL CHECK(topic IN ('approvals','decisions','payments')),
 email boolean NOT NULL, PRIMARY KEY(account_id,topic)
);
CREATE FUNCTION cufs.wants_email(p_account uuid,p_topic text) RETURNS boolean
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT p_topic='security' OR coalesce((SELECT s.email FROM cufs.notification_settings s WHERE s.account_id=p_account AND s.topic=p_topic),p_topic<>'payments')
$$;

-- For the API: sign-in and passwords, now reporting the event that the worker must announce.
DROP FUNCTION cufs.open_session(uuid,text,text);
CREATE FUNCTION cufs.open_session(p_account uuid,p_password_hash text,p_token_hash text,p_device_hash text,p_detail text) RETURNS TABLE(opened boolean,alert uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE known boolean; others boolean;
BEGIN
 opened:=false;
 -- FOR UPDATE: two first sign-ins from different devices take turns, so the second one is announced.
 PERFORM 1 FROM cufs.accounts a WHERE a.id=p_account AND a.active AND a.password_hash=p_password_hash FOR UPDATE;
 IF NOT FOUND THEN RETURN NEXT; RETURN; END IF;
 SELECT coalesce(bool_or(d.device_hash=p_device_hash),false),count(*)>0 INTO known,others FROM cufs.devices d WHERE d.account_id=p_account;
 INSERT INTO cufs.devices(account_id,device_hash) VALUES(p_account,p_device_hash) ON CONFLICT(account_id,device_hash) DO UPDATE SET last_seen=now();
 INSERT INTO cufs.sessions(token_hash,account_id,expires_at) VALUES(p_token_hash,p_account,now()+interval '12 hours');
 INSERT INTO cufs.account_events(account_id,action,detail) VALUES(p_account,'signed_in',p_detail);
 IF others AND NOT known THEN
  INSERT INTO cufs.account_events(account_id,action,detail) VALUES(p_account,'new_device',p_detail) RETURNING id INTO alert;
 END IF;
 opened:=true; RETURN NEXT;
END $$;
-- Like session_account, but does not keep the session open: the app asks for notifications by itself.
CREATE FUNCTION cufs.session_peek(p_token_hash text) RETURNS TABLE(id uuid,email text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id,a.email FROM cufs.sessions s JOIN cufs.accounts a ON a.id=s.account_id
 WHERE s.token_hash=p_token_hash AND a.active AND s.revoked_at IS NULL AND s.expires_at>now() AND s.seen_at>now()-interval '30 minutes'
$$;
-- Records a request for any email, so that the answer does not show whether an account exists.
CREATE FUNCTION cufs.request_password(p_email text) RETURNS uuid
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.account_events(account_id,action) VALUES((SELECT a.id FROM cufs.accounts a WHERE a.email=p_email AND a.active),'password_requested') RETURNING id
$$;
DROP FUNCTION cufs.set_password(text,text);
CREATE FUNCTION cufs.set_password(p_code_hash text,p_password_hash text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE account uuid; event uuid;
BEGIN
 SELECT a.id INTO account FROM cufs.accounts a WHERE a.active
 AND a.id=(SELECT c.account_id FROM cufs.password_codes c WHERE c.code_hash=p_code_hash) FOR UPDATE;
 IF NOT FOUND THEN RETURN NULL; END IF;
 UPDATE cufs.password_codes SET used_at=now() WHERE code_hash=p_code_hash AND used_at IS NULL AND expires_at>now();
 IF NOT FOUND THEN RETURN NULL; END IF;
 UPDATE cufs.password_codes SET used_at=now() WHERE account_id=account AND used_at IS NULL;
 UPDATE cufs.sessions SET revoked_at=now() WHERE account_id=account AND revoked_at IS NULL;
 UPDATE cufs.accounts SET password_hash=p_password_hash WHERE id=account;
 INSERT INTO cufs.account_events(account_id,action) VALUES(account,'password_set') RETURNING id INTO event;
 RETURN event;
END $$;

-- For the API: a person's own notifications. Leaving a merchant hides what came from it.
CREATE FUNCTION cufs.visible_notifications(p_account uuid) RETURNS SETOF cufs.notifications
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT n.* FROM cufs.notifications n WHERE n.account_id=p_account AND (n.tenant_id IS NULL OR EXISTS(
 SELECT 1 FROM cufs.memberships m JOIN cufs.tenants t ON t.id=m.tenant_id WHERE m.tenant_id=n.tenant_id
 AND m.issuer='cosmicforge-pay' AND m.subject=p_account::text AND m.active AND t.active))
$$;
CREATE FUNCTION cufs.my_notifications(p_account uuid,p_limit integer,p_offset integer)
 RETURNS TABLE(id uuid,merchant_id text,topic text,title text,body text,link text,created_at timestamptz,read boolean)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT n.id,coalesce(n.tenant_id::text,''),n.topic,n.title,n.body,n.link,n.created_at,n.read_at IS NOT NULL
 FROM cufs.visible_notifications(p_account) n ORDER BY n.created_at DESC,n.id DESC LIMIT p_limit OFFSET p_offset
$$;
CREATE FUNCTION cufs.my_unread(p_account uuid) RETURNS integer
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT count(*)::integer FROM (SELECT 1 FROM cufs.visible_notifications(p_account) n WHERE n.read_at IS NULL LIMIT 100) x
$$;
-- "All" means up to the newest one the person has seen, so one that arrives meanwhile stays unread.
CREATE FUNCTION cufs.mark_read(p_account uuid,p_id uuid,p_all boolean) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE seen cufs.notifications%ROWTYPE;
BEGIN
 SELECT * INTO seen FROM cufs.notifications n WHERE n.account_id=p_account AND n.id=p_id;
 IF NOT FOUND THEN RETURN false; END IF;
 UPDATE cufs.notifications n SET read_at=now() WHERE n.account_id=p_account AND n.read_at IS NULL
 AND (n.id=p_id OR (p_all AND (n.created_at,n.id)<=(seen.created_at,seen.id)));
 RETURN true;
END $$;
CREATE FUNCTION cufs.my_settings(p_account uuid) RETURNS TABLE(topic text,email boolean)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT t.topic,cufs.wants_email(p_account,t.topic) FROM unnest(ARRAY['approvals','decisions','payments']) WITH ORDINALITY t(topic,n) ORDER BY t.n
$$;
CREATE FUNCTION cufs.set_setting(p_account uuid,p_topic text,p_email boolean) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notification_settings(account_id,topic,email) VALUES(p_account,p_topic,p_email)
 ON CONFLICT(account_id,topic) DO UPDATE SET email=excluded.email
$$;

-- For the worker. Runs inside the merchant's scope, like every read of financial records.
CREATE FUNCTION cufs.actor_of(p_issuer text,p_subject text) RETURNS text
 LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to(p_issuer,'UTF8')||'\x00'::bytea||convert_to(p_subject,'UTF8')),'hex')
$$;
CREATE FUNCTION cufs.notify_event(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; shop text; amount text; what text; v_topic text; v_title text; v_body text; v_intro text; v_tag text; v_tone text;
BEGIN
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
 SELECT t.name INTO shop FROM cufs.tenants t WHERE t.id=p_tenant AND t.active;
 IF i.id IS NULL OR shop IS NULL THEN RETURN; END IF;
 amount:='₦'||to_char(i.amount_minor/100.0,'FM999,999,999,990.00'); what:=' '||i.reference||' for '||amount||' at '||shop;
 IF o.event_type='intent.created' AND i.kind IN ('refund','transfer') THEN
  -- Already decided while this job waited: asking for approval would only confuse.
  IF i.state<>'approval_pending' THEN RETURN; END IF;
  v_topic:='approvals'; v_title:='A '||i.kind||' needs your approval'; v_body:=initcap(i.kind)||what||' is waiting for you to approve or reject it.';
  v_intro:='Someone at '||shop||' asked for this '||i.kind||'. Check it, then approve or reject it.'; v_tag:='Waiting for you'; v_tone:='waiting';
 ELSIF o.event_type IN ('intent.approved','intent.rejected') THEN
  v_topic:='decisions'; v_title:='Your '||i.kind||' was '||i.state; v_body:='Your '||i.kind||what||' was '||i.state||'.';
  v_intro:='Another person checked the '||i.kind||' you asked for and '||i.state||' it.'; v_tag:=initcap(i.state); v_tone:=CASE i.state WHEN 'approved' THEN 'good' ELSE 'bad' END;
 ELSIF o.event_type='intent.sandbox_confirmed' THEN
  v_topic:='payments'; v_title:='Payment confirmed'; v_body:='Payment'||what||' was confirmed. This is a test payment.';
  v_intro:='A payment at '||shop||' was confirmed. This is a test payment, so no real money moved.'; v_tag:='Confirmed'; v_tone:='good';
 ELSE RETURN;
 END IF;
 RETURN QUERY INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT a.id,p_tenant,p_event,v_topic,v_title,v_body,'/'||i.kind||'s?record='||i.id||'&shop='||p_tenant,
  jsonb_build_object('intro',v_intro,'tag',v_tag,'tone',v_tone,'amount',amount,'button',CASE v_topic WHEN 'approvals' THEN 'Review ' ELSE 'View ' END||i.kind,'facts',jsonb_build_array(jsonb_build_array('Type',initcap(i.kind)),
   jsonb_build_array('Reference',i.reference),jsonb_build_array('Shop',shop),
   jsonb_build_array('Created',to_char(i.created_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)'))),
  CASE WHEN cufs.wants_email(a.id,v_topic) THEN 'queued' ELSE 'off' END
 FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject AND a.active
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND CASE v_topic
  WHEN 'approvals' THEN m.role='checker' AND cufs.actor_of(m.issuer,m.subject)<>i.created_by
  WHEN 'decisions' THEN cufs.actor_of(m.issuer,m.subject)=i.created_by
  ELSE m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=i.created_by END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
CREATE FUNCTION cufs.account_notice(p_event uuid) RETURNS TABLE(action text,email text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT v.action,a.email FROM cufs.account_events v JOIN cufs.accounts a ON a.id=v.account_id AND a.active WHERE v.id=p_event
$$;
-- The worker can make a code only for an account that asked for one within the last hour.
CREATE FUNCTION cufs.email_password_code(p_event uuid,p_code_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 INSERT INTO cufs.password_codes(code_hash,account_id,expires_at)
 SELECT p_code_hash,a.id,now()+interval '1 hour' FROM cufs.account_events v JOIN cufs.accounts a ON a.id=v.account_id AND a.active
 WHERE v.id=p_event AND v.action='password_requested' AND v.happened_at>now()-interval '1 hour';
 RETURN FOUND;
END $$;
CREATE FUNCTION cufs.notify_account(p_event uuid) RETURNS uuid
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.notifications(account_id,event_id,topic,title,body,link,details,email_state)
 SELECT v.account_id,v.id,'security',
  CASE v.action WHEN 'password_set' THEN 'Your password was changed' ELSE 'New sign-in to your account' END,
  CASE v.action WHEN 'password_set' THEN 'Your password was changed on ' ELSE 'Someone signed in from a new device ('||coalesce(v.detail,'unknown browser')||') on ' END
  ||to_char(v.happened_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY "at" HH24:MI')||' (Lagos time). If this was not you, choose a new password now.',
  '/forgot-password',jsonb_build_object('tag','Security','intro',CASE v.action WHEN 'password_set' THEN 'The password of your account was changed, and every device was signed out.'
   ELSE 'Someone signed in to your account from a device we have not seen before.' END,
   'facts',CASE v.action WHEN 'password_set' THEN '[]'::jsonb ELSE jsonb_build_array(jsonb_build_array('Device',coalesce(v.detail,'Unknown browser'))) END
   ||jsonb_build_array(jsonb_build_array('When',to_char(v.happened_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)'))),'queued'
 FROM cufs.account_events v JOIN cufs.accounts a ON a.id=v.account_id AND a.active
 WHERE v.id=p_event AND v.action IN ('password_set','new_device') ON CONFLICT DO NOTHING RETURNING id
$$;
-- Empty when it was already sent, or when the person left the merchant or lost the account meanwhile.
CREATE FUNCTION cufs.notification_mail(p_id uuid) RETURNS TABLE(email text,title text,body text,link text,security boolean,details jsonb)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.email,n.title,n.body,n.link,n.topic='security',n.details FROM cufs.notifications x JOIN cufs.accounts a ON a.id=x.account_id AND a.active
 JOIN LATERAL cufs.visible_notifications(x.account_id) n ON n.id=x.id WHERE x.id=p_id AND x.email_state='queued'
$$;
CREATE FUNCTION cufs.finish_mail(p_id uuid,p_sent boolean) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.notifications SET email_state=CASE WHEN p_sent THEN 'sent' ELSE 'failed' END WHERE id=p_id AND email_state='queued'
$$;
CREATE FUNCTION cufs.clean_up() RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 DELETE FROM cufs.notifications WHERE created_at<now()-interval '180 days';
 DELETE FROM cufs.sessions WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.password_codes WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.devices WHERE last_seen<now()-interval '1 year';
$$;
REVOKE ALL ON FUNCTION cufs.wants_email(uuid,text),cufs.open_session(uuid,text,text,text,text),cufs.session_peek(text),cufs.request_password(text),
 cufs.set_password(text,text),cufs.visible_notifications(uuid),cufs.my_notifications(uuid,integer,integer),cufs.my_unread(uuid),cufs.mark_read(uuid,uuid,boolean),
 cufs.my_settings(uuid),cufs.set_setting(uuid,text,boolean),cufs.actor_of(text,text),cufs.notify_event(uuid,uuid),cufs.account_notice(uuid),
 cufs.email_password_code(uuid,text),cufs.notify_account(uuid),cufs.notification_mail(uuid),cufs.finish_mail(uuid,boolean),cufs.clean_up() FROM PUBLIC;
