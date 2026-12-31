-- Permission that is lent. An owner lets one person of the team ask for refunds or payouts, or approve them, although their role does
-- not: for a purpose, up to an amount, for a time, and until it is taken back. It is checked when it is used and again just before
-- money leaves. Still sandbox only. Expand step: who lends nothing notices nothing, and the previous release keeps working.
CREATE TABLE cufs.mandates (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 action text NOT NULL CHECK(action IN ('ask','approve')), kind text NOT NULL CHECK(kind IN ('refund','transfer')),
 purpose text NOT NULL CHECK(length(purpose) BETWEEN 1 AND 200),
 -- Who may use it. The actor is filled in here, from the member of the team with this subject.
 member text NOT NULL CHECK(length(member) BETWEEN 1 AND 200), holder text NOT NULL, giver text NOT NULL,
 -- For one request, and for all of them together.
 max_minor bigint NOT NULL CHECK(max_minor BETWEEN 1 AND 1000000000000000), total_minor bigint NOT NULL CHECK(total_minor BETWEEN 1 AND 1000000000000000),
 recipient_id uuid, -- only for this one
 starts_at timestamptz NOT NULL, ends_at timestamptz NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 revoked_at timestamptz, revoked_by text, revoke_reason text CHECK(length(revoke_reason) BETWEEN 1 AND 500),
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT mandates_key UNIQUE(tenant_id,mode,giver,request_key), FOREIGN KEY(tenant_id,mode,recipient_id) REFERENCES cufs.recipients(tenant_id,mode,id),
 CONSTRAINT mandates_amounts CHECK(max_minor<=total_minor), CONSTRAINT mandates_recipient CHECK(recipient_id IS NULL OR kind='transfer'), CONSTRAINT mandates_other CHECK(holder<>giver),
 CONSTRAINT mandates_time CHECK(ends_at>starts_at AND ends_at<=starts_at+interval '90 days' AND starts_at<=created_at+interval '90 days' AND ends_at>created_at),
 CONSTRAINT mandates_revoked CHECK(num_nonnulls(revoked_at,revoked_by,revoke_reason) IN (0,3))
);
CREATE INDEX mandates_list ON cufs.mandates(tenant_id,mode,created_at DESC,id DESC);
CREATE INDEX mandates_holder ON cufs.mandates(tenant_id,mode,holder,created_at DESC);
ALTER TABLE cufs.mandates ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.mandates FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.mandates USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)) WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.mandates FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- With which lent permission something was asked for, and approved.
ALTER TABLE cufs.intents ADD COLUMN mandate_id uuid, ADD CONSTRAINT intents_mandate FOREIGN KEY(tenant_id,mode,mandate_id) REFERENCES cufs.mandates(tenant_id,mode,id), ADD CONSTRAINT intents_mandate_kind CHECK(mandate_id IS NULL OR kind IN ('refund','transfer'));
ALTER TABLE cufs.approvals ADD COLUMN mandate_id uuid, ADD CONSTRAINT approvals_mandate FOREIGN KEY(tenant_id,mode,mandate_id) REFERENCES cufs.mandates(tenant_id,mode,id);
CREATE INDEX intents_by_mandate ON cufs.intents(tenant_id,mode,mandate_id) WHERE mandate_id IS NOT NULL;
CREATE INDEX approvals_by_mandate ON cufs.approvals(tenant_id,mode,mandate_id) WHERE mandate_id IS NOT NULL;
CREATE TRIGGER mandate BEFORE UPDATE OF mandate_id ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Is this somebody of the team now, or an owner?
CREATE FUNCTION cufs.in_team(p_tenant uuid,p_actor text,p_owner boolean) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT EXISTS(SELECT 1 FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND cufs.actor_of(m.issuer,m.subject)=p_actor AND m.active AND (m.role='owner' OR NOT p_owner)
  AND (m.issuer<>'cosmicforge-pay' OR EXISTS(SELECT 1 FROM cufs.accounts u WHERE u.id::text=m.subject AND u.active)))
