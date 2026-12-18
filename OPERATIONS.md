# Lethe Operations Guide

This guide covers scheduling, alerting, and recovering from partial runs in production.

---

## 1. Scheduling

Lethe is a batch CLI, not a daemon. Run it on a schedule via `cron`, systemd timers, or a Kubernetes `CronJob`:

- **Prevent overlapping jobs:** Set `concurrencyPolicy: Forbid` in Kubernetes (or `flock` in cron). Lethe also enforces a per-entity session advisory lock (`pg_try_advisory_lock`) as a second line of defense.
- **Keep dry-run in CI:** Run `lethe validate -p policy.yaml` and `lethe plan -p policy.yaml` in CI whenever `policy.yaml` changes.
- **Throttle production runs:** Use `--batch-pause 100ms` to limit WAL spikes and replica lag, and `--actor <job-name>` (or `LETHE_ACTOR`) to attribute every run in `lethe_audit`.
- **Drain large initial backlogs:** Use `--up-to-cap` so each scheduled run processes up to `min(max_rows_per_run, max_percent_of_table%)` rows cleanly without tripping the circuit breaker.

Example Kubernetes `CronJob` command:

```bash
lethe run -p /etc/lethe/policy.yaml --apply --batch-pause 100ms --actor k8s-lethe-cron
```

---

## 2. Alerting

Alert on **both** process exit codes and `lethe_audit` error rows:

1. **Non-zero CLI exit code:** Any preflight failure, circuit breaker trip, advisory lock contention, or batch error exits non-zero.
2. **Audit errors (`lethe_audit.error IS NOT NULL`):**
   ```sql
   SELECT run_id, batch_no, entity, action, actor, error, finished_at
   FROM lethe_audit
   WHERE error IS NOT NULL
     AND finished_at > now() - INTERVAL '24 hours'
   ORDER BY finished_at DESC;
   ```
3. **Missing scheduled runs:** Alert if `MAX(finished_at)` in `lethe_audit` where `dry_run = false` is older than your schedule interval + grace window.
4. **High `NULL TRIGGER` count:** Check `lethe plan` output periodically; rows with `trigger IS NULL` never expire.

---

## 3. Recovering After a Partial Run

Every Lethe batch commits in its own transaction (`FOR UPDATE SKIP LOCKED`), so a partial run is **safe by design**:
- Previously committed batches are permanently recorded in `lethe_audit` and `lethe_audit_tables`.
- The interrupted or failed batch rolled back cleanly.
- `engine.Run` writes a failure/abort row (`error IS NOT NULL`) to `lethe_audit` and releases the entity advisory lock.

### Recovery Steps

1. **Inspect the failure:**
   ```sql
   SELECT run_id, batch_no, entity, rows_affected, error, started_at, finished_at
   FROM lethe_audit
   ORDER BY id DESC
   LIMIT 20;
   ```
2. **Resolve the cause:**
   - **Circuit breaker tripped:** Verify counts with `lethe plan -p policy.yaml`. If expected (e.g., an initial backlog), re-run with `--up-to-cap` or adjust `defaults` in `policy.yaml`.
   - **Statement timeout (`SQLSTATE 57014`):** Check for missing indexes on the root `trigger` column or child FK columns (see [README.md](README.md#required-indexes--scale-tuning)), or reduce `batch_size`.
   - **Advisory lock contention:** Wait for the active `lethe run` to finish before retrying.
3. **Resume cleanly:**
   Run `lethe plan -p policy.yaml` to confirm remaining eligible rows, then re-run `lethe run -p policy.yaml --apply`. Already-deleted or already-anonymized (`<anonymized_marker> IS NOT NULL`) rows are automatically skipped.
