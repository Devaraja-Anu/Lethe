# Lethe

**Safe, auditable data retention for Go and PostgreSQL. Dry-run by default.**

Lethe is an embeddable Go library and CLI that enforces declarative YAML retention policies (`delete` and `anonymize`) in PostgreSQL with preflight safety checks, legal holds, circuit breakers, and a PII-free audit log.

> [!NOTE]
> **Not Legal Advice:** Lethe enforces the retention policies you define; it does not by itself make an organization compliant with the Digital Personal Data Protection (DPDP) Act, 2023 or any other regulation. Verify retention periods, legal holds, and erasure workflows with legal counsel.

---

## Key Safety Guarantees

- **Dry-run by default:** `lethe run` inspects and writes a `dry_run = true` audit record without modifying target tables. Mutations require an explicit `--apply` flag.
- **Zero PII in logs or audit:** `log/slog` and `lethe_audit` record run IDs, entity names, counts, cutoffs, and policy hashes only—never row contents.
- **FK preflight (`pg_constraint`):** Refuses to run if any inbound foreign key lacks `ON DELETE CASCADE` and is not declared in `children`.
- **Circuit breakers:** Aborts before mutating if eligible rows exceed `max_rows_per_run` or `max_percent_of_table`.
- **Concurrency & lock safety:** Acquires a per-entity session advisory lock (`pg_try_advisory_lock`), processes rows in small `FOR UPDATE SKIP LOCKED` batches, and bounds each batch with `statement_timeout`.
- **Point-in-time consistency:** Computes a single UTC `runStart` per run for both retention cutoffs (calendar-aware `AddDate`) and legal-hold expiration checks.
- **Atomic anonymization:** Updates redacted columns and the `anonymized_marker` timestamp in the exact same `UPDATE` statement (`AND <marker> IS NULL` for idempotency).

---

## 15-Minute Quickstart

### Prerequisites
- Go 1.26+
- Docker (for local PostgreSQL) or an existing PostgreSQL instance

### 1. Start PostgreSQL & Set `DATABASE_URL`
```bash
git clone https://github.com/Devaraja-Anu/Lethe.git
cd Lethe
make db-up
export DATABASE_URL="postgres://lethe:lethe_password@localhost:5432/lethe_test?sslmode=disable"
```
*(PowerShell: `$env:DATABASE_URL="postgres://lethe:lethe_password@localhost:5432/lethe_test?sslmode=disable"`)*

### 2. Apply Lethe Tables & Seed Sample Schema
```bash
# Create lethe_holds, lethe_audit, and lethe_schema_version
go run ./cmd/lethe migrate

# Load sample application tables and test fixtures
make fixtures
```

### 3. Validate Your Policy Against the Live Database
```bash
go run ./cmd/lethe validate -p examples/policy.yaml
```
If your database has an uncovered `ON DELETE RESTRICT` foreign key (such as `user_orders` in the test fixtures), `validate` blocks and names the exact constraint so you can add it to `children` in `policy.yaml`.

### 4. Inspect Counts (`plan`) & Dry-Run (`run`)
```bash
# Read-only breakdown: total, eligible, held (row/rule), NULL triggers, already anonymized
go run ./cmd/lethe plan -p examples/policy.yaml

# Dry-run execution (writes dry_run=true audit rows, changes zero target rows)
go run ./cmd/lethe run -p examples/policy.yaml
```

### 5. Place & Inspect Legal Holds
```bash
# Hold user 1 indefinitely for an audit
go run ./cmd/lethe hold add --entity users --id 1 --reason "Tax Audit" --basis "Income Tax Act"

# List active holds
go run ./cmd/lethe hold list

# Release a hold by its ID when resolved
go run ./cmd/lethe hold release --id 1
```

### 6. Apply Retention Changes
```bash
go run ./cmd/lethe run -p examples/policy.yaml --apply
```

---

## CLI Reference

Connection strings are passed via `--db` or `DATABASE_URL` (never stored in `policy.yaml`). Every command exits non-zero on validation failures, preflight issues, guard trips, or failed batches.

