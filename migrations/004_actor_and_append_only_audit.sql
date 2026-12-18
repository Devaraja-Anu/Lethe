-- Lethe Migration 004: Actor attribution and append-only audit protection

ALTER TABLE lethe_holds
  ADD COLUMN IF NOT EXISTS created_by  TEXT,
  ADD COLUMN IF NOT EXISTS released_by TEXT;

ALTER TABLE lethe_audit
  ADD COLUMN IF NOT EXISTS actor TEXT;

CREATE OR REPLACE FUNCTION lethe_prevent_audit_mutation()
RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION '% is append-only: % is not permitted', TG_TABLE_NAME, TG_OP;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_lethe_audit_append_only ON lethe_audit;
CREATE TRIGGER trg_lethe_audit_append_only
  BEFORE UPDATE OR DELETE ON lethe_audit
  FOR EACH ROW
  EXECUTE FUNCTION lethe_prevent_audit_mutation();

DROP TRIGGER IF EXISTS trg_lethe_audit_tables_append_only ON lethe_audit_tables;
CREATE TRIGGER trg_lethe_audit_tables_append_only
  BEFORE UPDATE OR DELETE ON lethe_audit_tables
  FOR EACH ROW
  EXECUTE FUNCTION lethe_prevent_audit_mutation();

DROP TRIGGER IF EXISTS trg_lethe_audit_no_truncate ON lethe_audit;
CREATE TRIGGER trg_lethe_audit_no_truncate
  BEFORE TRUNCATE ON lethe_audit
  FOR EACH STATEMENT
  EXECUTE FUNCTION lethe_prevent_audit_mutation();

DROP TRIGGER IF EXISTS trg_lethe_audit_tables_no_truncate ON lethe_audit_tables;
CREATE TRIGGER trg_lethe_audit_tables_no_truncate
  BEFORE TRUNCATE ON lethe_audit_tables
  FOR EACH STATEMENT
  EXECUTE FUNCTION lethe_prevent_audit_mutation();
