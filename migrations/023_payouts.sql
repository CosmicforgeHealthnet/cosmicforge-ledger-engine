-- A payout is a transfer to one of the shop's recipients, such as a seller's withdrawal. It is asked for, then a
-- person approves or rejects it, as any transfer. In the sandbox an approved payout counts as paid; nothing moves.
ALTER TABLE cufs.intents ADD COLUMN recipient_id uuid,
 ADD CONSTRAINT intents_recipient FOREIGN KEY(tenant_id,mode,recipient_id) REFERENCES cufs.recipients(tenant_id,mode,id),
 ADD CONSTRAINT intents_payout CHECK(recipient_id IS NULL OR kind='transfer');
CREATE INDEX intents_by_recipient ON cufs.intents(tenant_id,mode,recipient_id) WHERE recipient_id IS NOT NULL;

-- The recipient of a payout is part of what was approved, so it never changes.
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id,NEW.application_id,NEW.customer_id,NEW.reason,NEW.recipient_id)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id,OLD.application_id,OLD.customer_id,OLD.reason,OLD.recipient_id)
 OR (NEW.channel IS DISTINCT FROM OLD.channel AND NOT (OLD.channel IS NULL AND OLD.state='created' AND NEW.state='sandbox_confirmed'))
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state IN ('sandbox_confirmed','sandbox_failed')) OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;

-- Nothing is asked for, or approved, for a recipient that was disabled.
CREATE FUNCTION cufs.guard_payout() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NEW.recipient_id IS NOT NULL AND (TG_OP='INSERT' OR NEW.state='approved') AND NOT EXISTS(SELECT 1 FROM cufs.recipients r
  WHERE (r.tenant_id,r.mode,r.id)=(NEW.tenant_id,NEW.mode,NEW.recipient_id) AND r.state='active')
 THEN RAISE EXCEPTION 'the recipient is disabled'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_payout BEFORE INSERT OR UPDATE ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.guard_payout();

-- Shops can now hear of payouts.
DO $$ DECLARE c text; BEGIN
 SELECT conname INTO c FROM pg_constraint WHERE conrelid='cufs.webhook_endpoints'::regclass AND contype='c' AND pg_get_constraintdef(oid) LIKE '%events <@%';
 EXECUTE format('ALTER TABLE cufs.webhook_endpoints DROP CONSTRAINT %I',c);
END $$;
ALTER TABLE cufs.webhook_endpoints ADD CONSTRAINT webhook_endpoints_events CHECK(cardinality(events) BETWEEN 1 AND 20 AND events <@ ARRAY['payment.succeeded',
 'payment.failed','refund.succeeded','refund.failed','payout.succeeded','payout.failed','settlement.paid','settlement.reconciled','dispute.updated',
 'checkout.completed','checkout.expired']::text[]);

CREATE OR REPLACE FUNCTION cufs.webhook_event(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,data jsonb)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; r cufs.recipients%ROWTYPE; v_type text;
BEGIN
 PERFORM set_config('cufs.tenant_id',p_tenant::text,true),set_config('cufs.mode','sandbox',true);
 SELECT * INTO o FROM cufs.outbox x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=p_event;
 IF NOT FOUND THEN RETURN; END IF;
 IF o.event_type IN ('intent.sandbox_confirmed','intent.sandbox_failed','intent.approved','intent.rejected') THEN
  SELECT * INTO i FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=o.aggregate_id;
  v_type := CASE
   WHEN i.kind='payment' AND o.event_type='intent.sandbox_confirmed' THEN 'payment.succeeded'
   WHEN i.kind='payment' AND o.event_type='intent.sandbox_failed' THEN 'payment.failed'
   WHEN i.kind='refund' AND o.event_type='intent.approved' THEN 'refund.succeeded'
   WHEN i.kind='refund' AND o.event_type='intent.rejected' THEN 'refund.failed'
   WHEN i.kind='transfer' AND i.recipient_id IS NOT NULL AND o.event_type='intent.approved' THEN 'payout.succeeded'
   WHEN i.kind='transfer' AND i.recipient_id IS NOT NULL AND o.event_type='intent.rejected' THEN 'payout.failed' END;
  IF v_type IS NULL THEN RETURN; END IF;
  IF i.recipient_id IS NOT NULL THEN
   SELECT * INTO r FROM cufs.recipients x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=i.recipient_id;
   RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object','payout','id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
    'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'reason',i.reason,
    'recipient',jsonb_build_object('id',r.id,'reference',r.reference,'bank_code',r.bank_code,'bank',r.bank,'account_name',r.holder,'last4',r.last4),
    'created_at',i.created_at,'updated_at',i.updated_at);
   RETURN;
  END IF;
  RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object',i.kind,'id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
   'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'channel',i.channel,
   'fee_minor',i.fee_minor,'payment_id',i.payment_id,'application_id',i.application_id,'customer_id',i.customer_id,
   'created_at',i.created_at,'updated_at',i.updated_at);
 ELSIF o.event_type IN ('settlement.paid','settlement.reconciled') THEN
  RETURN QUERY SELECT o.event_type,s.id,jsonb_build_object('object','settlement','id',s.id,'reference',s.reference,'status',s.state,
   'amount_minor',s.amount_minor,'currency',s.currency,'gross_minor',s.gross_minor,'fees_minor',s.fees_minor,'refunds_minor',s.refunds_minor,
   'payments',s.payments,'due',s.due,'paid_at',s.paid_at,'reconciled_at',s.matched_at)
   FROM cufs.settlements s WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 ELSIF o.event_type LIKE 'dispute.%' THEN
  RETURN QUERY SELECT 'dispute.updated'::text,d.id,jsonb_build_object('object','dispute','id',d.id,'payment_id',d.payment_id,'status',d.state,
   'reason',d.reason,'amount_minor',d.amount_minor,'currency',d.currency,'respond_by',d.respond_by,'opened_at',d.opened_at,'closed_at',d.closed_at)
   FROM cufs.disputes d WHERE d.tenant_id=p_tenant AND d.mode='sandbox' AND d.id=o.aggregate_id;
 ELSIF o.event_type IN ('checkout.paid','checkout.expired') THEN
  RETURN QUERY SELECT CASE o.event_type WHEN 'checkout.paid' THEN 'checkout.completed' ELSE 'checkout.expired' END,s.id,
   jsonb_build_object('object','checkout_session','id',s.id,'payment_id',s.payment_id,'status',s.state,'reference',x.reference,
   'amount_minor',x.amount_minor,'currency',x.currency,'customer_email',s.customer_email,'paid_with',s.method,'paid_at',s.paid_at,
   'returned_minor',s.returned_minor,'expires_at',s.expires_at)
   FROM cufs.checkout_sessions s JOIN cufs.intents x ON (x.tenant_id,x.mode,x.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 END IF;
END $$;
REVOKE ALL ON FUNCTION cufs.webhook_event(uuid,uuid) FROM PUBLIC;
