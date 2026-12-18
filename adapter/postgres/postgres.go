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
	"github.com/devaraja-anu/lethe/hold"
	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/devaraja-anu/lethe/policy"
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

// ResolveHolds backfills table_schema and table_name for legacy active holds
// using the policy's entity-to-table mapping, and refuses to run if any active
// hold cannot be resolved.
func (a *Adapter) ResolveHolds(ctx context.Context, entities []policy.EntityPolicy) error {
	rows, err := a.pool.Query(ctx, `
		SELECT id, COALESCE(entity, '')
		FROM lethe_holds
		WHERE released_at IS NULL
		  AND (table_schema IS NULL OR table_name IS NULL)
		ORDER BY id ASC
	`)
	if err != nil {
		return fmt.Errorf("query unresolved active holds: %w", err)
	}

	type unresolvedHold struct {
		id     int64
		entity string
	}
	var pending []unresolvedHold
	for rows.Next() {
		var u unresolvedHold
		if err := rows.Scan(&u.id, &u.entity); err != nil {
			rows.Close()
			return fmt.Errorf("scan unresolved active hold: %w", err)
		}
		pending = append(pending, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate unresolved active holds: %w", err)
	}
	rows.Close()

	if len(pending) == 0 {
		return nil
	}

	defSchema, err := currentSchema(ctx, a.pool)
	if err != nil {
		return err
	}

	type resolvedTarget struct {
		schema string
		table  string
	}
	entityTables := make(map[string]resolvedTarget, len(entities))
	for _, e := range entities {
		s, t, _, err := resolveTableRef(ctx, a.pool, e.Table, defSchema)
		if err != nil {
			return fmt.Errorf("resolve table for entity %q: %w", e.Name, err)
		}
		entityTables[e.Name] = resolvedTarget{schema: s, table: t}
	}

	for _, u := range pending {
		target, ok := entityTables[u.entity]
		if !ok || target.table == "" {
			return fmt.Errorf("active hold #%d has unresolvable entity %q: cannot resolve physical table from policy", u.id, u.entity)
		}
		if _, err := a.pool.Exec(ctx, `
			UPDATE lethe_holds
			SET table_schema = $1, table_name = $2
			WHERE id = $3
			  AND (table_schema IS NULL OR table_name IS NULL)
		`, target.schema, target.table, u.id); err != nil {
			return fmt.Errorf("backfill active hold #%d: %w", u.id, err)
		}
	}
	return nil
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
	tx, err := s.conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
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

	// Acquire the shared global hold lock as a separate statement before selecting
	// candidates so newly committed hold.Add transactions are visible in READ COMMITTED.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1, $2)", hold.HoldLockNamespace, hold.HoldLockKey); err != nil {
		_ = tx.Rollback(context.Background())
		return nil, fmt.Errorf("acquire shared hold lock: %w", err)
	}
	return tx, nil
}

func selectBatchIDs(
	ctx context.Context,
	tx pgx.Tx,
	req adapter.BatchRequest,
	defSchema, rootSchema, rootTable, safeTable, safePK, safeTrigger, safeMarker string,
) ([]any, []descendantPath, error) {
	entity := req.Entity

	descendants, err := discoverDescendants(ctx, tx, defSchema, entity)
	if err != nil {
		return nil, nil, fmt.Errorf("discover descendants for %q: %w", entity.Name, err)
	}

	holdPredicate := ""
	if entity.HoldIf != "" {
		holdPredicate = fmt.Sprintf("AND NOT (%s)", entity.HoldIf)
	}

	markerPredicate := ""
	if safeMarker != "" {
		markerPredicate = fmt.Sprintf("AND %s IS NULL", safeMarker)
	}

	args := []any{req.Cutoff, req.RunStart, req.Limit}
	holdExistsSQL, err := buildHoldExistsExpr(safeTable, rootSchema, rootTable, entity.PrimaryKey, descendants, "$2", &args)
	if err != nil {
		return nil, nil, fmt.Errorf("build hold predicate for %q: %w", entity.Name, err)
	}

	selectSQL := fmt.Sprintf(`
		SELECT %s FROM %s
		WHERE %s IS NOT NULL
		  AND %s < $1
		  %s
		  %s
		  AND NOT %s
		ORDER BY %s ASC
		LIMIT $3
		FOR UPDATE SKIP LOCKED
	`, safePK, safeTable, safeTrigger, safeTrigger, markerPredicate, holdPredicate, holdExistsSQL, safePK)

	rows, err := tx.Query(ctx, selectSQL, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("select batch %d candidates: %w", req.BatchNo, err)
	}

	var rawIDs []any
	for rows.Next() {
		var id any
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scan batch %d id: %w", req.BatchNo, err)
		}
		rawIDs = append(rawIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("iterate batch %d rows: %w", req.BatchNo, err)
	}
	rows.Close()
	return rawIDs, descendants, nil
}

