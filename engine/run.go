package engine

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"time"

	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// letheLockNamespace is the 32-bit advisory lock namespace ("LETH").
	letheLockNamespace int32 = 0x4C455448

	// DefaultStatementTimeout bounds how long a single batch transaction may execute.
	DefaultStatementTimeout = 30 * time.Second
)

// ErrAdvisoryLockHeld is returned when another Lethe process already holds the entity lock.
var ErrAdvisoryLockHeld = errors.New("advisory lock already held by another run")

// CircuitBreakerError is returned when a pre-mutation or in-flight safety cap trips.
type CircuitBreakerError struct {
	Entity   string
	Rule     string
	Eligible int64
	Limit    int64
}

func (e *CircuitBreakerError) Error() string {
	return fmt.Sprintf("circuit breaker %q tripped for entity %q: eligible=%d exceeds limit=%d",
		e.Rule, e.Entity, e.Eligible, e.Limit)
}

// RunOptions configures an execution of the retention engine.
// Dry-run is always the default unless Apply is explicitly set to true.
type RunOptions struct {
	RunID            uuid.UUID
	RunStart         time.Time
	PolicyHash       string
	Apply            bool
	StatementTimeout time.Duration
}

// EntityRunResult captures the outcome of processing a single entity.
type EntityRunResult struct {
	EntityName   string
	TableName    string
	Action       policy.Action
	Cutoff       time.Time
	RowsAffected int64
	RowsHeld     int64
	BatchNo      int
}

// RunResult summarizes an entire retention run across all configured entities.
type RunResult struct {
	RunID          uuid.UUID
	RunStart       time.Time
	PolicyHash     string
	DryRun         bool
	Entities       []EntityRunResult
	TotalAffected  int64
	TotalHeld      int64
	BatchesWritten int
}

// PreflightError is returned when Run aborts due to schema or FK preflight issues.
type PreflightError struct {
	Issues []Issue
}

func (e *PreflightError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "preflight check failed with %d issue(s):", len(e.Issues))
	for _, issue := range e.Issues {
		fmt.Fprintf(&b, "\n  - %s", issue.String())
	}
	return b.String()
}

// Run executes the retention policy against PostgreSQL.
// - Uses a single injected RunID and RunStart (UTC) across all entities in the run.
// - Increments batch_no monotonically (1, 2, ...) across entities to satisfy uq_lethe_audit_run_batch.
// - Dry-run is the default; Apply=true executes batched deletions with safety guards (Step 9).
func Run(ctx context.Context, pool *pgxpool.Pool, pol *policy.Policy, opts RunOptions) (RunResult, error) {
	if opts.RunID == uuid.Nil {
		opts.RunID = uuid.New()
	}
	if opts.RunStart.IsZero() {
		opts.RunStart = time.Now().UTC()
	} else {
		opts.RunStart = opts.RunStart.UTC()
	}
	if opts.StatementTimeout <= 0 {
		opts.StatementTimeout = DefaultStatementTimeout
	}

	if opts.Apply {
		for _, e := range pol.Entities {
			if e.Action == policy.ActionAnonymize {
				return RunResult{}, fmt.Errorf("--apply for action %q (entity %q) is not yet implemented (scheduled for Step 11)", e.Action, e.Name)
			}
		}
	}

	// 1. Preflight safety check before any planning, locking, or audit writes.
	issues, err := Preflight(ctx, pool, pol)
	if err != nil {
		return RunResult{}, fmt.Errorf("preflight check failed: %w", err)
	}
	if len(issues) > 0 {
		return RunResult{}, &PreflightError{Issues: issues}
	}

	result := RunResult{
		RunID:      opts.RunID,
		RunStart:   opts.RunStart,
		PolicyHash: opts.PolicyHash,
		DryRun:     !opts.Apply,
		Entities:   make([]EntityRunResult, 0, len(pol.Entities)),
	}

	// 2. Monotonic batch_no shared across all entities under opts.RunID.
	batchNo := 0
	for _, entity := range pol.Entities {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		if !opts.Apply {
			entityStart := time.Now().UTC()

			summary, err := PlanEntity(ctx, pool, entity, opts.RunStart)
			if err != nil {
				return result, fmt.Errorf("dry-run entity %q: %w", entity.Name, err)
			}

			batchNo++
			rec := audit.Record{
				RunID:        opts.RunID,
				BatchNo:      batchNo,
				Entity:       entity.Name,
				Action:       string(entity.Action),
				RowsAffected: int(summary.Eligible),
				RowsHeld:     int(summary.TotalHeld()),
				Cutoff:       summary.Cutoff,
				PolicyHash:   opts.PolicyHash,
				DryRun:       true,
				StartedAt:    entityStart,
				FinishedAt:   time.Now().UTC(),
			}
			if err := audit.Write(ctx, pool, rec); err != nil {
				return result, fmt.Errorf("write audit for entity %q: %w", entity.Name, err)
			}

			result.Entities = append(result.Entities, EntityRunResult{
				EntityName:   entity.Name,
				TableName:    entity.Table,
				Action:       entity.Action,
				Cutoff:       summary.Cutoff,
				RowsAffected: summary.Eligible,
				RowsHeld:     summary.TotalHeld(),
				BatchNo:      batchNo,
			})
			result.TotalAffected += summary.Eligible
			result.TotalHeld += summary.TotalHeld()
			result.BatchesWritten = batchNo
			continue
		}

		er, err := applyDeleteEntity(ctx, pool, pol.Defaults, entity, opts, &batchNo)
		if err != nil {
			return result, fmt.Errorf("apply entity %q: %w", entity.Name, err)
		}
		result.Entities = append(result.Entities, er)
		result.TotalAffected += er.RowsAffected
		result.TotalHeld += er.RowsHeld
		result.BatchesWritten = batchNo
	}

	return result, nil
}

