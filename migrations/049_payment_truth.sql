-- What the providers said about one request of a shop, for the status that keeps every part apart. The tables of the providers belong to no shop,
-- so the API reads only this. A request that moved to another provider counts for the last one that has it, and a card
-- that was refused no longer counts once money came in by bank transfer.
CREATE INDEX provider_messages_aside ON cufs.provider_messages(shop_id,about) WHERE state='set_aside';
CREATE INDEX provider_credits_session ON cufs.provider_credits(session_id);
CREATE FUNCTION cufs.provider_evidence(p_tenant uuid,p_intent uuid) RETURNS TABLE(provider text,state text,reference text,failure text,asked_at timestamptz,answered_at timestamptz,received_minor bigint,conflicts text[])
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH asked AS (SELECT q.* FROM cufs.provider_requests q WHERE q.shop_id=p_tenant AND (q.key=p_intent::text OR (q.payment_id=p_intent AND q.capability='card'))),
 best AS (SELECT * FROM asked a ORDER BY (a.state='succeeded') DESC,(a.state<>'moved') DESC,a.started_at DESC LIMIT 1),
 -- Money that a customer sent to the account of a checkout: the provider confirmed each of these.
 came AS (SELECT min(c.provider) AS provider,string_agg(c.reference,', ' ORDER BY c.booked_at,c.reference) AS reference,sum(c.amount_minor)::bigint AS amount,min(c.booked_at) AS first_at,max(c.booked_at) AS last_at
  FROM cufs.provider_credits c JOIN cufs.checkout_sessions s ON s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=c.session_id WHERE c.shop_id=p_tenant AND s.payment_id=p_intent)
 SELECT coalesce(b.provider,c.provider),b.state,coalesce(b.reference,left(c.reference,500)),b.failure,coalesce(b.started_at,c.first_at),coalesce(b.ended_at,c.last_at),c.amount,
  ARRAY(SELECT DISTINCT m.why FROM cufs.provider_messages m WHERE m.shop_id=p_tenant AND m.state='set_aside' AND m.about IN (SELECT a.key FROM asked a) ORDER BY 1)
 FROM came c LEFT JOIN best b ON b.state='succeeded' OR c.amount IS NULL
$$;
REVOKE ALL ON FUNCTION cufs.provider_evidence(uuid,uuid) FROM PUBLIC;
