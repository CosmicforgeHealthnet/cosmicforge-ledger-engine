-- A shop keeps its own data with a checkout, as with other gateways: an order or booking id and the like. It is
-- given back to the shop and in webhooks (with the payment, its refunds and the checkout), never to the customer.
-- The API cannot change it: no UPDATE is granted on the column.
ALTER TABLE cufs.checkout_sessions ADD COLUMN metadata jsonb
 CONSTRAINT checkout_metadata CHECK(metadata IS NULL OR (jsonb_typeof(metadata)='object' AND octet_length(metadata::text)<=8192));

CREATE OR REPLACE FUNCTION cufs.webhook_event(p_tenant uuid,p_event uuid) RETURNS TABLE(event_type text,resource_id uuid,data jsonb)
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,cufs AS $$
DECLARE o cufs.outbox%ROWTYPE; i cufs.intents%ROWTYPE; p cufs.intents%ROWTYPE; r cufs.recipients%ROWTYPE; v_type text; v_decision text;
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
  SELECT a.reason INTO v_decision FROM cufs.approvals a WHERE a.tenant_id=p_tenant AND a.mode='sandbox' AND a.intent_id=i.id;
  IF i.payment_id IS NOT NULL THEN
   SELECT * INTO p FROM cufs.intents x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=i.payment_id;
  END IF;
  IF i.recipient_id IS NOT NULL THEN
   SELECT * INTO r FROM cufs.recipients x WHERE x.tenant_id=p_tenant AND x.mode='sandbox' AND x.id=i.recipient_id;
   RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object','payout','id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
    'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'reason',i.reason,'decision_reason',v_decision,
    'recipient',jsonb_build_object('id',r.id,'reference',r.reference,'bank_code',r.bank_code,'bank',r.bank,'account_name',r.holder,'last4',r.last4),
    'created_at',i.created_at,'updated_at',i.updated_at);
   RETURN;
  END IF;
  RETURN QUERY SELECT v_type,i.id,jsonb_build_object('object',i.kind,'id',i.id,'reference',i.reference,'amount_minor',i.amount_minor,
   'currency',i.currency,'status',CASE WHEN v_type LIKE '%.succeeded' THEN 'succeeded' ELSE 'failed' END,'channel',i.channel,
   'fee_minor',i.fee_minor,'payment_id',i.payment_id,'payment_reference',p.reference,
   'application_id',coalesce(i.application_id,p.application_id),'customer_id',coalesce(i.customer_id,p.customer_id),'card_id',i.card_id,
   'reason',i.reason,'decision_reason',v_decision,
   'metadata',(SELECT cs.metadata FROM cufs.checkout_sessions cs WHERE cs.tenant_id=p_tenant AND cs.mode='sandbox' AND cs.payment_id=coalesce(i.payment_id,i.id)),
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
   'amount_minor',x.amount_minor,'currency',x.currency,'customer_email',s.customer_email,'customer_id',x.customer_id,'paid_with',s.method,
   'paid_at',s.paid_at,'returned_minor',s.returned_minor,'expires_at',s.expires_at,'saved_card_id',s.saved_card_id,'metadata',s.metadata)
   FROM cufs.checkout_sessions s JOIN cufs.intents x ON (x.tenant_id,x.mode,x.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 END IF;
END $$;
REVOKE ALL ON FUNCTION cufs.webhook_event(uuid,uuid) FROM PUBLIC;
