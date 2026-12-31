-- One CosmicForge app warns about a person, and requests for money that the same person is part of wait in every app and shop until
-- somebody of CosmicForge looked. A signal never stops, pays or takes anything itself, and no app or shop learns what another one said.
-- Still sandbox only. Expand step: without signals everything runs as before, and the previous release keeps working.
ALTER TABLE cufs.connected_apps DROP CONSTRAINT connected_apps_scopes_check,
 ADD CONSTRAINT connected_apps_scopes_check CHECK(cardinality(scopes)>0 AND scopes <@ ARRAY['read','payments','people','events','sign_in','signals']),
 ADD CONSTRAINT connected_apps_signals_key CHECK(NOT 'signals'=ANY(scopes) OR event_key IS NOT NULL);

-- What an app may warn about. There is no place for words of its own, so nothing about health or journeys can come along.
CREATE TABLE cufs.signal_kinds (kind text PRIMARY KEY CHECK(kind ~ '^[a-z_]{1,40}$'), about text NOT NULL CHECK(length(about) BETWEEN 1 AND 200));
INSERT INTO cufs.signal_kinds VALUES
 ('account_takeover','Somebody else seems to use the account of this person'),
 ('identity_misuse','The person seems to use the identity of somebody else, or an invented one'),
 ('mule','The person seems to pass on money for others'),
 ('payment_abuse','Payments with stolen cards, or false claims to get money back'),
 ('fraud_ring','The person seems to work together with others to cheat'),
 ('fake_activity','Appointments, trips, orders or bookings that seem never to have happened');
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.signal_kinds FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- When a signal counts: any one, only a strong one, or none (off). Strong: an app is sure, or two apps warn about the same person.
-- CosmicForge sets it with the operator command. The last rule of a kind counts.
CREATE TABLE cufs.signal_rules (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, kind text NOT NULL REFERENCES cufs.signal_kinds(kind), acts_on text NOT NULL CHECK(acts_on IN ('any','strong','off')),
 -- How long a new signal lasts.
 days integer NOT NULL CHECK(days BETWEEN 1 AND 365), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 200), created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX signal_rules_used ON cufs.signal_rules(kind,id DESC);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.signal_rules FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
INSERT INTO cufs.signal_rules(kind,acts_on,days,reason)
 SELECT k.kind,CASE WHEN k.kind IN ('account_takeover','mule') THEN 'any' ELSE 'strong' END,90,'First rule' FROM cufs.signal_kinds k;

