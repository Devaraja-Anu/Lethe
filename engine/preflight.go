package engine

import (
	"context"
	"fmt"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/policy"
)

// Type and constant aliases preserved for callers of package engine.
type IssueKind = adapter.IssueKind
type Issue = adapter.Issue

const (
	IssueMissingTable        = adapter.IssueMissingTable
	IssueMissingColumn       = adapter.IssueMissingColumn
	IssueInvalidPrimaryKey   = adapter.IssueInvalidPrimaryKey
	IssueInvalidTriggerType  = adapter.IssueInvalidTriggerType
	IssueInvalidMarkerType   = adapter.IssueInvalidMarkerType
	IssueNonNullableColumn   = adapter.IssueNonNullableColumn
	IssueUncoveredForeignKey = adapter.IssueUncoveredForeignKey
)

// Preflight verifies all entities in a policy against the storage adapter.
// A non-empty []Issue indicates schema or FK safety violations; error indicates an adapter/query failure.
func Preflight(ctx context.Context, a adapter.Adapter, pol *policy.Policy) ([]Issue, error) {
	if err := a.ResolveHolds(ctx, pol.Entities); err != nil {
		return nil, fmt.Errorf("resolve holds: %w", err)
	}

	var allIssues []Issue
	for _, entity := range pol.Entities {
		issues, err := PreflightEntity(ctx, a, entity)
		if err != nil {
			return nil, fmt.Errorf("preflight entity %q: %w", entity.Name, err)
		}
		allIssues = append(allIssues, issues...)
	}
	return allIssues, nil
}

// PreflightEntity delegates single-entity schema and FK verification to the storage adapter.
func PreflightEntity(ctx context.Context, a adapter.Adapter, entity policy.EntityPolicy) ([]Issue, error) {
	return a.PreflightEntity(ctx, entity)
}
