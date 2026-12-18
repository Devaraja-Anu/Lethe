# Changelog

All notable changes to Lethe are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **Per-table audit counts (`lethe_audit_tables`):** Migration `003` records `root`, `child`, and `ON DELETE CASCADE` (`cascade`) row counts per batch.
- **Failed & aborted run auditing:** Preflight errors, lock contention, circuit breaker trips, batch errors, and cancellations are persisted to `lethe_audit`.
- **Actor attribution & append-only audit:** Migration `004` adds `actor` to `lethe_audit`, `created_by`/`released_by` to `lethe_holds`, `--actor` / `LETHE_ACTOR` support, and `BEFORE UPDATE OR DELETE` / `BEFORE TRUNCATE` triggers on `lethe_audit` and `lethe_audit_tables`.
- **Schema-qualified tables:** `<schema>.<table>` support across policy validation, preflight, planning, holds, and batch execution.
- **Backlog draining & throttling:** `--up-to-cap` (`RunOptions.UpToCap`) and `--batch-pause` (`RunOptions.BatchPause`).
- **Physical-table holds & cascade safety:** Migration `002` (`table_schema`, `table_name`), two-tier hold locking (`0x4C484C44`) in `READ COMMITTED`, recursive cascade preflight, and descendant hold protection.
- **Scale & operations:** 1,000,000-row scale benchmark, documented required indexes, minimum-privilege `lethe_runner` role, and PostgreSQL 15–17 CI matrix.
- **Release tooling:** MIT `LICENSE`, `lethe version` / `--version`, and automated release workflow for prebuilt binaries.

### Fixed
- Calendar-clamped month-end retention cutoff arithmetic in UTC.
- Dry-run circuit breaker evaluation and reporting.
- Subquery aliasing for schema-qualified tables in `PlanEntity`.

## [0.1.0] - V1 Core Engine

### Added
- Declarative YAML policy parser (`policy.yaml`) with strict field checking, JSON Schema, and `internal/sqlsafe` identifier validation.
- Embedded forward-only PostgreSQL migrations (`lethe_holds`, `lethe_audit`, `lethe_schema_version`).
- Read-only `plan` classification (`Classify`) and `validate` (`pg_constraint` FK preflight).
- Dry-run by default `run`, batched `FOR UPDATE SKIP LOCKED` `delete` and atomic `anonymize` (`--apply`), advisory locking, circuit breakers, and `statement_timeout`.
- Legal hold management CLI (`lethe hold add|list|release`).