-- Reached only through functions: an app sees its own, CosmicForge's compliance and auditors see all, and a shop none.
CREATE TABLE cufs.signals (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), app_id uuid NOT NULL REFERENCES cufs.connected_apps(id), signal_id uuid NOT NULL,
 app_person_id uuid NOT NULL REFERENCES cufs.app_people(id), kind text NOT NULL REFERENCES cufs.signal_kinds(kind), strength text NOT NULL CHECK(strength IN ('suspected','confirmed')),
 -- The app's own number of its case.
 reference text CHECK(reference ~ '^[A-Za-z0-9._:-]{1,100}$'),
 seen_at timestamptz NOT NULL, reported_at timestamptz NOT NULL DEFAULT now(), ends_at timestamptz NOT NULL,
 body text NOT NULL CHECK(length(body)<=8192), body_hash text NOT NULL CHECK(length(body_hash)=64), signature text NOT NULL CHECK(length(signature)<=300),
 withdrawn_at timestamptz, withdraw_reason text CHECK(withdraw_reason IN ('mistake','solved')), withdraw_body text CHECK(length(withdraw_body)<=8192), withdraw_signature text CHECK(length(withdraw_signature)<=300),
 -- Two people of compliance can end the signal of an app: one asks and another one agrees.
 dismiss_asked_by uuid REFERENCES cufs.staff(id), dismiss_reason text CHECK(length(dismiss_reason) BETWEEN 1 AND 500), dismissed_by uuid REFERENCES cufs.staff(id), dismissed_at timestamptz,
 UNIQUE(app_id,signal_id), CHECK(ends_at>reported_at AND ends_at<=reported_at+interval '366 days'),
 CONSTRAINT signals_withdrawn CHECK(num_nonnulls(withdrawn_at,withdraw_reason,withdraw_body,withdraw_signature) IN (0,4)),
 CONSTRAINT signals_asked CHECK((dismiss_asked_by IS NULL)=(dismiss_reason IS NULL)),
 CONSTRAINT signals_dismissed CHECK((dismissed_by IS NULL)=(dismissed_at IS NULL) AND (dismissed_by IS NULL OR (dismiss_asked_by IS NOT NULL AND dismissed_by<>dismiss_asked_by))),
 CONSTRAINT signals_one_end CHECK(withdrawn_at IS NULL OR dismissed_at IS NULL)
);
CREATE INDEX signals_person ON cufs.signals(app_person_id);
CREATE INDEX signals_app ON cufs.signals(app_id,reported_at DESC,id);
CREATE INDEX signals_list ON cufs.signals(reported_at DESC,id);
CREATE FUNCTION cufs.guard_signal() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE ends text[] := ARRAY['withdrawn_at','withdraw_reason','withdraw_body','withdraw_signature','dismiss_asked_by','dismiss_reason','dismissed_by','dismissed_at'];
BEGIN
 IF TG_OP='UPDATE' THEN
  IF to_jsonb(NEW)-ends IS DISTINCT FROM to_jsonb(OLD)-ends OR OLD.withdrawn_at IS NOT NULL OR OLD.dismissed_at IS NOT NULL
   OR (NEW.dismissed_by IS NOT NULL AND (NEW.dismiss_asked_by,NEW.dismiss_reason) IS DISTINCT FROM (OLD.dismiss_asked_by,OLD.dismiss_reason)) THEN RAISE EXCEPTION 'immutable signal'; END IF;
  RETURN NEW;
 END IF;
 IF num_nonnulls(NEW.withdrawn_at,NEW.dismiss_asked_by,NEW.dismissed_by)>0 OR NOT EXISTS(SELECT 1 FROM cufs.connected_apps a JOIN cufs.tenants t ON t.id=a.tenant_id AND t.active
  WHERE a.id=NEW.app_id AND a.active AND 'signals'=ANY(a.scopes)) THEN RAISE EXCEPTION 'not a signal of this app' USING ERRCODE='CF010'; END IF;
 IF NOT EXISTS(SELECT 1 FROM cufs.app_people l WHERE l.id=NEW.app_person_id AND l.app_id=NEW.app_id) THEN RAISE EXCEPTION 'unknown person' USING ERRCODE='CF001'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.signals FOR EACH ROW EXECUTE FUNCTION cufs.guard_signal();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.signals FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE FUNCTION cufs.signal_state(s cufs.signals) RETURNS text LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT CASE WHEN s.withdrawn_at IS NOT NULL THEN 'withdrawn' WHEN s.dismissed_at IS NOT NULL THEN 'dismissed' WHEN s.ends_at<=now() THEN 'ended' ELSE 'active' END
$$;
CREATE FUNCTION cufs.signal_rule(p_kind text) RETURNS SETOF cufs.signal_rules LANGUAGE sql STABLE SET search_path=pg_catalog,cufs AS $$
 SELECT * FROM cufs.signal_rules r WHERE r.kind=p_kind ORDER BY r.id DESC LIMIT 1
$$;

-- For an app. The same signal again gives the first answer. An app cannot flood the others: 200 new ones in 24 hours.
CREATE FUNCTION cufs.report_signal(p_app uuid,p_signal uuid,p_person uuid,p_kind text,p_strength text,p_reference text,p_seen timestamptz,p_body text,p_hash text,p_signature text) RETURNS TABLE(id uuid,replay boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE s cufs.signals%ROWTYPE; r cufs.signal_rules%ROWTYPE;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('signals:'||p_app,0));
 SELECT * INTO s FROM cufs.signals x WHERE x.app_id=p_app AND x.signal_id=p_signal;
 IF FOUND THEN
  IF s.body_hash<>p_hash THEN RAISE EXCEPTION 'used for another signal' USING ERRCODE='CF023'; END IF;
  RETURN QUERY SELECT s.id,true; RETURN;
 END IF;
 SELECT * INTO r FROM cufs.signal_rule(p_kind);
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown kind' USING ERRCODE='CF025'; END IF;
 IF (SELECT count(*) FROM cufs.signals x WHERE x.app_id=p_app AND x.reported_at>now()-interval '24 hours')>=200 THEN RAISE EXCEPTION 'too many signals' USING ERRCODE='CF029'; END IF;
 INSERT INTO cufs.signals(app_id,signal_id,app_person_id,kind,strength,reference,seen_at,ends_at,body,body_hash,signature)
  VALUES(p_app,p_signal,p_person,p_kind,p_strength,p_reference,p_seen,now()+make_interval(days=>r.days),p_body,p_hash,p_signature) RETURNING * INTO s;
 PERFORM cufs.app_note(p_app,cufs.actor_of('connected-app',p_app::text),'signal.reported',s.id);
 RETURN QUERY SELECT s.id,false;