| Command | Purpose |
|---|---|
| `lethe migrate [--db <url>] [--print]` | Apply embedded migrations (`lethe_holds`, `lethe_audit`) or print SQL |
| `lethe validate -p policy.yaml [--db <url>]` | Validate YAML schema and run PostgreSQL catalog/FK preflight |
| `lethe plan -p policy.yaml [--db <url>]` | Print read-only counts (`eligible`, `held`, `null trigger`, `anonymized`) |
| `lethe run -p policy.yaml [--db <url>] [--apply] [--up-to-cap] [--batch-pause 100ms] [--actor <name>]` | Execute retention policy (dry-run by default; `--apply` mutates) |
| `lethe hold add (--entity <e> [-p policy.yaml] \| [--schema <s>] --table <t>) --id <pk> --reason <r> [--basis <b>] [--until <YYYY-MM-DD\|RFC3339>] [--actor <name>]` | Place a legal hold on a record |
| `lethe hold list [--entity <e>] [--schema <s>] [--table <t>] [--all]` | List active holds (or `--all` for expired/released) |
| `lethe hold release --id <hold_id> [--actor <name>]` | Release an active hold (`released_at = now()`) |
| `lethe version` / `lethe --version` | Print the Lethe CLI version |

See [POLICY.md](POLICY.md) for the complete `policy.yaml` specification, [schema/policy.schema.json](schema/policy.schema.json) for IDE autocompletion, and [OPERATIONS.md](OPERATIONS.md) for scheduling, alerting, and partial-run recovery.

---

## Using Lethe as a Go Library

```go
pol, policyHash, err := policy.LoadFileWithHash("policy.yaml")
if err != nil {
	return err
}

pg := postgres.New(pool)
res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
	RunStart:   time.Now().UTC(),
	PolicyHash: policyHash,
	Apply:      false, // dry-run by default
})
```

---

## Required Indexes & Scale Tuning

For large tables (millions of rows), create these indexes using `CREATE INDEX CONCURRENTLY` to avoid sequential scans and long locks:

1. **Root entity trigger index:**
   ```sql
   -- For delete entities:
   CREATE INDEX CONCURRENTLY idx_users_last_activity_at ON users (last_activity_at);

   -- For anonymize entities (partial index excludes already-anonymized rows):
   CREATE INDEX CONCURRENTLY idx_tickets_closed_at_unredacted
     ON support_tickets (closed_at)
     WHERE anonymized_at IS NULL;
   ```
2. **Child & cascade foreign key indexes:**
   ```sql
   -- Every child table in `children` and every `ON DELETE CASCADE` descendant
   -- must have an index on its referencing foreign key column:
   CREATE INDEX CONCURRENTLY idx_user_sessions_user_id ON user_sessions (user_id);
   ```
   Without an index on the child FK column, `DELETE FROM child WHERE fk = ANY($1)`, `ON DELETE CASCADE`, and descendant hold checks will sequentially scan the child table on every batch.
3. **Legal holds index (managed by Lethe migrations):**
   `lethe_holds` includes the partial index `idx_lethe_holds_active_table` on `(table_schema, table_name, record_id) WHERE released_at IS NULL`.
4. **Throttling & backlog draining:**
   - Use `--batch-pause 100ms` (or `RunOptions.BatchPause`) to add a pause between committed batches and limit WAL generation / replica lag.
   - Use `--up-to-cap` to process up to `max_rows_per_run` / `max_percent_of_table` per run when working down an initial backlog.

---

## Minimum-Privilege Database Role

Run `lethe migrate` with a schema-owner/migration role during deployment, and run `lethe plan`, `lethe run`, and `lethe hold` with a dedicated least-privilege role (`lethe_runner`):