// CheckCircuitBreakers verifies that planned eligible rows do not exceed configured safety caps.
func CheckCircuitBreakers(defaults policy.Defaults, summary EntitySummary) error {
	if defaults.MaxRowsPerRun > 0 && summary.Eligible > int64(defaults.MaxRowsPerRun) {
		return &CircuitBreakerError{
			Entity:   summary.EntityName,
			Rule:     "max_rows_per_run",
			Eligible: summary.Eligible,
			Limit:    int64(defaults.MaxRowsPerRun),
		}
	}
	if defaults.MaxPercentOfTable > 0 && summary.TotalRows > 0 {
		// Cross-multiply to avoid float rounding: eligible/total > maxPct/100
		if summary.Eligible*100 > int64(defaults.MaxPercentOfTable)*summary.TotalRows {
			allowedRows := (int64(defaults.MaxPercentOfTable) * summary.TotalRows) / 100
			return &CircuitBreakerError{
				Entity:   summary.EntityName,
				Rule:     "max_percent_of_table",
				Eligible: summary.Eligible,
				Limit:    allowedRows,
			}
		}
	}
	return nil
}

func resolveBatchSize(defaults policy.Defaults, entity policy.EntityPolicy) int {
	if entity.BatchSize != nil && *entity.BatchSize > 0 {
		return *entity.BatchSize
	}
	if defaults.BatchSize > 0 {
		return defaults.BatchSize
	}
	return policy.DefaultBatchSize
}

func entityLockKey(entityName string) int32 {
	return int32(crc32.ChecksumIEEE([]byte(entityName)))
}

