-- API keys let a shop's own systems use the API. A secret key is for the shop's server; a publishable key
-- may be seen by anyone and is for the checkout. Of a secret key only its SHA-256 digest is kept, so nobody
-- can read it back. A key belongs to one application and only stops by being revoked.
CREATE TABLE cufs.api_keys (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 application_id uuid NOT NULL, kind text NOT NULL CHECK(kind IN ('secret','publishable')),
 label text NOT NULL CHECK(length(label) BETWEEN 1 AND 60 AND label !~ '[[:cntrl:]]'),
 token_hash text NOT NULL UNIQUE CHECK(token_hash ~ '^[0-9a-f]{64}$'),
 -- A publishable key is public, so it is kept whole and can be shown again. A secret key never is.
 public_value text CHECK(public_value ~ '^pk_test_[A-Z2-7]{26}$'),
 last4 text NOT NULL CHECK(last4 ~ '^[A-Z2-7]{4}$'),
 allowed_ips cidr[] NOT NULL DEFAULT '{}' CHECK(cardinality(allowed_ips)<=10),
 created_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 last_used_at timestamptz, revoked_by text, revoked_at timestamptz,
 replaces uuid,
 PRIMARY KEY(tenant_id,mode,id), FOREIGN KEY(tenant_id,mode,application_id) REFERENCES cufs.applications(tenant_id,mode,id),
 -- Rotating revokes the old key and makes this one in the same transaction.
 FOREIGN KEY(tenant_id,mode,replaces) REFERENCES cufs.api_keys(tenant_id,mode,id),
 CONSTRAINT api_keys_public CHECK((kind='publishable')=(public_value IS NOT NULL)),
 CONSTRAINT api_keys_revoked CHECK(num_nonnulls(revoked_by,revoked_at) IN (0,2))
);
-- One publishable key per application at a time.
CREATE UNIQUE INDEX api_keys_one_publishable ON cufs.api_keys(tenant_id,mode,application_id) WHERE kind='publishable' AND revoked_at IS NULL;
CREATE INDEX api_keys_list ON cufs.api_keys(tenant_id,mode,application_id,created_at DESC);

ALTER TABLE cufs.api_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.api_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.api_keys USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))
 WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.api_keys FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- A key never changes, except when it is used or revoked, and revoking is final.
CREATE FUNCTION cufs.guard_api_key() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE active integer;
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.revoked_at IS NOT NULL OR NEW.last_used_at IS NOT NULL THEN RAISE EXCEPTION 'a new key is unused and active'; END IF;
  -- Counted under a lock per application, so two requests at once cannot pass the limit.
  PERFORM pg_advisory_xact_lock(hashtextextended('api_keys:'||NEW.tenant_id||':'||NEW.application_id,0));
  SELECT count(*) INTO active FROM cufs.api_keys k WHERE (k.tenant_id,k.mode,k.application_id)=(NEW.tenant_id,NEW.mode,NEW.application_id)
   AND k.kind='secret' AND k.revoked_at IS NULL;
  IF NEW.kind='secret' AND active>=5 THEN RAISE EXCEPTION 'too many active secret keys' USING ERRCODE='23514'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.application_id,NEW.kind,NEW.label,NEW.token_hash,NEW.public_value,NEW.last4,NEW.allowed_ips,NEW.created_by,NEW.created_at,NEW.replaces)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.application_id,OLD.kind,OLD.label,OLD.token_hash,OLD.public_value,OLD.last4,OLD.allowed_ips,OLD.created_by,OLD.created_at,OLD.replaces)
 THEN RAISE EXCEPTION 'immutable api key'; END IF;
 IF OLD.revoked_at IS NOT NULL AND (NEW.revoked_at,NEW.revoked_by) IS DISTINCT FROM (OLD.revoked_at,OLD.revoked_by) THEN RAISE EXCEPTION 'api key already revoked'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.api_keys FOR EACH ROW EXECUTE FUNCTION cufs.guard_api_key();

-- Signing in with a secret key: before the shop is known, so it looks across shops and gives only what the
-- request needs. Use is written down at most once a minute, so busy keys do not write on every request.
CREATE FUNCTION cufs.api_key_principal(p_hash text,p_tenant uuid) RETURNS TABLE(id uuid,allowed_ips cidr[])
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE k cufs.api_keys%ROWTYPE;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT x.* INTO k FROM cufs.api_keys x JOIN cufs.tenants t ON t.id=x.tenant_id AND t.active
  WHERE x.token_hash=p_hash AND x.tenant_id=p_tenant AND x.mode='sandbox' AND x.kind='secret' AND x.revoked_at IS NULL;
 IF NOT FOUND THEN RETURN; END IF;
 IF k.last_used_at IS NULL OR k.last_used_at<now()-interval '1 minute' THEN
  UPDATE cufs.api_keys x SET last_used_at=now() WHERE (x.tenant_id,x.mode,x.id)=(k.tenant_id,k.mode,k.id) AND x.revoked_at IS NULL;
 END IF;
 RETURN QUERY SELECT k.id,k.allowed_ips;
END $$;
REVOKE ALL ON FUNCTION cufs.api_key_principal(text,uuid) FROM PUBLIC;
