-- Lets the API list the merchants one signed-in person belongs to, without access to the directory itself.
CREATE FUNCTION cufs.merchants_of(p_issuer text,p_subject text) RETURNS TABLE(tenant_id uuid,name text,role text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT t.id,t.name,m.role FROM cufs.memberships m JOIN cufs.tenants t ON t.id=m.tenant_id
 WHERE m.issuer=p_issuer AND m.subject=p_subject AND m.active AND t.active ORDER BY t.name,t.id LIMIT 100
$$;
-- A local token belongs to one merchant, and local subjects repeat across merchants, so it lists only its own.
CREATE FUNCTION cufs.local_merchant(p_hash text) RETURNS TABLE(tenant_id uuid,name text,subject text,role text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT t.id,t.name,m.subject,m.role FROM cufs.local_tokens k JOIN cufs.memberships m USING(tenant_id,issuer,subject)
 JOIN cufs.tenants t ON t.id=m.tenant_id WHERE k.token_hash=p_hash
 AND k.expires_at>now() AND k.revoked_at IS NULL AND m.active AND t.active
$$;
REVOKE ALL ON FUNCTION cufs.merchants_of(text,text),cufs.local_merchant(text) FROM PUBLIC;
