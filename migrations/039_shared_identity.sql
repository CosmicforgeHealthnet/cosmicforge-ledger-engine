-- One CosmicForge identity for every CosmicForge app, credentials of their own for the apps, and an inbox for what they report.
-- A person is one record here, whatever apps they use. Each app knows the person by an ID of its own, so two apps cannot compare
-- their users, and it is told the person's email only when the person agreed. CUFS keeps no names and no medical or trip details.

-- An app of CosmicForge itself, such as HealthNet. Only CosmicForge adds one, with the operator command: whoever may show
-- "Sign in with CosmicForge" could otherwise be anybody. It acts for one application of one shop, through the same API as a shop's server.
CREATE TABLE cufs.connected_apps (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 code text NOT NULL UNIQUE CHECK(code ~ '^[a-z][a-z0-9-]{1,29}$'), name text NOT NULL CHECK(length(name) BETWEEN 1 AND 60 AND name !~ '[[:cntrl:]]'),
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL DEFAULT 'sandbox' CHECK(mode='sandbox'), application_id uuid NOT NULL,
 scopes text[] NOT NULL CHECK(cardinality(scopes)>0 AND scopes <@ ARRAY['read','payments','people','events','sign_in']),
 redirect_uris text[] NOT NULL DEFAULT '{}' CHECK(cardinality(redirect_uris)<=10),
 -- The app signs its events with a private key that only it has. This is the public half, so not even CUFS can write one in its name.
 event_key bytea CHECK(length(event_key)=32),
 active boolean NOT NULL DEFAULT true, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(tenant_id,mode,application_id) REFERENCES cufs.applications(tenant_id,mode,id),
 CHECK(NOT 'sign_in'=ANY(scopes) OR cardinality(redirect_uris)>0), CHECK(NOT 'events'=ANY(scopes) OR event_key IS NOT NULL)
);
CREATE FUNCTION cufs.guard_connected_app() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.id,NEW.code,NEW.tenant_id,NEW.mode,NEW.application_id,NEW.created_at) IS DISTINCT FROM (OLD.id,OLD.code,OLD.tenant_id,OLD.mode,OLD.application_id,OLD.created_at)
 THEN RAISE EXCEPTION 'an app keeps its code and its shop'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE UPDATE ON cufs.connected_apps FOR EACH ROW EXECUTE FUNCTION cufs.guard_connected_app();
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.connected_apps FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- Only a digest is kept. A new secret leaves the old one a day, so the app can change over.
CREATE TABLE cufs.app_secrets (
 secret_hash text PRIMARY KEY CHECK(secret_hash ~ '^[0-9a-f]{64}$'), app_id uuid NOT NULL REFERENCES cufs.connected_apps(id),
 created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz
);
CREATE INDEX app_secrets_app ON cufs.app_secrets(app_id);

-- A person. Without an account it is somebody an app told us about, who never signed in with CosmicForge.
CREATE TABLE cufs.people (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid UNIQUE REFERENCES cufs.accounts(id),
 -- Set when the person of an app turned out to be somebody we knew: that record goes on, this one stays for the history.
 same_as uuid REFERENCES cufs.people(id), created_at timestamptz NOT NULL DEFAULT now(),
 CHECK(same_as IS NULL OR (account_id IS NULL AND same_as<>id))
);
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.people FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
-- How one app knows one person. The id is what the app is given; subject_ref is the app's own number for the person.
CREATE TABLE cufs.app_people (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), app_id uuid NOT NULL REFERENCES cufs.connected_apps(id), person_id uuid NOT NULL REFERENCES cufs.people(id),
 subject_ref text CHECK(subject_ref ~ '^[A-Za-z0-9._:-]{1,100}$'),
 roles text[] NOT NULL DEFAULT '{}' CHECK(roles <@ ARRAY['customer','doctor','driver','fleet_owner','agent','vendor','landlord']),
 -- What the person agreed to share, and when. Empty until they sign in, and again after they disconnect the app.
 shares text[] NOT NULL DEFAULT '{}' CHECK(shares <@ ARRAY['openid','email']), connected_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(app_id,subject_ref), UNIQUE(app_id,person_id), CHECK((connected_at IS NULL)=(cardinality(shares)=0))
);
CREATE INDEX app_people_person ON cufs.app_people(person_id);
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.app_people FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- Codes and passes are kept as digests. A code works once, for two minutes; a pass works for 15 minutes.
CREATE TABLE cufs.app_codes (
 code_hash text PRIMARY KEY CHECK(length(code_hash)=64), app_id uuid NOT NULL REFERENCES cufs.connected_apps(id), account_id uuid NOT NULL REFERENCES cufs.accounts(id),
 redirect_uri text NOT NULL, challenge text NOT NULL CHECK(challenge ~ '^[A-Za-z0-9_-]{43}$'), nonce text CHECK(length(nonce)<=200),
 shares text[] NOT NULL, signed_in_at timestamptz NOT NULL, expires_at timestamptz NOT NULL DEFAULT now()+interval '2 minutes', used_at timestamptz
);
CREATE TABLE cufs.app_tokens (
 token_hash text PRIMARY KEY CHECK(length(token_hash)=64), app_id uuid NOT NULL REFERENCES cufs.connected_apps(id),
 -- A pass for one person, from a sign-in; otherwise the app's own pass.
 app_person_id uuid REFERENCES cufs.app_people(id), code_hash text, scopes text[] NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL DEFAULT now()+interval '15 minutes', revoked_at timestamptz,
 CHECK((app_person_id IS NULL)=(code_hash IS NULL))
);
CREATE INDEX app_tokens_person ON cufs.app_tokens(app_person_id) WHERE app_person_id IS NOT NULL;
CREATE INDEX app_tokens_code ON cufs.app_tokens(code_hash) WHERE code_hash IS NOT NULL;