```sql
CREATE ROLE lethe_runner WITH LOGIN PASSWORD '...';

-- Schema access
GRANT USAGE ON SCHEMA public TO lethe_runner;

-- Lethe metadata & append-only audit tables (no UPDATE/DELETE/TRUNCATE on audit)
GRANT SELECT ON lethe_schema_version TO lethe_runner;
GRANT SELECT, INSERT ON lethe_audit, lethe_audit_tables TO lethe_runner;
GRANT USAGE, SELECT ON SEQUENCE lethe_audit_id_seq, lethe_audit_tables_id_seq TO lethe_runner;

-- Legal holds (add + release only; no DELETE)
GRANT SELECT, INSERT, UPDATE ON lethe_holds TO lethe_runner;
GRANT USAGE, SELECT ON SEQUENCE lethe_holds_id_seq TO lethe_runner;

-- Target tables (grant only what each entity's action requires)
GRANT SELECT, DELETE ON users, user_sessions TO lethe_runner;
GRANT SELECT, UPDATE (email, phone, name, anonymized_at) ON support_tickets TO lethe_runner;
```

> [!NOTE]
> Even if a higher-privileged role is used, Migration `004` installs `BEFORE UPDATE OR DELETE` and `BEFORE TRUNCATE` triggers on `lethe_audit` and `lethe_audit_tables` so audit rows remain append-only.

---

## Supported PostgreSQL Versions

- **Locally verified:** PostgreSQL 16 (`postgres:16-alpine`).
- **CI matrix:** PostgreSQL 15, 16, and 17 (`15-alpine`, `16-alpine`, `17-alpine`).
- **Minimum required features:** `FOR UPDATE SKIP LOCKED`, `pg_try_advisory_lock`, `COUNT(*) FILTER`, `pg_constraint` catalog inspection, and metadata-only `ALTER TABLE ... ADD COLUMN` (PostgreSQL 12+ compatible; 15–17 tested).

---

## Compatibility Promise

- **Policy File (`version: 1`):** All valid `version: 1` `policy.yaml` files remain backwards-compatible across `0.x` and `1.x` releases. Only additive optional fields may be introduced under `version: 1`; breaking schema or semantic changes require a new policy `version` (e.g. `version: 2`).
- **Go Library API:** Follows [Semantic Versioning](https://semver.org/). During `v0.x`, exported option/result structs (`engine.RunOptions`, `hold.AddParams`, `audit.Record`) may gain additive fields while preserving existing function signatures where practical; breaking public API changes after `v1.0.0` require a major version bump. Packages under `internal/` are private.
- **Database Migrations:** Embedded migrations are forward-only, additive, and safe to re-run. `lethe migrate` upgrades older Lethe schemas in place without altering existing `lethe_holds` or `lethe_audit` data, and `migrations.EnsureCompatible` refuses to run if the database schema version does not match the binary's `ExpectedSchemaVersion`.

---

## Troubleshooting

- **`[UNCOVERED_FOREIGN_KEY]` during `validate` or `run`:**
  An inbound foreign key on another table references your target table without `ON DELETE CASCADE` and is missing from `children`. Either add `{ table: <child>, fk: <col> }` to `children` in `policy.yaml` or update the FK to `ON DELETE CASCADE`.
- **`schema compatibility check failed`:**
  Run `lethe migrate` to create or upgrade `lethe_holds` and `lethe_audit`.
- **`advisory lock already held by another run`:**
  Another `lethe run --apply` is currently processing the same entity. Wait for it to finish before retrying.
- **`circuit breaker "max_rows_per_run" / "max_percent_of_table" tripped`:**
  More rows are eligible than your safety cap allows. Inspect `lethe plan` to verify the retention cutoff and `hold_if` predicate; if draining an expected backlog, pass `--up-to-cap` or raise limits in `defaults`.
- **High `NULL TRIGGER` count in `lethe plan`:**
  Rows with `trigger IS NULL` never match `< cutoff` and are skipped. Backfill or clean up null timestamps in the application if those rows should expire.

> [!WARNING]
> **Security:** `hold_if` in `policy.yaml` is incorporated as a SQL predicate in candidate queries. Treat `policy.yaml` as trusted application configuration (source-controlled / restricted CI/CD).

---

## Development & Testing

```bash
make test                               # Unit tests
go test -p 1 -count=1 ./...             # Full unit + PostgreSQL integration suite
```
