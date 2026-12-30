-- CosmicForge's own staff. A staff account is apart from every shop: it can never be in one, and no role in a shop opens anything here.
-- Everything below is reached only through functions that check who asks, so the API cannot skip a rule. Nothing here changes the ledger.
CREATE TABLE cufs.staff (
 id uuid PRIMARY KEY REFERENCES cufs.accounts(id), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 60 AND name=btrim(name) AND name !~ '[[:cntrl:]]'),
 -- One role each, so nobody can both ask and approve. A security admin looks after staff, and decides nothing about money.
 role text NOT NULL CHECK(role IN ('compliance','treasury_maker','treasury_checker','support','auditor','security_admin')),
 active boolean NOT NULL DEFAULT true, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.staff FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- A second role for a short time, for an emergency. Somebody else looks at it afterwards.
CREATE TABLE cufs.staff_emergencies (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), staff_id uuid NOT NULL REFERENCES cufs.staff(id),
 role text NOT NULL CHECK(role IN ('compliance','treasury_maker','support','auditor')), reason text NOT NULL CHECK(length(reason) BETWEEN 1 AND 500),
 given_by uuid NOT NULL REFERENCES cufs.staff(id), given_at timestamptz NOT NULL DEFAULT now(), ends_at timestamptz NOT NULL,
 reviewed_by uuid REFERENCES cufs.staff(id), review text CHECK(length(review) BETWEEN 1 AND 500), reviewed_at timestamptz,
 CHECK(given_by<>staff_id), CHECK(ends_at<=given_at+interval '4 hours'), CHECK(num_nonnulls(reviewed_by,review,reviewed_at) IN (0,3)),
 CHECK(reviewed_by<>staff_id AND reviewed_by<>given_by)
);
CREATE INDEX staff_emergencies_staff ON cufs.staff_emergencies(staff_id,ends_at DESC);
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.staff_emergencies FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- What staff did and why, also with a case. It only grows. Without staff_id it was the operator command.
CREATE TABLE cufs.staff_events (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, staff_id uuid REFERENCES cufs.staff(id), action text NOT NULL CHECK(action ~ '^[a-z]+\.[a-z_]+$'),
 shop_id uuid REFERENCES cufs.tenants(id), about uuid, note text CHECK(length(note) BETWEEN 1 AND 500), at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX staff_events_about ON cufs.staff_events(about,id DESC);
CREATE INDEX staff_events_staff ON cufs.staff_events(staff_id,id DESC);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.staff_events FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Both sides take the same lock, so an account cannot become staff and join a shop at the same moment.
CREATE FUNCTION cufs.keep_staff_apart() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_account text := CASE TG_TABLE_NAME WHEN 'staff' THEN to_jsonb(NEW)->>'id' WHEN 'people' THEN to_jsonb(NEW)->>'account_id' ELSE to_jsonb(NEW)->>'subject' END;
BEGIN
 IF v_account IS NULL THEN RETURN NEW; END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended(v_account,11));
 IF TG_TABLE_NAME='staff' THEN
  IF EXISTS(SELECT 1 FROM cufs.memberships m WHERE m.issuer='cosmicforge-pay' AND m.subject=v_account AND m.active) OR EXISTS(SELECT 1 FROM cufs.people p WHERE p.account_id=NEW.id)
  THEN RAISE EXCEPTION 'this account is used outside CosmicForge' USING ERRCODE='CF020'; END IF;
 ELSIF EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id::text=v_account) THEN RAISE EXCEPTION 'this account belongs to staff' USING ERRCODE='CF020'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER apart BEFORE INSERT ON cufs.staff FOR EACH ROW EXECUTE FUNCTION cufs.keep_staff_apart();
