# Lethe Architecture & Design Decisions

This document records the architectural and design decisions made during the planning and implementation of Lethe, including context, options considered, decisions taken, and rationale.

---

## Decision 1: Anonymization Idempotency via Marker Column

- **Status:** Accepted (V1)
- **Context:**
  When a row is anonymized, its trigger timestamp (e.g. `last_activity_at`) remains older than the retention cutoff. Without a state change, subsequent runs would repeatedly select and re-anonymize the same rows.
- **Options Considered:**
  1. *Marker column on the target table (e.g. `anonymized_at TIMESTAMPTZ`).*
  2. *Internal tracking table (`lethe_anonymized(entity, record_id, anonymized_at)`).*
- **Decision:**
  Adopt Option 1 (marker column) for V1.
- **Details & Operational Rules:**
  - **Atomic UPDATE:** The marker column must be updated in the exact same `UPDATE` statement that redacts the personal data fields. This prevents partial state in the event of a crash.
  - **Selector Predicate:** The candidate query appends `AND <anonymized_marker> IS NULL`.
  - **Zero-Downtime Migration:** In PostgreSQL 11+, `ALTER TABLE ... ADD COLUMN ... TIMESTAMPTZ` (nullable, no default) is a metadata-only change that does not rewrite the table or lock it for extended periods. This will be highlighted in documentation.
  - **Partial Index:** Recommend `CREATE INDEX ON <table> (<trigger>) WHERE <anonymized_marker> IS NULL;` in docs for large tables.
  - **Re-activation Contract:** If an anonymized user returns and receives new personal data, clearing the marker column is the host application's responsibility in V1.
  - **Rejection of Tracking Table:** The `lethe_anonymized` alternative was rejected for V1 to avoid anti-join overhead on every batch and orphan management when parent rows are hard-deleted.

---

## Decision 2: Retention Duration Representation & Calendar Arithmetic

- **Status:** Accepted
- **Context:**
  Go's standard `time.Duration` operates strictly in nanoseconds up to hours. It cannot accurately represent calendar months (`m`) or years (`y`) due to variable month lengths (28–31 days) and leap years. Using a naive 365-day approximation introduces drift and subtle legal retention calculation bugs.
- **Decision:**
  - Parse policy retention durations into a dedicated struct:
    ```go
    type Retention struct {
        Years  int
        Months int
        Days   int
    }
    ```
  - Compute the cutoff using Go's calendar-aware arithmetic:
    ```go
    cutoff := runStart.AddDate(-retention.Years, -retention.Months, -retention.Days)
    ```

---

## Decision 3: Single Point-in-Time `runStart` Parameter

- **Status:** Accepted
- **Context:**
  The draft specification used the application clock for retention cutoff while relying on PostgreSQL's `now()` in SQL for legal hold expiry (`AND (h.until IS NULL OR h.until > now())`). This created clock discrepancy and non-deterministic behavior across long-running batch iterations.
- **Decision:**
  Generate a single UTC timestamp (`runStart`) at the beginning of a run in Go and pass it as a query parameter for both:
  1. Retention cutoff: `WHERE <trigger> < $cutoff`
  2. Hold expiration check: `AND (h.until IS NULL OR h.until > $runStart)`
- **Rationale:**
  - Guarantees point-in-time determinism across all batches in a run.
  - Conservative safety posture: A legal hold scheduled to expire mid-run continues to protect records until the entire run completes.
  - The exact `runStart` and `cutoff` are recorded in `lethe_audit` for audit reproducibility.

---

## Decision 4: Partial Index on `lethe_holds` for Fast Subqueries

- **Status:** Accepted
- **Context:**
  The batch query uses a `NOT EXISTS` correlated subquery against `lethe_holds`:
  ```sql
  AND NOT EXISTS (
    SELECT 1 FROM lethe_holds h
    WHERE h.entity = $entity
      AND h.record_id = <table>.<pk>::text
      AND h.released_at IS NULL
      AND (h.until IS NULL OR h.until > $runStart)
  )
  ```
  On tables with millions of candidate rows, evaluating this subquery without an optimized index would cause sequential scans or slow index scans.