-- What an app may report, by version. An event about anything else is refused.
CREATE TABLE cufs.app_event_types (
 type text NOT NULL, schema_version integer NOT NULL CHECK(schema_version>0), subject text NOT NULL, outcome text NOT NULL CHECK(outcome IN ('done','cancelled','missed','returned')),
 about text NOT NULL, PRIMARY KEY(type,schema_version), CHECK(type LIKE subject||'.%')
);
INSERT INTO cufs.app_event_types VALUES
 ('appointment.completed',1,'appointment','done','The appointment took place'),
 ('appointment.cancelled',1,'appointment','cancelled','The appointment was called off'),
 ('appointment.missed',1,'appointment','missed','Somebody did not come to the appointment'),
 ('order.delivered',1,'order','done','The order reached the customer'),
 ('order.cancelled',1,'order','cancelled','The order was called off'),
 ('order.returned',1,'order','returned','The customer sent the order back'),
 ('trip.completed',1,'trip','done','The trip took place'),
 ('trip.cancelled',1,'trip','cancelled','The trip was called off'),
 ('booking.completed',1,'booking','done','The stay, viewing or rental took place'),
 ('booking.cancelled',1,'booking','cancelled','The stay, viewing or rental was called off');
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.app_event_types FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- The inbox. An event is kept whole, as it was signed, before anything is done with it.
CREATE TABLE cufs.app_events (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 app_id uuid NOT NULL REFERENCES cufs.connected_apps(id), producer text NOT NULL, event_id uuid NOT NULL,
 event_type text NOT NULL, schema_version integer NOT NULL, occurred_at timestamptz NOT NULL, jurisdiction text NOT NULL CHECK(jurisdiction='NG'),
 reference text NOT NULL CHECK(reference ~ '^[A-Za-z0-9._:-]{1,100}$'), entity_version integer NOT NULL CHECK(entity_version>0),
 app_person_id uuid REFERENCES cufs.app_people(id), intent_id uuid, correlation_id uuid, causation_id uuid,
 body text NOT NULL CHECK(length(body)<=8192), body_hash text NOT NULL CHECK(length(body_hash)=64), signature text NOT NULL CHECK(length(signature)<=300),
 -- outdated: something newer was known already. conflict: it says something else than an event of the same version, or names another payment.
 state text NOT NULL DEFAULT 'received' CHECK(state IN ('received','applied','outdated','conflict')),
 received_at timestamptz NOT NULL DEFAULT now(), handled_at timestamptz,
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,app_id,event_id), FOREIGN KEY(event_type,schema_version) REFERENCES cufs.app_event_types(type,schema_version),
 FOREIGN KEY(tenant_id,mode,intent_id) REFERENCES cufs.intents(tenant_id,mode,id), CHECK((state='received')=(handled_at IS NULL))
);
CREATE INDEX app_events_list ON cufs.app_events(tenant_id,mode,received_at DESC,id DESC);
CREATE INDEX app_events_payment ON cufs.app_events(tenant_id,mode,intent_id) WHERE intent_id IS NOT NULL;
-- What became of each appointment, order, trip or booking: the newest that its app reported.
CREATE TABLE cufs.app_outcomes (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), app_id uuid NOT NULL REFERENCES cufs.connected_apps(id), subject text NOT NULL, reference text NOT NULL,
 outcome text NOT NULL, entity_version integer NOT NULL, intent_id uuid, event uuid NOT NULL, occurred_at timestamptz NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,app_id,subject,reference), FOREIGN KEY(tenant_id,mode,event) REFERENCES cufs.app_events(tenant_id,mode,id)
);
CREATE INDEX app_outcomes_payment ON cufs.app_outcomes(tenant_id,mode,intent_id) WHERE intent_id IS NOT NULL;
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['app_events','app_outcomes'] LOOP
  EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
  EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
  EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
  EXECUTE format('CREATE TRIGGER no_delete BEFORE DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;
-- An event belongs to the app's own shop, to a payment of the app's own application and to a person the app knows. Only its state changes, once.
CREATE FUNCTION cufs.guard_app_event() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE a cufs.connected_apps%ROWTYPE;
BEGIN
 IF TG_OP='UPDATE' THEN
  IF to_jsonb(NEW)-'state'-'handled_at' IS DISTINCT FROM to_jsonb(OLD)-'state'-'handled_at' OR OLD.state<>'received' THEN RAISE EXCEPTION 'immutable app event'; END IF;
  RETURN NEW;
 END IF;
 SELECT * INTO a FROM cufs.connected_apps x WHERE x.id=NEW.app_id;
 IF NEW.state<>'received' OR a.tenant_id<>NEW.tenant_id OR a.code<>NEW.producer OR NOT a.active OR NOT 'events'=ANY(a.scopes)
 THEN RAISE EXCEPTION 'not an event of this app'; END IF;
 IF NEW.app_person_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.app_people p WHERE p.id=NEW.app_person_id AND p.app_id=NEW.app_id)
 THEN RAISE EXCEPTION 'unknown person' USING ERRCODE='CF001'; END IF;
 IF NEW.intent_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.intents i WHERE (i.tenant_id,i.mode,i.id)=(NEW.tenant_id,NEW.mode,NEW.intent_id)
  AND i.kind='payment' AND i.application_id=a.application_id) THEN RAISE EXCEPTION 'unknown payment' USING ERRCODE='CF002'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.app_events FOR EACH ROW EXECUTE FUNCTION cufs.guard_app_event();