CREATE TRIGGER apart BEFORE INSERT OR UPDATE ON cufs.people FOR EACH ROW EXECUTE FUNCTION cufs.keep_staff_apart();
CREATE TRIGGER apart BEFORE INSERT OR UPDATE ON cufs.memberships FOR EACH ROW WHEN (NEW.active AND NEW.issuer='cosmicforge-pay') EXECUTE FUNCTION cufs.keep_staff_apart();
-- As in 039, but staff do not sign in to other apps with their staff account.
CREATE OR REPLACE FUNCTION cufs.sign_in_app(p_session text,p_code text,p_redirect text) RETURNS TABLE(app_id uuid,name text,account_id uuid,shares text[])
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id,a.name,h.id,coalesce((SELECT l.shares FROM cufs.people p JOIN cufs.app_people l ON l.person_id=p.id WHERE p.account_id=h.id AND l.app_id=a.id),'{}')
 FROM cufs.connected_apps a JOIN cufs.tenants t ON t.id=a.tenant_id AND t.active, LATERAL (SELECT cufs.session_holder(p_session,false) AS id) h
 WHERE a.code=p_code AND a.active AND 'sign_in'=ANY(a.scopes) AND p_redirect=ANY(a.redirect_uris) AND h.id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id=h.id)
$$;

CREATE FUNCTION cufs.staff_roles(p_staff uuid) RETURNS text[] LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT array_agg(DISTINCT x.role ORDER BY x.role) FROM (SELECT s.role FROM cufs.staff s WHERE s.id=p_staff AND s.active
  UNION ALL SELECT e.role FROM cufs.staff_emergencies e JOIN cufs.staff s ON s.id=e.staff_id AND s.active WHERE e.staff_id=p_staff AND e.ends_at>now()) x