$$;
CREATE FUNCTION cufs.guard_mandate() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  SELECT cufs.actor_of(m.issuer,m.subject) INTO NEW.holder FROM cufs.memberships m WHERE m.tenant_id=NEW.tenant_id AND m.subject=NEW.member AND m.active AND m.role<>'owner' ORDER BY m.issuer LIMIT 1;
  IF NEW.holder IS NULL OR NOT cufs.in_team(NEW.tenant_id,NEW.holder,false) THEN RAISE EXCEPTION 'nobody to lend to' USING ERRCODE='23503',CONSTRAINT='mandates_member'; END IF;
  IF NEW.revoked_at IS NOT NULL OR NEW.created_at<>now() OR NOT cufs.in_team(NEW.tenant_id,NEW.giver,true) THEN RAISE EXCEPTION 'only an owner lends permission'; END IF;
  RETURN NEW;
 END IF;
 IF (to_jsonb(NEW)-ARRAY['revoked_at','revoked_by','revoke_reason'])<>(to_jsonb(OLD)-ARRAY['revoked_at','revoked_by','revoke_reason']) THEN RAISE EXCEPTION 'immutable mandate'; END IF;
 IF OLD.revoked_at IS NOT NULL OR NEW.revoked_at IS DISTINCT FROM now() THEN RAISE EXCEPTION 'invalid end of a mandate'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.mandates FOR EACH ROW EXECUTE FUNCTION cufs.guard_mandate();
-- What was asked for or approved with it, without one request. What was rejected or failed does not count.
CREATE FUNCTION cufs.mandate_used(p_tenant uuid,p_id uuid,p_except uuid) RETURNS bigint LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT ((SELECT coalesce(sum(i.amount_minor),0) FROM cufs.intents i WHERE i.tenant_id=p_tenant AND i.mode='sandbox' AND i.mandate_id=p_id AND i.state NOT IN ('rejected','failed') AND i.id IS DISTINCT FROM p_except)
  +(SELECT coalesce(sum(i.amount_minor),0) FROM cufs.approvals v JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(v.tenant_id,v.mode,v.intent_id)
   WHERE v.tenant_id=p_tenant AND v.mode='sandbox' AND v.mandate_id=p_id AND v.decision='approved' AND i.state NOT IN ('rejected','failed') AND i.id IS DISTINCT FROM p_except))::bigint
$$;
-- Why a lent permission does not cover something now. Null: it does, or none was used. Without an amount only the rest is checked.
CREATE FUNCTION cufs.mandate_stops(p_tenant uuid,p_id uuid,p_actor text,p_action text,p_kind text,p_amount bigint,p_recipient uuid,p_intent uuid) RETURNS text
 LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE m cufs.mandates%ROWTYPE;
BEGIN
 IF p_id IS NULL THEN RETURN NULL; END IF;
 SELECT * INTO m FROM cufs.mandates x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_id;
 RETURN CASE WHEN m.id IS NULL OR m.holder IS DISTINCT FROM p_actor THEN 'missing'
  WHEN m.revoked_at IS NOT NULL OR NOT cufs.in_team(p_tenant,m.giver,true) OR NOT cufs.in_team(p_tenant,m.holder,false) THEN 'revoked'
  WHEN m.ends_at<=now() THEN 'ended' WHEN m.starts_at>now() THEN 'not_started'
  WHEN m.action<>p_action OR m.kind<>p_kind THEN 'other_action'
  WHEN m.recipient_id IS NOT NULL AND m.recipient_id IS DISTINCT FROM p_recipient THEN 'other_recipient'
  WHEN p_amount>m.max_minor THEN 'amount' WHEN p_amount>m.total_minor-cufs.mandate_used(p_tenant,p_id,p_intent) THEN 'total' END;
END $$;
CREATE FUNCTION cufs.mandate_text(p_why text) RETURNS text LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE p_why WHEN 'revoked' THEN 'was taken back' WHEN 'ended' THEN 'has ended' ELSE 'does not cover it' END
$$;
-- The lock makes two uses at the same moment count one after the other, and a use wait for a permission that is being taken back.
CREATE FUNCTION cufs.ask_with_mandate() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM 1 FROM cufs.mandates m WHERE m.tenant_id=NEW.tenant_id AND m.mode=NEW.mode AND m.id=NEW.mandate_id FOR UPDATE;
 IF cufs.mandate_stops(NEW.tenant_id,NEW.mandate_id,NEW.created_by,'ask',NEW.kind,NEW.amount_minor,NEW.recipient_id,NEW.id) IS NOT NULL THEN RAISE EXCEPTION 'not covered by the lent permission'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER ask_with_mandate BEFORE INSERT ON cufs.intents FOR EACH ROW WHEN (NEW.mandate_id IS NOT NULL) EXECUTE FUNCTION cufs.ask_with_mandate();
