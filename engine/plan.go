package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EntitySummary holds the retention counts and categorization breakdown for a single entity.
type EntitySummary struct {
	EntityName        string
	TableName         string
	Action            policy.Action
	Retention         string
	Cutoff            time.Time
	TotalRows         int64
	Eligible          int64
	HeldByRow         int64
	HeldByRule        int64
	NullTrigger       int64
	AlreadyAnonymized int64
	NotYetExpired     int64
}

// TotalHeld returns the total number of expired records that are protected by any hold.
func (s EntitySummary) TotalHeld() int64 {
	return s.HeldByRow + s.HeldByRule
}

// RetentionSummary holds the plan results across all entities configured in a policy.
type RetentionSummary struct {
	RunStart time.Time
	Entities []EntitySummary
}

// Backward-compatible type aliases for existing plan references
type EntityPlan = EntitySummary
type PlanResult = RetentionSummary

// Plan computes the retention breakdown summary for all entities configured in a policy.
func Plan(ctx context.Context, pool *pgxpool.Pool, pol *policy.Policy, runStart time.Time) (RetentionSummary, error) {
	summary := RetentionSummary{
		RunStart: runStart,
		Entities: make([]EntitySummary, 0, len(pol.Entities)),
	}

	for _, entity := range pol.Entities {
		es, err := PlanEntity(ctx, pool, entity, runStart)
		if err != nil {
			return RetentionSummary{}, fmt.Errorf("planning entity %q: %w", entity.Name, err)
		}
		summary.Entities = append(summary.Entities, es)
	}

	return summary, nil
}

// PlanEntity executes a read-only count query to determine row classification for an entity.
func PlanEntity(ctx context.Context, pool *pgxpool.Pool, entity policy.EntityPolicy, runStart time.Time) (EntitySummary, error) {
	ret, err := entity.RetentionDuration()
	if err != nil {
		return EntitySummary{}, fmt.Errorf("invalid retention for %q: %w", entity.Name, err)
	}
	cutoff := ret.Cutoff(runStart)

	safeTable, err := sqlsafe.Quote(entity.Table)
	if err != nil {
		return EntitySummary{}, fmt.Errorf("invalid table name %q: %w", entity.Table, err)
	}
	safePK, err := sqlsafe.Quote(entity.PrimaryKey)
	if err != nil {
		return EntitySummary{}, fmt.Errorf("invalid primary key %q: %w", entity.PrimaryKey, err)
	}
	safeTrigger, err := sqlsafe.Quote(entity.Trigger)
	if err != nil {
		return EntitySummary{}, fmt.Errorf("invalid trigger %q: %w", entity.Trigger, err)
	}

	// Build marker expressions
	markerNotNullExpr := "FALSE"
	markerNullExpr := "TRUE"
	if entity.AnonymizedMarker != "" {
		safeMarker, err := sqlsafe.Quote(entity.AnonymizedMarker)
		if err != nil {
			return EntitySummary{}, fmt.Errorf("invalid anonymized_marker %q: %w", entity.AnonymizedMarker, err)
		}
		markerNotNullExpr = fmt.Sprintf("%s IS NOT NULL", safeMarker)
		markerNullExpr = fmt.Sprintf("%s IS NULL", safeMarker)
	}

	// Build rule hold expressions
	ruleHoldExpr := "FALSE"
	notRuleHoldExpr := "TRUE"
	if entity.HoldIf != "" {
		ruleHoldExpr = fmt.Sprintf("(%s)", entity.HoldIf)
		notRuleHoldExpr = fmt.Sprintf("NOT (%s)", entity.HoldIf)
	}

	// Fast candidate check: row is expired, trigger not null, and not already anonymized
	candidateExpr := fmt.Sprintf("(%s IS NOT NULL AND %s AND %s < $1)", safeTrigger, markerNullExpr, safeTrigger)

	// PostgreSQL single-pass classification query with FILTER (WHERE ...)
	// Parameter $1: cutoff
	// Parameter $2: entity name
	// Parameter $3: runStart
	//
	// Optimization: The inner query short-circuits the EXISTS check via CASE WHEN is_candidate,
	// so lethe_holds is only probed for rows that are actually expired candidates.
	query := fmt.Sprintf(`
		SELECT
			COUNT(*) AS total_rows,
			COUNT(*) FILTER (WHERE %s IS NULL) AS null_trigger,
			COUNT(*) FILTER (WHERE %s) AS already_anonymized,
			COUNT(*) FILTER (WHERE %s IS NOT NULL AND %s AND %s >= $1) AS not_yet_expired,
			COUNT(*) FILTER (WHERE is_candidate AND %s) AS held_by_rule,
			COUNT(*) FILTER (WHERE is_candidate AND %s AND has_row_hold) AS held_by_row,
			COUNT(*) FILTER (WHERE is_candidate AND %s AND NOT has_row_hold) AS eligible
		FROM (
			SELECT
				%s.*,
				%s AS is_candidate,
				CASE
					WHEN %s THEN EXISTS (
						SELECT 1 FROM lethe_holds h
						WHERE h.entity = $2
						  AND h.record_id = %s.%s::text
						  AND h.released_at IS NULL
						  AND (h.until IS NULL OR h.until > $3)
					)
					ELSE FALSE
				END AS has_row_hold
			FROM %s
		) %s;
	`,
		safeTrigger,                                               // null_trigger
		markerNotNullExpr,                                         // already_anonymized
		safeTrigger, markerNullExpr, safeTrigger,                  // not_yet_expired
		ruleHoldExpr,                                              // held_by_rule
		notRuleHoldExpr,                                           // held_by_row
		notRuleHoldExpr,                                           // eligible
		safeTable,                                                 // safeTable.*
		candidateExpr,                                             // is_candidate
		candidateExpr,                                             // CASE WHEN is_candidate THEN EXISTS ...
		safeTable, safePK,                                         // h.record_id = safeTable.safePK::text
		safeTable, safeTable,                                      // FROM safeTable safeTable
	)

	var es EntitySummary
	es.EntityName = entity.Name
	es.TableName = entity.Table
	es.Action = entity.Action
	es.Retention = entity.Retention
	es.Cutoff = cutoff

	row := pool.QueryRow(ctx, query, cutoff, entity.Name, runStart)
	err = row.Scan(
		&es.TotalRows,
		&es.NullTrigger,
		&es.AlreadyAnonymized,
		&es.NotYetExpired,
		&es.HeldByRule,
		&es.HeldByRow,
		&es.Eligible,
	)
	if err != nil {
		return EntitySummary{}, fmt.Errorf("executing classification query for %q: %w", entity.Name, err)
	}

	return es, nil
}