END $$;
CREATE FUNCTION cufs.withdraw_signal(p_app uuid,p_id uuid,p_reason text,p_body text,p_signature text) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE s cufs.signals%ROWTYPE;
BEGIN
 SELECT * INTO s FROM cufs.signals x WHERE x.id=p_id AND x.app_id=p_app FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such signal' USING ERRCODE='CF024'; END IF;
 IF cufs.signal_state(s)<>'active' THEN RETURN; END IF; -- over already
 UPDATE cufs.signals x SET withdrawn_at=now(),withdraw_reason=p_reason,withdraw_body=p_body,withdraw_signature=p_signature WHERE x.id=p_id;
 PERFORM cufs.app_note(p_app,cufs.actor_of('connected-app',p_app::text),'signal.withdrawn',p_id);
END $$;
-- An app sees only what it said itself.
CREATE FUNCTION cufs.app_signals(p_app uuid,p_id uuid,p_person uuid,p_limit integer,p_offset integer) RETURNS TABLE(id uuid,signal_id uuid,person_id uuid,kind text,strength text,reference text,state text,
 seen_at timestamptz,reported_at timestamptz,ends_at timestamptz,total bigint) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT s.id,s.signal_id,s.app_person_id,s.kind,s.strength,s.reference,cufs.signal_state(s),s.seen_at,s.reported_at,s.ends_at,count(*) OVER () FROM cufs.signals s
 WHERE s.app_id=p_app AND (p_id IS NULL OR s.id=p_id) AND (p_person IS NULL OR s.app_person_id=p_person) ORDER BY s.reported_at DESC,s.id LIMIT p_limit OFFSET p_offset
$$;

-- The signals that count for one request, and what the person has to do with it: they receive the money, asked for it or approved it.
-- An app's person is recognised when the shop of that app gave the recipient or customer the app's own number for them.
CREATE FUNCTION cufs.signals_about(p_tenant uuid,p_intent uuid) RETURNS TABLE(signal uuid,part text) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH i AS (SELECT * FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent),
 named AS (
  SELECT r.reference,'recipient' AS part FROM i JOIN cufs.recipients r ON (r.tenant_id,r.mode,r.id)=(i.tenant_id,i.mode,i.recipient_id)
  UNION ALL SELECT c.reference,'customer' FROM i JOIN cufs.intents p ON (p.tenant_id,p.mode,p.id)=(i.tenant_id,i.mode,i.payment_id) JOIN cufs.customers c ON (c.tenant_id,c.mode,c.id)=(p.tenant_id,p.mode,p.customer_id)),
 hands AS (
  SELECT i.created_by AS actor,'requester' AS part FROM i
  UNION SELECT a.checker,'approver' FROM cufs.approvals a WHERE a.tenant_id=p_tenant AND a.mode='sandbox' AND a.intent_id=p_intent
  UNION SELECT v.checker,'approver' FROM cufs.approval_votes v WHERE v.tenant_id=p_tenant AND v.mode='sandbox' AND v.what='request' AND v.subject_id=p_intent),
 who AS (
  SELECT l.person_id,n.part FROM named n JOIN cufs.connected_apps a ON a.tenant_id=p_tenant JOIN cufs.app_people l ON l.app_id=a.id AND l.subject_ref=n.reference
  UNION SELECT p.id,h.part FROM hands h JOIN cufs.memberships m ON m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND cufs.actor_of(m.issuer,m.subject)=h.actor JOIN cufs.people p ON p.account_id=CASE WHEN m.subject ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN m.subject::uuid END),
 open AS (
  SELECT DISTINCT l.person_id,s.id,s.app_id,s.strength,r.acts_on FROM (SELECT DISTINCT person_id FROM who) w JOIN cufs.app_people l ON l.person_id=w.person_id JOIN cufs.signals s ON s.app_person_id=l.id AND cufs.signal_state(s)='active'
  CROSS JOIN LATERAL cufs.signal_rule(s.kind) r WHERE r.acts_on<>'off'),
 strong AS (SELECT o.person_id,bool_or(o.strength='confirmed') OR count(DISTINCT o.app_id)>1 AS yes FROM open o GROUP BY o.person_id)
 SELECT o.id,w.part FROM who w JOIN open o ON o.person_id=w.person_id JOIN strong s ON s.person_id=w.person_id WHERE o.acts_on='any' OR s.yes
