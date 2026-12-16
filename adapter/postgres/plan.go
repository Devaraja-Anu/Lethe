package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/internal/sqlsafe"
	"github.com/devaraja-anu/lethe/policy"
)

// PlanEntity executes a read-only count query to determine row classification for an entity.
func (a *Adapter) PlanEntity(ctx context.Context, entity policy.EntityPolicy, runStart time.Time) (adapter.EntitySummary, error) {
	ret, err := entity.RetentionDuration()
	if err != nil {
		return adapter.EntitySummary{}, fmt.Errorf("invalid retention for %q: %w", entity.Name, err)
	}
	cutoff := ret.Cutoff(runStart)

	safeTable, err := sqlsafe.Quote(entity.Table)
	if err != nil {
		return adapter.EntitySummary{}, fmt.Errorf("invalid table name %q: %w", entity.Table, err)
	}
	safePK, err := sqlsafe.Quote(entity.PrimaryKey)
	if err != nil {
		return adapter.EntitySummary{}, fmt.Errorf("invalid primary key %q: %w", entity.PrimaryKey, err)
	}
	safeTrigger, err := sqlsafe.Quote(entity.Trigger)
	if err != nil {
		return adapter.EntitySummary{}, fmt.Errorf("invalid trigger %q: %w", entity.Trigger, err)
	}

	markerNotNullExpr := "FALSE"
	markerNullExpr := "TRUE"
	if entity.AnonymizedMarker != "" {
		safeMarker, err := sqlsafe.Quote(entity.AnonymizedMarker)
		if err != nil {
			return adapter.EntitySummary{}, fmt.Errorf("invalid anonymized_marker %q: %w", entity.AnonymizedMarker, err)
		}
		markerNotNullExpr = fmt.Sprintf("%s IS NOT NULL", safeMarker)
		markerNullExpr = fmt.Sprintf("%s IS NULL", safeMarker)
	}

	ruleHoldExpr := "FALSE"
	notRuleHoldExpr := "TRUE"
	if entity.HoldIf != "" {
		ruleHoldExpr = fmt.Sprintf("(%s)", entity.HoldIf)
		notRuleHoldExpr = fmt.Sprintf("NOT (%s)", entity.HoldIf)
	}

	candidateExpr := fmt.Sprintf("(%s IS NOT NULL AND %s AND %s < $1)", safeTrigger, markerNullExpr, safeTrigger)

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
		safeTrigger,
		markerNotNullExpr,
		safeTrigger, markerNullExpr, safeTrigger,
		ruleHoldExpr,
		notRuleHoldExpr,
		notRuleHoldExpr,
		safeTable,
		candidateExpr,
		candidateExpr,
		safeTable, safePK,
		safeTable, safeTable,
	)

	var es adapter.EntitySummary
	es.EntityName = entity.Name
	es.TableName = entity.Table
	es.Action = entity.Action
	es.Retention = entity.Retention
	es.Cutoff = cutoff

	row := a.pool.QueryRow(ctx, query, cutoff, entity.Name, runStart)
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
		return adapter.EntitySummary{}, fmt.Errorf("executing classification query for %q: %w", entity.Name, err)
	}

	return es, nil
}