$$;
-- Who is signed in here, and what is missing before they may do anything: an authenticator app, or its code in this session.
-- An emailed code is not enough for staff, and neither is a browser that is trusted for 30 days.
CREATE FUNCTION cufs.staff_me(p_session text) RETURNS TABLE(id uuid,name text,role text,roles text[],needs text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT s.id,s.name,s.role,cufs.staff_roles(s.id),CASE WHEN x.confirmed_at IS NULL THEN 'authenticator' WHEN n.verified_at IS NULL OR n.verified_at<x.confirmed_at THEN 'second_step' ELSE '' END
 FROM cufs.staff s JOIN cufs.sessions n ON n.token_hash=p_session LEFT JOIN cufs.authenticators x ON x.account_id=s.id AND x.confirmed_at IS NOT NULL
 WHERE s.active AND s.id=cufs.session_holder(p_session,false)
$$;
-- Every function for staff starts here. fresh: the code was given within the last five minutes.
CREATE FUNCTION cufs.staff_check(p_session text,p_roles text[],p_fresh boolean) RETURNS uuid
 LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE m record;
BEGIN
 IF cufs.session_holder(p_session,false) IS NULL THEN RAISE EXCEPTION 'not signed in' USING ERRCODE='CF013'; END IF;
 SELECT * INTO m FROM cufs.staff_me(p_session);
 IF NOT FOUND THEN RAISE EXCEPTION 'not staff' USING ERRCODE='CF010'; END IF;
 IF m.needs='authenticator' THEN RAISE EXCEPTION 'authenticator app needed' USING ERRCODE='CF012'; END IF;
 IF NOT m.roles && p_roles THEN RAISE EXCEPTION 'not with this role' USING ERRCODE='CF010'; END IF;
 IF m.needs<>'' OR (p_fresh AND cufs.session_holder(p_session,true) IS NULL) THEN RAISE EXCEPTION 'second step needed' USING ERRCODE='CF011'; END IF;
 RETURN m.id;
END $$;

-- Payments and payouts that wait for a person. Only compliance and auditors see who receives the money; support does not see the shop's words either.
CREATE FUNCTION cufs.staff_case_rows(p_shop uuid,p_intent uuid,p_full boolean,p_words boolean) RETURNS TABLE(shop_id uuid,shop text,request_id uuid,kind text,reference text,
 amount_minor bigint,currency text,reason text,recipient text,why text,since timestamptz,state text,request_state text,owner_id uuid,owner text,priority text,recommended_by uuid,recommended_name text,
 decided_by text,decision_reason text,decided_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM set_config('cufs.tenant_id',p_shop::text,true),set_config('cufs.mode','sandbox',true);
 RETURN QUERY SELECT t.id,t.name,i.id,i.kind,i.reference,i.amount_minor,i.currency,CASE WHEN p_words THEN coalesce(i.reason,'') ELSE '' END,
   coalesce(CASE WHEN p_full THEN r.holder ELSE regexp_replace(r.holder,'(\S)\S*','\1***','g') END||', '||r.bank||' '||r.last4,''),
   c.why,c.created_at,c.state,i.state,o.staff_id,os.name,coalesce(p.note,'normal'),d.staff_id,ds.name,c.decided_by,c.decision_reason,c.decided_at
  FROM cufs.risk_checks c JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(c.tenant_id,c.mode,c.intent_id) JOIN cufs.tenants t ON t.id=c.tenant_id
  LEFT JOIN cufs.recipients r ON (r.tenant_id,r.mode,r.id)=(i.tenant_id,i.mode,i.recipient_id)
  LEFT JOIN LATERAL (SELECT CASE v.action WHEN 'case.taken' THEN v.staff_id END AS staff_id FROM cufs.staff_events v WHERE v.about=i.id AND v.shop_id=p_shop AND v.action IN ('case.taken','case.released') ORDER BY v.id DESC LIMIT 1) o ON true
  LEFT JOIN cufs.staff os ON os.id=o.staff_id
  LEFT JOIN LATERAL (SELECT v.note FROM cufs.staff_events v WHERE v.about=i.id AND v.shop_id=p_shop AND v.action='case.priority' ORDER BY v.id DESC LIMIT 1) p ON true
  LEFT JOIN LATERAL (SELECT CASE v.action WHEN 'case.recommended' THEN v.staff_id END AS staff_id FROM cufs.staff_events v WHERE v.about=i.id AND v.shop_id=p_shop AND v.action IN ('case.recommended','case.returned') ORDER BY v.id DESC LIMIT 1) d ON true
  LEFT JOIN cufs.staff ds ON ds.id=d.staff_id
  WHERE c.tenant_id=p_shop AND c.mode='sandbox' AND (CASE WHEN p_intent IS NULL THEN c.state='in_review' AND i.state='approved' ELSE c.intent_id=p_intent AND (c.state='in_review' OR c.decided_at IS NOT NULL) END);
END $$;
CREATE FUNCTION cufs.staff_sees(p_staff uuid) RETURNS TABLE(names boolean,words boolean) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT cufs.staff_roles(p_staff) && ARRAY['compliance','auditor'],cufs.staff_roles(p_staff)<>ARRAY['support']
$$;
CREATE FUNCTION cufs.staff_cases(p_session text) RETURNS TABLE(shop_id uuid,shop text,request_id uuid,kind text,reference text,
 amount_minor bigint,currency text,reason text,recipient text,why text,since timestamptz,state text,request_state text,owner_id uuid,owner text,priority text,recommended_by uuid,recommended_name text,
 decided_by text,decision_reason text,decided_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker','support','auditor'],false); see record; t uuid;
BEGIN
 SELECT * INTO see FROM cufs.staff_sees(me);
 PERFORM set_config('cufs.mode','sandbox',true);
 FOR t IN SELECT x.id FROM cufs.tenants x ORDER BY x.id LOOP -- the rows of each shop are only visible in its own scope
  PERFORM set_config('cufs.tenant_id',t::text,true);
  IF EXISTS(SELECT 1 FROM cufs.risk_checks c WHERE c.tenant_id=t AND c.mode='sandbox' AND c.state='in_review') THEN
   RETURN QUERY SELECT * FROM cufs.staff_case_rows(t,NULL,see.names,see.words);
  END IF;
 END LOOP;
END $$;
-- Opening one case is written down, because it shows more about a shop than the list needs to.
CREATE FUNCTION cufs.staff_case(p_session text,p_shop uuid,p_intent uuid) RETURNS TABLE(shop_id uuid,shop text,request_id uuid,kind text,reference text,
 amount_minor bigint,currency text,reason text,recipient text,why text,since timestamptz,state text,request_state text,owner_id uuid,owner text,priority text,recommended_by uuid,recommended_name text,
 decided_by text,decision_reason text,decided_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker','support','auditor'],false); see record;
BEGIN
 SELECT * INTO see FROM cufs.staff_sees(me);
 RETURN QUERY SELECT * FROM cufs.staff_case_rows(p_shop,p_intent,see.names,see.words);
 IF FOUND THEN INSERT INTO cufs.staff_events(staff_id,action,shop_id,about) VALUES(me,'case.viewed',p_shop,p_intent); END IF;
END $$;
CREATE FUNCTION cufs.staff_case_history(p_session text,p_shop uuid,p_intent uuid) RETURNS TABLE(at timestamptz,who text,action text,note text)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker','support','auditor'],false);
 RETURN QUERY SELECT v.at,s.name,v.action,v.note FROM cufs.staff_events v JOIN cufs.staff s ON s.id=v.staff_id
  WHERE v.shop_id=p_shop AND v.about=p_intent AND v.action LIKE 'case.%' AND v.action<>'case.viewed' ORDER BY v.id LIMIT 500;
END $$;
-- Stopping needs one person of compliance. Letting go needs two: one recommends it and another one agrees.
CREATE FUNCTION cufs.staff_case_act(p_session text,p_shop uuid,p_intent uuid,p_action text,p_note text) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE decides boolean := p_action IN ('recommend','return','allow','stop'); me uuid; c record; v_state text;
BEGIN
 me := cufs.staff_check(p_session,CASE WHEN decides THEN ARRAY['compliance'] ELSE ARRAY['compliance','support'] END,decides);
 PERFORM set_config('cufs.tenant_id',p_shop::text,true),set_config('cufs.mode','sandbox',true);
 PERFORM 1 FROM cufs.risk_checks x WHERE x.tenant_id=p_shop AND x.mode='sandbox' AND x.intent_id=p_intent FOR UPDATE;
 SELECT * INTO c FROM cufs.staff_case_rows(p_shop,p_intent,false,false);
 IF NOT FOUND THEN RAISE EXCEPTION 'no such case' USING ERRCODE='CF024'; END IF;
 IF c.state<>'in_review' OR c.request_state<>'approved' THEN RAISE EXCEPTION 'the case is over' USING ERRCODE='CF023'; END IF;
 IF p_action<>'take' AND p_action<>'release' AND p_note IS NULL THEN RAISE EXCEPTION 'say why' USING ERRCODE='CF025'; END IF;
 IF p_action='take' THEN
  IF c.owner_id=me THEN RETURN; END IF;
 ELSIF p_action='release' THEN
  IF c.owner_id IS NULL THEN RETURN; END IF;
 ELSIF p_action='priority' THEN
  IF p_note NOT IN ('low','normal','high') THEN RAISE EXCEPTION 'low, normal or high' USING ERRCODE='CF025'; END IF;
 ELSIF p_action='recommend' THEN
  IF c.recommended_by IS NOT NULL THEN RAISE EXCEPTION 'recommended already' USING ERRCODE='CF023'; END IF;
 ELSIF p_action='return' THEN
  IF c.recommended_by IS NULL THEN RAISE EXCEPTION 'nothing was recommended' USING ERRCODE='CF023'; END IF;
 ELSIF p_action='allow' THEN
  IF c.recommended_by IS NULL THEN RAISE EXCEPTION 'nobody recommended it yet' USING ERRCODE='CF026'; END IF;
  IF c.recommended_by=me THEN RAISE EXCEPTION 'somebody else must agree' USING ERRCODE='CF022'; END IF;
  IF NOT EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id=c.recommended_by AND s.active) THEN RAISE EXCEPTION 'whoever recommended it left' USING ERRCODE='CF026'; END IF;
 ELSIF p_action NOT IN ('note','stop') THEN RAISE EXCEPTION 'unknown action' USING ERRCODE='CF025'; END IF;
 INSERT INTO cufs.staff_events(staff_id,action,shop_id,about,note) VALUES(me,'case.'||CASE p_action WHEN 'take' THEN 'taken' WHEN 'release' THEN 'released' WHEN 'recommend' THEN 'recommended'
  WHEN 'return' THEN 'returned' WHEN 'allow' THEN 'allowed' WHEN 'stop' THEN 'stopped' ELSE p_action END,p_shop,p_intent,p_note);
 IF p_action IN ('allow','stop') THEN
  v_state := CASE p_action WHEN 'allow' THEN 'allowed' ELSE 'stopped' END;
  UPDATE cufs.risk_checks x SET state=v_state,decided_by=(SELECT s.name FROM cufs.staff s WHERE s.id=me),decision_reason=p_note,decided_at=now()
   WHERE x.tenant_id=p_shop AND x.mode='sandbox' AND x.intent_id=p_intent;
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(p_shop,'sandbox',cufs.actor_of('cosmicforge-staff',me::text),'risk.'||v_state,p_intent);
 END IF;
END $$;

-- Adds somebody or changes their role. by is empty for the operator command, which makes the first security admin. invite: they still need a password.
CREATE FUNCTION cufs.put_staff(p_by uuid,p_email text,p_name text,p_role text,p_reason text) RETURNS TABLE(id uuid,invite boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE v_id uuid; v_new boolean;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended(p_email,7));
 SELECT a.id INTO v_id FROM cufs.accounts a WHERE a.email=p_email FOR UPDATE;
 IF v_id=p_by THEN RAISE EXCEPTION 'somebody else must change you' USING ERRCODE='CF022'; END IF;
 IF v_id IS NULL THEN INSERT INTO cufs.accounts(email) VALUES(p_email) RETURNING id INTO v_id; END IF;
 IF EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id=v_id) THEN
  -- What was lent belonged to the old role, so two roles that must stay apart never meet.
  UPDATE cufs.staff_emergencies e SET ends_at=now() WHERE e.staff_id=v_id AND e.ends_at>now() AND NOT EXISTS(SELECT 1 FROM cufs.staff s WHERE s.id=v_id AND s.role=p_role);
  UPDATE cufs.staff s SET name=p_name,role=p_role,active=true,updated_at=now() WHERE s.id=v_id;
 ELSE INSERT INTO cufs.staff(id,name,role) VALUES(v_id,p_name,p_role); END IF;
 UPDATE cufs.accounts a SET active=true WHERE a.id=v_id AND NOT a.active;
 SELECT a.password_hash IS NULL INTO v_new FROM cufs.accounts a WHERE a.id=v_id;
 INSERT INTO cufs.staff_events(staff_id,action,about,note) VALUES(p_by,'staff.set_'||p_role,v_id,p_reason);
 RETURN QUERY SELECT v_id,v_new;
END $$;
-- Ends everything at once: sessions, password and lent roles.
CREATE FUNCTION cufs.end_staff(p_by uuid,p_staff uuid,p_reason text) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF p_staff=p_by THEN RAISE EXCEPTION 'somebody else must stop you' USING ERRCODE='CF022'; END IF;
 UPDATE cufs.staff s SET active=false,updated_at=now() WHERE s.id=p_staff AND s.active;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such person' USING ERRCODE='CF024'; END IF;
 UPDATE cufs.staff_emergencies e SET ends_at=now() WHERE e.staff_id=p_staff AND e.ends_at>now();
 UPDATE cufs.accounts a SET active=false,password_hash=NULL WHERE a.id=p_staff;
 UPDATE cufs.sessions s SET revoked_at=now() WHERE s.account_id=p_staff AND s.revoked_at IS NULL;
 UPDATE cufs.password_codes c SET used_at=now() WHERE c.account_id=p_staff AND c.used_at IS NULL;
 INSERT INTO cufs.account_events(account_id,action) VALUES(p_staff,'account_disabled');
 INSERT INTO cufs.staff_events(staff_id,action,about,note) VALUES(p_by,'staff.stopped',p_staff,p_reason);
END $$;
CREATE FUNCTION cufs.staff_list(p_session text) RETURNS TABLE(id uuid,name text,email text,role text,active boolean,authenticator boolean,created_at timestamptz)
 LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['security_admin','auditor'],false);
 RETURN QUERY SELECT s.id,s.name,a.email,s.role,s.active,cufs.second_step_method(s.id)='app',s.created_at FROM cufs.staff s JOIN cufs.accounts a ON a.id=s.id ORDER BY s.active DESC,s.name,s.id;
END $$;
CREATE FUNCTION cufs.staff_put(p_session text,p_email text,p_name text,p_role text,p_reason text) RETURNS TABLE(id uuid,invite boolean)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT * FROM cufs.put_staff(cufs.staff_check(p_session,ARRAY['security_admin'],true),p_email,p_name,p_role,p_reason) $$;
CREATE FUNCTION cufs.staff_stop(p_session text,p_staff uuid,p_reason text) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT cufs.end_staff(cufs.staff_check(p_session,ARRAY['security_admin'],true),p_staff,p_reason) $$;

CREATE FUNCTION cufs.staff_lend(p_session text,p_staff uuid,p_role text,p_minutes integer,p_reason text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['security_admin'],true); s cufs.staff%ROWTYPE; v_id uuid;
BEGIN
 IF p_staff=me THEN RAISE EXCEPTION 'not to yourself' USING ERRCODE='CF022'; END IF;
 SELECT * INTO s FROM cufs.staff x WHERE x.id=p_staff AND x.active FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such person' USING ERRCODE='CF024'; END IF;
 -- Security admins look after access. They never decide, not even for an hour.
 IF s.role='security_admin' THEN RAISE EXCEPTION 'not to a security admin' USING ERRCODE='CF010'; END IF;
 IF p_role=ANY(cufs.staff_roles(p_staff)) THEN RAISE EXCEPTION 'they have it already' USING ERRCODE='CF023'; END IF;
 INSERT INTO cufs.staff_emergencies(staff_id,role,reason,given_by,ends_at) VALUES(p_staff,p_role,p_reason,me,now()+make_interval(mins=>p_minutes)) RETURNING id INTO v_id;
 INSERT INTO cufs.staff_events(staff_id,action,about,note) VALUES(me,'emergency.given_'||p_role,p_staff,p_reason);
 RETURN v_id;
END $$;
-- The person themselves, or a security admin, ends it early.
CREATE FUNCTION cufs.staff_lend_end(p_session text,p_id uuid) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['compliance','treasury_maker','treasury_checker','support','auditor','security_admin'],false); v_staff uuid;
BEGIN
 UPDATE cufs.staff_emergencies e SET ends_at=now() WHERE e.id=p_id AND e.ends_at>now() AND (e.staff_id=me OR 'security_admin'=ANY(cufs.staff_roles(me))) RETURNING e.staff_id INTO v_staff;
 IF NOT FOUND THEN RAISE EXCEPTION 'nothing to end' USING ERRCODE='CF024'; END IF;
 INSERT INTO cufs.staff_events(staff_id,action,about) VALUES(me,'emergency.ended',v_staff);
