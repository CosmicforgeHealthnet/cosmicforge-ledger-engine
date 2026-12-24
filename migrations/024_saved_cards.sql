-- Saved cards: a customer may choose, on the checkout page, to keep the card they paid with for later payments
-- that the shop asks for, such as a renewal. Sandbox test cards only. As with every card here, the number is
-- never stored: only the brand, the last four digits and the expiry, and what later charges of that test card do.
CREATE TABLE cufs.saved_cards (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 customer_id uuid NOT NULL, session_id uuid NOT NULL,
 brand text NOT NULL CHECK(brand IN ('visa','mastercard','verve')), last4 text NOT NULL CHECK(last4 ~ '^[0-9]{4}$'),
 exp_month integer NOT NULL CHECK(exp_month BETWEEN 1 AND 12), exp_year integer NOT NULL CHECK(exp_year BETWEEN 2000 AND 2100),
 later text NOT NULL CHECK(later IN ('approve','decline')),
 state text NOT NULL DEFAULT 'active' CHECK(state IN ('active','removed')),
 created_at timestamptz NOT NULL DEFAULT now(),
 removed_by text CHECK(length(removed_by) BETWEEN 1 AND 300), removed_at timestamptz,
 CONSTRAINT saved_cards_removed CHECK(CASE state WHEN 'active' THEN num_nonnulls(removed_by,removed_at)=0 ELSE num_nonnulls(removed_by,removed_at)=2 END),
 PRIMARY KEY(tenant_id,mode,id), UNIQUE(tenant_id,mode,session_id),
 FOREIGN KEY(tenant_id,mode,customer_id) REFERENCES cufs.customers(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,session_id) REFERENCES cufs.checkout_sessions(tenant_id,mode,id)
);
CREATE INDEX saved_cards_by_customer ON cufs.saved_cards(tenant_id,mode,customer_id,created_at DESC);
CREATE INDEX saved_cards_list ON cufs.saved_cards(tenant_id,mode,created_at DESC,id DESC);
ALTER TABLE cufs.saved_cards ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.saved_cards FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.saved_cards USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))
 WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.saved_cards FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

-- A card is saved only from a paid session that offered it, by the customer's choice, for the session's customer,
-- with the card that paid. Then it never changes, except that it can be removed once.
CREATE FUNCTION cufs.guard_saved_card() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'active' OR NOT EXISTS(SELECT 1 FROM cufs.checkout_sessions s JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE (s.tenant_id,s.mode,s.id)=(NEW.tenant_id,NEW.mode,NEW.session_id) AND s.state='paid' AND s.method='card' AND s.save_offered AND s.save_requested
    AND i.customer_id=NEW.customer_id AND s.card_brand=NEW.brand AND s.card_last4=NEW.last4)
  THEN RAISE EXCEPTION 'a card is saved only from a paid checkout, by the customer''s choice'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.customer_id,NEW.session_id,NEW.brand,NEW.last4,NEW.exp_month,NEW.exp_year,NEW.later,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.customer_id,OLD.session_id,OLD.brand,OLD.last4,OLD.exp_month,OLD.exp_year,OLD.later,OLD.created_at)
 THEN RAISE EXCEPTION 'immutable saved card'; END IF;
 IF OLD.state<>'active' OR NEW.state<>'removed' OR NEW.removed_at<>now() THEN RAISE EXCEPTION 'a saved card can only be removed, once'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.saved_cards FOR EACH ROW EXECUTE FUNCTION cufs.guard_saved_card();

-- A session says whether it offers to save the card, which needs a customer, and keeps the customer's answer
-- and the card's expiry while the bank asks for its code.
ALTER TABLE cufs.checkout_sessions ADD COLUMN save_offered boolean NOT NULL DEFAULT false,
 ADD COLUMN save_requested boolean NOT NULL DEFAULT false,
 ADD COLUMN card_exp_month integer CHECK(card_exp_month BETWEEN 1 AND 12), ADD COLUMN card_exp_year integer CHECK(card_exp_year BETWEEN 2000 AND 2100),
 ADD COLUMN saved_card_id uuid,
 ADD CONSTRAINT checkout_saved_card FOREIGN KEY(tenant_id,mode,saved_card_id) REFERENCES cufs.saved_cards(tenant_id,mode,id),
 ADD CONSTRAINT checkout_save CHECK((save_offered OR NOT save_requested) AND (save_requested OR saved_card_id IS NULL)),
 ADD CONSTRAINT checkout_card_expiry CHECK(num_nonnulls(card_exp_month,card_exp_year) IN (0,2));