func applyDeleteEntity(
	ctx context.Context,
	pool *pgxpool.Pool,
	defaults policy.Defaults,
	entity policy.EntityPolicy,
	opts RunOptions,
	batchNo *int,
) (EntityRunResult, error) {
	// 1. Acquire a dedicated connection for the session advisory lock.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return EntityRunResult{}, fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()

	lockKey := entityLockKey(entity.Name)
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2)", letheLockNamespace, lockKey).Scan(&locked); err != nil {
		return EntityRunResult{}, fmt.Errorf("acquire advisory lock: %w", err)
	}
	if !locked {
		return EntityRunResult{}, fmt.Errorf("%w: entity %q", ErrAdvisoryLockHeld, entity.Name)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1, $2)", letheLockNamespace, lockKey)
	}()

	// 2. Plan and evaluate circuit breakers before mutating any data.
	summary, err := PlanEntity(ctx, pool, entity, opts.RunStart)
	if err != nil {
		return EntityRunResult{}, err
	}
	if err := CheckCircuitBreakers(defaults, summary); err != nil {
		return EntityRunResult{}, err
	}

	batchSize := resolveBatchSize(defaults, entity)
	var totalDeleted int64

	// 3. Batched delete loop: each batch commits in its own transaction.
	for {
		if err := ctx.Err(); err != nil {
			return EntityRunResult{}, err
		}

		// Defense-in-depth check against max_rows_per_run during the loop.
		remainingCap := 0
		if defaults.MaxRowsPerRun > 0 {
			rem := int64(defaults.MaxRowsPerRun) - totalDeleted
			if rem <= 0 {
				break
			}
			if rem < int64(batchSize) {
				remainingCap = int(rem)
			}
		}
		limit := batchSize
		if remainingCap > 0 {
			limit = remainingCap
		}

		nextBatch := *batchNo + 1
		deleted, err := processDeleteBatch(
			ctx, conn, entity, summary.Cutoff, opts.RunStart,
			limit, opts.StatementTimeout, opts.RunID, nextBatch, opts.PolicyHash,
			summary.TotalHeld(), totalDeleted == 0,
		)
		if err != nil {
			return EntityRunResult{}, err
		}

		if deleted > 0 || totalDeleted == 0 {
			*batchNo = nextBatch
		}
		totalDeleted += int64(deleted)

		if deleted < limit {
			break
		}
	}

	return EntityRunResult{
		EntityName:   entity.Name,
		TableName:    entity.Table,
		Action:       entity.Action,
		Cutoff:       summary.Cutoff,
		RowsAffected: totalDeleted,
		RowsHeld:     summary.TotalHeld(),
		BatchNo:      *batchNo,
	}, nil
}

