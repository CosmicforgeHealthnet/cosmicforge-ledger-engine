-- People create their own account and shop. Nothing exists until they open the emailed link and repeat their
-- password, so nobody can open an account with somebody else's email address.
CREATE TABLE cufs.sign_ups (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL CHECK(email=lower(btrim(email)) AND length(email) BETWEEN 3 AND 254),
 business_name text NOT NULL CHECK(length(business_name) BETWEEN 1 AND 120),
 -- Empty when the email already had an account: then nothing can be confirmed.
 password_hash text CHECK(password_hash LIKE '$argon2id$%'),
 -- More than one when an email had to be sent again.
 code_hashes text[] NOT NULL DEFAULT '{}',
 created_at timestamptz NOT NULL DEFAULT now(), used_at timestamptz
);
CREATE INDEX sign_ups_codes ON cufs.sign_ups USING gin(code_hashes);
ALTER TABLE cufs.account_events DROP CONSTRAINT account_events_action_check,
 ADD CONSTRAINT account_events_action_check CHECK(action IN ('account_created','account_invited','account_disabled','password_requested','password_set','signed_in','new_device','sign_in_failed','signed_out'));

-- For the API. It is told the same for every email.
CREATE FUNCTION cufs.sign_up(p_email text,p_business text,p_password_hash text) RETURNS uuid
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 INSERT INTO cufs.sign_ups(email,business_name,password_hash)
 VALUES(p_email,p_business,CASE WHEN EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.email=p_email) THEN NULL ELSE p_password_hash END) RETURNING id
$$;
CREATE FUNCTION cufs.open_sign_up(p_code_hash text) RETURNS TABLE(id uuid,email text,password_hash text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT s.id,s.email,s.password_hash FROM cufs.sign_ups s WHERE s.code_hashes @> ARRAY[p_code_hash] AND s.used_at IS NULL
 AND s.password_hash IS NOT NULL AND s.created_at>now()-interval '24 hours' AND NOT EXISTS(SELECT 1 FROM cufs.accounts a WHERE a.email=s.email)
$$;
-- Creates the account and its shop, with the person as owner. Empty when the link no longer works.
CREATE FUNCTION cufs.confirm_sign_up(p_code_hash text) RETURNS uuid
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE s record; account uuid; shop uuid;
BEGIN
 -- One at a time for each email: somebody can sign up twice and open both links.
 PERFORM pg_advisory_xact_lock(hashtextextended(u.email,7)) FROM cufs.sign_ups u WHERE u.code_hashes @> ARRAY[p_code_hash];
 SELECT * INTO s FROM cufs.open_sign_up(p_code_hash);
 IF NOT FOUND THEN RETURN NULL; END IF;
 UPDATE cufs.sign_ups u SET used_at=now() WHERE u.id=s.id AND u.used_at IS NULL;
 IF NOT FOUND THEN RETURN NULL; END IF;
 INSERT INTO cufs.accounts(email,password_hash) VALUES(s.email,s.password_hash) ON CONFLICT(email) DO NOTHING RETURNING id INTO account;
 IF account IS NULL THEN RETURN NULL; END IF;
 INSERT INTO cufs.tenants(name) SELECT u.business_name FROM cufs.sign_ups u WHERE u.id=s.id RETURNING id INTO shop;
 INSERT INTO cufs.memberships(tenant_id,issuer,subject,role) VALUES(shop,'cosmicforge-pay',account::text,'owner');
 INSERT INTO cufs.account_events(account_id,action) VALUES(account,'account_created');
 PERFORM set_config('cufs.tenant_id',shop::text,true),set_config('cufs.mode','sandbox',true);
 INSERT INTO cufs.audit_events(tenant_id,mode,actor,action,aggregate_id)
 VALUES(shop,'sandbox',cufs.actor_of('cosmicforge-pay',account::text),'merchant.created by sign-up',shop);
 -- The waiting copies of the password are not needed any more.
 UPDATE cufs.sign_ups u SET password_hash=NULL WHERE u.email=s.email;
 RETURN account;
END $$;

-- For the worker. Empty when there is nobody to write to, such as a disabled account.
CREATE FUNCTION cufs.sign_up_notice(p_id uuid) RETURNS TABLE(email text,known boolean)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT s.email,a.id IS NOT NULL FROM cufs.sign_ups s LEFT JOIN cufs.accounts a ON a.email=s.email
 WHERE s.id=p_id AND s.used_at IS NULL AND s.created_at>now()-interval '24 hours' AND (a.active OR (a.id IS NULL AND s.password_hash IS NOT NULL))
$$;
CREATE FUNCTION cufs.email_sign_up_code(p_id uuid,p_code_hash text) RETURNS boolean
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
BEGIN
 UPDATE cufs.sign_ups SET code_hashes=array_append(code_hashes,p_code_hash)
 WHERE id=p_id AND used_at IS NULL AND password_hash IS NOT NULL AND length(p_code_hash)=64 AND created_at>now()-interval '24 hours';
 RETURN FOUND;
END $$;
CREATE OR REPLACE FUNCTION cufs.clean_up() RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 DELETE FROM cufs.notifications WHERE created_at<now()-interval '180 days';
 DELETE FROM cufs.sessions WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.password_codes WHERE expires_at<now()-interval '30 days';
 DELETE FROM cufs.devices WHERE last_seen<now()-interval '1 year';
 DELETE FROM cufs.sign_ups WHERE created_at<now()-interval '2 days';
$$;
REVOKE ALL ON FUNCTION cufs.sign_up(text,text,text),cufs.open_sign_up(text),cufs.confirm_sign_up(text),
 cufs.sign_up_notice(uuid),cufs.email_sign_up_code(uuid,text) FROM PUBLIC;
