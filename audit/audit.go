package audit

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// DBTX is the minimal execution interface satisfied by both *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// Record represents a single PII-free audit entry written to lethe_audit.
type Record struct {
	RunID        uuid.UUID
	BatchNo      int
	Entity       string
	Action       string
	RowsAffected int
	RowsHeld     int
	Cutoff       time.Time
	PolicyHash   string
	DryRun       bool
	Error        *string
	StartedAt    time.Time
	FinishedAt   time.Time
}

// Write inserts a single audit record into lethe_audit.
func Write(ctx context.Context, db DBTX, rec Record) error {
	_, err := db.Exec(ctx, `
		INSERT INTO lethe_audit (
			run_id,
			batch_no,
			entity,
			action,
			rows_affected,
			rows_held,
			cutoff,
			policy_hash,
			dry_run,
			error,
			started_at,
			finished_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12
		)
	`,
		rec.RunID,
		rec.BatchNo,
		rec.Entity,
		rec.Action,
		rec.RowsAffected,
		rec.RowsHeld,
		rec.Cutoff.UTC(),
		rec.PolicyHash,
		rec.DryRun,
		rec.Error,
		rec.StartedAt.UTC(),
		rec.FinishedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("insert lethe_audit (run_id=%s, batch_no=%d, entity=%q): %w", rec.RunID, rec.BatchNo, rec.Entity, err)
	}
	return nil
}