$$;

-- What each check knew: the rule, the numbers and the signals. With it anybody can see later why the answer was what it was.
CREATE TABLE cufs.risk_basis (
 id bigint GENERATED ALWAYS AS IDENTITY, tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), intent_id uuid NOT NULL,
 said text NOT NULL CHECK(said IN ('allowed','waiting','in_review','stopped')), rule_id bigint REFERENCES cufs.risk_rules(id), inputs jsonb NOT NULL, at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(id), FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.risk_checks(tenant_id,mode,intent_id)
);
CREATE INDEX risk_basis_request ON cufs.risk_basis(tenant_id,mode,intent_id,id);
ALTER TABLE cufs.risk_basis ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.risk_basis FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.risk_basis USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true)) WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON cufs.risk_basis FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- As in 035, and the signals about whoever is part of the request count too. They never stop it: a person looks.
CREATE OR REPLACE FUNCTION cufs.check_risk(p_tenant uuid,p_intent uuid) RETURNS TABLE(outcome text,wait_seconds integer,event uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE i cufs.intents%ROWTYPE; c cufs.risk_checks%ROWTYPE; r cufs.risk_rules%ROWTYPE; said text:='allowed'; v_why text; v_until timestamptz; v_event uuid;
 v_many bigint; v_since timestamptz; v_signals jsonb;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO i FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent FOR UPDATE;
 -- Sent already, too early, or not its turn in its plan: begin_execution knows what to do.
 IF NOT FOUND OR i.state<>'approved' OR cufs.sent_later(p_tenant,p_intent)>now() OR EXISTS(SELECT 1 FROM cufs.plan_steps s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.intent_id=p_intent AND s.state='waiting') THEN
  RETURN QUERY SELECT 'allow',0,NULL::uuid; RETURN;
 END IF;
 SELECT * INTO c FROM cufs.risk_checks x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent FOR UPDATE;
 IF c.state IN ('allowed','stopped') THEN said:=c.state;
 ELSIF c.state='in_review' THEN
  UPDATE cufs.risk_checks x SET checked_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
  said:='in_review';
 ELSE
  SELECT * INTO r FROM cufs.risk_rule(p_tenant,i.kind);
  IF r.review_count IS NOT NULL THEN
   SELECT count(*) INTO v_many FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.kind=i.kind AND q.kind IN ('refund','transfer')
    AND q.created_at>i.created_at-interval '24 hours' AND (q.created_at,q.id)<=(i.created_at,i.id) AND q.state<>'rejected';
  END IF;
  SELECT p.created_at INTO v_since FROM cufs.recipients p WHERE p.tenant_id=p_tenant AND p.mode='sandbox' AND p.id=i.recipient_id;
  SELECT jsonb_agg(jsonb_build_object('id',s.id,'kind',s.kind,'strength',s.strength,'part',x.part,'rule',(SELECT u.id FROM cufs.signal_rule(s.kind) u)) ORDER BY s.reported_at,s.id,x.part)
   INTO v_signals FROM cufs.signals_about(p_tenant,p_intent) x JOIN cufs.signals s ON s.id=x.signal;
  IF i.amount_minor>r.stop_over_minor THEN said:='stopped'; v_why:='The amount is above the one that is always stopped';
  ELSIF i.amount_minor>r.review_over_minor THEN said:='in_review'; v_why:='Large amount';
  ELSIF v_many>r.review_count THEN said:='in_review'; v_why:='Many requests in 24 hours'; END IF;
  IF said<>'stopped' AND v_signals IS NOT NULL THEN said:='in_review'; v_why:=coalesce(v_why||'. ','')||'Fraud signal'; END IF;
  IF said='allowed' AND v_since+make_interval(hours=>r.wait_hours)>now() THEN said:='waiting'; v_why:='The recipient is new'; v_until:=v_since+make_interval(hours=>r.wait_hours); END IF;
  INSERT INTO cufs.risk_checks(tenant_id,mode,intent_id,state,why,wait_until) VALUES(p_tenant,'sandbox',p_intent,said,v_why,v_until)
   ON CONFLICT(tenant_id,mode,intent_id) DO UPDATE SET state=excluded.state,why=excluded.why,wait_until=excluded.wait_until,checked_at=now();
  IF c.state IS DISTINCT FROM said THEN
   INSERT INTO cufs.risk_basis(tenant_id,mode,intent_id,said,rule_id,inputs) VALUES(p_tenant,'sandbox',p_intent,said,r.id,
    jsonb_strip_nulls(jsonb_build_object('amount_minor',i.amount_minor,'requests_in_24_hours',v_many,'recipient_since',v_since,'signals',v_signals)));
  END IF;
 END IF;
 IF said='stopped' THEN
  INSERT INTO cufs.executions(tenant_id,mode,intent_id,next_try_at) VALUES(p_tenant,'sandbox',p_intent,now());
  UPDATE cufs.intents q SET state='processing',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
  UPDATE cufs.executions x SET state='failed',provider='cufs',failure='Stopped by a risk check',finished_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.intent_id=p_intent;
  UPDATE cufs.intents q SET state='failed',updated_at=now() WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent;
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_tenant,'sandbox','system:risk','intent.stopped',p_intent);
  INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version) VALUES(p_tenant,'sandbox','intent.failed',p_intent,1) RETURNING id INTO v_event;
  -- Checked here for the same reason as in begin_execution.
  SET CONSTRAINTS ALL IMMEDIATE;
  SET CONSTRAINTS ALL DEFERRED;
 END IF;
 RETURN QUERY SELECT CASE said WHEN 'allowed' THEN 'allow' WHEN 'waiting' THEN 'wait' WHEN 'in_review' THEN 'review' ELSE 'stop' END,
  CASE said WHEN 'waiting' THEN greatest(1,least(900,ceil(extract(epoch FROM v_until-now()))))::integer WHEN 'in_review' THEN 300 ELSE 0 END,v_event;
