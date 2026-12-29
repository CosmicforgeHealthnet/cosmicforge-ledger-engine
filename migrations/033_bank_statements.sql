-- The statement of the bank or provider, compared line by line with our own ledger (SIM_CLEARING is our view of the same money).
-- What fits by reference and amount is matched at once. The rest is a list of differences, and each correction needs an approval.
-- Still sandbox only. Expand step: the previous release keeps working and writes none of this.
CREATE TABLE cufs.bank_statements (
 tenant_id uuid NOT NULL REFERENCES cufs.tenants(id), mode text NOT NULL CHECK(mode='sandbox'), id uuid NOT NULL DEFAULT gen_random_uuid(),
 from_day date NOT NULL, to_day date NOT NULL CHECK(to_day>=from_day), opening_minor bigint NOT NULL, closing_minor bigint NOT NULL, lines integer NOT NULL CHECK(lines BETWEEN 0 AND 1000),
 imported_by text NOT NULL, imported_at timestamptz NOT NULL DEFAULT now(), request_key text NOT NULL CHECK(length(request_key) BETWEEN 12 AND 100), request_hash text NOT NULL CHECK(length(request_hash)=64),
 PRIMARY KEY(tenant_id,mode,id), CONSTRAINT bank_statements_key UNIQUE(tenant_id,mode,imported_by,request_key), UNIQUE(tenant_id,mode,from_day), UNIQUE(tenant_id,mode,to_day)
);
CREATE TABLE cufs.bank_lines (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), statement_id uuid NOT NULL, line integer NOT NULL CHECK(line BETWEEN 1 AND 1000),
 -- Above zero the money came in, below zero it went out.
 day date NOT NULL, amount_minor bigint NOT NULL CHECK(amount_minor<>0 AND abs(amount_minor)<=100000000000), reference text NOT NULL CHECK(length(reference)<=200), description text NOT NULL CHECK(length(description)<=200),
 PRIMARY KEY(tenant_id,mode,statement_id,line), FOREIGN KEY(tenant_id,mode,statement_id) REFERENCES cufs.bank_statements(tenant_id,mode,id)
);
CREATE INDEX bank_lines_reference ON cufs.bank_lines(tenant_id,mode,lower(reference));
-- Which ledger entries a line stands for. An entry is on the statement once; together the entries have the amount of the line.
CREATE TABLE cufs.bank_matches (
 tenant_id uuid NOT NULL, mode text NOT NULL CHECK(mode='sandbox'), entry_id uuid NOT NULL, statement_id uuid NOT NULL, line integer NOT NULL,
 how text NOT NULL CHECK(how IN ('reference','person','correction')), reason text CHECK(length(reason) BETWEEN 1 AND 500), matched_by text NOT NULL, matched_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(tenant_id,mode,entry_id), FOREIGN KEY(tenant_id,mode,statement_id,line) REFERENCES cufs.bank_lines(tenant_id,mode,statement_id,line),
 CONSTRAINT bank_matches_reason CHECK((how='reference')=(reason IS NULL))
);
CREATE INDEX bank_matches_line ON cufs.bank_matches(tenant_id,mode,statement_id,line);

-- A correction can be for one line of a statement: approved, its posting and the entries it completes are matched with that line.
ALTER TABLE cufs.ledger_requests ADD COLUMN statement_id uuid, ADD COLUMN line integer, ADD COLUMN entry_ids uuid[],
 ADD CONSTRAINT ledger_requests_line CHECK(num_nonnulls(statement_id,line,entry_ids) IN (0,3) AND (statement_id IS NULL OR kind IN ('money_found','money_returned','provider_fee','pay_tax'))),
 ADD CONSTRAINT ledger_requests_line_fk FOREIGN KEY(tenant_id,mode,statement_id,line) REFERENCES cufs.bank_lines(tenant_id,mode,statement_id,line);
CREATE UNIQUE INDEX ledger_requests_line_once ON cufs.ledger_requests(tenant_id,mode,statement_id,line) WHERE state='approval_pending' AND statement_id IS NOT NULL;

DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['bank_statements','bank_lines','bank_matches'] LOOP
 EXECUTE format('ALTER TABLE cufs.%I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE cufs.%I FORCE ROW LEVEL SECURITY',t);
 EXECUTE format('CREATE POLICY tenant_scope ON cufs.%I USING (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true)) WITH CHECK (tenant_id::text = current_setting(''cufs.tenant_id'',true) AND mode=current_setting(''cufs.mode'',true))',t);
 EXECUTE format('CREATE TRIGGER immutable_row BEFORE UPDATE OR DELETE ON cufs.%I FOR EACH ROW EXECUTE FUNCTION cufs.immutable()',t);
 END LOOP;
END $$;