END $$;
CREATE FUNCTION cufs.staff_lend_review(p_session text,p_id uuid,p_review text) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE me uuid := cufs.staff_check(p_session,ARRAY['auditor','security_admin'],true); e cufs.staff_emergencies%ROWTYPE;
BEGIN
 SELECT * INTO e FROM cufs.staff_emergencies x WHERE x.id=p_id FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'no such access' USING ERRCODE='CF024'; END IF;
 IF me IN (e.staff_id,e.given_by) THEN RAISE EXCEPTION 'somebody else must look at it' USING ERRCODE='CF022'; END IF;
 IF e.ends_at>now() OR e.reviewed_at IS NOT NULL THEN RAISE EXCEPTION 'not now' USING ERRCODE='CF023'; END IF;
 UPDATE cufs.staff_emergencies x SET reviewed_by=me,review=p_review,reviewed_at=now() WHERE x.id=p_id;
 INSERT INTO cufs.staff_events(staff_id,action,about,note) VALUES(me,'emergency.reviewed',e.staff_id,p_review);
END $$;
CREATE FUNCTION cufs.staff_lends(p_session text) RETURNS TABLE(id uuid,staff_id uuid,name text,role text,reason text,given_by text,given_at timestamptz,ends_at timestamptz,state text,reviewed_by text,review text,reviewed_at timestamptz)
 LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['auditor','security_admin'],false);
 RETURN QUERY SELECT e.id,e.staff_id,s.name,e.role,e.reason,g.name,e.given_at,e.ends_at,CASE WHEN e.ends_at>now() THEN 'running' WHEN e.reviewed_at IS NULL THEN 'to_review' ELSE 'reviewed' END,r.name,e.review,e.reviewed_at
  FROM cufs.staff_emergencies e JOIN cufs.staff s ON s.id=e.staff_id JOIN cufs.staff g ON g.id=e.given_by LEFT JOIN cufs.staff r ON r.id=e.reviewed_by
  ORDER BY e.reviewed_at IS NOT NULL,e.given_at DESC,e.id LIMIT 200;
