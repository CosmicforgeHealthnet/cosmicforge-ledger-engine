-- The people a shop will pay out to, such as a doctor or a pharmacy that works through it. Test details only:
-- the bank is one of the made-up sandbox banks, the name comes from the sandbox account check, and of the
-- number only the last four digits are kept. A recipient is never changed, only disabled.
CREATE TABLE cufs.recipients (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 bank_code text NOT NULL CHECK(bank_code ~ '^[0-9]{6}$'), bank text NOT NULL CHECK(length(bank) BETWEEN 2 AND 60 AND bank !~ '[0-9]{5}'),
 holder text NOT NULL CHECK(length(holder) BETWEEN 2 AND 100 AND holder !~ '[0-9]{5}'),
 last4 text NOT NULL CHECK(last4 ~ '^[0-9]{4}$'), currency text NOT NULL DEFAULT 'NGN' CHECK(currency='NGN'),
 -- The shop's own name for the recipient, such as its user id. One active recipient has it at a time.
 reference text CHECK(reference ~ '^[A-Za-z0-9_.:-]{1,64}$'),
 state text NOT NULL DEFAULT 'active' CHECK(state IN ('active','disabled')),
 created_by text NOT NULL CHECK(length(created_by) BETWEEN 1 AND 300), created_at timestamptz NOT NULL DEFAULT now(),
 disabled_by text CHECK(length(disabled_by) BETWEEN 1 AND 300), disabled_at timestamptz,
 CONSTRAINT recipients_disabled CHECK(CASE state WHEN 'active' THEN num_nonnulls(disabled_by,disabled_at)=0 ELSE num_nonnulls(disabled_by,disabled_at)=2 END),
 PRIMARY KEY(tenant_id,mode,id)
);
CREATE UNIQUE INDEX recipients_reference ON cufs.recipients(tenant_id,mode,reference) WHERE reference IS NOT NULL AND state='active';
CREATE INDEX recipients_list ON cufs.recipients(tenant_id,mode,created_at DESC,id DESC);

ALTER TABLE cufs.recipients ENABLE ROW LEVEL SECURITY;
ALTER TABLE cufs.recipients FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_scope ON cufs.recipients USING (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true))
 WITH CHECK (tenant_id::text = current_setting('cufs.tenant_id',true) AND mode=current_setting('cufs.mode',true));
CREATE TRIGGER no_delete BEFORE DELETE ON cufs.recipients FOR EACH ROW EXECUTE FUNCTION cufs.immutable();

CREATE FUNCTION cufs.guard_recipient() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.state<>'active' THEN RAISE EXCEPTION 'a new recipient is active'; END IF;
  RETURN NEW;
 END IF;
 IF (NEW.tenant_id,NEW.mode,NEW.id,NEW.bank_code,NEW.bank,NEW.holder,NEW.last4,NEW.currency,NEW.reference,NEW.created_by,NEW.created_at)
 IS DISTINCT FROM (OLD.tenant_id,OLD.mode,OLD.id,OLD.bank_code,OLD.bank,OLD.holder,OLD.last4,OLD.currency,OLD.reference,OLD.created_by,OLD.created_at)
 THEN RAISE EXCEPTION 'immutable recipient'; END IF;
 IF OLD.state<>'active' OR NEW.state<>'disabled' OR NEW.disabled_at<>now() THEN RAISE EXCEPTION 'a recipient can only be disabled, once'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT OR UPDATE ON cufs.recipients FOR EACH ROW EXECUTE FUNCTION cufs.guard_recipient();
