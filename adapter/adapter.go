package adapter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
)

// ErrAdvisoryLockHeld is returned when another Lethe process already holds the entity lock.
var ErrAdvisoryLockHeld = errors.New("advisory lock already held by another run")

// Adapter defines the storage-layer contract required by the retention engine.
type Adapter interface {
	// ResolveHolds backfills physical table metadata for legacy active holds and
	// refuses to run if any active hold cannot be resolved against the policy.
	ResolveHolds(ctx context.Context, entities []policy.EntityPolicy) error

	// PreflightEntity inspects database metadata and foreign keys for a single entity.
	PreflightEntity(ctx context.Context, entity policy.EntityPolicy) ([]Issue, error)

	// PlanEntity computes read-only row classification counts at runStart.
	PlanEntity(ctx context.Context, entity policy.EntityPolicy, runStart time.Time) (EntitySummary, error)

	// WriteAudit persists a single PII-free audit record (used for dry-run mode).
	WriteAudit(ctx context.Context, rec audit.Record) error

	// BeginEntity acquires a session-scoped exclusive lock for an entity's apply loop.
	// Returns ErrAdvisoryLockHeld if another run already holds the lock.
	BeginEntity(ctx context.Context, entityName string) (EntitySession, error)
}

// EntitySession represents an exclusively locked storage session for processing one entity.
type EntitySession interface {
	// DeleteBatch executes one transactional batch of child-first + parent deletions
	// and writes the corresponding audit record inside the same transaction.
	DeleteBatch(ctx context.Context, req BatchRequest) (BatchResult, error)

	// AnonymizeBatch executes one transactional batch of atomic in-place redactions
	// (setting redacted columns and anonymized_marker in the same UPDATE) and writes
	// the corresponding audit record inside the same transaction.
	AnonymizeBatch(ctx context.Context, req BatchRequest) (BatchResult, error)

	// Close releases the session advisory lock and underlying connection.
	Close() error
}

// BatchRequest carries the parameters needed to execute and audit a single batch.
type BatchRequest struct {
	Entity           policy.EntityPolicy
	Cutoff           time.Time
	RunStart         time.Time
	Limit            int
	StatementTimeout time.Duration

	RunID          uuid.UUID
	BatchNo        int
	PolicyHash     string
	Actor          string
	RowsHeld       int64
	WriteZeroAudit bool
}

// BatchResult reports the outcome of a single batch execution.
type BatchResult struct {
	RowsAffected int
}

// IssueKind categorizes a schema or foreign-key preflight failure.
type IssueKind string

const (
	IssueMissingTable        IssueKind = "MISSING_TABLE"
	IssueMissingColumn       IssueKind = "MISSING_COLUMN"
	IssueInvalidPrimaryKey   IssueKind = "INVALID_PRIMARY_KEY"
	IssueInvalidTriggerType  IssueKind = "INVALID_TRIGGER_TYPE"
	IssueInvalidMarkerType   IssueKind = "INVALID_MARKER_TYPE"
	IssueNonNullableColumn   IssueKind = "NON_NULLABLE_COLUMN"
	IssueUncoveredForeignKey IssueKind = "UNCOVERED_FOREIGN_KEY"
)

// Issue describes a single preflight mismatch between policy.yaml and the live database.
type Issue struct {
	Entity     string
	Table      string
	Column     string
	Constraint string
	Kind       IssueKind
	Message    string
}

// String formats an Issue for human-readable CLI output.
func (i Issue) String() string {
	var parts []string
	if i.Entity != "" {
		parts = append(parts, fmt.Sprintf("entity %q", i.Entity))
	}
	if i.Table != "" {
		parts = append(parts, fmt.Sprintf("table %q", i.Table))
	}
	if i.Column != "" {
		parts = append(parts, fmt.Sprintf("column %q", i.Column))
	}
	if i.Constraint != "" {
		parts = append(parts, fmt.Sprintf("constraint %q", i.Constraint))
	}
	prefix := strings.Join(parts, " ")
	if prefix == "" {
		return fmt.Sprintf("[%s] %s", i.Kind, i.Message)
	}
	return fmt.Sprintf("[%s] %s: %s", i.Kind, prefix, i.Message)
}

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