func commitBatchAudit(ctx context.Context, tx pgx.Tx, req adapter.BatchRequest, batchStart time.Time, affected int, tableCounts []audit.TableCount) error {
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
		Actor:        req.Actor,
		StartedAt:    batchStart,
		FinishedAt:   time.Now().UTC(),
		TableCounts:  tableCounts,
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

	defSchema, err := currentSchema(ctx, tx)
	if err != nil {
		return adapter.BatchResult{}, err
	}
	schema, table, safeTable, err := resolveTableRef(ctx, tx, entity.Table, defSchema)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid table %q: %w", entity.Table, err)
	}

	rawIDs, descendants, err := selectBatchIDs(ctx, tx, req, defSchema, schema, table, safeTable, safePK, safeTrigger, "")
	if err != nil {
		return adapter.BatchResult{}, err
	}

	if len(rawIDs) == 0 {
		if req.WriteZeroAudit {
			if err := commitBatchAudit(ctx, tx, req, batchStart, 0, nil); err != nil {
				return adapter.BatchResult{}, err
			}
		}
		return adapter.BatchResult{RowsAffected: 0}, nil
	}

	typedIDs := toTypedSlice(rawIDs)

	// Count ON DELETE CASCADE descendants before deleting children or parent rows.
	var cascadeCounts []audit.TableCount
	for _, d := range descendants {
		if d.Role != audit.RoleCascade {
			continue
		}
		n, err := countDescendantRows(ctx, tx, d, typedIDs)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("count cascade %s.%s batch %d: %w", d.Schema, d.Table, req.BatchNo, err)
		}
		cascadeCounts = append(cascadeCounts, audit.TableCount{
			TableSchema:  d.Schema,
			TableName:    d.Table,
			Role:         audit.RoleCascade,
			RowsAffected: n,
		})
	}

	var childCounts []audit.TableCount
	// Delete children first in the same transaction.
	for _, child := range entity.Children {
		childSchema, childTable, safeChildTable, err := resolveTableRef(ctx, tx, child.Table, defSchema)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("invalid child table %q: %w", child.Table, err)
		}
		safeFK, err := sqlsafe.Quote(child.ForeignKeyColumn)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("invalid child fk %q: %w", child.ForeignKeyColumn, err)
		}
		delChildSQL := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1)", safeChildTable, safeFK)
		childTag, err := tx.Exec(ctx, delChildSQL, typedIDs)
		if err != nil {
			return adapter.BatchResult{}, fmt.Errorf("delete child %q batch %d: %w", child.Table, req.BatchNo, err)
		}
		childCounts = append(childCounts, audit.TableCount{
			TableSchema:  childSchema,
			TableName:    childTable,
			Role:         audit.RoleChild,
			RowsAffected: childTag.RowsAffected(),
		})
	}

	// Delete parent rows.
	delParentSQL := fmt.Sprintf("DELETE FROM %s WHERE %s = ANY($1)", safeTable, safePK)
	tag, err := tx.Exec(ctx, delParentSQL, typedIDs)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("delete parent %q batch %d: %w", entity.Table, req.BatchNo, err)
	}

	deleted := int(tag.RowsAffected())
	tableCounts := make([]audit.TableCount, 0, 1+len(childCounts)+len(cascadeCounts))
	tableCounts = append(tableCounts, audit.TableCount{
		TableSchema:  schema,
		TableName:    table,
		Role:         audit.RoleRoot,
		RowsAffected: int64(deleted),
	})
	tableCounts = append(tableCounts, childCounts...)
	tableCounts = append(tableCounts, cascadeCounts...)

	if err := commitBatchAudit(ctx, tx, req, batchStart, deleted, tableCounts); err != nil {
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

	defSchema, err := currentSchema(ctx, tx)
	if err != nil {
		return adapter.BatchResult{}, err
	}
	schema, table, safeTable, err := resolveTableRef(ctx, tx, entity.Table, defSchema)
	if err != nil {
		return adapter.BatchResult{}, fmt.Errorf("invalid table %q: %w", entity.Table, err)
	}

	rawIDs, _, err := selectBatchIDs(ctx, tx, req, defSchema, schema, table, safeTable, safePK, safeTrigger, safeMarker)
	if err != nil {
		return adapter.BatchResult{}, err
	}

	if len(rawIDs) == 0 {
		if req.WriteZeroAudit {
			if err := commitBatchAudit(ctx, tx, req, batchStart, 0, nil); err != nil {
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
	tableCounts := []audit.TableCount{{
		TableSchema:  schema,
		TableName:    table,
		Role:         audit.RoleRoot,
		RowsAffected: int64(updated),
	}}
	if err := commitBatchAudit(ctx, tx, req, batchStart, updated, tableCounts); err != nil {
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
