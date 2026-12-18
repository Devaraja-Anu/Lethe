-- Lethe Migration 002: Physical table targeting for legal holds

ALTER TABLE lethe_holds
  ADD COLUMN IF NOT EXISTS table_schema TEXT,
  ADD COLUMN IF NOT EXISTS table_name   TEXT;

ALTER TABLE lethe_holds
  ALTER COLUMN entity DROP NOT NULL;

-- Partial index for active holds lookup by physical table
CREATE INDEX IF NOT EXISTS idx_lethe_holds_active_table
  ON lethe_holds (table_schema, table_name, record_id)
  WHERE released_at IS NULL;
