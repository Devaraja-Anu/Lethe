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

Must have: fit for real databases

Schema-qualified tables, since it only looks in current_schema() today.
A way to work through a large backlog. Currently, exceeding max_rows_per_run aborts every run, so offer an explicit "process up to the cap" mode.
Proof it performs at scale: test on millions of rows, document the required indexes and add a pause between batches to limit database load and replica lag.
A documented minimum-privilege database role and a tested list of supported Postgres versions.

Must have: release basics

A license, tagged releases, a changelog and prebuilt binaries.
A stated compatibility promise for the policy file, Go API and migrations.
CLI tests and a short operations guide covering scheduling, alerting and what to do after a partial run.

---

## Notes / Context

- Keep V1 invariants intact (dry-run by default, zero PII in logs/audit, `sqlsafe` identifiers, point-in-time `runStart`, atomic anonymization, FK preflight, advisory locks).
- Owner-written vs. agent-assisted boundaries in `AGENTS.md` still apply.
