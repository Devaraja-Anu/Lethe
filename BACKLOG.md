# Lethe Backlog & Overlooked Items

A running list of overlooked items, edge cases, and follow-up tasks to tackle in batches.

---

Must have: correctness (Batch 1 — Done, unit and live PG integration tested)

- [x] Fix the bugs above: cascades, hold validation and month-end math, and show breaker trips in dry-run.
- [x] Close the hold race, for example by having hold add and each batch take the same per-entity lock (implemented via shared/exclusive global hold lock `0x4C484C44` in `READ COMMITTED`).
- [x] Check holds on every row that will be removed, including children and deeper descendants (physical table `(table_schema, table_name, record_id)` + Migration 002 + backfill).

Must have: provable behavior (Batch 2 — Done, unit and live PG integration tested)

- [x] Audit per table, counting child and cascaded rows (`lethe_audit_tables` + Migration 003).
- [x] Record failed and aborted runs, not only successful batches (`writeFailureAudit` in `engine/run.go`).
- [x] Log who placed or released a hold and who ran `--apply`, and protect the audit table from edits (`created_by`/`released_by`/`actor`, `--actor`/`LETHE_ACTOR`, and append-only triggers in Migration 004).

Must have: fit for real databases (Batch 3 — Done, unit and live PG integration tested)

- [x] Schema-qualified tables (`policy.SplitTableName`, `resolveTableRef`, `lethe_alt` integration test).
- [x] Explicit `--up-to-cap` mode (`RunOptions.UpToCap`, `effectiveRowCap`, multi-run backlog drain).
- [x] Proof it performs at scale: `TestHardening_MillionRows` (490k/1M rows deleted in 9.77s), required indexes documented in `README.md`, and `--batch-pause` / `RunOptions.BatchPause`.
- [x] Documented minimum-privilege database role (`lethe_runner` grants in `README.md`) and supported Postgres versions (PG 15–17 CI matrix, PG 16 locally verified).

Must have: release basics (Batch 4 — Done, unit, CLI, and live PG integration tested)

- [x] A license (`LICENSE` — MIT), tagged releases workflow (`.github/workflows/release.yml`), a changelog (`CHANGELOG.md`), `lethe version`/`--version`, and prebuilt cross-compiled binaries.
- [x] A stated compatibility promise for the policy file, Go API, and migrations (`README.md`).
- [x] CLI tests (`cmd/lethe/main_test.go`) and a short operations guide (`OPERATIONS.md`) covering scheduling, alerting, and partial-run recovery.

---

## Notes / Context

- Keep V1 invariants intact (dry-run by default, zero PII in logs/audit, `sqlsafe` identifiers, point-in-time `runStart`, atomic anonymization, FK preflight, advisory locks).
- Owner-written vs. agent-assisted boundaries in `AGENTS.md` still apply.
