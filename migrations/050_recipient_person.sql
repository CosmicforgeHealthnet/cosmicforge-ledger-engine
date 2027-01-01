-- Whose payout account it is. reference names the account and is free for one active recipient only; subject_ref is the app's own number
-- for the person, as in app_people, and all payout accounts of that person can have it.
-- Still sandbox only. Expand step: without it everything runs as before, and the previous release keeps working.
ALTER TABLE cufs.recipients ADD COLUMN subject_ref text CHECK(subject_ref ~ '^[A-Za-z0-9._:-]{1,100}$');
CREATE INDEX recipients_subject ON cufs.recipients(tenant_id,mode,subject_ref) WHERE subject_ref IS NOT NULL;

-- As in 022. A recipient from before, or added without it, can be told once whose it is; after that it never changes.
CREATE OR REPLACE FUNCTION cufs.guard_recipient() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE ends text[] := ARRAY['state','disabled_by','disabled_at'];
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'active' THEN RAISE EXCEPTION 'a new recipient is active'; END IF;
  RETURN NEW;
 END IF;
 IF OLD.subject_ref IS NULL AND NEW.subject_ref IS NOT NULL AND OLD.state='active' AND to_jsonb(NEW)-'subject_ref'=to_jsonb(OLD)-'subject_ref' THEN RETURN NEW; END IF;
 IF to_jsonb(NEW)-ends IS DISTINCT FROM to_jsonb(OLD)-ends THEN RAISE EXCEPTION 'immutable recipient'; END IF;
 IF OLD.state<>'active' OR NEW.state<>'disabled' OR NEW.disabled_at<>now() THEN RAISE EXCEPTION 'a recipient can only be disabled, once'; END IF;
 RETURN NEW;
END $$;

-- As in 047, and a recipient with a subject_ref is recognised by it instead of by its reference.
CREATE OR REPLACE FUNCTION cufs.signals_about(p_tenant uuid,p_intent uuid) RETURNS TABLE(signal uuid,part text) LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
 WITH i AS (SELECT * FROM cufs.intents q WHERE q.tenant_id=p_tenant AND q.mode='sandbox' AND q.id=p_intent),
 named AS (
  SELECT coalesce(r.subject_ref,r.reference) AS reference,'recipient' AS part FROM i JOIN cufs.recipients r ON (r.tenant_id,r.mode,r.id)=(i.tenant_id,i.mode,i.recipient_id)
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
