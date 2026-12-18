package audit

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DBTX is the minimal execution interface satisfied by both *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, arguments ...any) pgx.Row
}

// TableRole identifies how a table participated in a retention batch.
type TableRole string

const (
	RoleRoot    TableRole = "root"
	RoleChild   TableRole = "child"
	RoleCascade TableRole = "cascade"
)

// TableCount records the number of rows affected in a single physical table during a batch.
type TableCount struct {
	TableSchema  string
	TableName    string
	Role         TableRole
	RowsAffected int64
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
	Actor        string
	StartedAt    time.Time
	FinishedAt   time.Time
	TableCounts  []TableCount
}

// Write inserts a single audit record into lethe_audit and any per-table counts into lethe_audit_tables.
func Write(ctx context.Context, db DBTX, rec Record) error {
	var actorPtr *string
	if rec.Actor != "" {
		a := rec.Actor
		actorPtr = &a
	}

	var auditID int64
	err := db.QueryRow(ctx, `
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
			actor,
			started_at,
			finished_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
		)
		RETURNING id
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
		actorPtr,
		rec.StartedAt.UTC(),
		rec.FinishedAt.UTC(),
	).Scan(&auditID)
	if err != nil {
		return fmt.Errorf("insert lethe_audit (run_id=%s, batch_no=%d, entity=%q): %w", rec.RunID, rec.BatchNo, rec.Entity, err)
	}

	for _, tc := range rec.TableCounts {
		if _, err := db.Exec(ctx, `
			INSERT INTO lethe_audit_tables (
				audit_id,
				table_schema,
				table_name,
				role,
				rows_affected
			) VALUES ($1, $2, $3, $4, $5)
		`, auditID, tc.TableSchema, tc.TableName, string(tc.Role), tc.RowsAffected); err != nil {
			return fmt.Errorf("insert lethe_audit_tables (audit_id=%d, table=%s.%s): %w", auditID, tc.TableSchema, tc.TableName, err)
		}
	}
	return nil
}