CREATE FUNCTION cufs.guard_checkout_save() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.save_requested OR NEW.saved_card_id IS NOT NULL THEN RAISE EXCEPTION 'a new checkout session has no saved card'; END IF;
  IF NEW.save_offered AND NOT EXISTS(SELECT 1 FROM cufs.intents i WHERE (i.tenant_id,i.mode,i.id)=(NEW.tenant_id,NEW.mode,NEW.payment_id) AND i.customer_id IS NOT NULL)
  THEN RAISE EXCEPTION 'saving a card needs a customer'; END IF;
  RETURN NEW;
 END IF;
 IF NEW.save_offered IS DISTINCT FROM OLD.save_offered OR (OLD.saved_card_id IS NOT NULL AND NEW.saved_card_id IS DISTINCT FROM OLD.saved_card_id)
  OR (OLD.state IN ('paid','cancelled','expired') AND (NEW.save_requested,NEW.card_exp_month,NEW.card_exp_year) IS DISTINCT FROM (OLD.save_requested,OLD.card_exp_month,OLD.card_exp_year))
 THEN RAISE EXCEPTION 'checkout card saving is fixed'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_save BEFORE INSERT OR UPDATE ON cufs.checkout_sessions FOR EACH ROW EXECUTE FUNCTION cufs.guard_checkout_save();

-- A payment the shop takes from a saved card names it, and never changes it.
ALTER TABLE cufs.intents ADD COLUMN card_id uuid,
 ADD CONSTRAINT intents_card FOREIGN KEY(tenant_id,mode,card_id) REFERENCES cufs.saved_cards(tenant_id,mode,id),
 ADD CONSTRAINT intents_card_payment CHECK(card_id IS NULL OR kind='payment');
CREATE INDEX intents_by_card ON cufs.intents(tenant_id,mode,card_id) WHERE card_id IS NOT NULL;
CREATE OR REPLACE FUNCTION cufs.guard_intent_update() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.kind,NEW.amount_minor,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at,NEW.payment_id,NEW.application_id,NEW.customer_id,NEW.reason,NEW.recipient_id,NEW.card_id)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.kind,OLD.amount_minor,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at,OLD.payment_id,OLD.application_id,OLD.customer_id,OLD.reason,OLD.recipient_id,OLD.card_id)
 OR (NEW.channel IS DISTINCT FROM OLD.channel AND NOT (OLD.channel IS NULL AND OLD.state='created' AND NEW.state='sandbox_confirmed'))
 THEN RAISE EXCEPTION 'immutable intent fields'; END IF;
 IF NOT ((OLD.state='created' AND OLD.kind='payment' AND NEW.state IN ('sandbox_confirmed','sandbox_failed')) OR
 (OLD.state='approval_pending' AND OLD.kind IN ('refund','transfer') AND NEW.state IN ('approved','rejected')))
 THEN RAISE EXCEPTION 'invalid intent transition'; END IF;
 RETURN NEW;
END $$;
-- Only an active card of the payment's own customer can be charged.
CREATE FUNCTION cufs.guard_card_payment() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NEW.card_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM cufs.saved_cards c WHERE (c.tenant_id,c.mode,c.id)=(NEW.tenant_id,NEW.mode,NEW.card_id)
  AND c.state='active' AND c.customer_id=NEW.customer_id)
 THEN RAISE EXCEPTION 'the card cannot be charged'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_card BEFORE INSERT ON cufs.intents FOR EACH ROW EXECUTE FUNCTION cufs.guard_card_payment();

-- Webhooks name the card that paid, and the card that a checkout saved.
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
   'fee_minor',i.fee_minor,'payment_id',i.payment_id,'application_id',i.application_id,'customer_id',i.customer_id,'card_id',i.card_id,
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
   'paid_at',s.paid_at,'returned_minor',s.returned_minor,'expires_at',s.expires_at,'saved_card_id',s.saved_card_id)
   FROM cufs.checkout_sessions s JOIN cufs.intents x ON (x.tenant_id,x.mode,x.id)=(s.tenant_id,s.mode,s.payment_id)
   WHERE s.tenant_id=p_tenant AND s.mode='sandbox' AND s.id=o.aggregate_id;
 END IF;
END $$;
REVOKE ALL ON FUNCTION cufs.webhook_event(uuid,uuid) FROM PUBLIC;
