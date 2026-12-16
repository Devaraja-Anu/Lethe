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
| `lethe run -p policy.yaml [--db <url>] [--apply]` | Execute retention policy (dry-run by default; `--apply` mutates) |
| `lethe hold add --entity <e> --id <pk> --reason <r> [--basis <b>] [--until <YYYY-MM-DD\|RFC3339>]` | Place a legal hold on a record |
| `lethe hold list [--entity <e>] [--all]` | List active holds (or `--all` for expired/released) |
| `lethe hold release --id <hold_id>` | Release an active hold (`released_at = now()`) |

See [POLICY.md](POLICY.md) for the complete `policy.yaml` specification and [schema/policy.schema.json](schema/policy.schema.json) for IDE autocompletion.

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

## Troubleshooting

- **`[UNCOVERED_FOREIGN_KEY]` during `validate` or `run`:**
  An inbound foreign key on another table references your target table without `ON DELETE CASCADE` and is missing from `children`. Either add `{ table: <child>, fk: <col> }` to `children` in `policy.yaml` or update the FK to `ON DELETE CASCADE`.
- **`schema compatibility check failed`:**
  Run `lethe migrate` to create or upgrade `lethe_holds` and `lethe_audit`.
- **`advisory lock already held by another run`:**
  Another `lethe run --apply` is currently processing the same entity. Wait for it to finish before retrying.
- **`circuit breaker "max_rows_per_run" / "max_percent_of_table" tripped`:**
  More rows are eligible than your safety cap allows. Inspect `lethe plan` to verify the retention cutoff and `hold_if` predicate before raising limits in `defaults`.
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
