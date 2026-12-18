package hold_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/adapter/postgres"
	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/hold"
	"github.com/devaraja-anu/lethe/migrations"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestParseUntil(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		raw     string
		wantNil bool
		wantErr bool
	}{
		{name: "empty returns nil", raw: "", wantNil: true},
		{name: "whitespace returns nil", raw: "   ", wantNil: true},
		{name: "valid future date", raw: "2031-01-01"},
		{name: "valid future RFC3339", raw: "2026-06-15T12:00:01Z"},
		{name: "past date rejected", raw: "2026-06-15", wantErr: true}, // 00:00:00Z < 12:00:00Z
		{name: "exact now rejected", raw: "2026-06-15T12:00:00Z", wantErr: true},
		{name: "invalid format rejected", raw: "01-01-2031", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := hold.ParseUntil(tc.raw, now)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got nil (%v)", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if tc.wantNil && got != nil {
				t.Fatalf("expected nil, got %v", got)
			}
			if !tc.wantNil && got == nil {
				t.Fatal("expected non-nil time, got nil")
			}
		})
	}
}

func TestHoldStatus(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour)
	past := now.Add(-24 * time.Hour)

	tests := []struct {
		name string
		h    hold.Hold
		want hold.Status
	}{
		{name: "indefinite active", h: hold.Hold{}, want: hold.StatusActive},
		{name: "future until active", h: hold.Hold{Until: &future}, want: hold.StatusActive},
		{name: "exact until is expired", h: hold.Hold{Until: &now}, want: hold.StatusExpired},
		{name: "past until is expired", h: hold.Hold{Until: &past}, want: hold.StatusExpired},
		{name: "released overrides future until", h: hold.Hold{Until: &future, ReleasedAt: &now}, want: hold.StatusReleased},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.h.Status(now); got != tc.want {
				t.Errorf("Status() = %s, want %s", got, tc.want)
			}
		})
	}
}

func getIntegrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://lethe:lethe_password@localhost:5432/lethe_test?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping integration test: database connection failed: %v", err)
		return nil
	}
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("skipping integration test: database ping failed: %v", err)
		return nil
	}
	return pool
}

func setupHoldFixtures(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := migrations.Run(ctx, pool); err != nil {
		t.Fatalf("migrations.Run failed: %v", err)
	}
	schemaSQL, err := os.ReadFile(filepath.Join("..", "testdata", "schema.sql"))
	if err != nil {
		t.Fatalf("read schema.sql: %v", err)
	}
	if _, err := pool.Exec(ctx, string(schemaSQL)); err != nil {
		t.Fatalf("exec schema.sql: %v", err)
	}
	fixturesSQL, err := os.ReadFile(filepath.Join("..", "testdata", "fixtures.sql"))
	if err != nil {
		t.Fatalf("read fixtures.sql: %v", err)
	}
	if _, err := pool.Exec(ctx, string(fixturesSQL)); err != nil {
		t.Fatalf("exec fixtures.sql: %v", err)
	}
}

func TestHold_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupHoldFixtures(t, ctx, pool)

	usersEntity := policy.EntityPolicy{
		Name:       "users",
		Table:      "users",
		PrimaryKey: "id",
		Trigger:    "last_activity_at",
		Retention:  "3y",
		Action:     policy.ActionDelete,
		HoldIf:     "kyc_verified = true",
	}
	pg := postgres.New(pool)

	// Baseline plan before adding a hold on user 1.
	planBefore, err := engine.PlanEntity(ctx, pg, usersEntity, time.Now().UTC())
	if err != nil {
		t.Fatalf("PlanEntity before hold: %v", err)
	}

	// 1. Add an active hold on eligible user 1.
	until := time.Now().UTC().Add(365 * 24 * time.Hour)
	added, err := hold.Add(ctx, pool, hold.AddParams{
		Entity:     "users",
		TableName:  "users",
		PrimaryKey: "id",
		RecordID:   "1",
		Reason:     "Tax Audit 2026",
		Basis:      "Income Tax Act",
		Until:      &until,
		Actor:      "legal-counsel",
	})
	if err != nil {
		t.Fatalf("hold.Add failed: %v", err)
	}
	if added.ID <= 0 || added.Basis == nil || *added.Basis != "Income Tax Act" {
		t.Fatalf("unexpected added hold: %+v", added)
	}
	if added.CreatedBy == nil || *added.CreatedBy != "legal-counsel" {
		t.Fatalf("expected CreatedBy=legal-counsel, got %v", added.CreatedBy)
	}

	// Verify user 1 is now protected in PlanEntity.
	planHeld, err := engine.PlanEntity(ctx, pg, usersEntity, time.Now().UTC())
	if err != nil {
		t.Fatalf("PlanEntity while held: %v", err)
	}
	if planHeld.Eligible != planBefore.Eligible-1 || planHeld.HeldByRow != planBefore.HeldByRow+1 {
		t.Fatalf("expected Eligible=%d HeldByRow=%d, got Eligible=%d HeldByRow=%d",
			planBefore.Eligible-1, planBefore.HeldByRow+1, planHeld.Eligible, planHeld.HeldByRow)
	}

	// 2. List active holds vs all holds.
	active, err := hold.List(ctx, pool, hold.ListFilter{Entity: "users"})
	if err != nil {
		t.Fatalf("hold.List active failed: %v", err)
	}
	// Fixtures seed 2 active holds (id 1, 2) + 2 inactive (id 3 expired, id 4 released) + our new hold.
	if len(active) != 3 {
		t.Fatalf("expected 3 active holds for users, got %d", len(active))
	}

	all, err := hold.List(ctx, pool, hold.ListFilter{Entity: "users", IncludeInactive: true})
	if err != nil {
		t.Fatalf("hold.List all failed: %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("expected 5 total holds for users, got %d", len(all))
	}

	// 3. Release the hold and verify idempotency/error cases.
	released, err := hold.ReleaseBy(ctx, pool, added.ID, "compliance-lead")
	if err != nil {
		t.Fatalf("hold.ReleaseBy failed: %v", err)
	}
	if released.ReleasedAt == nil {
		t.Fatal("expected ReleasedAt to be populated")
	}
	if released.ReleasedBy == nil || *released.ReleasedBy != "compliance-lead" {
		t.Fatalf("expected ReleasedBy=compliance-lead, got %v", released.ReleasedBy)
	}
	if released.CreatedBy == nil || *released.CreatedBy != "legal-counsel" {
		t.Fatalf("expected CreatedBy=legal-counsel preserved, got %v", released.CreatedBy)
	}

	// Releasing again should return ErrHoldAlreadyReleased.
	_, err = hold.Release(ctx, pool, added.ID)
	if !errors.Is(err, hold.ErrHoldAlreadyReleased) {
		t.Fatalf("expected ErrHoldAlreadyReleased, got %v", err)
	}

	// Releasing a nonexistent ID should return ErrHoldNotFound.
	_, err = hold.Release(ctx, pool, 999999)
	if !errors.Is(err, hold.ErrHoldNotFound) {
		t.Fatalf("expected ErrHoldNotFound, got %v", err)
	}

	// Verify user 1 is eligible again after release.
	planAfterRelease, err := engine.PlanEntity(ctx, pg, usersEntity, time.Now().UTC())
	if err != nil {
		t.Fatalf("PlanEntity after release: %v", err)
	}
	if planAfterRelease.Eligible != planBefore.Eligible {
		t.Fatalf("expected Eligible=%d after release, got %d", planBefore.Eligible, planAfterRelease.Eligible)
	}
}
