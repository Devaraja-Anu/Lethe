package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/policy"
)

// Type aliases preserved for callers of package engine.
type EntitySummary = adapter.EntitySummary
type RetentionSummary = adapter.RetentionSummary
type EntityPlan = adapter.EntitySummary
type PlanResult = adapter.RetentionSummary

// Plan computes the retention breakdown summary for all entities configured in a policy.
func Plan(ctx context.Context, a adapter.Adapter, pol *policy.Policy, runStart time.Time) (RetentionSummary, error) {
	if err := a.ResolveHolds(ctx, pol.Entities); err != nil {
		return RetentionSummary{}, fmt.Errorf("resolve holds: %w", err)
	}

	summary := RetentionSummary{
		RunStart: runStart,
		Entities: make([]EntitySummary, 0, len(pol.Entities)),
	}

	for _, entity := range pol.Entities {
		es, err := PlanEntity(ctx, a, entity, runStart)
		if err != nil {
			return RetentionSummary{}, fmt.Errorf("planning entity %q: %w", entity.Name, err)
		}
		summary.Entities = append(summary.Entities, es)
	}

	return summary, nil
}

// PlanEntity delegates read-only row classification for an entity to the storage adapter.
func PlanEntity(ctx context.Context, a adapter.Adapter, entity policy.EntityPolicy, runStart time.Time) (EntitySummary, error) {
	return a.PlanEntity(ctx, entity, runStart)
}