-- For the worker. Events may come late, twice or in the wrong order: the highest version wins, and nothing here moves money.
CREATE FUNCTION cufs.apply_app_event(p_tenant uuid,p_event uuid) RETURNS text
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v cufs.app_events%ROWTYPE; t cufs.app_event_types%ROWTYPE; o cufs.app_outcomes%ROWTYPE; result text := 'applied';
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO v FROM cufs.app_events x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN NULL; END IF;
 SELECT * INTO t FROM cufs.app_event_types x WHERE (x.type,x.schema_version)=(v.event_type,v.schema_version);
 PERFORM pg_advisory_xact_lock(hashtextextended('app_outcome:'||v.app_id||':'||t.subject||':'||v.reference,0));
 SELECT x.state INTO v.state FROM cufs.app_events x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF v.state<>'received' THEN RETURN v.state; END IF;
 SELECT * INTO o FROM cufs.app_outcomes x WHERE (x.tenant_id,x.mode,x.app_id,x.subject,x.reference)=(p_tenant,'sandbox',v.app_id,t.subject,v.reference);
 IF FOUND THEN
  IF v.intent_id<>o.intent_id OR (v.entity_version=o.entity_version AND t.outcome<>o.outcome) THEN result := 'conflict';
  ELSIF v.entity_version<=o.entity_version THEN result := 'outdated'; END IF;
 END IF;
 IF result='applied' THEN
  INSERT INTO cufs.app_outcomes(tenant_id,mode,app_id,subject,reference,outcome,entity_version,intent_id,event,occurred_at)
  VALUES(p_tenant,'sandbox',v.app_id,t.subject,v.reference,t.outcome,v.entity_version,v.intent_id,v.id,v.occurred_at)
  ON CONFLICT(tenant_id,mode,app_id,subject,reference) DO UPDATE SET outcome=EXCLUDED.outcome,entity_version=EXCLUDED.entity_version,
   intent_id=coalesce(EXCLUDED.intent_id,app_outcomes.intent_id),event=EXCLUDED.event,occurred_at=EXCLUDED.occurred_at,updated_at=now();
 END IF;
 UPDATE cufs.app_events x SET state=result,handled_at=now() WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 RETURN result;