END $$;
CREATE FUNCTION cufs.staff_log(p_session text,p_staff uuid,p_about uuid,p_shop uuid,p_from timestamptz,p_to timestamptz,p_limit integer,p_offset integer)
 RETURNS TABLE(at timestamptz,staff_id uuid,who text,action text,shop_id uuid,about uuid,note text,total bigint)
 LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM cufs.staff_check(p_session,ARRAY['auditor','security_admin'],false);
 RETURN QUERY SELECT v.at,v.staff_id,coalesce(s.name,'Operator command'),v.action,v.shop_id,v.about,v.note,count(*) OVER () FROM cufs.staff_events v LEFT JOIN cufs.staff s ON s.id=v.staff_id
  WHERE (p_staff IS NULL OR v.staff_id=p_staff) AND (p_about IS NULL OR v.about=p_about) AND (p_shop IS NULL OR v.shop_id=p_shop) AND (p_from IS NULL OR v.at>=p_from) AND (p_to IS NULL OR v.at<p_to)
  ORDER BY v.id DESC LIMIT p_limit OFFSET p_offset;
END $$;
REVOKE ALL ON FUNCTION cufs.keep_staff_apart(),cufs.staff_roles(uuid),cufs.staff_me(text),cufs.staff_check(text,text[],boolean),cufs.staff_case_rows(uuid,uuid,boolean,boolean),cufs.staff_sees(uuid),
 cufs.staff_cases(text),cufs.staff_case(text,uuid,uuid),cufs.staff_case_history(text,uuid,uuid),cufs.staff_case_act(text,uuid,uuid,text,text),cufs.put_staff(uuid,text,text,text,text),
 cufs.end_staff(uuid,uuid,text),cufs.staff_list(text),cufs.staff_put(text,text,text,text,text),cufs.staff_stop(text,uuid,text),cufs.staff_lend(text,uuid,text,integer,text),
 cufs.staff_lend_end(text,uuid),cufs.staff_lend_review(text,uuid,text),cufs.staff_lends(text),cufs.staff_log(text,uuid,uuid,uuid,timestamptz,timestamptz,integer,integer) FROM PUBLIC;
