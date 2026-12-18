-- Lethe Migration 003: Per-table audit counts (root, child, and cascaded descendants)

CREATE TABLE IF NOT EXISTS lethe_audit_tables (
  id            BIGSERIAL PRIMARY KEY,
  audit_id      BIGINT NOT NULL REFERENCES lethe_audit(id),
  table_schema  TEXT NOT NULL,
  table_name    TEXT NOT NULL,
  role          TEXT NOT NULL CHECK (role IN ('root', 'child', 'cascade')),
  rows_affected BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_lethe_audit_tables_audit_id
  ON lethe_audit_tables (audit_id);
