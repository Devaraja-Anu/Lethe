package postgres

import (
	"context"
	"fmt"
	"hash/crc32"
	"sort"
	"strings"
	"time"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// letheLockNamespace is the 32-bit advisory lock namespace ("LETH").
const letheLockNamespace int32 = 0x4C455448

// Adapter implements adapter.Adapter backed by a PostgreSQL pgxpool.Pool.
type Adapter struct {
	pool *pgxpool.Pool
}

// New constructs a PostgreSQL adapter wrapping pool.
func New(pool *pgxpool.Pool) *Adapter {
	return &Adapter{pool: pool}
}

// WriteAudit persists a single PII-free audit record into lethe_audit.
func (a *Adapter) WriteAudit(ctx context.Context, rec audit.Record) error {
	return audit.Write(ctx, a.pool, rec)
}

// BeginEntity acquires a dedicated connection and a session advisory lock for entityName.
func (a *Adapter) BeginEntity(ctx context.Context, entityName string) (adapter.EntitySession, error) {
	conn, err := a.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection: %w", err)
	}

	lockKey := entityLockKey(entityName)
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2)", letheLockNamespace, lockKey).Scan(&locked); err != nil {
		conn.Release()
		return nil, fmt.Errorf("acquire advisory lock: %w", err)
	}
	if !locked {
		conn.Release()
		return nil, fmt.Errorf("%w: entity %q", adapter.ErrAdvisoryLockHeld, entityName)
	}

	return &entitySession{
		conn:    conn,
		lockKey: lockKey,
	}, nil
}

func entityLockKey(entityName string) int32 {
	return int32(crc32.ChecksumIEEE([]byte(entityName)))
}

type entitySession struct {
	conn    *pgxpool.Conn
	lockKey int32
}

func (s *entitySession) Close() error {
	if s.conn == nil {
		return nil
	}
	unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1, $2)", letheLockNamespace, s.lockKey)
	s.conn.Release()
	s.conn = nil
	return err
}

func (s *entitySession) beginBatchTx(ctx context.Context, req adapter.BatchRequest) (pgx.Tx, error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin batch %d tx: %w", req.BatchNo, err)
	}

	timeoutMs := req.StatementTimeout.Milliseconds()
	if timeoutMs < 1 {
		timeoutMs = 1
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", fmt.Sprintf("%d", timeoutMs)); err != nil {
		_ = tx.Rollback(context.Background())
		return nil, fmt.Errorf("set statement_timeout: %w", err)
	}
	return tx, nil
}

func selectBatchIDs(
	ctx context.Context,
	tx pgx.Tx,
	req adapter.BatchRequest,
	safeTable, safePK, safeTrigger, safeMarker string,
) ([]any, error) {
	entity := req.Entity

	holdPredicate := ""
	if entity.HoldIf != "" {
		holdPredicate = fmt.Sprintf("AND NOT (%s)", entity.HoldIf)
	}

	markerPredicate := ""
	if safeMarker != "" {
		markerPredicate = fmt.Sprintf("AND %s IS NULL", safeMarker)
	}

	selectSQL := fmt.Sprintf(`
		SELECT %s FROM %s
		WHERE %s IS NOT NULL
		  AND %s < $1
		  %s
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
	`, safePK, safeTable, safeTrigger, safeTrigger, markerPredicate, holdPredicate, safeTable, safePK, safePK)

	rows, err := tx.Query(ctx, selectSQL, req.Cutoff, entity.Name, req.RunStart, req.Limit)
	if err != nil {
		return nil, fmt.Errorf("select batch %d candidates: %w", req.BatchNo, err)
	}

	var rawIDs []any
	for rows.Next() {
		var id any
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan batch %d id: %w", req.BatchNo, err)
		}
		rawIDs = append(rawIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate batch %d rows: %w", req.BatchNo, err)
	}
	rows.Close()
	return rawIDs, nil
}

