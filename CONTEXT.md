# Lethe Project Context & Continuity Log

This file records the current state of the repository, key architectural decisions, completed work, and active tasks. When starting a new conversation or agent session, read this file first to resume immediately without redundant discovery.

---

## 1. Project Overview & Mission

- **Project:** Lethe (safe, auditable data retention for Go & PostgreSQL).
- **Core Action:** Batched, transactional deletion (`delete`) and redaction (`anonymize`) of expired rows under the DPDP Act, 2023 / DPDP Rules, 2025.
- **Invariants:**
  1. Dry-run by default (`--apply` required to mutate).
  2. Zero PII in logs or `lethe_audit`.
  3. No string-concatenated SQL; strictly parameterized values with identifiers quoted via `internal/sqlsafe`.
  4. Point-in-time consistency via a single UTC `runStart` parameter.
  5. Atomic anonymization (marker column updated in the exact same `UPDATE` as redacted fields).
  6. Foreign key preflight checks against `pg_constraint`.
  7. Advisory locking per entity (`0x4C455448`, CRC32 hash).

---

## 2. Division of Labor (`steps.md`)

Per contributor guidelines, the project owner hand-writes high-risk core components:
- **Human-Written (H):**
  - Batch loop & transaction logic (`FOR UPDATE SKIP LOCKED`).
  - `internal/sqlsafe` identifier validation & quoting.
  - Safety guards (circuit breakers, statement timeouts, advisory locks).
  - Policy schema design & decision functions.
  - Adapter interface extraction.
- **Agent-Assisted (AI):**
  - Boilerplate, test scaffolding, and fixtures.
  - Adversarial reviews (identifying edge cases, deadlocks, leaked rows, race conditions).
  - Documentation, schema definitions, and tooling configs.
  - CLI routing and argument wiring.
- **Rule:** The agent must **never** make changes to code or architecture without explicit human permission.

---

## 3. Completed Milestones

