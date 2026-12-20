-- An owner may decide on every refund and transfer, also on their own. For everybody else the rule stays:
-- nobody decides on what they asked for themselves. Each approval records that an owner made it.
ALTER TABLE cufs.approvals ADD COLUMN by_owner boolean NOT NULL DEFAULT false,
 DROP CONSTRAINT approvals_check,
 ADD CONSTRAINT approvals_separate CHECK(checker<>maker OR by_owner);

-- Same as 006, but owners also hear about requests that wait for approval, and nobody is told about a
-- decision that they made themselves.
CREATE OR REPLACE FUNCTION cufs.notify_event(p_tenant uuid,p_event uuid) RETURNS TABLE(notification uuid,send boolean)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; shop text; amount text; what text; v_topic text; v_title text; v_body text; v_intro text; v_tag text; v_tone text;
BEGIN
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
 SELECT t.name INTO shop FROM cufs.tenants t WHERE t.id=p_tenant AND t.active;
 IF i.id IS NULL OR shop IS NULL THEN RETURN; END IF;
 amount:='₦'||to_char(i.amount_minor/100.0,'FM999,999,999,990.00'); what:=' '||i.reference||' for '||amount||' at '||shop;
 IF o.event_type='intent.created' AND i.kind IN ('refund','transfer') THEN
  -- Already decided while this job waited: asking for approval would only confuse.
  IF i.state<>'approval_pending' THEN RETURN; END IF;
  v_topic:='approvals'; v_title:='A '||i.kind||' needs your approval'; v_body:=initcap(i.kind)||what||' is waiting for you to approve or reject it.';
  v_intro:='Someone at '||shop||' asked for this '||i.kind||'. Check it, then approve or reject it.'; v_tag:='Waiting for you'; v_tone:='waiting';
 ELSIF o.event_type IN ('intent.approved','intent.rejected') THEN
  v_topic:='decisions'; v_title:='Your '||i.kind||' was '||i.state; v_body:='Your '||i.kind||what||' was '||i.state||'.';
  v_intro:='Another person checked the '||i.kind||' you asked for and '||i.state||' it.'; v_tag:=initcap(i.state); v_tone:=CASE i.state WHEN 'approved' THEN 'good' ELSE 'bad' END;
 ELSIF o.event_type='intent.sandbox_confirmed' THEN
  v_topic:='payments'; v_title:='Payment confirmed'; v_body:='Payment'||what||' was confirmed. This is a test payment.';
  v_intro:='A payment at '||shop||' was confirmed. This is a test payment, so no real money moved.'; v_tag:='Confirmed'; v_tone:='good';
 ELSE RETURN;
 END IF;
 RETURN QUERY INSERT INTO cufs.notifications(account_id,tenant_id,event_id,topic,title,body,link,details,email_state)
 SELECT a.id,p_tenant,p_event,v_topic,v_title,v_body,'/'||i.kind||'s?record='||i.id||'&shop='||p_tenant,
  jsonb_build_object('intro',v_intro,'tag',v_tag,'tone',v_tone,'amount',amount,'button',CASE v_topic WHEN 'approvals' THEN 'Review ' ELSE 'View ' END||i.kind,'facts',jsonb_build_array(jsonb_build_array('Type',initcap(i.kind)),
   jsonb_build_array('Reference',i.reference),jsonb_build_array('Shop',shop),
   jsonb_build_array('Created',to_char(i.created_at AT TIME ZONE 'Africa/Lagos','FMDD Mon YYYY, HH24:MI')||' (Lagos)'))),
  CASE WHEN cufs.wants_email(a.id,v_topic) THEN 'queued' ELSE 'off' END
 FROM cufs.memberships m JOIN cufs.accounts a ON a.id::text=m.subject AND a.active
 WHERE m.tenant_id=p_tenant AND m.issuer='cosmicforge-pay' AND m.active AND CASE v_topic
  WHEN 'approvals' THEN m.role IN ('owner','checker') AND cufs.actor_of(m.issuer,m.subject)<>i.created_by
  WHEN 'decisions' THEN cufs.actor_of(m.issuer,m.subject)=i.created_by AND NOT EXISTS(SELECT 1 FROM cufs.approvals v
   WHERE v.tenant_id=p_tenant AND v.mode='sandbox' AND v.intent_id=i.id AND v.checker=i.created_by)
  ELSE m.role='owner' OR cufs.actor_of(m.issuer,m.subject)=i.created_by END
 ON CONFLICT DO NOTHING RETURNING id,email_state='queued';
END $$;
