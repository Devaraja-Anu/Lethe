package hold

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrHoldNotFound is returned when no hold exists with the requested ID.
	ErrHoldNotFound = errors.New("hold not found")

	// ErrHoldAlreadyReleased is returned when attempting to release an already-released hold.
	ErrHoldAlreadyReleased = errors.New("hold already released")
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
	ID         int64
	Entity     string
	RecordID   string
	Reason     string
	Basis      *string
	Until      *time.Time
	CreatedAt  time.Time
	ReleasedAt *time.Time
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
	Entity   string
	RecordID string
	Reason   string
	Basis    string
	Until    *time.Time
}

// Add inserts a new legal hold into lethe_holds.
func Add(ctx context.Context, pool *pgxpool.Pool, p AddParams) (Hold, error) {
	entity := strings.TrimSpace(p.Entity)
	recordID := strings.TrimSpace(p.RecordID)
	reason := strings.TrimSpace(p.Reason)
	if entity == "" {
		return Hold{}, fmt.Errorf("entity is required")
	}
	if recordID == "" {
		return Hold{}, fmt.Errorf("record_id is required")
	}
	if reason == "" {
		return Hold{}, fmt.Errorf("reason is required")
	}

	var basisPtr *string
	if b := strings.TrimSpace(p.Basis); b != "" {
		basisPtr = &b
	}

	var untilPtr *time.Time
	if p.Until != nil {
		u := p.Until.UTC()
		if !u.After(time.Now().UTC()) {
			return Hold{}, fmt.Errorf("until %s must be in the future", u.Format(time.RFC3339))
		}
		untilPtr = &u
	}

	var h Hold
	err := pool.QueryRow(ctx, `
		INSERT INTO lethe_holds (entity, record_id, reason, basis, until)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, entity, record_id, reason, basis, until, created_at, released_at
	`, entity, recordID, reason, basisPtr, untilPtr).Scan(
		&h.ID, &h.Entity, &h.RecordID, &h.Reason, &h.Basis, &h.Until, &h.CreatedAt, &h.ReleasedAt,
	)
	if err != nil {
		return Hold{}, fmt.Errorf("insert lethe_holds: %w", err)
	}
	return h, nil
}

// ListFilter controls which holds are returned by List.
type ListFilter struct {
	Entity          string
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

	if !f.IncludeInactive {
		args = append(args, now)
		conditions = append(conditions, fmt.Sprintf("released_at IS NULL AND (until IS NULL OR until > $%d)", len(args)))
	}

	query := `
		SELECT id, entity, record_id, reason, basis, until, created_at, released_at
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
			&h.ID, &h.Entity, &h.RecordID, &h.Reason, &h.Basis, &h.Until, &h.CreatedAt, &h.ReleasedAt,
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
	if id <= 0 {
		return Hold{}, fmt.Errorf("hold id must be positive, got %d", id)
	}

	var h Hold
	err := pool.QueryRow(ctx, `
		UPDATE lethe_holds
		SET released_at = now()
		WHERE id = $1
		  AND released_at IS NULL
		RETURNING id, entity, record_id, reason, basis, until, created_at, released_at
	`, id).Scan(
		&h.ID, &h.Entity, &h.RecordID, &h.Reason, &h.Basis, &h.Until, &h.CreatedAt, &h.ReleasedAt,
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
