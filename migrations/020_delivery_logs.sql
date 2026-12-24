-- Delivery logs: a shop can send a finished delivery again. The new delivery carries the same body, so the
-- same event ID: the shop's server knows it already has it. It points at the one it repeats.
ALTER TABLE cufs.webhook_deliveries ADD COLUMN retry_of uuid;
ALTER TABLE cufs.webhook_deliveries ADD CONSTRAINT webhook_retry_of FOREIGN KEY(tenant_id,mode,retry_of) REFERENCES cufs.webhook_deliveries(tenant_id,mode,id);
CREATE INDEX webhook_deliveries_state ON cufs.webhook_deliveries(tenant_id,mode,state,created_at DESC);
CREATE INDEX webhook_deliveries_event ON cufs.webhook_deliveries(tenant_id,mode,event_id);
CREATE INDEX webhook_deliveries_resource ON cufs.webhook_deliveries(tenant_id,mode,resource_id);

CREATE OR REPLACE FUNCTION cufs.guard_webhook_delivery() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.endpoint_id,NEW.event_id,NEW.event_type,NEW.resource_id,NEW.payload,NEW.created_at,NEW.retry_of)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.endpoint_id,OLD.event_id,OLD.event_type,OLD.resource_id,OLD.payload,OLD.created_at,OLD.retry_of)
 THEN RAISE EXCEPTION 'immutable webhook delivery'; END IF;
 IF NEW.attempts<OLD.attempts THEN RAISE EXCEPTION 'attempts only grow'; END IF;
 IF OLD.state IN ('delivered','failed') AND NEW.state IS DISTINCT FROM OLD.state THEN RAISE EXCEPTION 'webhook delivery finished'; END IF;
 RETURN NEW;
END $$;
