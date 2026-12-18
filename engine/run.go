package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
)

// DefaultStatementTimeout bounds how long a single batch transaction may execute.
const DefaultStatementTimeout = 30 * time.Second

// ErrAdvisoryLockHeld is returned when another Lethe process already holds the entity lock.
var ErrAdvisoryLockHeld = adapter.ErrAdvisoryLockHeld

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
	Error        string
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

// Run executes the retention policy using the provided storage adapter.
// - Uses a single injected RunID and RunStart (UTC) across all entities in the run.
// - Increments batch_no monotonically (1, 2, ...) across entities to satisfy uq_lethe_audit_run_batch.
// - Dry-run is the default; Apply=true executes batched deletions with safety guards.
func Run(ctx context.Context, a adapter.Adapter, pol *policy.Policy, opts RunOptions) (RunResult, error) {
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

	// 1. Preflight safety check before any planning, locking, or audit writes.
	issues, err := Preflight(ctx, a, pol)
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
	var breakerErrs []error
	for _, entity := range pol.Entities {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		if !opts.Apply {
			entityStart := time.Now().UTC()

			summary, err := PlanEntity(ctx, a, entity, opts.RunStart)
			if err != nil {
				return result, fmt.Errorf("dry-run entity %q: %w", entity.Name, err)
			}

			var errPtr *string
			var errStr string
			if cbErr := CheckCircuitBreakers(pol.Defaults, summary); cbErr != nil {
				errStr = cbErr.Error()
				errPtr = &errStr
				breakerErrs = append(breakerErrs, cbErr)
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
				Error:        errPtr,
				StartedAt:    entityStart,
				FinishedAt:   time.Now().UTC(),
			}
			if err := a.WriteAudit(ctx, rec); err != nil {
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
				Error:        errStr,
			})
			result.TotalAffected += summary.Eligible
			result.TotalHeld += summary.TotalHeld()
			result.BatchesWritten = batchNo
			continue
		}

		er, err := applyEntity(ctx, a, pol.Defaults, entity, opts, &batchNo)
		if err != nil {
			return result, fmt.Errorf("apply entity %q: %w", entity.Name, err)
		}
		result.Entities = append(result.Entities, er)
		result.TotalAffected += er.RowsAffected
		result.TotalHeld += er.RowsHeld
		result.BatchesWritten = batchNo
	}

	if len(breakerErrs) > 0 {
		return result, errors.Join(breakerErrs...)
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

func applyEntity(
	ctx context.Context,
	a adapter.Adapter,
	defaults policy.Defaults,
	entity policy.EntityPolicy,
	opts RunOptions,
	batchNo *int,
) (EntityRunResult, error) {
	// 1. Acquire a session-scoped advisory lock for this entity.
	sess, err := a.BeginEntity(ctx, entity.Name)
	if err != nil {
		return EntityRunResult{}, err
	}
	defer sess.Close()

	// 2. Plan and evaluate circuit breakers before mutating any data.
	summary, err := PlanEntity(ctx, a, entity, opts.RunStart)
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
		req := adapter.BatchRequest{
			Entity:           entity,
			Cutoff:           summary.Cutoff,
			RunStart:         opts.RunStart,
			Limit:            limit,
			StatementTimeout: opts.StatementTimeout,
			RunID:            opts.RunID,
			BatchNo:          nextBatch,
			PolicyHash:       opts.PolicyHash,
			RowsHeld:         summary.TotalHeld(),
			WriteZeroAudit:   totalDeleted == 0,
		}

		var res adapter.BatchResult
		switch entity.Action {
		case policy.ActionDelete:
			res, err = sess.DeleteBatch(ctx, req)
		case policy.ActionAnonymize:
			res, err = sess.AnonymizeBatch(ctx, req)
		default:
			return EntityRunResult{}, fmt.Errorf("unsupported action %q", entity.Action)
		}
		if err != nil {
			return EntityRunResult{}, err
		}

		if res.RowsAffected > 0 || totalDeleted == 0 {
			*batchNo = nextBatch
		}
		totalDeleted += int64(res.RowsAffected)

		if res.RowsAffected < limit {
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