-- Lent permission never counts where more than one person must approve, nor for a request that waits with its plan or batch.
CREATE FUNCTION cufs.approve_with_mandate() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE;
BEGIN
 PERFORM 1 FROM cufs.mandates m WHERE m.tenant_id=NEW.tenant_id AND m.mode=NEW.mode AND m.id=NEW.mandate_id FOR UPDATE;
 SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=NEW.tenant_id AND x.mode=NEW.mode AND x.id=NEW.intent_id;
 IF NEW.by_owner OR NEW.approvers<>1 OR (cufs.approved_with(NEW.tenant_id,NEW.intent_id)).what<>'request'
  OR cufs.mandate_stops(NEW.tenant_id,NEW.mandate_id,NEW.checker,'approve',i.kind,CASE NEW.decision WHEN 'approved' THEN i.amount_minor END,i.recipient_id,i.id) IS NOT NULL THEN RAISE EXCEPTION 'not covered by the lent permission'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER approve_with_mandate BEFORE INSERT ON cufs.approvals FOR EACH ROW WHEN (NEW.mandate_id IS NOT NULL) EXECUTE FUNCTION cufs.approve_with_mandate();
-- Whoever leaves the team loses what was lent to them for good, also if they come back. What an owner lent ends when they are no
-- longer an owner.
CREATE FUNCTION cufs.end_mandates() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE who text:=cufs.actor_of(OLD.issuer,OLD.subject); shop text:=current_setting('cufs.tenant_id',true); m text:=current_setting('cufs.mode',true);
BEGIN
 PERFORM set_config('cufs.tenant_id',OLD.tenant_id::text,true),set_config('cufs.mode','sandbox',true);
 UPDATE cufs.mandates x SET revoked_at=now(),revoked_by='system:team',revoke_reason=CASE WHEN x.giver=who THEN 'The person who lent it is no longer an owner' ELSE 'The person left the team' END
  WHERE x.tenant_id=OLD.tenant_id AND x.mode='sandbox' AND x.revoked_at IS NULL AND x.ends_at>now() AND ((x.holder=who AND NOT NEW.active) OR x.giver=who);
 PERFORM set_config('cufs.tenant_id',coalesce(shop,''),true),set_config('cufs.mode',coalesce(m,''),true);
 RETURN NULL;
END $$;
CREATE TRIGGER end_mandates AFTER UPDATE ON cufs.memberships FOR EACH ROW WHEN ((OLD.active AND NOT NEW.active) OR (OLD.role='owner' AND NEW.role<>'owner')) EXECUTE FUNCTION cufs.end_mandates();