END $$;

-- For staff. Which app said it is for compliance and auditors only.
CREATE FUNCTION cufs.staff_signals(p_session text,p_state text,p_person uuid,p_limit integer,p_offset integer) RETURNS TABLE(id uuid,app text,app_name text,person_id uuid,app_person_id uuid,kind text,strength text,
 reference text,state text,seen_at timestamptz,reported_at timestamptz,ends_at timestamptz,withdraw_reason text,dismiss_asked_by uuid,dismiss_asked_name text,dismiss_reason text,dismissed_name text,over_at timestamptz,total bigint)
 LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['compliance','auditor'],false);
 RETURN QUERY SELECT s.id,a.code,a.name,l.person_id,s.app_person_id,s.kind,s.strength,s.reference,cufs.signal_state(s),s.seen_at,s.reported_at,s.ends_at,s.withdraw_reason,
   s.dismiss_asked_by,q.name,s.dismiss_reason,d.name,coalesce(s.withdrawn_at,s.dismissed_at),count(*) OVER ()
  FROM cufs.signals s JOIN cufs.connected_apps a ON a.id=s.app_id JOIN cufs.app_people l ON l.id=s.app_person_id LEFT JOIN cufs.staff q ON q.id=s.dismiss_asked_by LEFT JOIN cufs.staff d ON d.id=s.dismissed_by
  WHERE (p_state IS NULL OR cufs.signal_state(s)=p_state) AND (p_person IS NULL OR l.person_id=p_person)
  ORDER BY s.dismiss_asked_by IS NOT NULL AND cufs.signal_state(s)='active' DESC,s.reported_at DESC,s.id LIMIT p_limit OFFSET p_offset;
