package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RunOptions configures an execution of the retention engine.
// Dry-run is always the default unless Apply is explicitly set to true.
type RunOptions struct {
	RunID      uuid.UUID
	RunStart   time.Time
	PolicyHash string
	Apply      bool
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
// DRAFT FOR OWNER REVIEW:
// - Uses a single injected RunID and RunStart (UTC) across all entities in the run.
// - Increments batch_no monotonically (1, 2, ...) across entities to satisfy uq_lethe_audit_run_batch.
// - Dry-run only in Step 8; Apply=true is explicitly rejected until Step 9.
func Run(ctx context.Context, pool *pgxpool.Pool, pol *policy.Policy, opts RunOptions) (RunResult, error) {
	if opts.Apply {
		return RunResult{}, fmt.Errorf("--apply mode is not yet implemented (scheduled for Step 9)")
	}
	if opts.RunID == uuid.Nil {
		opts.RunID = uuid.New()
	}
	if opts.RunStart.IsZero() {
		opts.RunStart = time.Now().UTC()
	} else {
		opts.RunStart = opts.RunStart.UTC()
	}

	// 1. Preflight safety check before any planning or audit writes.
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
		DryRun:     true,
		Entities:   make([]EntityRunResult, 0, len(pol.Entities)),
	}

	// 2. Monotonic batch_no shared across all entities under opts.RunID.
	batchNo := 0
	for _, entity := range pol.Entities {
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
	}

	return result, nil
}
