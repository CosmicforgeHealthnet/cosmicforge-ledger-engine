-- People see where they are signed in, and can end every other session at once.
-- The previous release opens sessions without a name, so it stays nullable.
ALTER TABLE cufs.sessions ADD COLUMN browser text CHECK(length(browser) BETWEEN 1 AND 100);
CREATE FUNCTION cufs.name_session(p_session text,p_browser text) RETURNS void
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 UPDATE cufs.sessions SET browser=nullif(left(p_browser,100),'') WHERE token_hash=p_session AND browser IS NULL
$$;
-- Open means the same as in session_account: not signed out, not quiet for 30 minutes and not older than 12 hours.
CREATE FUNCTION cufs.my_sessions(p_session text) RETURNS TABLE(browser text,seen_at timestamptz,status text)
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 SELECT coalesce(s.browser,'Unknown browser'),s.seen_at,CASE WHEN s.token_hash=p_session THEN 'current'
  WHEN s.revoked_at IS NULL AND s.expires_at>now() AND s.seen_at>now()-interval '30 minutes' THEN 'active' ELSE 'ended' END
 FROM cufs.sessions s WHERE s.account_id=(SELECT x.account_id FROM cufs.sessions x WHERE x.token_hash=p_session)
 ORDER BY s.token_hash=p_session DESC,s.revoked_at IS NOT NULL,s.seen_at DESC LIMIT 8
$$;
CREATE FUNCTION cufs.close_other_sessions(p_session text) RETURNS integer
 LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH closed AS (UPDATE cufs.sessions s SET revoked_at=now() WHERE s.account_id=(SELECT x.account_id FROM cufs.sessions x WHERE x.token_hash=p_session)
  AND s.token_hash<>p_session AND s.revoked_at IS NULL AND s.expires_at>now() RETURNING s.account_id),
 noted AS (INSERT INTO cufs.account_events(account_id,action) SELECT account_id,'signed_out' FROM closed RETURNING 1)
 SELECT count(*)::integer FROM noted
$$;
REVOKE ALL ON FUNCTION cufs.name_session(text,text),cufs.my_sessions(text),cufs.close_other_sessions(text) FROM PUBLIC;