-- Every ledger entry that moved money at the bank, seen as the bank sees it, with the references it may be known by there.
-- Money that came back has the references of what it undoes. security_invoker: the reader's own rights apply.
-- open: the bank should still show it. An entry and its reversal cancel each other when the bank showed neither.
CREATE VIEW cufs.clearing_entries WITH (security_invoker=true) AS
 SELECT l.tenant_id,l.mode,l.entry_id,l.kind,l.reverses,l.created_at,(l.created_at AT TIME ZONE 'Africa/Lagos')::date AS day,CASE l.side WHEN 'debit' THEN l.amount_minor ELSE -l.amount_minor END AS amount_minor,
  coalesce(x.provider_reference,s.provider_reference,s.reference,i.reference,l.entry_id::text) AS reference,
  array_remove(ARRAY[l.entry_id::text,l.source_id::text,o.id::text,o.intent_id::text,o.settlement_id::text,o.dispute_id::text,lower(i.reference),lower(x.provider_reference),lower(s.reference),lower(s.provider_reference)],NULL) AS refs,
  -- IN and not a join: read once and kept in memory, also when a shop is so new that the planner knows nothing about it.
  l.entry_id IN (SELECT m.entry_id FROM cufs.bank_matches m) AS matched,
  l.entry_id NOT IN (SELECT m.entry_id FROM cufs.bank_matches m) AND l.entry_id NOT IN (SELECT r.reverses FROM cufs.postings r WHERE r.reverses IS NOT NULL AND r.id NOT IN (SELECT m.entry_id FROM cufs.bank_matches m))
   AND (l.reverses IS NULL OR l.reverses IN (SELECT m.entry_id FROM cufs.bank_matches m)) AS open
 FROM cufs.ledger_lines l JOIN cufs.ledger_accounts a ON (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id) AND a.code='SIM_CLEARING'
 LEFT JOIN cufs.journal o ON (o.tenant_id,o.mode)=(l.tenant_id,l.mode) AND o.id=coalesce(l.reverses,l.entry_id)
 LEFT JOIN cufs.intents i ON (i.tenant_id,i.mode,i.id)=(o.tenant_id,o.mode,o.intent_id) LEFT JOIN cufs.executions x ON (x.tenant_id,x.mode,x.intent_id)=(o.tenant_id,o.mode,o.intent_id)
 LEFT JOIN cufs.settlements s ON (s.tenant_id,s.mode,s.id)=(o.tenant_id,o.mode,o.settlement_id);

-- Statements follow each other without a gap, so no day and no line can be left out or counted twice.
CREATE FUNCTION cufs.guard_bank_statement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
DECLARE last cufs.bank_statements%ROWTYPE;
BEGIN
 SELECT * INTO last FROM cufs.bank_statements s WHERE s.tenant_id=NEW.tenant_id AND s.mode=NEW.mode ORDER BY s.to_day DESC LIMIT 1;
 IF FOUND AND (NEW.from_day<>last.to_day+1 OR NEW.opening_minor<>last.closing_minor) THEN RAISE EXCEPTION 'a statement follows the one before it'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT ON cufs.bank_statements FOR EACH ROW EXECUTE FUNCTION cufs.guard_bank_statement();
CREATE FUNCTION cufs.guard_bank_line() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.bank_statements s WHERE (s.tenant_id,s.mode,s.id)=(NEW.tenant_id,NEW.mode,NEW.statement_id) AND s.imported_at=now() AND NEW.day BETWEEN s.from_day AND s.to_day)
 THEN RAISE EXCEPTION 'this statement has no such day, or takes no more lines'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard BEFORE INSERT ON cufs.bank_lines FOR EACH ROW EXECUTE FUNCTION cufs.guard_bank_line();
CREATE FUNCTION cufs.validate_bank_statement() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF (SELECT (count(*),coalesce(sum(l.amount_minor),0)) IS DISTINCT FROM (NEW.lines::bigint,(NEW.closing_minor-NEW.opening_minor)::numeric) FROM cufs.bank_lines l WHERE (l.tenant_id,l.mode,l.statement_id)=(NEW.tenant_id,NEW.mode,NEW.id))
 THEN RAISE EXCEPTION 'the statement does not add up'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT ON cufs.bank_statements DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_bank_statement();
CREATE FUNCTION cufs.validate_bank_match() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,cufs AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM cufs.clearing_entries e WHERE (e.tenant_id,e.mode,e.entry_id)=(NEW.tenant_id,NEW.mode,NEW.entry_id))
  OR (SELECT l.amount_minor FROM cufs.bank_lines l WHERE (l.tenant_id,l.mode,l.statement_id,l.line)=(NEW.tenant_id,NEW.mode,NEW.statement_id,NEW.line))<>
  (SELECT sum(e.amount_minor) FROM cufs.bank_matches m JOIN cufs.clearing_entries e ON (e.tenant_id,e.mode,e.entry_id)=(m.tenant_id,m.mode,m.entry_id) WHERE (m.tenant_id,m.mode,m.statement_id,m.line)=(NEW.tenant_id,NEW.mode,NEW.statement_id,NEW.line))
 THEN RAISE EXCEPTION 'the line and its entries have different amounts'; END IF;
 IF NEW.how='correction' AND NOT EXISTS(SELECT 1 FROM cufs.ledger_requests q WHERE (q.tenant_id,q.mode,q.statement_id,q.line)=(NEW.tenant_id,NEW.mode,NEW.statement_id,NEW.line) AND q.state='approved') THEN RAISE EXCEPTION 'missing approval evidence'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER validate AFTER INSERT ON cufs.bank_matches DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION cufs.validate_bank_match();
