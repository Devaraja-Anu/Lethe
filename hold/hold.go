package hold

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// HoldLockNamespace is the 32-bit advisory lock namespace ("LHLD") for coordinating
	// legal hold insertions against active retention batches.
	HoldLockNamespace int32 = 0x4C484C44

	// HoldLockKey is the global hold lock key within HoldLockNamespace.
	HoldLockKey int32 = 1

	// DefaultHoldLockTimeout bounds how long hold.Add waits for in-flight batches.
	DefaultHoldLockTimeout = 5 * time.Second
)

var (
	// ErrHoldNotFound is returned when no hold exists with the requested ID.
	ErrHoldNotFound = errors.New("hold not found")

	// ErrHoldAlreadyReleased is returned when attempting to release an already-released hold.
	ErrHoldAlreadyReleased = errors.New("hold already released")

	// ErrRecordNotFound is returned when the target record does not exist in the target table.
	ErrRecordNotFound = errors.New("target record not found")
)

// Status represents the lifecycle state of a legal hold at a point in time.
type Status string

const (
	StatusActive   Status = "ACTIVE"
	StatusExpired  Status = "EXPIRED"
	StatusReleased Status = "RELEASED"
)

// Hold mirrors a row in lethe_holds.
type Hold struct {
	ID          int64
	Entity      *string
	TableSchema string
	TableName   string
	RecordID    string
	Reason      string
	Basis       *string
	Until       *time.Time
	CreatedAt   time.Time
	CreatedBy   *string
	ReleasedAt  *time.Time
	ReleasedBy  *string
}

// Status computes whether the hold is active, expired, or released at now.
func (h Hold) Status(now time.Time) Status {
	if h.ReleasedAt != nil {
		return StatusReleased
	}
	if h.Until != nil && !h.Until.After(now) {
		return StatusExpired
	}
	return StatusActive
}

// ParseUntil parses an optional --until flag value (YYYY-MM-DD or RFC3339) in UTC
// and rejects timestamps that are not strictly in the future relative to now.
func ParseUntil(raw string, now time.Time) (*time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	var parsed time.Time
	var err error
	if strings.ContainsAny(trimmed, "Tt ") {
		parsed, err = time.Parse(time.RFC3339, trimmed)
	} else {
		parsed, err = time.Parse("2006-01-02", trimmed)
	}
	if err != nil {
		return nil, fmt.Errorf("invalid --until %q: expected YYYY-MM-DD or RFC3339 timestamp: %w", raw, err)
	}

	utc := parsed.UTC()
	if !utc.After(now.UTC()) {
		return nil, fmt.Errorf("--until %s must be in the future", utc.Format(time.RFC3339))
	}
	return &utc, nil
}

// AddParams configures a new legal hold insertion.
type AddParams struct {
	Entity      string
	TableSchema string
	TableName   string
	PrimaryKey  string
	RecordID    string
	Reason      string
	Basis       string
	Until       *time.Time
	Actor       string
	LockTimeout time.Duration
}