END $$;

CREATE FUNCTION cufs.app_note(p_app uuid,p_actor text,p_action text,p_about uuid) RETURNS void
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE v_tenant uuid := (SELECT a.tenant_id FROM cufs.connected_apps a WHERE a.id=p_app);
BEGIN
 PERFORM set_config('cufs.tenant_id',v_tenant::text,true),set_config('cufs.mode','sandbox',true);
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) VALUES(v_tenant,'sandbox',p_actor,p_action,p_about);
END $$;
-- The app that a code and secret belong to. Nothing comes back for a wrong secret, a stopped app or a closed shop.
CREATE FUNCTION cufs.app_login(p_code text,p_secret_hash text) RETURNS cufs.connected_apps
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.* FROM cufs.connected_apps a JOIN cufs.tenants t ON t.id=a.tenant_id AND t.active JOIN cufs.app_secrets s ON s.app_id=a.id
 WHERE a.code=p_code AND a.active AND s.secret_hash=p_secret_hash AND (s.expires_at IS NULL OR s.expires_at>now())
$$;
-- The app's own pass. No scopes asked for means all it may have. problem says why there is none.
CREATE FUNCTION cufs.app_pass(p_code text,p_secret_hash text,p_token_hash text,p_scopes text[]) RETURNS TABLE(problem text,scopes text[],tenant_id uuid)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE a cufs.connected_apps%ROWTYPE; allowed text[];
BEGIN
 SELECT * INTO a FROM cufs.app_login(p_code,p_secret_hash);
 IF a.id IS NULL THEN RETURN QUERY SELECT 'invalid_client',NULL::text[],NULL::uuid; RETURN; END IF;
 allowed := array_remove(a.scopes,'sign_in');
 IF cardinality(p_scopes)>0 AND NOT p_scopes <@ allowed OR cardinality(allowed)=0 THEN RETURN QUERY SELECT 'invalid_scope',NULL::text[],NULL::uuid; RETURN; END IF;
 IF cardinality(p_scopes)>0 THEN allowed := p_scopes; END IF;
 INSERT INTO cufs.app_tokens(token_hash,app_id,scopes) VALUES(p_token_hash,a.id,allowed);
 RETURN QUERY SELECT ''::text,allowed,a.tenant_id;
END $$;
-- Who a pass speaks for in this shop. What an app may do now counts, not what it could when the pass was given.
CREATE FUNCTION cufs.app_principal(p_token_hash text,p_tenant uuid) RETURNS TABLE(app_id uuid,application_id uuid,scopes text[])
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id,a.application_id,ARRAY(SELECT unnest(k.scopes) INTERSECT SELECT unnest(a.scopes)) FROM cufs.app_tokens k JOIN cufs.connected_apps a ON a.id=k.app_id AND a.active
 JOIN cufs.tenants t ON t.id=a.tenant_id AND t.active
 WHERE k.token_hash=p_token_hash AND k.app_person_id IS NULL AND k.revoked_at IS NULL AND k.expires_at>now() AND a.tenant_id=p_tenant
