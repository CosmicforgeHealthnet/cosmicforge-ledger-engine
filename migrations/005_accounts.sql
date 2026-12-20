-- Our own sign-in: accounts, password codes and sessions. Members that use it have the issuer 'cosmicforge-pay'
-- and their account ID as subject. The API reaches these tables only through the functions below.
CREATE TABLE cufs.accounts (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 email text NOT NULL UNIQUE CHECK(email=lower(btrim(email)) AND length(email) BETWEEN 3 AND 254),
 password_hash text CHECK(password_hash LIKE '$argon2id$%'),
 active boolean NOT NULL DEFAULT true, created_at timestamptz NOT NULL DEFAULT now()
);
-- Single-use codes for choosing a password. Only their hashes are stored.
CREATE TABLE cufs.password_codes (
 code_hash text PRIMARY KEY CHECK(length(code_hash)=64), account_id uuid NOT NULL REFERENCES cufs.accounts(id),
 expires_at timestamptz NOT NULL, used_at timestamptz
);
CREATE INDEX password_codes_account ON cufs.password_codes(account_id);
CREATE TABLE cufs.sessions (
 token_hash text PRIMARY KEY CHECK(length(token_hash)=64), account_id uuid NOT NULL REFERENCES cufs.accounts(id),
 created_at timestamptz NOT NULL DEFAULT now(), seen_at timestamptz NOT NULL DEFAULT now(),
 expires_at timestamptz NOT NULL, revoked_at timestamptz
);
CREATE INDEX sessions_account ON cufs.sessions(account_id);
-- A failed sign-in for an unknown email is recorded without an account, so it takes as long as a known one.
CREATE TABLE cufs.account_events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid REFERENCES cufs.accounts(id),
 action text NOT NULL CHECK(action IN ('account_invited','account_disabled','password_set','signed_in','sign_in_failed','signed_out')),
 happened_at timestamptz NOT NULL DEFAULT now(), CHECK(account_id IS NOT NULL OR action='sign_in_failed')
);
CREATE INDEX account_events_list ON cufs.account_events(account_id,happened_at DESC);
CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.account_events FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

CREATE FUNCTION cufs.account_password(p_email text) RETURNS TABLE(id uuid,password_hash text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT a.id,a.password_hash FROM cufs.accounts a WHERE a.email=p_email AND a.active AND a.password_hash IS NOT NULL
$$;
CREATE FUNCTION cufs.sign_in_failed(p_email text) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.account_events(account_id,action) VALUES((SELECT a.id FROM cufs.accounts a WHERE a.email=p_email),'sign_in_failed')
$$;
-- Takes the hash that was checked, so a password changed in the meantime cannot open a session.
CREATE FUNCTION cufs.open_session(p_account uuid,p_password_hash text,p_token_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 PERFORM 1 FROM cufs.accounts a WHERE a.id=p_account AND a.active AND a.password_hash=p_password_hash FOR SHARE;
 IF NOT FOUND THEN RETURN false; END IF;
 INSERT INTO cufs.sessions(token_hash,account_id,expires_at) VALUES(p_token_hash,p_account,now()+interval '12 hours');
 INSERT INTO cufs.account_events(account_id,action) VALUES(p_account,'signed_in');
 RETURN true;
END $$;
-- A session ends after 30 minutes without a request, and after 12 hours in any case.
CREATE FUNCTION cufs.session_account(p_token_hash text) RETURNS TABLE(id uuid,email text)
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.sessions s SET seen_at=now() FROM cufs.accounts a
 WHERE s.token_hash=p_token_hash AND a.id=s.account_id AND a.active AND s.revoked_at IS NULL
 AND s.expires_at>now() AND s.seen_at>now()-interval '30 minutes' RETURNING a.id,a.email
$$;
CREATE FUNCTION cufs.close_session(p_token_hash text) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH closed AS (UPDATE cufs.sessions SET revoked_at=now() WHERE token_hash=p_token_hash AND revoked_at IS NULL RETURNING account_id)
 INSERT INTO cufs.account_events(account_id,action) SELECT account_id,'signed_out' FROM closed
$$;
CREATE FUNCTION cufs.password_code_email(p_code_hash text) RETURNS text
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce((SELECT a.email FROM cufs.password_codes c JOIN cufs.accounts a ON a.id=c.account_id
 WHERE c.code_hash=p_code_hash AND c.used_at IS NULL AND c.expires_at>now() AND a.active),'')
$$;
-- A new password uses up every code and signs the account out everywhere.
CREATE FUNCTION cufs.set_password(p_code_hash text,p_password_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE account uuid;
BEGIN
 SELECT a.id INTO account FROM cufs.accounts a WHERE a.active
 AND a.id=(SELECT c.account_id FROM cufs.password_codes c WHERE c.code_hash=p_code_hash) FOR UPDATE;
 IF NOT FOUND THEN RETURN false; END IF;
 UPDATE cufs.password_codes SET used_at=now() WHERE code_hash=p_code_hash AND used_at IS NULL AND expires_at>now();
 IF NOT FOUND THEN RETURN false; END IF;
 UPDATE cufs.password_codes SET used_at=now() WHERE account_id=account AND used_at IS NULL;
 UPDATE cufs.sessions SET revoked_at=now() WHERE account_id=account AND revoked_at IS NULL;
 UPDATE cufs.accounts SET password_hash=p_password_hash WHERE id=account;
 INSERT INTO cufs.account_events(account_id,action) VALUES(account,'password_set');
 RETURN true;
END $$;
REVOKE ALL ON FUNCTION cufs.account_password(text),cufs.sign_in_failed(text),cufs.open_session(uuid,text,text),
 cufs.session_account(text),cufs.close_session(text),cufs.password_code_email(text),cufs.set_password(text,text) FROM PUBLIC;