func commitBatchAudit(ctx context.Context, tx pgx.Tx, req adapter.BatchRequest, batchStart time.Time, affected int) error {
	rec := audit.Record{
		RunID:        req.RunID,
		BatchNo:      req.BatchNo,
		Entity:       req.Entity.Name,
		Action:       string(req.Entity.Action),
		RowsAffected: affected,
		RowsHeld:     int(req.RowsHeld),
		Cutoff:       req.Cutoff,
		PolicyHash:   req.PolicyHash,
		DryRun:       false,
		StartedAt:    batchStart,
		FinishedAt:   time.Now().UTC(),
	}
	if err := audit.Write(ctx, tx, rec); err != nil {
		return fmt.Errorf("write audit batch %d: %w", req.BatchNo, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit batch %d: %w", req.BatchNo, err)
	}
	return nil
}

func (s *entitySession) DeleteBatch(ctx context.Context, req adapter.BatchRequest) (adapter.BatchResult, error) {
	batchStart := time.Now().UTC()
	entity := req.Entity

	safeTable, err := sqlsafe.Quote(entity.Table)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid table %q: %w", entity.Table, err)
	}
	safePK, err := sqlsafe.Quote(entity.PrimaryKey)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid primary_key %q: %w", entity.PrimaryKey, err)
	}
	safeTrigger, err := sqlsafe.Quote(entity.Trigger)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid trigger %q: %w", entity.Trigger, err)
	}

	tx, err := s.beginBatchTx(ctx, req)
	if err != nil {
		return adapter.BatchResult{}, err
	}
	defer tx.Rollback(context.Background())

	rawIDs, err := selectBatchIDs(ctx, tx, req, safeTable, safePK, safeTrigger, "")
	if err != nil {
		return adapter.BatchResult{}, err
	}

	if len(rawIDs) == 0 {
		if req.WriteZeroAudit {
			if err := commitBatchAudit(ctx, tx, req, batchStart, 0); err != nil {
				return adapter.BatchResult{}, err
			}
		}
		return adapter.BatchResult{RowsAffected: 0}, nil
	}

	typedIDs := toTypedSlice(rawIDs)

	// Delete children first in the same transaction.
	for _, child := range entity.Children {
		safeChildTable, err := sqlsafe.Quote(child.Table)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("invalid child table %q: %w", child.Table, err)
		}
		safeFK, err := sqlsafe.Quote(child.ForeignKeyColumn)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("invalid child fk %q: %w", child.ForeignKeyColumn, err)
		}
		delChildSQL := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1)", safeChildTable, safeFK)
		if _, err := tx.Exec(ctx, delChildSQL, typedIDs); err != nil {
			return adapter.BatchResult{}, fmt.Errorf("delete child %q batch %d: %w", child.Table, req.BatchNo, err)
		}
	}

	// Delete parent rows.
	delParentSQL := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1)", safeTable, safePK)
	tag, err := tx.Exec(ctx, delParentSQL, typedIDs)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("delete parent %q batch %d: %w", entity.Table, req.BatchNo, err)
	}

	deleted := int(tag.RowsAffected())
	if err := commitBatchAudit(ctx, tx, req, batchStart, deleted); err != nil {
		return adapter.BatchResult{}, err
	}

	return adapter.BatchResult{RowsAffected: deleted}, nil
}

func (s *entitySession) AnonymizeBatch(ctx context.Context, req adapter.BatchRequest) (adapter.BatchResult, error) {
	batchStart := time.Now().UTC()
	entity := req.Entity

	if entity.AnonymizedMarker == "" {
		return adapter.BatchResult{}, fmt.Errorf("anonymized_marker is required for entity %q", entity.Name)
	}
	if len(entity.Anonymize) == 0 {
		return adapter.BatchResult{}, fmt.Errorf("anonymize map is required for entity %q", entity.Name)
	}

	safeTable, err := sqlsafe.Quote(entity.Table)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid table %q: %w", entity.Table, err)
	}
	safePK, err := sqlsafe.Quote(entity.PrimaryKey)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid primary_key %q: %w", entity.PrimaryKey, err)
	}
	safeTrigger, err := sqlsafe.Quote(entity.Trigger)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid trigger %q: %w", entity.Trigger, err)
	}
	safeMarker, err := sqlsafe.Quote(entity.AnonymizedMarker)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid anonymized_marker %q: %w", entity.AnonymizedMarker, err)
	}

	tx, err := s.beginBatchTx(ctx, req)
	if err != nil {
		return adapter.BatchResult{}, err
	}
	defer tx.Rollback(context.Background())

	rawIDs, err := selectBatchIDs(ctx, tx, req, safeTable, safePK, safeTrigger, safeMarker)
	if err != nil {
		return adapter.BatchResult{}, err
	}

	if len(rawIDs) == 0 {
		if req.WriteZeroAudit {
			if err := commitBatchAudit(ctx, tx, req, batchStart, 0); err != nil {
				return adapter.BatchResult{}, err
			}
		}
		return adapter.BatchResult{RowsAffected: 0}, nil
	}

	typedIDs := toTypedSlice(rawIDs)

	// Build deterministic, parameterized SET clauses and update anonymized_marker atomically.
	cols := make([]string, 0, len(entity.Anonymize))
	for col := range entity.Anonymize {
		cols = append(cols, col)
	}
	sort.Strings(cols)

	args := make([]any, 0, 1+len(cols))
	args = append(args, typedIDs) // $1

	setClauses := make([]string, 0, len(cols)+1)
	for _, col := range cols {
		safeCol, err := sqlsafe.Quote(col)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("invalid anonymize column %q: %w", col, err)
		}
		val := entity.Anonymize[col]
		if val == nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = NULL", safeCol))
			continue
		}

		args = append(args, *val)
		paramIdx := len(args)
		if strings.Contains(*val, "{id}") {
			setClauses = append(setClauses, fmt.Sprintf("%s = replace($%d, '{id}', %s::text)", safeCol, paramIdx, safePK))
		} else {
			setClauses = append(setClauses, fmt.Sprintf("%s = $%d", safeCol, paramIdx))
		}
	}
	setClauses = append(setClauses, fmt.Sprintf("%s = now()", safeMarker))

	updateSQL := fmt.Sprintf("UPDATE %s SET %s WHERE %s = ANY($1) AND %s IS NULL",
		safeTable, strings.Join(setClauses, ", "), safePK, safeMarker)

	tag, err := tx.Exec(ctx, updateSQL, args...)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("anonymize %q batch %d: %w", entity.Table, req.BatchNo, err)
	}

	updated := int(tag.RowsAffected())
	if err := commitBatchAudit(ctx, tx, req, batchStart, updated); err != nil {
		return adapter.BatchResult{}, err
	}

	return adapter.BatchResult{RowsAffected: updated}, nil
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