// Add inserts a new legal hold into lethe_holds under the global exclusive hold lock,
// verifying the target table and record exist before committing.
func Add(ctx context.Context, pool *pgxpool.Pool, p AddParams) (Hold, error) {
	entity := strings.TrimSpace(p.Entity)
	tableSchema := strings.TrimSpace(p.TableSchema)
	tableName := strings.TrimSpace(p.TableName)
	pkCol := strings.TrimSpace(p.PrimaryKey)
	recordID := strings.TrimSpace(p.RecordID)
	reason := strings.TrimSpace(p.Reason)

	if tableName == "" {
		return Hold{}, fmt.Errorf("table_name is required")
	}
	if err := sqlsafe.Validate(tableName); err != nil {
		return Hold{}, fmt.Errorf("invalid table_name %q: %w", tableName, err)
	}
	if tableSchema != "" {
		if err := sqlsafe.Validate(tableSchema); err != nil {
			return Hold{}, fmt.Errorf("invalid table_schema %q: %w", tableSchema, err)
		}
	}
	if pkCol != "" {
		if err := sqlsafe.Validate(pkCol); err != nil {
			return Hold{}, fmt.Errorf("invalid primary_key %q: %w", pkCol, err)
		}
	}
	if recordID == "" {
		return Hold{}, fmt.Errorf("record_id is required")
	}
	if reason == "" {
		return Hold{}, fmt.Errorf("reason is required")
	}

	var entityPtr *string
	if entity != "" {
		entityPtr = &entity
	}

	var basisPtr *string
	if b := strings.TrimSpace(p.Basis); b != "" {
		basisPtr = &b
	}

	var actorPtr *string
	if a := strings.TrimSpace(p.Actor); a != "" {
		actorPtr = &a
	}

	var untilPtr *time.Time
	if p.Until != nil {
		u := p.Until.UTC()
		if !u.After(time.Now().UTC()) {
			return Hold{}, fmt.Errorf("until %s must be in the future", u.Format(time.RFC3339))
		}
		untilPtr = &u
	}

	lockTimeout := p.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = DefaultHoldLockTimeout
	}
	lockTimeoutMs := lockTimeout.Milliseconds()
	if lockTimeoutMs < 1 {
		lockTimeoutMs = 1
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Hold{}, fmt.Errorf("begin hold tx: %w", err)
	}
	defer tx.Rollback(context.Background())

	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", fmt.Sprintf("%d", lockTimeoutMs)); err != nil {
		return Hold{}, fmt.Errorf("set lock_timeout: %w", err)
	}

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", HoldLockNamespace, HoldLockKey); err != nil {
		return Hold{}, fmt.Errorf("acquire exclusive hold lock: %w", err)
	}

	if tableSchema == "" {
		if err := tx.QueryRow(ctx, "SELECT current_schema()").Scan(&tableSchema); err != nil {
			return Hold{}, fmt.Errorf("resolve current_schema: %w", err)
		}
		if err := sqlsafe.Validate(tableSchema); err != nil {
			return Hold{}, fmt.Errorf("invalid resolved schema %q: %w", tableSchema, err)
		}
	}

	var tableOID uint32
	err = tx.QueryRow(ctx, `
		SELECT c.oid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		  AND c.relname = $2
		  AND c.relkind IN ('r', 'p')
	`, tableSchema, tableName).Scan(&tableOID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("table %s.%s does not exist", tableSchema, tableName)
	}
	if err != nil {
		return Hold{}, fmt.Errorf("lookup table %s.%s: %w", tableSchema, tableName, err)
	}

	if pkCol == "" {
		pkRows, err := tx.Query(ctx, `
			SELECT a.attname
			FROM pg_index i
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
			WHERE i.indrelid = $1
			  AND i.indisprimary
			ORDER BY array_position(i.indkey, a.attnum)
		`, tableOID)
		if err != nil {
			return Hold{}, fmt.Errorf("lookup primary key for %s.%s: %w", tableSchema, tableName, err)
		}
		var pkCols []string
		for pkRows.Next() {
			var col string
			if err := pkRows.Scan(&col); err != nil {
				pkRows.Close()
				return Hold{}, fmt.Errorf("scan primary key for %s.%s: %w", tableSchema, tableName, err)
			}
			pkCols = append(pkCols, col)
		}
		if err := pkRows.Err(); err != nil {
			pkRows.Close()
			return Hold{}, fmt.Errorf("iterate primary key for %s.%s: %w", tableSchema, tableName, err)
		}
		pkRows.Close()

		if len(pkCols) == 0 {
			return Hold{}, fmt.Errorf("table %s.%s has no primary key", tableSchema, tableName)
		}
		if len(pkCols) > 1 {
			return Hold{}, fmt.Errorf("table %s.%s has a composite primary key (%s); holds require a single-column primary key", tableSchema, tableName, strings.Join(pkCols, ", "))
		}
		pkCol = pkCols[0]
		if err := sqlsafe.Validate(pkCol); err != nil {
			return Hold{}, fmt.Errorf("invalid primary key %q on %s.%s: %w", pkCol, tableSchema, tableName, err)
		}
	}

	safeQualifiedTable, err := sqlsafe.QuoteQualified(tableSchema, tableName)
	if err != nil {
		return Hold{}, err
	}
	safePK, err := sqlsafe.Quote(pkCol)
	if err != nil {
		return Hold{}, err
	}

	var exists bool
	existsSQL := fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s WHERE %s::text = $1)", safeQualifiedTable, safePK)
	if err := tx.QueryRow(ctx, existsSQL, recordID).Scan(&exists); err != nil {
		return Hold{}, fmt.Errorf("verify record %q in %s.%s: %w", recordID, tableSchema, tableName, err)
	}
	if !exists {
		return Hold{}, fmt.Errorf("%w: record %q does not exist in %s.%s", ErrRecordNotFound, recordID, tableSchema, tableName)
	}

	var h Hold
	err = tx.QueryRow(ctx, `
		INSERT INTO lethe_holds (entity, table_schema, table_name, record_id, reason, basis, until, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, entity, COALESCE(table_schema, ''), COALESCE(table_name, ''), record_id, reason, basis, until, created_at, created_by, released_at, released_by
	`, entityPtr, tableSchema, tableName, recordID, reason, basisPtr, untilPtr, actorPtr).Scan(
		&h.ID, &h.Entity, &h.TableSchema, &h.TableName, &h.RecordID, &h.Reason, &h.Basis, &h.Until, &h.CreatedAt, &h.CreatedBy, &h.ReleasedAt, &h.ReleasedBy,
	)
	if err != nil {
		return Hold{}, fmt.Errorf("insert lethe_holds: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Hold{}, fmt.Errorf("commit hold: %w", err)
	}
	return h, nil
}

