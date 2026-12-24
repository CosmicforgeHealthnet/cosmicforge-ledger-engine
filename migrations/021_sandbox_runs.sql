-- Sandbox scenarios: a shop runs a fixed test, such as a declined card or a repeated request, and sees whether
-- CUFS behaved as promised. The records a run makes are ordinary sandbox records; this keeps what was checked.
-- A run is written once, when it ends, and never changed.
CREATE TABLE cufs.sandbox_runs (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 scenario text NOT NULL CHECK(scenario IN ('card_success','card_declined','timeout_then_success','duplicate_request','amount_mismatch',
  'partial_refund','settlement_mismatch')),
 passed boolean NOT NULL, outcome text NOT NULL CHECK(length(outcome) BETWEEN 1 AND 40),
 payment_id uuid, refund_id uuid,
 payment_state text CHECK(length(payment_state)<=40), provider_attempts integer NOT NULL DEFAULT 0 CHECK(provider_attempts BETWEEN 0 AND 10),
 outcomes integer NOT NULL DEFAULT 0 CHECK(outcomes BETWEEN 0 AND 10), webhook_event text CHECK(webhook_event ~ '^[a-z_]+\.[a-z_]+$'),
 steps jsonb NOT NULL CHECK(jsonb_typeof(steps)='array' AND jsonb_array_length(steps) BETWEEN 1 AND 20),
 run_by text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,payment_id) REFERENCES cufs.intents(tenant_id,mode,id),
 FOREIGN KEY(tenant_id,mode,refund_id) REFERENCES cufs.intents(tenant_id,mode,id)
);
CREATE INDEX sandbox_runs_list ON cufs.sandbox_runs(tenant_id,mode,scenario,created_at DESC);
ALTER TABLE cufs.sandbox_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.sandbox_runs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.sandbox_runs USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))
 WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.sandbox_runs FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
CREATE TRIGGER immutable_row BEFORE UPDATE ON cufs.sandbox_runs FOR EACH ROW EXECUTE FUNCTION cufs.immutable();
