package engine_test

import (
	"context"
	"strings"
	"testing"

	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/policy"
)

func TestIssueString(t *testing.T) {
	issue := engine.Issue{
		Entity:     "users",
		Table:      "user_orders",
		Column:     "user_id",
		Constraint: "user_orders_user_id_fkey",
		Kind:       engine.IssueUncoveredForeignKey,
		Message:    "uncovered FK",
	}
	got := issue.String()
	for _, want := range []string{
		"[UNCOVERED_FOREIGN_KEY]",
		`entity "users"`,
		`table "user_orders"`,
		`column "user_id"`,
		`constraint "user_orders_user_id_fkey"`,
		"uncovered FK",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Issue.String() = %q, expected to contain %q", got, want)
		}
	}
}

func TestPreflight_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	defer pool.Close()

	ctx := context.Background()
	strPtr := func(s string) *string { return &s }

	t.Run("uncovered RESTRICT FK blocks delete and names constraint", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:       "users",
			Table:      "users",
			PrimaryKey: "id",
			Trigger:    "last_activity_at",
			Retention:  "3y",
			Action:     policy.ActionDelete,
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 1 {
			t.Fatalf("expected 1 issue (user_orders uncovered FK), got %d: %+v", len(issues), issues)
		}
		got := issues[0]
		if got.Kind != engine.IssueUncoveredForeignKey {
			t.Errorf("expected kind %s, got %s", engine.IssueUncoveredForeignKey, got.Kind)
		}
		if got.Table != "user_orders" {
			t.Errorf("expected referencing table user_orders, got %q", got.Table)
		}
		if got.Constraint == "" {
			t.Errorf("expected constraint name to be populated")
		}
	})

	t.Run("delete passes when RESTRICT FK is in children and CASCADE FK is automatic", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:       "users",
			Table:      "users",
			PrimaryKey: "id",
			Trigger:    "last_activity_at",
			Retention:  "3y",
			Action:     policy.ActionDelete,
			Children: []policy.Child{
				{Table: "user_orders", ForeignKeyColumn: "user_id"},
			},
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 0 {
			t.Fatalf("expected 0 issues, got %+v", issues)
		}
	})

	t.Run("anonymize passes on valid support_tickets schema", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:             "support_tickets",
			Table:            "support_tickets",
			PrimaryKey:       "id",
			Trigger:          "closed_at",
			Retention:        "1y",
			Action:           policy.ActionAnonymize,
			AnonymizedMarker: "anonymized_at",
			Anonymize: map[string]*string{
				"email": strPtr("redacted-{id}@invalid"),
				"phone": nil,
				"name":  strPtr("REDACTED"),
			},
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 0 {
			t.Fatalf("expected 0 issues, got %+v", issues)
		}
	})

	t.Run("anonymize rejects null replacement on NOT NULL column", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:             "users",
			Table:            "users",
			PrimaryKey:       "id",
			Trigger:          "last_activity_at",
			Retention:        "3y",
			Action:           policy.ActionAnonymize,
			AnonymizedMarker: "anonymized_at",
			Anonymize: map[string]*string{
				"name": nil, // users.name is NOT NULL
			},
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 1 || issues[0].Kind != engine.IssueNonNullableColumn {
			t.Fatalf("expected 1 IssueNonNullableColumn, got %+v", issues)
		}
	})

	t.Run("missing table reports IssueMissingTable", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:       "ghost",
			Table:      "nonexistent_table",
			PrimaryKey: "id",
			Trigger:    "created_at",
			Retention:  "1y",
			Action:     policy.ActionDelete,
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 1 || issues[0].Kind != engine.IssueMissingTable {
			t.Fatalf("expected 1 IssueMissingTable, got %+v", issues)
		}
	})

	t.Run("non-timestamp trigger and marker report type issues", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:             "support_tickets",
			Table:            "support_tickets",
			PrimaryKey:       "id",
			Trigger:          "email", // TEXT, not timestamp
			Retention:        "1y",
			Action:           policy.ActionAnonymize,
			AnonymizedMarker: "name", // TEXT, not timestamp
			Anonymize: map[string]*string{
				"details": strPtr("REDACTED"),
			},
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 2 {
			t.Fatalf("expected 2 issues, got %+v", issues)
		}
		if issues[0].Kind != engine.IssueInvalidTriggerType || issues[1].Kind != engine.IssueInvalidMarkerType {
			t.Errorf("unexpected issue kinds: %+v", issues)
		}
	})

	t.Run("composite primary key in database reports IssueInvalidPrimaryKey", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:       "composite",
			Table:      "composite_pk_table",
			PrimaryKey: "tenant_id",
			Trigger:    "last_used_at",
			Retention:  "1y",
			Action:     policy.ActionDelete,
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 1 || issues[0].Kind != engine.IssueInvalidPrimaryKey {
			t.Fatalf("expected 1 IssueInvalidPrimaryKey, got %+v", issues)
		}
	})

	t.Run("missing child table and missing child fk column", func(t *testing.T) {
		e := policy.EntityPolicy{
			Name:       "support_tickets",
			Table:      "support_tickets",
			PrimaryKey: "id",
			Trigger:    "closed_at",
			Retention:  "1y",
			Action:     policy.ActionDelete,
			Children: []policy.Child{
				{Table: "missing_child", ForeignKeyColumn: "ticket_id"},
				{Table: "user_sessions", ForeignKeyColumn: "missing_fk"},
			},
		}
		issues, err := engine.PreflightEntity(ctx, pool, e)
		if err != nil {
			t.Fatalf("PreflightEntity failed: %v", err)
		}
		if len(issues) != 2 {
			t.Fatalf("expected 2 issues, got %+v", issues)
		}
		if issues[0].Kind != engine.IssueMissingTable || issues[1].Kind != engine.IssueMissingColumn {
			t.Errorf("unexpected issue kinds: %+v", issues)
		}
	})
}