-- Same as 037, and the lent permissions that were used must still hold when it is sent.
CREATE OR REPLACE FUNCTION cufs.recheck_execution(p_tenant uuid,p_intent uuid) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; a cufs.approvals%ROWTYPE; why text; v_event uuid; asked text; allowed text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 IF NOT FOUND OR i.state<>'approved' THEN RETURN NULL; END IF;
 IF cufs.close_intent(p_tenant,p_intent,'expired',NULL,'It was not sent in time',NULL) THEN
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.failed',p_intent,1) RETURNING id INTO v_event;
  SET CONSTRAINTS ALL IMMEDIATE;
  SET CONSTRAINTS ALL DEFERRED;
  RETURN v_event;
 END IF;
 -- Not its turn in its plan, or too early: begin_execution refuses it, and it is checked when its time comes.
 IF cufs.sent_later(p_tenant,p_intent)>now() OR EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent AND s.state='waiting') THEN RETURN NULL; END IF;
 SELECT * INTO a FROM cufs.approvals x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
 asked:=cufs.mandate_stops(p_tenant,i.mandate_id,i.created_by,'ask',i.kind,i.amount_minor,i.recipient_id,i.id);
 allowed:=cufs.mandate_stops(p_tenant,a.mandate_id,a.checker,'approve',i.kind,i.amount_minor,i.recipient_id,i.id);
 -- Whoever leaves a team keeps a membership that is not active. Nobody without any can approve, except the second test
 -- person of a sandbox scenario.
 why:=CASE WHEN NOT EXISTS(SELECT 1 FROM cufs.tenants t WHERE t.id=p_tenant AND t.active) THEN 'The shop is closed'
  WHEN a.mandate_id IS NULL AND EXISTS(SELECT 1 FROM cufs.memberships m WHERE m.tenant_id=p_tenant AND cufs.actor_of(m.issuer,m.subject)=a.checker AND NOT (m.active AND (m.role='owner' OR (m.role='checker' AND a.checker<>a.maker))
   AND (m.issuer<>'cosmicforge-pay' OR EXISTS(SELECT 1 FROM cufs.accounts u WHERE u.id::text=m.subject AND u.active)))) THEN 'The person who approved it may not approve any more'
  WHEN a.approvers>1+cufs.votes_for(p_tenant,cufs.approved_with(p_tenant,p_intent),a.checker) THEN 'A person who approved it may not approve any more'
  WHEN asked IS NOT NULL THEN 'The lent permission that it was asked with '||cufs.mandate_text(asked)
  WHEN allowed IS NOT NULL THEN 'The lent permission that it was approved with '||cufs.mandate_text(allowed)
  WHEN EXISTS(SELECT 1 FROM cufs.recipients r WHERE r.tenant_id=p_tenant AND r.mode='sandbox' AND r.id=i.recipient_id AND r.state<>'active') THEN 'The recipient was disabled'
  WHEN cufs.request_over_limit(p_tenant,p_intent) IS NOT NULL THEN 'It is over a limit that was set after the approval' END;
 IF why IS NULL THEN RETURN NULL; END IF;
 INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',p_intent,now());
 UPDATE cufs.intents q SET state='processing',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 UPDATE cufs.executions x SET state='failed',provider='cufs',failure=why,finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
 UPDATE cufs.intents q SET state='failed',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:execution','intent.stopped',p_intent);
 INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.failed',p_intent,1) RETURNING id INTO v_event;
 -- Checked here for the same reason as in begin_execution.
 SET CONSTRAINTS ALL IMMEDIATE;
 SET CONSTRAINTS ALL DEFERRED;
 RETURN v_event;
END $$;