### Step 0: Setup, Fixtures & Tooling (Completed)
- **Dependencies:** Configured in `go.mod` (Go 1.26+, `pgx/v5`, `goccy/go-yaml`, `google/uuid`).
- **Postgres Migrations:** [migrations/001_create_lethe_tables.sql](file:///C:/Programming/Projects/Lethe/migrations/001_create_lethe_tables.sql) (`lethe_holds` with active partial index + `lethe_audit`).
- **Test Schema & Fixtures:** 
  - [testdata/schema.sql](file:///C:/Programming/Projects/Lethe/testdata/schema.sql): Parents, children (cascade vs restrict FKs), nullable triggers, and composite PKs.
  - [testdata/fixtures.sql](file:///C:/Programming/Projects/Lethe/testdata/fixtures.sql): Expired users, active users, active/expired/released holds, and already-anonymized records.
- **Developer Experience & Policy Documentation:**
  - [POLICY.md](file:///C:/Programming/Projects/Lethe/POLICY.md): Comprehensive developer guide for `policy.yaml`.
  - [schema/policy.schema.json](file:///C:/Programming/Projects/Lethe/schema/policy.schema.json): JSON Schema Draft-07 for IDE autocomplete & validation.
  - [examples/policy.yaml](file:///C:/Programming/Projects/Lethe/examples/policy.yaml): Richly commented reference starter template.
- **Task Runner:** Standardized on [Makefile](file:///C:/Programming/Projects/Lethe/Makefile). Removed redundant PowerShell scripts.

### Step 1: Throwaway Spike (Completed)
- **Standalone Spike:** Implemented in [cmd/spike/cmd.go](file:///C:/Programming/Projects/Lethe/cmd/spike/cmd.go).
- **Verified Mechanics:**
  - `FOR UPDATE SKIP LOCKED` candidate selection and locking in ascending PK order.
  - Child-first cascading deletion (`DELETE FROM user_sessions WHERE user_id = ANY($ids)`).
  - Parent deletion (`DELETE FROM users WHERE id = ANY($ids)`).
  - Resumable batch loop committing per iteration with immediate deferred rollback cleanup (`defer tx.Rollback(ctx)` inside `processBatch`).
  - Point-in-time consistency with single `runStart` UTC timestamp.
  - Successfully verified against edge cases in `testdata/fixtures.sql` (active holds, future holds, expired holds, released holds, KYC predicate, and NULL triggers).

### Step 2: Safe Identifiers (`internal/sqlsafe`) (Completed)
- **Implementation:** [internal/sqlsafe/sqlsafe.go](file:///C:/Programming/Projects/Lethe/internal/sqlsafe/sqlsafe.go).
  - `Validate(s)`: Rejects empty strings, strings exceeding 63 bytes (`NAMEDATALEN - 1`), and non-alphanumeric characters outside `^[a-zA-Z_][a-zA-Z0-9_]*$`.
  - `Quote(s)`: Sanitizes single identifiers using `pgx.Identifier{s}.Sanitize()`.
  - `QuoteQualified(parts...)`: Validates each segment and formats multi-part identifiers (e.g. `"public"."users"`).
- **Adversarial Test Suite:** [internal/sqlsafe/sqlsafe_test.go](file:///C:/Programming/Projects/Lethe/internal/sqlsafe/sqlsafe_test.go).
  - 48 subtests passing in 0.4s.
  - Tested SQL injection vectors, double/single quote breakouts, comment delimiters, null bytes, control characters, unicode homoglyphs, and 63/64-byte boundaries.

### Step 3: Policy Types, Parser & Validation (Completed)
- **Implementation:** Package [policy](file:///C:/Programming/Projects/Lethe/policy).
  - [policy/types.go](file:///C:/Programming/Projects/Lethe/policy/types.go): `Policy`, `Defaults`, `EntityPolicy` (aliased as `Entity`), `Child`, and `Action`. Replaced terse `FK` with descriptive `ForeignKeyColumn`.
  - [policy/parser.go](file:///C:/Programming/Projects/Lethe/policy/parser.go): `Load(io.Reader)` and `LoadFile(path)` with strict YAML parsing (`yaml.DisallowUnknownField()`) and line-numbered formatting.
  - [policy/validate.go](file:///C:/Programming/Projects/Lethe/policy/validate.go): Comprehensive semantic validation covering single PK enforcement, identifier validation, retention format checks, template token checks, and action-specific rules.
  - [policy/errors.go](file:///C:/Programming/Projects/Lethe/policy/errors.go): Context-aware breadcrumb formatting (`entity '...' -> field '...'`) and multi-error aggregation.
- **Unit & Adversarial Tests:** [policy/policy_test.go](file:///C:/Programming/Projects/Lethe/policy/policy_test.go).
  - Tests loading `examples/policy.yaml`, strict rejection of unknown fields/typos with line numbers, composite primary key rejections, SQL injection vectors, template tokens, action conflicts, and multi-error aggregation. All passing.

### Step 4: Retention Duration and Cutoff (Completed)
- **Implementation:** [policy/retention.go](file:///C:/Programming/Projects/Lethe/policy/retention.go).
  - `Retention{Years, Months, Days}`: Calendar-aware duration avoiding nanosecond float drift (ADR 2).
  - `ParseRetention(s)`: Parses strictly positive durations with 'y', 'm', 'd' units; rejects zeros, negatives, units outside [dmy], whitespace, and compound units.
  - `Cutoff(runStart, retention)` / `retention.Cutoff(runStart)`: Computes point-in-time boundary via `runStart.AddDate(-Years, -Months, -Days)`.
  - `EntityPolicy.RetentionDuration()`: Helper method to retrieve parsed `Retention`.
  - Wired into `policy.Validate()` to replace regex validation with semantic parsing.
- **Unit & Boundary Tests:** [policy/retention_test.go](file:///C:/Programming/Projects/Lethe/policy/retention_test.go).
  - Complete coverage of valid/invalid inputs, String round-tripping, leap years (Feb 29), month-end normalizations (e.g. March 31 -> March 2, May 31 -> May 1), and timezone preservation. All passing.

---

### Step 5: Embedded Migrations and Owned Tables (Completed)
- **Schema & Tables:**
  - [migrations/001_create_lethe_tables.sql](file:///C:/Programming/Projects/Lethe/migrations/001_create_lethe_tables.sql): Updated `lethe_audit` with `batch_no` and unique constraint `uq_lethe_audit_run_batch (run_id, batch_no)` alongside `lethe_holds` with active partial index.
- **Embedded Runner:**
  - [migrations/migrations.go](file:///C:/Programming/Projects/Lethe/migrations/migrations.go): Compile-time embedding via `//go:embed *.sql`.
  - Session-level advisory lock `pg_advisory_lock(0x4C455448, 0)` acquired on a dedicated connection to guard migrations.
  - Automatic `lethe_schema_version` bootstrap and transactional sequential execution.
  - `EnsureCompatible(ctx, pool)` enforces schema compliance, returning descriptive `ErrSchemaMismatch` if unmigrated or outdated.
  - `Print(io.Writer)` formats and dumps embedded SQL for dry-run inspection without database connections.
- **CLI Subcommand:**
  - [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go): Added CLI entrypoint with `lethe migrate [--db <url>] [--print]` using stdlib `flag` and `log/slog`.
- **Tests:**
  - [migrations/migrations_test.go](file:///C:/Programming/Projects/Lethe/migrations/migrations_test.go): Unit tests for loader/printer and full lifecycle integration test (fresh DB migration, idempotency re-run, version verification, constraint validation).

---

### Step 6: Classification Function and Retention Summary (Plan Mode) (Completed)
- **Pure Classification:**
  - [engine/classify.go](file:///C:/Programming/Projects/Lethe/engine/classify.go): Pure, deterministic `Classify(facts, cutoff) -> (Disposition, Reason)` function.
  - Returns `DispositionProcess` or `DispositionSkip` with reason codes: `EXPIRED`, `HELD_BY_ROW`, `HELD_BY_RULE`, `NULL_TRIGGER`, `ALREADY_ANONYMIZED`, `NOT_YET_EXPIRED`.
- **Retention Summary Query:**
  - [engine/plan.go](file:///C:/Programming/Projects/Lethe/engine/plan.go): Single-pass classification using PostgreSQL `COUNT(*) FILTER (WHERE ...)`. Computes `RetentionSummary` across all configured entities with point-in-time `runStart`.
- **Differential & Adversarial Tests:**
  - [engine/classify_test.go](file:///C:/Programming/Projects/Lethe/engine/classify_test.go): Unit tests covering all precedence rules, boundary timestamps (exact, -1µs, +1µs), and hold interactions.
  - [engine/differential_test.go](file:///C:/Programming/Projects/Lethe/engine/differential_test.go): Differential test proving SQL classification counts and candidate IDs match `Classify()` across every fixture row in real PostgreSQL.
- **CLI Subcommand:**
  - [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go): Added `lethe plan [-p policy.yaml] [--db <url>]` command with tabular breakdown by entity and summary totals.

---

### Step 7: Preflight Checks and `lethe validate` (Completed)
- **Schema & FK Preflight:**
  - [engine/preflight.go](file:///C:/Programming/Projects/Lethe/engine/preflight.go): `Preflight` and `PreflightEntity` returning structured `[]Issue` diagnostics.
  - Inspects `pg_catalog` (`pg_class`, `pg_namespace`, `pg_attribute`, `pg_type`, `pg_index`) to verify table existence, single-column PK match, `timestamp`/`timestamptz` types for `trigger` and `anonymized_marker`, `anonymize` target column existence and nullability, and `children` table/FK column existence.
  - Inspects `pg_constraint` (`contype = 'f'`) for inbound foreign keys on delete entities; blocks any FK lacking `ON DELETE CASCADE` (`confdeltype = 'c'`) and not declared in `children`, naming the offending constraint.
- **CLI Subcommand:**
  - [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go): Wired `lethe validate [-p policy.yaml] [--db <url>]` with non-zero exit on validation or preflight issues.
- **Tests:**
  - [engine/preflight_test.go](file:///C:/Programming/Projects/Lethe/engine/preflight_test.go): Unit and PostgreSQL integration tests covering `RESTRICT` FK rejection, `CASCADE` + `children` coverage, `anonymize` nullability, missing tables/columns, non-timestamp trigger/marker, and composite PK rejection.

---

### Step 8: Dry-Run End-to-End and Audit Writes (Completed)
- **Policy Hashing:**
  - [policy/parser.go](file:///C:/Programming/Projects/Lethe/policy/parser.go): Added `LoadFileWithHash(path)` returning the validated policy and SHA-256 hex digest of raw policy bytes.
- **Audit Writer:**
  - [audit/audit.go](file:///C:/Programming/Projects/Lethe/audit/audit.go): Added `DBTX` interface (satisfied by `*pgxpool.Pool` and `pgx.Tx`), `Record`, and `Write` inserting PII-free rows into `lethe_audit`.
- **Dry-Run Engine:**
  - [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go): Added `Run(ctx, pool, pol, RunOptions)` threading injected `RunID` (UUID), single UTC `RunStart`, `PolicyHash`, and monotonic `batch_no` across entities (`uq_lethe_audit_run_batch`). Enforces `Preflight` before writing `dry_run = true` audit rows and rejects `Apply: true` until Step 9.
- **CLI Subcommand:**
  - [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go): Wired `lethe run [-p policy.yaml] [--db <url>] [--apply]` (dry-run by default, non-zero exit on any failure).
- **Tests:**
  - [engine/run_test.go](file:///C:/Programming/Projects/Lethe/engine/run_test.go): Unit and PostgreSQL integration tests verifying `dry_run = true` audit rows, `policy_hash`, zero target table mutations, and preflight abort behavior.

---

### Step 9: Real Delete with Safety Guards (Completed)
- **Implementation:** [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go), [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go).
  - Session advisory lock per entity (`pg_try_advisory_lock(0x4C455448, crc32(entity_name))`) on a dedicated connection (`pool.Acquire`) with `ErrAdvisoryLockHeld` and `context.Background()`-backed deferred unlock.
  - Pre-mutation circuit breakers (`CheckCircuitBreakers`): `max_rows_per_run` and integer cross-multiplied `max_percent_of_table`, plus in-loop `remainingCap` defense-in-depth.
  - Batched `FOR UPDATE SKIP LOCKED` loop deleting `children` first, then parent, and writing a `dry_run = false` `lethe_audit` row inside each batch transaction.
  - Transaction-local `statement_timeout` (`SELECT set_config('statement_timeout', $1, true)`) and `ctx.Err()` / `signal.NotifyContext` cancellation handling.
- **Tests:** [engine/run_test.go](file:///C:/Programming/Projects/Lethe/engine/run_test.go).
  - Unit tests for `CheckCircuitBreakers` and rejecting `--apply` for `anonymize` until Step 11.
  - Integration tests (`TestRun_ApplyDelete_Integration`) proving `max_rows_per_run`, `max_percent_of_table`, advisory lock contention, end-to-end apply delete + post-run invariant, `statement_timeout` (`57014`) rollback, and context cancellation rollback + advisory lock release.

---

### Step 10: Extract the Adapter Interface (Completed)
- **Interface & Types:** [adapter/adapter.go](file:///C:/Programming/Projects/Lethe/adapter/adapter.go).
  - Defined `Adapter` (`PreflightEntity`, `PlanEntity`, `WriteAudit`, `BeginEntity`) and `EntitySession` (`DeleteBatch`, `Close`), plus `BatchRequest`, `BatchResult`, `Issue`/`IssueKind`, `EntitySummary`/`RetentionSummary`, and `ErrAdvisoryLockHeld`.
- **PostgreSQL Implementation:** [adapter/postgres/](file:///C:/Programming/Projects/Lethe/adapter/postgres).
  - Isolated all `pgx` / `pgxpool` / `pgconn` and `sqlsafe` SQL logic in [adapter/postgres/postgres.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/postgres.go), [adapter/postgres/plan.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/plan.go), and [adapter/postgres/preflight.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/preflight.go).
  - Moved PostgreSQL integration tests (`TestDifferential_PlanMatchesClassify`, `TestPreflight_Integration`, `TestRun_DryRunAndAudit_Integration`, `TestRun_ApplyDelete_Integration`) to `adapter/postgres/`.
- **Engine & CLI:**
  - Updated [engine/plan.go](file:///C:/Programming/Projects/Lethe/engine/plan.go), [engine/preflight.go](file:///C:/Programming/Projects/Lethe/engine/preflight.go), [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go), and [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go) to depend on `adapter.Adapter` with zero `pgx` imports in `engine/`.
  - Added fake-adapter unit tests (`TestRun_Orchestration_FakeAdapter`) in [engine/run_test.go](file:///C:/Programming/Projects/Lethe/engine/run_test.go).

---

### Step 11: The `anonymize` Action (Completed)
- **Interface & Engine:** [adapter/adapter.go](file:///C:/Programming/Projects/Lethe/adapter/adapter.go), [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go).
  - Added `AnonymizeBatch` to `adapter.EntitySession` and generalized `applyEntity` to dispatch `ActionDelete` and `ActionAnonymize` through the shared advisory lock, circuit breaker, `remainingCap`, and cancellation guards.
- **PostgreSQL Implementation:** [adapter/postgres/postgres.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/postgres.go).
  - Implemented `AnonymizeBatch` with `AND <anonymized_marker> IS NULL` candidate selection (`FOR UPDATE SKIP LOCKED`), parameterized `SET` clauses supporting `NULL`, string literals, and `{id}` interpolation (`replace($n, '{id}', <pk>::text)`), and atomic `<anonymized_marker> = now()` in the same `UPDATE` statement + in-transaction `lethe_audit` write.
- **Tests:** [engine/run_test.go](file:///C:/Programming/Projects/Lethe/engine/run_test.go), [adapter/postgres/run_test.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/run_test.go).
  - Added `TestRun_ApplyAnonymize_FakeAdapter` and `TestRun_ApplyAnonymize_Integration` verifying `{id}` interpolation, `NULL` redaction, untouched unexpired/held/already-anonymized rows, and second-run idempotency.

---

### Step 12: Legal Hold CLI (`lethe hold`) (Completed)
- **Package `hold/`:** [hold/hold.go](file:///C:/Programming/Projects/Lethe/hold/hold.go).
  - Implemented `Hold`, `Status(now)` (`ACTIVE` / `EXPIRED` / `RELEASED`), `ParseUntil` (`YYYY-MM-DD` / `RFC3339`, strictly future UTC), `Add`, `List` (active-only by default or `IncludeInactive`, with optional `Entity` filter), and `Release` (`ErrHoldNotFound` / `ErrHoldAlreadyReleased`).
- **CLI Subcommands:** [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go).
  - Wired `lethe hold add`, `lethe hold list`, and `lethe hold release` with `migrations.EnsureCompatible` checks and tabular output.
- **Tests:** [hold/hold_test.go](file:///C:/Programming/Projects/Lethe/hold/hold_test.go).
  - Added unit tests (`TestParseUntil`, `TestHoldStatus`) and PostgreSQL integration tests (`TestHold_Integration`) verifying `Add`/`List`/`Release` and end-to-end hold protection + release with `engine.PlanEntity`.

---

### Step 13: Hardening Tests (Completed)
- **Hardening Suite:** [adapter/postgres/hardening_test.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/hardening_test.go).
  - `TestHardening_ConcurrentRuns`: Verifies two concurrent `engine.Run` goroutines on the same entity result in 1 winner and 1 `ErrAdvisoryLockHeld` with zero double-processing.
  - `TestHardening_CrashAndResume`: Simulates mid-run cancellation after 3 committed batches (`300` rows) on a `1,000+` row dataset and verifies a resumed run finishes all remaining eligible rows cleanly.
  - `TestHardening_ScaleAndExplainAnalyze`: Seeds `100,000` rows + `5,000` holds, verifies `EXPLAIN (ANALYZE, BUFFERS)` index usage on `lethe_holds` (`idx_lethe_holds_active`), and deletes `45,000` eligible rows in bounded time (`~3s`).
  - `TestHardening_PostRunInvariant`: Verifies in SQL after `--apply` that zero non-held expired rows remain unprocessed for both `delete` (`users`) and `anonymize` (`support_tickets`).

---

### Step 14: Dogfooding, Documentation & Polish (Completed)
- **Documentation:** [README.md](file:///C:/Programming/Projects/Lethe/README.md).
  - Added project overview, "Not Legal Advice" notice, safety guarantees, 15-minute quickstart, CLI reference, Go library usage snippet, and troubleshooting guide.
- **CLI Polish:** [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go).
  - Updated `lethe --help` with `DATABASE_URL` and exit code documentation; verified `migrate`, `plan`, and `hold list` end-to-end against PostgreSQL.

### Post-V1 Batch 1: Correctness Fixes (Completed)
- **Month-End Math:** [policy/retention.go](file:///C:/Programming/Projects/Lethe/policy/retention.go) clamps day-of-month in UTC after subtracting years/months before subtracting days.
- **Dry-Run Circuit Breakers:** [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go), [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go) evaluate `CheckCircuitBreakers` in dry-run, record breaker errors in `lethe_audit.error`, evaluate remaining entities, and exit non-zero with `CircuitBreakerError`.
- **Physical-Table Holds & Migration 002:** [migrations/002_holds_physical_table.sql](file:///C:/Programming/Projects/Lethe/migrations/002_holds_physical_table.sql) adds `table_schema`, `table_name`, nullable `entity`, and `idx_lethe_holds_active_table`; `ExpectedSchemaVersion` bumped to `2`.
- **Hold Locking, Validation & Backfill:** [hold/hold.go](file:///C:/Programming/Projects/Lethe/hold/hold.go) acquires `pg_advisory_xact_lock(0x4C484C44, 1)` with `lock_timeout` in `READ COMMITTED` and verifies target record existence; [adapter/postgres/postgres.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/postgres.go) takes `pg_advisory_xact_lock_shared(0x4C484C44, 1)` in `READ COMMITTED` per batch and implements `ResolveHolds` backfill/refusal.
- **Cascade Preflight & Descendant Holds:** [adapter/postgres/descendants.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/descendants.go), [adapter/postgres/preflight.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/preflight.go), [adapter/postgres/plan.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/plan.go) traverse `ON DELETE CASCADE` and `children` edges for transitive FK preflight and descendant hold protection.

### Post-V1 Batch 2: Provable Behavior (Completed)
- **Per-Table Audit Counts (Migration 003):** [migrations/003_audit_table_counts.sql](file:///C:/Programming/Projects/Lethe/migrations/003_audit_table_counts.sql), [audit/audit.go](file:///C:/Programming/Projects/Lethe/audit/audit.go), [adapter/postgres/descendants.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/descendants.go), [adapter/postgres/postgres.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/postgres.go) record `root`, `child`, and `ON DELETE CASCADE` (`cascade`) row counts into `lethe_audit_tables` inside each batch transaction.
- **Failed & Aborted Run Auditing:** [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go) records error rows in `lethe_audit` for preflight failures (`_preflight`), lock contention, circuit breaker trips, batch failures, and context cancellations using a detached timeout context.
- **Actor Attribution & Append-Only Audit (Migration 004):** [migrations/004_actor_and_append_only_audit.sql](file:///C:/Programming/Projects/Lethe/migrations/004_actor_and_append_only_audit.sql), [hold/hold.go](file:///C:/Programming/Projects/Lethe/hold/hold.go), [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go) add `created_by`/`released_by` on `lethe_holds`, `actor` on `lethe_audit` (`--actor`, `LETHE_ACTOR`, OS user), and `BEFORE UPDATE OR DELETE` / `BEFORE TRUNCATE` append-only triggers on `lethe_audit` and `lethe_audit_tables` (`ExpectedSchemaVersion = 4`).

### Post-V1 Batch 3: Fit for Real Databases (Completed)
- **Schema-Qualified Tables:** [policy/validate.go](file:///C:/Programming/Projects/Lethe/policy/validate.go) (`SplitTableName`), [schema/policy.schema.json](file:///C:/Programming/Projects/Lethe/schema/policy.schema.json), [adapter/postgres/descendants.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/descendants.go) (`resolveTableRef`), [adapter/postgres/plan.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/plan.go), [adapter/postgres/preflight.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/preflight.go), [adapter/postgres/postgres.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/postgres.go), and [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go) support `<schema>.<table>` references across preflight, planning, holds, and batch execution.
- **Backlog Drain (`--up-to-cap`):** [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go) (`RunOptions.UpToCap`, `effectiveRowCap`) and [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go) allow processing up to `min(max_rows_per_run, max_percent_of_table)` without aborting.
- **Scale Proof & Batch Pause:** [engine/run.go](file:///C:/Programming/Projects/Lethe/engine/run.go) (`RunOptions.BatchPause`, `--batch-pause`), [adapter/postgres/hardening_test.go](file:///C:/Programming/Projects/Lethe/adapter/postgres/hardening_test.go) (`TestHardening_MillionRows` — 490,000 of 1,000,000 rows deleted in 9.77s), and [README.md](file:///C:/Programming/Projects/Lethe/README.md) (Required Indexes & Scale Tuning).
- **Least-Privilege Role & PG Matrix:** [README.md](file:///C:/Programming/Projects/Lethe/README.md) documents `lethe_runner` minimum grants and supported PostgreSQL versions (15–17); [.github/workflows/ci.yml](file:///C:/Programming/Projects/Lethe/.github/workflows/ci.yml) runs against `15-alpine`, `16-alpine`, and `17-alpine`.

### Post-V1 Batch 4: Release Basics (Completed)
- **License, Changelog & Release Automation:** [LICENSE](file:///C:/Programming/Projects/Lethe/LICENSE) (MIT), [CHANGELOG.md](file:///C:/Programming/Projects/Lethe/CHANGELOG.md), [.github/workflows/release.yml](file:///C:/Programming/Projects/Lethe/.github/workflows/release.yml) (cross-compiled binaries + `checksums.txt` on `v*.*.*` tags), and `lethe version` / `--version` in [cmd/lethe/main.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main.go).
- **Compatibility Promise:** [README.md](file:///C:/Programming/Projects/Lethe/README.md) states backwards-compatibility guarantees for `version: 1` policies, SemVer Go API, and forward-only migrations.
- **CLI Tests & Operations Guide:** [cmd/lethe/main_test.go](file:///C:/Programming/Projects/Lethe/cmd/lethe/main_test.go) (offline + live PostgreSQL CLI tests) and [OPERATIONS.md](file:///C:/Programming/Projects/Lethe/OPERATIONS.md) (scheduling, alerting, and partial-run recovery).

---

## 4. Current Status: All Post-V1 Batches (1–4) Complete

- Batches 1–4 are complete and pass all unit, CLI, and live PostgreSQL integration tests (`go test -p 1 -count=1 ./...`).
- Ready to tag a release (e.g. `git tag v0.2.0`) when desired.

---

## 5. Architecture Decisions Log (Summary of `decisions.md`)

- **ADR 1 (Anonymization Idempotency):** Marker column (`anonymized_at TIMESTAMPTZ`) updated in the same atomic `UPDATE` statement; candidate query includes `AND <marker> IS NULL`.
- **ADR 2 (Retention Arithmetic):** Dedicated struct `Retention{Years, Months, Days}` using Go's `AddDate(-y, -m, -d)` to avoid leap-year and variable-month drift.
- **ADR 3 (Point-in-Time Consistency):** Go computes single UTC `runStart` at initialization, passed as parameter for both retention cutoff and hold expiry checks.
- **ADR 4 (Active Holds Partial Index):** Partial index on `lethe_holds (entity, record_id) WHERE released_at IS NULL` for microsecond `NOT EXISTS` checks.
- **ADR 5 (Advisory Locking Scheme):** 2-argument integer form: `pg_try_advisory_lock(0x4C455448, crc32(entity_name))`.
- **ADR 6 (Dependency Selection):** `pgx/v5`, `goccy/go-yaml` (strict mode), `google/uuid`, stdlib `flag` and `log/slog`.
- **Documentation Strategy:** Single, curated [decisions.md](file:///C:/Programming/Projects/Lethe/decisions.md) in the project root to eliminate process bloat.

---

## 6. Quick Commands

```bash
make db-up         # Start Postgres test container
make migrate       # Run lethe_holds and lethe_audit migrations
make fixtures      # Seed test schema and edge-case fixtures
make test          # Run unit tests
make test-integration # Run real Postgres integration tests
```