$$;
CREATE FUNCTION cufs.app_event_key(p_app uuid) RETURNS TABLE(code text,event_key bytea)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$ SELECT a.code,a.event_key FROM cufs.connected_apps a WHERE a.id=p_app AND a.active $$;
CREATE FUNCTION cufs.revoke_app_pass(p_code text,p_secret_hash text,p_token_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE a cufs.connected_apps%ROWTYPE;
BEGIN
 SELECT * INTO a FROM cufs.app_login(p_code,p_secret_hash);
 IF a.id IS NULL THEN RETURN false; END IF;
 UPDATE cufs.app_tokens k SET revoked_at=now() WHERE k.token_hash=p_token_hash AND k.app_id=a.id AND k.revoked_at IS NULL;
 RETURN true;
END $$;

-- An app asks a person to sign in. The address must be exactly one that CosmicForge registered for the app.
CREATE FUNCTION cufs.sign_in_app(p_session text,p_code text,p_redirect text) RETURNS TABLE(app_id uuid,name text,account_id uuid,shares text[])
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id,a.name,h.id,coalesce((SELECT l.shares FROM cufs.people p JOIN cufs.app_people l ON l.person_id=p.id WHERE p.account_id=h.id AND l.app_id=a.id),'{}')
 FROM cufs.connected_apps a JOIN cufs.tenants t ON t.id=a.tenant_id AND t.active, LATERAL (SELECT cufs.session_holder(p_session,false) AS id) h
 WHERE a.code=p_code AND a.active AND 'sign_in'=ANY(a.scopes) AND p_redirect=ANY(a.redirect_uris) AND h.id IS NOT NULL
$$;
CREATE FUNCTION cufs.allow_app(p_session text,p_code text,p_redirect text,p_challenge text,p_nonce text,p_shares text[],p_code_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE r record;
BEGIN
 SELECT * INTO r FROM cufs.sign_in_app(p_session,p_code,p_redirect);
 IF NOT FOUND OR NOT 'openid'=ANY(p_shares) THEN RETURN false; END IF;
 INSERT INTO cufs.app_codes(code_hash,app_id,account_id,redirect_uri,challenge,nonce,shares,signed_in_at)
 SELECT p_code_hash,r.app_id,r.account_id,p_redirect,p_challenge,nullif(p_nonce,''),p_shares,s.created_at FROM cufs.sessions s WHERE s.token_hash=p_session;
 RETURN true;
END $$;
-- The app's server swaps the code for a pass and learns who signed in. With subject_ref it also says which of its users that is,
-- so somebody it told us about before and the person who signed in now become one.
CREATE FUNCTION cufs.exchange_app_code(p_code text,p_secret_hash text,p_code_hash text,p_redirect text,p_challenge text,p_subject text,p_token_hash text)
 RETURNS TABLE(problem text,subject uuid,email text,nonce text,shares text[],signed_in_at timestamptz)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE a cufs.connected_apps%ROWTYPE; c cufs.app_codes%ROWTYPE; v_email text; v_person uuid; mine cufs.app_people%ROWTYPE; told cufs.app_people%ROWTYPE; bad text := 'invalid_grant';
BEGIN
 SELECT * INTO a FROM cufs.app_login(p_code,p_secret_hash);
 IF a.id IS NULL THEN RETURN QUERY SELECT 'invalid_client',NULL::uuid,NULL::text,NULL::text,NULL::text[],NULL::timestamptz; RETURN; END IF;
 SELECT * INTO c FROM cufs.app_codes x WHERE x.code_hash=p_code_hash AND x.app_id=a.id FOR UPDATE;
 -- A code that is used again was seen by somebody else: the passes it gave end too.
 IF c.used_at IS NOT NULL THEN UPDATE cufs.app_tokens k SET revoked_at=now() WHERE k.code_hash=p_code_hash AND k.revoked_at IS NULL; END IF;
 IF c.code_hash IS NOT NULL AND c.used_at IS NULL AND c.expires_at>now() AND c.redirect_uri=p_redirect AND c.challenge=p_challenge AND 'sign_in'=ANY(a.scopes) THEN
  SELECT x.email INTO v_email FROM cufs.accounts x WHERE x.id=c.account_id AND x.active;
 END IF;
 IF v_email IS NULL THEN RETURN QUERY SELECT bad,NULL::uuid,NULL::text,NULL::text,NULL::text[],NULL::timestamptz; RETURN; END IF;
 UPDATE cufs.app_codes x SET used_at=now() WHERE x.code_hash=p_code_hash;
 -- One link at a time for each app: two sign-ins at once make one person.
 PERFORM pg_advisory_xact_lock(hashtextextended('app_people:'||a.id,0));
 INSERT INTO cufs.people(account_id) VALUES(c.account_id) ON CONFLICT(account_id) DO NOTHING;
 SELECT p.id INTO v_person FROM cufs.people p WHERE p.account_id=c.account_id;
 SELECT * INTO mine FROM cufs.app_people l WHERE l.app_id=a.id AND l.person_id=v_person;
 IF p_subject IS NOT NULL THEN SELECT * INTO told FROM cufs.app_people l WHERE l.app_id=a.id AND l.subject_ref=p_subject; END IF;
 IF p_subject IS NOT NULL AND (mine.subject_ref<>p_subject OR (told.id IS NOT NULL AND mine.id IS NOT NULL AND told.id<>mine.id)
  OR (mine.id IS NULL AND told.id IS NOT NULL AND EXISTS(SELECT 1 FROM cufs.people p WHERE p.id=told.person_id AND p.account_id IS NOT NULL))) THEN
  RETURN QUERY SELECT 'subject_taken'::text,NULL::uuid,NULL::text,NULL::text,NULL::text[],NULL::timestamptz; RETURN;
 END IF;
 IF mine.id IS NULL AND told.id IS NOT NULL THEN
  UPDATE cufs.app_people l SET person_id=v_person WHERE l.id=told.id;
  UPDATE cufs.people p SET same_as=v_person WHERE p.id=told.person_id;
  mine := told;
 ELSIF mine.id IS NULL THEN
  INSERT INTO cufs.app_people(app_id,person_id) VALUES(a.id,v_person) RETURNING * INTO mine;
 END IF;
 IF mine.connected_at IS NULL THEN PERFORM cufs.app_note(a.id,cufs.actor_of('cosmicforge-pay',c.account_id::text),'person.connected',mine.id); END IF;
 UPDATE cufs.app_people l SET subject_ref=coalesce(l.subject_ref,p_subject),shares=c.shares,connected_at=coalesce(l.connected_at,now()),updated_at=now() WHERE l.id=mine.id;
 INSERT INTO cufs.app_tokens(token_hash,app_id,app_person_id,code_hash,scopes) VALUES(p_token_hash,a.id,mine.id,p_code_hash,c.shares);
 RETURN QUERY SELECT ''::text,mine.id,CASE WHEN 'email'=ANY(c.shares) THEN v_email END,c.nonce,c.shares,c.signed_in_at;
END $$;
CREATE FUNCTION cufs.pass_holder(p_token_hash text) RETURNS TABLE(subject uuid,email text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT l.id,CASE WHEN 'email'=ANY(k.scopes) AND 'email'=ANY(l.shares) THEN c.email END FROM cufs.app_tokens k JOIN cufs.connected_apps a ON a.id=k.app_id AND a.active
 JOIN cufs.app_people l ON l.id=k.app_person_id AND l.connected_at IS NOT NULL JOIN cufs.people p ON p.id=l.person_id JOIN cufs.accounts c ON c.id=p.account_id AND c.active
 WHERE k.token_hash=p_token_hash AND k.revoked_at IS NULL AND k.expires_at>now()
$$;
-- For the person: the apps they signed in to, and a way out. The app keeps its ID of the person for its records, and nothing else.
CREATE FUNCTION cufs.my_apps(p_session text) RETURNS TABLE(code text,name text,shares text[],connected_at timestamptz)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.code,a.name,l.shares,l.connected_at FROM cufs.people p JOIN cufs.app_people l ON l.person_id=p.id AND l.connected_at IS NOT NULL
 JOIN cufs.connected_apps a ON a.id=l.app_id WHERE p.account_id=cufs.session_holder(p_session,false) ORDER BY a.name,a.code
$$;
CREATE FUNCTION cufs.disconnect_app(p_session text,p_code text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE l cufs.app_people%ROWTYPE; v_account uuid := cufs.session_holder(p_session,false);
BEGIN
 UPDATE cufs.app_people x SET shares='{}',connected_at=NULL,updated_at=now() FROM cufs.people p,cufs.connected_apps a
 WHERE p.id=x.person_id AND p.account_id=v_account AND a.id=x.app_id AND a.code=p_code AND x.connected_at IS NOT NULL RETURNING x.* INTO l;
 IF NOT FOUND THEN RETURN false; END IF;
 UPDATE cufs.app_tokens k SET revoked_at=now() WHERE k.app_person_id=l.id AND k.revoked_at IS NULL;
 UPDATE cufs.app_codes c SET used_at=now() WHERE c.app_id=l.app_id AND c.account_id=v_account AND c.used_at IS NULL;
 PERFORM cufs.app_note(l.app_id,cufs.actor_of('cosmicforge-pay',v_account::text),'person.disconnected',l.id);
 RETURN true;
END $$;
-- For an app: a person of its own, by its own number for them. Told again, it changes what they are in the app.
CREATE FUNCTION cufs.app_person(p_app uuid,p_id uuid,p_subject text) RETURNS TABLE(id uuid,subject_ref text,roles text[],connected boolean,created_at timestamptz)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT l.id,l.subject_ref,l.roles,l.connected_at IS NOT NULL,l.created_at FROM cufs.app_people l WHERE l.app_id=p_app AND (l.id=p_id OR l.subject_ref=p_subject)
$$;
CREATE FUNCTION cufs.put_app_person(p_app uuid,p_subject text,p_roles text[]) RETURNS TABLE(id uuid,created boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
#variable_conflict use_column
DECLARE l cufs.app_people%ROWTYPE; v_person uuid;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('app_people:'||p_app,0));
 SELECT * INTO l FROM cufs.app_people x WHERE x.app_id=p_app AND x.subject_ref=p_subject;
 IF NOT FOUND THEN
  INSERT INTO cufs.people DEFAULT VALUES RETURNING id INTO v_person;
  INSERT INTO cufs.app_people(app_id,person_id,subject_ref,roles) VALUES(p_app,v_person,p_subject,p_roles) RETURNING * INTO l;
  PERFORM cufs.app_note(p_app,cufs.actor_of('connected-app',p_app::text),'person.added',l.id);
  RETURN QUERY SELECT l.id,true; RETURN;
 END IF;
 IF l.roles IS DISTINCT FROM p_roles THEN
  UPDATE cufs.app_people x SET roles=p_roles,updated_at=now() WHERE x.id=l.id;
  PERFORM cufs.app_note(p_app,cufs.actor_of('connected-app',p_app::text),'person.changed',l.id);
 END IF;
 RETURN QUERY SELECT l.id,false;
END $$;

-- Somebody who only wants an identity, such as a customer of an app, signs up without a shop.
ALTER TABLE cufs.sign_ups ALTER COLUMN business_name DROP NOT NULL;
CREATE OR REPLACE FUNCTION cufs.confirm_sign_up(p_code_hash text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE s record; account uuid; shop uuid; v_name text;
BEGIN
 -- One at a time for each email: somebody can sign up twice and open both links.
 PERFORM pg_advisory_xact_lock(hashtextextended(u.email,7)) FROM cufs.sign_ups u WHERE u.code_hashes @> ARRAY[p_code_hash];
 SELECT * INTO s FROM cufs.open_sign_up(p_code_hash);
 IF NOT FOUND THEN RETURN NULL; END IF;
 UPDATE cufs.sign_ups u SET used_at=now() WHERE u.id=s.id AND u.used_at IS NULL RETURNING u.business_name INTO v_name;
 IF NOT FOUND THEN RETURN NULL; END IF;
 INSERT INTO cufs.accounts(email,password_hash) VALUES(s.email,s.password_hash) ON CONFLICT(email) DO NOTHING RETURNING id INTO account;
 IF account IS NULL THEN RETURN NULL; END IF;
 INSERT INTO cufs.account_events(account_id,action) VALUES(account,'account_created');
 IF v_name IS NOT NULL THEN
  INSERT INTO cufs.tenants(name) VALUES(v_name) RETURNING id INTO shop;
  INSERT INTO cufs.memberships(tenant_id,issuer,subject,role) VALUES(shop,'cosmicforge-pay',account::text,'owner');
  PERFORM set_config('cufs.tenant_id',shop::text,true),set_config('cufs.mode','sandbox',true);
  INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id)
  VALUES(shop,'sandbox',cufs.actor_of('cosmicforge-pay',account::text),'merchant.created by sign-up',shop);
 END IF;
 -- The waiting copies of the password are not needed any more.
 UPDATE cufs.sign_ups u SET password_hash=NULL WHERE u.email=s.email;
 RETURN account;
END $$;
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
$$;
REVOKE ALL ON FUNCTION cufs.apply_app_event(uuid,uuid),cufs.app_note(uuid,text,text,uuid),cufs.app_login(text,text),cufs.app_pass(text,text,text,text[]),
 cufs.app_principal(text,uuid),cufs.app_event_key(uuid),cufs.revoke_app_pass(text,text,text),cufs.sign_in_app(text,text,text),
 cufs.allow_app(text,text,text,text,text,text[],text),cufs.exchange_app_code(text,text,text,text,text,text,text),cufs.pass_holder(text),
 cufs.my_apps(text),cufs.disconnect_app(text,text),cufs.app_person(uuid,uuid,text),cufs.put_app_person(uuid,text,text[]) FROM PUBLIC;