- **Decision:**
  Include a partial index in the migration:
  ```sql
  CREATE INDEX idx_lethe_holds_active 
  ON lethe_holds (entity, record_id) 
  WHERE released_at IS NULL;
  ```
- **Notes:**
  - Because the cast `<table>.<pk>::text` is on the candidate table side of the comparison, PostgreSQL can perform direct index lookups into `lethe_holds`.
  - The test suite will maintain a 1M-row fixture and execute `EXPLAIN (ANALYZE, BUFFERS)` to verify the execution plan.

---

## Decision 5: Advisory Lock Partitioning

- **Status:** Accepted
- **Context:**
  Postgres `pg_try_advisory_lock` must prevent overlapping runs for the same entity while avoiding cross-entity or cross-application lock collisions.
- **Decision:**
  Use the 2-argument integer form:
  ```sql
  SELECT pg_try_advisory_lock($namespace, $entity_hash);
  ```
  - `$namespace`: Constant 32-bit integer for Lethe (`0x4C455448`, ASCII for "LETH").
  - `$entity_hash`: Deterministic 32-bit hash (e.g. CRC32 or FNV-1a) of the entity name string.

---

## Decision 6: Dependency Selection & Footprint Minimization

- **Status:** Accepted
- **Context:**
  The project aims for safety, security, and minimal dependency attack surface, while replacing archived packages and keeping the CLI simple.
- **Decisions:**
  1. **PostgreSQL Driver:** `github.com/jackc/pgx/v5` (`v5.11.0` with `pgxpool`).
  2. **YAML Parsing:** `github.com/goccy/go-yaml` (replaces archived `gopkg.in/yaml.v3`; pure Go, actively maintained, supports `DisallowUnknownField()`).
  3. **UUID Generation:** `github.com/google/uuid` (`v1.6.0`). Zero external dependencies, native `database/sql` driver scanner/valuer support, battle-tested standard.
  4. **CLI Subcommands:** Go standard library `flag` (`flag.NewFlagSet`). Cobra held to minimize third-party dependencies.
  5. **Logging:** Go standard library `log/slog` (structured, strictly PII-free).
  6. **Checksums & Hashes:** Go standard library `crypto/sha256` and `hash/crc32` / `hash/fnv`.

---

## Decision 7: Calendar-Clamped Month-End Cutoff Arithmetic (Amends Decision 2)

- **Status:** Accepted
- **Context:**
  `time.Time.AddDate(-Years, -Months, -Days)` normalizes overflowing days forward (e.g. `2026-03-31 - 1m` becomes `2026-03-03`, and `2028-02-29 - 1y` becomes `2027-03-01`).
- **Decision:**
  Normalize `runStart` to UTC, subtract `Years` and `Months` while clamping the day-of-month to the last day of the target month (`2028-02-29 - 1y = 2027-02-28`, `2024-03-31 - 1m = 2024-02-29`), and then subtract `Days`.

---

## Decision 8: Two-Tier Hold Locking (`0x4C484C44`) in `READ COMMITTED`

- **Status:** Accepted
- **Context:**
  `lethe hold add` previously inserted into `lethe_holds` without coordinating with active `lethe run --apply` batches, creating a race where a hold added mid-run could miss an in-flight `selectBatchIDs` transaction.
- **Decision:**
  - Keep the entity-level session advisory lock (`0x4C455448`, `crc32(entityName)`) in `BeginEntity` to prevent overlapping runs.
  - Add a global hold lock in its own namespace (`0x4C484C44`, key `1`):
    - Each batch transaction runs in explicit `READ COMMITTED` isolation and executes `SELECT pg_advisory_xact_lock_shared(0x4C484C44, 1)` as a separate statement before selecting candidates.
    - `hold.Add` runs in `READ COMMITTED` with a bounded `lock_timeout` (default `5s`), acquires `pg_advisory_xact_lock(0x4C484C44, 1)` (exclusive), verifies the target row still exists, inserts into `lethe_holds`, and commits.