END $$;
-- A wrong signal ends like a held request is let go: one asks, another one agrees or says no. What it held already still needs its own decision.
CREATE FUNCTION cufs.staff_signal_act(p_session text,p_id uuid,p_action text,p_reason text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance'],true); s cufs.signals%ROWTYPE;
BEGIN
 SELECT * INTO s FROM cufs.signals x WHERE x.id=p_id FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such signal' USING ERRCODE='CF024'; END IF;
 IF p_reason IS NULL OR p_action NOT IN ('dismiss','agree','keep') THEN RAISE EXCEPTION 'say what and why' USING ERRCODE='CF025'; END IF;
 IF cufs.signal_state(s)<>'active' OR (p_action='dismiss')<>(s.dismiss_asked_by IS NULL) THEN RAISE EXCEPTION 'not now' USING ERRCODE='CF023'; END IF;
 IF p_action='dismiss' THEN UPDATE cufs.signals x SET dismiss_asked_by=me,dismiss_reason=p_reason WHERE x.id=p_id;
 ELSIF p_action='keep' THEN UPDATE cufs.signals x SET dismiss_asked_by=NULL,dismiss_reason=NULL WHERE x.id=p_id;
 ELSE
  IF s.dismiss_asked_by=me THEN RAISE EXCEPTION 'somebody else must agree' USING ERRCODE='CF022'; END IF;
  IF NOT EXISTS(SELECT 1 FROM cufs.staff f WHERE f.id=s.dismiss_asked_by AND f.active) THEN RAISE EXCEPTION 'whoever asked left' USING ERRCODE='CF026'; END IF;
  UPDATE cufs.signals x SET dismissed_by=me,dismissed_at=now() WHERE x.id=p_id;
 END IF;
 INSERT INTO cufs.staff_events(staff_id,action,about,note) VALUES(me,'signal.'||CASE p_action WHEN 'dismiss' THEN 'dismiss_asked' WHEN 'agree' THEN 'dismissed' ELSE 'kept' END,p_id,p_reason);
END $$;
-- Why the check answered as it did, for whoever sees the case. The signals are for compliance and auditors.
CREATE FUNCTION cufs.staff_case_basis(p_session text,p_shop uuid,p_intent uuid) RETURNS TABLE(at timestamptz,said text,rule jsonb,inputs jsonb,signals jsonb)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker','support','auditor'],false); v_full boolean := cufs.staff_roles(me) && ARRAY['compliance','auditor'];
BEGIN
 PERFORM set_config('cufs.tenant_id',p_shop::text,true),set_config('cufs.mode','sandbox',true);
 RETURN QUERY SELECT b.at,b.said,CASE WHEN r.id IS NOT NULL THEN jsonb_build_object('id',r.id,'stop_over_minor',r.stop_over_minor,'review_over_minor',r.review_over_minor,'review_count',r.review_count,'wait_hours',r.wait_hours) END,
   b.inputs-'signals',CASE WHEN v_full THEN coalesce((SELECT jsonb_agg(x.v||jsonb_build_object('app',a.code,'reported_at',s.reported_at,'state',cufs.signal_state(s)) ORDER BY x.n)
    FROM jsonb_array_elements(b.inputs->'signals') WITH ORDINALITY x(v,n) JOIN cufs.signals s ON s.id=(x.v->>'id')::uuid JOIN cufs.connected_apps a ON a.id=s.app_id),'[]') END
  FROM cufs.risk_basis b LEFT JOIN cufs.risk_rules r ON r.id=b.rule_id WHERE b.tenant_id=p_shop AND b.mode='sandbox' AND b.intent_id=p_intent ORDER BY b.id;
END $$;
REVOKE ALL ON FUNCTION cufs.guard_signal(),cufs.signal_state(cufs.signals),cufs.signal_rule(text),cufs.report_signal(uuid,uuid,uuid,text,text,text,timestamptz,text,text,text),cufs.withdraw_signal(uuid,uuid,text,text,text),
 cufs.app_signals(uuid,uuid,uuid,integer,integer),cufs.signals_about(uuid,uuid),cufs.staff_signals(text,text,uuid,integer,integer),cufs.staff_signal_act(text,uuid,text,text),cufs.staff_case_basis(text,uuid,uuid) FROM PUBLIC;