func processDeleteBatch(
	ctx context.Context,
	conn *pgxpool.Conn,
	entity policy.EntityPolicy,
	cutoff, runStart time.Time,
	limit int,
	statementTimeout time.Duration,
	runID uuid.UUID,
	batchNo int,
	policyHash string,
	rowsHeld int64,
	writeZeroAudit bool,
) (int, error) {
	batchStart := time.Now().UTC()

	safeTable, err := sqlsafe.Quote(entity.Table)
	if err != nil {
		return 0, fmt.Errorf("invalid table %q: %w", entity.Table, err)
	}
	safePK, err := sqlsafe.Quote(entity.PrimaryKey)
	if err != nil {
		return 0, fmt.Errorf("invalid primary_key %q: %w", entity.PrimaryKey, err)
	}
	safeTrigger, err := sqlsafe.Quote(entity.Trigger)
	if err != nil {
		return 0, fmt.Errorf("invalid trigger %q: %w", entity.Trigger, err)
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin batch %d tx: %w", batchNo, err)
	}
	defer tx.Rollback(context.Background())

	timeoutMs := statementTimeout.Milliseconds()
	if timeoutMs < 1 {
		timeoutMs = 1
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", fmt.Sprintf("%d", timeoutMs)); err != nil {
		return 0, fmt.Errorf("set statement_timeout: %w", err)
	}

	holdPredicate := ""
	if entity.HoldIf != "" {
		holdPredicate = fmt.Sprintf("AND NOT (%s)", entity.HoldIf)
	}

	selectSQL := fmt.Sprintf(`
		SELECT %s FROM %s
		WHERE %s IS NOT NULL
		  AND %s < $1
		  %s
		  AND NOT EXISTS (
		    SELECT 1 FROM lethe_holds h
		    WHERE h.entity = $2
		      AND h.record_id = %s.%s::text
		      AND h.released_at IS NULL
		      AND (h.until IS NULL OR h.until > $3)
		  )
		ORDER BY %s ASC
		LIMIT $4
		FOR UPDATE SKIP LOCKED
	`, safePK, safeTable, safeTrigger, safeTrigger, holdPredicate, safeTable, safePK, safePK)

	rows, err := tx.Query(ctx, selectSQL, cutoff, entity.Name, runStart, limit)
	if err != nil {
		return 0, fmt.Errorf("select batch %d candidates: %w", batchNo, err)
	}

	var rawIDs []any
	for rows.Next() {
		var id any
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan batch %d id: %w", batchNo, err)
		}
		rawIDs = append(rawIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate batch %d rows: %w", batchNo, err)
	}
	rows.Close()

	if len(rawIDs) == 0 {
		if writeZeroAudit {
			rec := audit.Record{
				RunID:        runID,
				BatchNo:      batchNo,
				Entity:       entity.Name,
				Action:       string(entity.Action),
				RowsAffected: 0,
				RowsHeld:     int(rowsHeld),
				Cutoff:       cutoff,
				PolicyHash:   policyHash,
				DryRun:       false,
				StartedAt:    batchStart,
				FinishedAt:   time.Now().UTC(),
			}
			if err := audit.Write(ctx, tx, rec); err != nil {
				return 0, fmt.Errorf("write zero-row audit batch %d: %w", batchNo, err)
			}
			if err := tx.Commit(ctx); err != nil {
				return 0, fmt.Errorf("commit zero-row batch %d: %w", batchNo, err)
			}
		}
		return 0, nil
	}

	typedIDs := toTypedSlice(rawIDs)

	// Delete children first in the same transaction.
	for _, child := range entity.Children {
		safeChildTable, err := sqlsafe.Quote(child.Table)
		if err != nil {
			return 0, fmt.Errorf("invalid child table %q: %w", child.Table, err)
		}
		safeFK, err := sqlsafe.Quote(child.ForeignKeyColumn)
		if err != nil {
			return 0, fmt.Errorf("invalid child fk %q: %w", child.ForeignKeyColumn, err)
		}
		delChildSQL := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1)", safeChildTable, safeFK)
		if _, err := tx.Exec(ctx, delChildSQL, typedIDs); err != nil {
			return 0, fmt.Errorf("delete child %q batch %d: %w", child.Table, batchNo, err)
		}
	}

	// Delete parent rows.
	delParentSQL := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1)", safeTable, safePK)
	tag, err := tx.Exec(ctx, delParentSQL, typedIDs)
	if err != nil {
		return 0, fmt.Errorf("delete parent %q batch %d: %w", entity.Table, batchNo, err)
	}

	deleted := int(tag.RowsAffected())

	rec := audit.Record{
		RunID:        runID,
		BatchNo:      batchNo,
		Entity:       entity.Name,
		Action:       string(entity.Action),
		RowsAffected: deleted,
		RowsHeld:     int(rowsHeld),
		Cutoff:       cutoff,
		PolicyHash:   policyHash,
		DryRun:       false,
		StartedAt:    batchStart,
		FinishedAt:   time.Now().UTC(),
	}
	if err := audit.Write(ctx, tx, rec); err != nil {
		return 0, fmt.Errorf("write audit batch %d: %w", batchNo, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit batch %d: %w", batchNo, err)
	}

	return deleted, nil
}

func toTypedSlice(vals []any) any {
	if len(vals) == 0 {
		return nil
	}
	switch vals[0].(type) {
	case int64:
		s := make([]int64, len(vals))
		for i, v := range vals {
			s[i] = v.(int64)
		}
		return s
	case int32:
		s := make([]int32, len(vals))
		for i, v := range vals {
			s[i] = v.(int32)
		}
		return s
	case string:
		s := make([]string, len(vals))
		for i, v := range vals {
			s[i] = v.(string)
		}
		return s
	case [16]byte:
		s := make([][16]byte, len(vals))
		for i, v := range vals {
			s[i] = v.([16]byte)
		}
		return s
	default:
		return vals
	}
}