---

## Decision 9: Physical-Table Holds & Descendant Hold Enforcement (Amends Decision 4)

- **Status:** Accepted
- **Context:**
  Matching holds by logical `entity` name was ambiguous when two entities shared a table or when holds needed to protect child or `ON DELETE CASCADE` descendant rows.
- **Decision:**
  - Migration `002_holds_physical_table.sql` adds `table_schema` and `table_name` to `lethe_holds`, makes `entity` nullable, and indexes `(table_schema, table_name, record_id) WHERE released_at IS NULL`.
  - `ResolveHolds` backfills legacy active holds from the policy and refuses to run if any active hold cannot be resolved.
  - `PreflightEntity` traverses `ON DELETE CASCADE` and declared `children` edges recursively to catch uncovered transitive FKs.
  - `PlanEntity` and `selectBatchIDs` check `lethe_holds` across the root table, `entity.Children`, and transitive `ON DELETE CASCADE` descendants; if any descendant is held, the parent row is skipped and counted as `held_by_row`.

---

## Decision 10: Dry-Run Circuit Breaker Prediction

- **Status:** Accepted
- **Context:**
  Dry-run previously skipped `CheckCircuitBreakers`, allowing CI or pre-flight dry-runs to pass even when `--apply` would immediately abort.
- **Decision:**
  Dry-run evaluates `CheckCircuitBreakers` for every entity, writes the `dry_run = true` `lethe_audit` row with the breaker message in `error`, continues evaluating remaining entities, and exits non-zero with `CircuitBreakerError`.

---

## Decision 11: Per-Table Audit Counts (`lethe_audit_tables`)

- **Status:** Accepted
- **Context:**
  `lethe_audit.rows_affected` only tracked parent rows, hiding how many `children` and `ON DELETE CASCADE` descendant rows were removed in a batch.
- **Decision:**
  Migration `003_audit_table_counts.sql` adds `lethe_audit_tables (audit_id, table_schema, table_name, role, rows_affected)` with `role IN ('root', 'child', 'cascade')`. In `DeleteBatch`, `ON DELETE CASCADE` descendants are counted along `descendantEdges` inside the batch transaction before deleting `children` or the parent, and all table counts are written atomically in the same transaction as `lethe_audit`.

---

## Decision 12: Append-Only Audit Triggers & Actor Attribution

- **Status:** Accepted
- **Context:**
  Audit rows and legal hold mutations lacked operator attribution, and `lethe_audit` could be modified or truncated by the database owner role.
- **Decision:**
  Migration `004_actor_and_append_only_audit.sql` adds `created_by`/`released_by` to `lethe_holds`, `actor` to `lethe_audit` (resolved from `--actor`, `LETHE_ACTOR`, or OS username), and `BEFORE UPDATE OR DELETE` / `BEFORE TRUNCATE` triggers (`lethe_prevent_audit_mutation`) on `lethe_audit` and `lethe_audit_tables` so audit records cannot be mutated or deleted.

---

## Decision 13: Schema-Qualified Tables & Explicit `--up-to-cap` / `--batch-pause`

- **Status:** Accepted
- **Context:**
  Production databases often place target tables outside `current_schema()`, have initial retention backlogs larger than `max_rows_per_run`, and need inter-batch throttling to control WAL/replica lag.
- **Decision:**
  1. `policy.SplitTableName` and `resolveTableRef` accept `<table>` or `<schema>.<table>` (validated per segment via `sqlsafe`), defaulting unqualified names to `current_schema()`.
  2. `lethe run` keeps strict circuit-breaker abort as the default; `--up-to-cap` (`RunOptions.UpToCap`) explicitly bounds each run to `min(max_rows_per_run, floor(max_percent_of_table% * total_rows))`.
  3. `--batch-pause` (`RunOptions.BatchPause`) inserts a context-cancellable pause between committed batches.