-- The email of a member, for the owners of their shop. Only for somebody that this shop lent something to.
CREATE FUNCTION cufs.member_email(p_member text) RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.email FROM cufs.accounts a WHERE a.id::text=p_member AND EXISTS(SELECT 1 FROM cufs.mandates m WHERE m.tenant_id::text=current_setting('cufs.tenant_id',true) AND m.member=p_member)
$$;
-- What was lent to a person, in all their shops, for the copy of their data.
CREATE FUNCTION cufs.my_mandates(p_account uuid) RETURNS TABLE(shop text,action text,kind text,purpose text,max_minor bigint,total_minor bigint,starts_at timestamptz,ends_at timestamptz,given_at timestamptz,taken_back_at timestamptz,by_you boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE t record; me text:=cufs.actor_of('cosmicforge-pay',p_account::text); was text:=current_setting('cufs.tenant_id',true); m text:=current_setting('cufs.mode',true);
BEGIN
 FOR t IN SELECT x.id,x.name FROM cufs.memberships b JOIN cufs.tenants x ON x.id=b.tenant_id WHERE b.issuer='cosmicforge-pay' AND b.subject=p_account::text LOOP
  PERFORM set_config('cufs.tenant_id',t.id::text,true),set_config('cufs.mode','sandbox',true);
  RETURN QUERY SELECT t.name,q.action,q.kind,q.purpose,q.max_minor,q.total_minor,q.starts_at,q.ends_at,q.created_at,q.revoked_at,q.giver=me FROM cufs.mandates q WHERE q.tenant_id=t.id AND q.mode='sandbox' AND me IN (q.holder,q.giver);
 END LOOP;
 PERFORM set_config('cufs.tenant_id',coalesce(was,''),true),set_config('cufs.mode',coalesce(m,''),true);
END $$;
-- Same as 044, with the lent permissions.
CREATE OR REPLACE FUNCTION cufs.my_data(p_session text) RETURNS TABLE(data jsonb,event uuid) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.person_check(p_session,true);
BEGIN
 SELECT jsonb_build_object(
  'account',(SELECT jsonb_build_object('actor',cufs.actor_of('cosmicforge-pay',a.id::text),'email',a.email,'created_at',a.created_at,'second_step',cufs.second_step_method(a.id),
   'backup_codes_left',(SELECT count(*) FROM cufs.backup_codes b WHERE b.account_id=me AND b.used_at IS NULL)) FROM cufs.accounts a WHERE a.id=me),
  'shops',(SELECT coalesce(jsonb_agg(jsonb_build_object('merchant_id',t.id,'name',t.name,'role',m.role,'member',m.active) ORDER BY t.name,t.id),'[]') FROM cufs.memberships m JOIN cufs.tenants t ON t.id=m.tenant_id
   WHERE m.issuer='cosmicforge-pay' AND m.subject=me::text),
  'team_changes',(SELECT coalesce(jsonb_agg(jsonb_build_object('at',v.happened_at,'shop',t.name,'action',v.action,'role',v.role,'about_you',v.account_id=me,'by_you',v.actor_id=me) ORDER BY v.happened_at DESC),'[]')
   FROM cufs.team_events v JOIN cufs.tenants t ON t.id=v.tenant_id WHERE me IN (v.account_id,v.actor_id)),
  'lent_permissions',(SELECT coalesce(jsonb_agg(to_jsonb(l) ORDER BY l.given_at DESC),'[]') FROM cufs.my_mandates(me) l),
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

-- Whoever is lent something is told, and both are told when the other one ends it.
CREATE FUNCTION cufs.notify_mandate(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; q cufs.mandates%ROWTYPE; shop text; what text; given boolean;
BEGIN
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event AND x.event_type IN ('mandate.given','mandate.revoked');
 IF NOT FOUND THEN RETURN; END IF;
 SELECT * INTO q FROM cufs.mandates x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
 SELECT t.name INTO shop FROM cufs.tenants t WHERE t.id=p_tenant AND t.active;
 IF q.id IS NULL OR shop IS NULL THEN RETURN; END IF;
 given:=o.event_type='mandate.given';
 what:=CASE q.action WHEN 'ask' THEN 'ask for ' ELSE 'approve ' END||CASE q.kind WHEN 'refund' THEN 'refunds' ELSE 'payouts' END||' at '||shop;
 RETURN QUERY INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT a.id,p_tenant,p_event,'team',CASE WHEN given THEN 'You were lent a permission' ELSE 'A lent permission was taken back' END,
  CASE WHEN given THEN 'You may '||what||' for a time: '||rtrim(q.purpose,'.')||'.' ELSE 'The permission to '||what||' was taken back: '||rtrim(q.revoke_reason,'.')||'.' END,'/overview',
  jsonb_build_object('tag','Team','tone',CASE WHEN given THEN 'good' ELSE 'waiting' END,'button','Open CosmicForge Pay','facts',jsonb_build_array(jsonb_build_array('Shop',shop),jsonb_build_array('Purpose',q.purpose),
   jsonb_build_array('Each at most','₦'||to_char(q.max_minor/100.0,'FM999,999,999,999,990.00')),jsonb_build_array('Together at most','₦'||to_char(q.total_minor/100.0,'FM999,999,999,999,990.00')),
   jsonb_build_array('Until',to_char(q.ends_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)'))),CASE WHEN cufs.wants_email(a.id,'team') THEN 'queued' ELSE 'off' END
 FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject AND a.active
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND cufs.actor_of(m.issuer,m.subject) IN (q.holder,q.giver) AND cufs.actor_of(m.issuer,m.subject)<>CASE WHEN given THEN q.giver ELSE q.revoked_by END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
ALTER FUNCTION cufs.notify_event(uuid,uuid) RENAME TO notify_intent;
CREATE FUNCTION cufs.notify_event(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean) LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT * FROM cufs.notify_intent(p_tenant,p_event) UNION ALL SELECT * FROM cufs.notify_mandate(p_tenant,p_event)
$$;
REVOKE ALL ON FUNCTION cufs.member_email(text),cufs.in_team(uuid,text,boolean),cufs.guard_mandate(),cufs.mandate_used(uuid,uuid,uuid),cufs.mandate_stops(uuid,uuid,text,text,text,bigint,uuid,uuid),cufs.ask_with_mandate(),cufs.approve_with_mandate(),
 cufs.end_mandates(),cufs.my_mandates(uuid),cufs.notify_mandate(uuid,uuid),cufs.notify_event(uuid,uuid) FROM PUBLIC;