// ListFilter controls which holds are returned by List.
type ListFilter struct {
	Entity          string
	TableSchema     string
	TableName       string
	IncludeInactive bool
	Now             time.Time
}

// List queries legal holds from lethe_holds ordered by ID ascending.
func List(ctx context.Context, pool *pgxpool.Pool, f ListFilter) ([]Hold, error) {
	now := f.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var conditions []string
	var args []any

	if entity := strings.TrimSpace(f.Entity); entity != "" {
		args = append(args, entity)
		conditions = append(conditions, fmt.Sprintf("entity = $%d", len(args)))
	}
	if schema := strings.TrimSpace(f.TableSchema); schema != "" {
		args = append(args, schema)
		conditions = append(conditions, fmt.Sprintf("table_schema = $%d", len(args)))
	}
	if table := strings.TrimSpace(f.TableName); table != "" {
		args = append(args, table)
		conditions = append(conditions, fmt.Sprintf("table_name = $%d", len(args)))
	}

	if !f.IncludeInactive {
		args = append(args, now)
		conditions = append(conditions, fmt.Sprintf("released_at IS NULL AND (until IS NULL OR until > $%d)", len(args)))
	}

	query := `
		SELECT id, entity, COALESCE(table_schema, ''), COALESCE(table_name, ''), record_id, reason, basis, until, created_at, created_by, released_at, released_by
		FROM lethe_holds
	`
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY id ASC"

	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query lethe_holds: %w", err)
	}
	defer rows.Close()

	var holds []Hold
	for rows.Next() {
		var h Hold
		if err := rows.Scan(
			&h.ID, &h.Entity, &h.TableSchema, &h.TableName, &h.RecordID, &h.Reason, &h.Basis, &h.Until, &h.CreatedAt, &h.CreatedBy, &h.ReleasedAt, &h.ReleasedBy,
		); err != nil {
			return nil, fmt.Errorf("scan lethe_holds: %w", err)
		}
		holds = append(holds, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lethe_holds: %w", err)
	}
	return holds, nil
}

// Release marks an active hold as released by setting released_at = now().
func Release(ctx context.Context, pool *pgxpool.Pool, id int64) (Hold, error) {
	return ReleaseBy(ctx, pool, id, "")
}

// ReleaseBy marks an active hold as released by setting released_at = now() and released_by = actor.
func ReleaseBy(ctx context.Context, pool *pgxpool.Pool, id int64, actor string) (Hold, error) {
	if id <= 0 {
		return Hold{}, fmt.Errorf("hold id must be positive, got %d", id)
	}

	var actorPtr *string
	if a := strings.TrimSpace(actor); a != "" {
		actorPtr = &a
	}

	var h Hold
	err := pool.QueryRow(ctx, `
		UPDATE lethe_holds
		SET released_at = now(),
		    released_by = $2
		WHERE id = $1
		  AND released_at IS NULL
		RETURNING id, entity, COALESCE(table_schema, ''), COALESCE(table_name, ''), record_id, reason, basis, until, created_at, created_by, released_at, released_by
	`, id, actorPtr).Scan(
		&h.ID, &h.Entity, &h.TableSchema, &h.TableName, &h.RecordID, &h.Reason, &h.Basis, &h.Until, &h.CreatedAt, &h.CreatedBy, &h.ReleasedAt, &h.ReleasedBy,
	)
	if err == nil {
		return h, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("release hold %d: %w", id, err)
	}

	var releasedAt *time.Time
	checkErr := pool.QueryRow(ctx, "SELECT released_at FROM lethe_holds WHERE id = $1", id).Scan(&releasedAt)
	if errors.Is(checkErr, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("%w: id=%d", ErrHoldNotFound, id)
	}
	if checkErr != nil {
		return Hold{}, fmt.Errorf("check hold %d: %w", id, checkErr)
	}
	return Hold{}, fmt.Errorf("%w: id=%d (released at %s)", ErrHoldAlreadyReleased, id, releasedAt.UTC().Format(time.RFC3339))
}
