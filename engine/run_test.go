package engine_test

import (
	"context"
	"errors"
	"hash/crc32"
	"path/filepath"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/migrations"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
)

func TestRun_RejectsApplyAnonymizeUntilStep11(t *testing.T) {
	_, err := engine.Run(context.Background(), nil, &policy.Policy{
		Version: 1,
		Entities: []policy.EntityPolicy{
			{
				Name:   "tickets",
				Action: policy.ActionAnonymize,
			},
		},
	}, engine.RunOptions{
		Apply: true,
	})
	if err == nil {
		t.Fatal("expected error when Apply is true for anonymize, got nil")
	}
}

func TestCheckCircuitBreakers(t *testing.T) {
	tests := []struct {
		name     string
		defaults policy.Defaults
		summary  engine.EntitySummary
		wantErr  bool
		wantRule string
	}{
		{
			name:     "within both limits",
			defaults: policy.Defaults{MaxRowsPerRun: 100, MaxPercentOfTable: 20},
			summary:  engine.EntitySummary{EntityName: "users", TotalRows: 100, Eligible: 20},
			wantErr:  false,
		},
		{
			name:     "trips max_rows_per_run",
			defaults: policy.Defaults{MaxRowsPerRun: 10, MaxPercentOfTable: 50},
			summary:  engine.EntitySummary{EntityName: "users", TotalRows: 100, Eligible: 11},
			wantErr:  true,
			wantRule: "max_rows_per_run",
		},
		{
			name:     "trips max_percent_of_table",
			defaults: policy.Defaults{MaxRowsPerRun: 100, MaxPercentOfTable: 20},
			summary:  engine.EntitySummary{EntityName: "users", TotalRows: 10, Eligible: 3},
			wantErr:  true,
			wantRule: "max_percent_of_table",
		},
		{
			name:     "empty table does not divide by zero",
			defaults: policy.Defaults{MaxRowsPerRun: 100, MaxPercentOfTable: 20},
			summary:  engine.EntitySummary{EntityName: "users", TotalRows: 0, Eligible: 0},
			wantErr:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := engine.CheckCircuitBreakers(tc.defaults, tc.summary)
			if tc.wantErr {
				var cbErr *engine.CircuitBreakerError
				if !errors.As(err, &cbErr) {
					t.Fatalf("expected *CircuitBreakerError, got %v", err)
				}
				if cbErr.Rule != tc.wantRule {
					t.Errorf("expected rule %q, got %q", tc.wantRule, cbErr.Rule)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestLoadFileWithHash(t *testing.T) {
	path := filepath.Join("..", "examples", "policy.yaml")
	pol, hash, err := policy.LoadFileWithHash(path)
	if err != nil {
		t.Fatalf("LoadFileWithHash failed: %v", err)
	}
	if len(pol.Entities) == 0 {
		t.Fatal("expected non-empty entities from examples/policy.yaml")
	}
	if len(hash) != 64 {
		t.Fatalf("expected 64-char SHA-256 hex digest, got %d chars (%q)", len(hash), hash)
	}
}

func TestRun_DryRunAndAudit_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	defer pool.Close()

	ctx := context.Background()
	if _, err := migrations.Run(ctx, pool); err != nil {
		t.Fatalf("migrations.Run failed: %v", err)
	}

	strPtr := func(s string) *string { return &s }

	// Record baseline row counts to prove zero mutations occur.
	tables := []string{"users", "user_sessions", "user_orders", "support_tickets"}
	beforeCounts := make(map[string]int64, len(tables))
	for _, tbl := range tables {
		var cnt int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		beforeCounts[tbl] = cnt
	}

	t.Run("dry-run writes audit rows and changes no data", func(t *testing.T) {
		pol := &policy.Policy{
			Version: 1,
			Entities: []policy.EntityPolicy{
				{
					Name:       "users",
					Table:      "users",
					PrimaryKey: "id",
					Trigger:    "last_activity_at",
					Retention:  "3y",
					Action:     policy.ActionDelete,
					Children: []policy.Child{
						{Table: "user_orders", ForeignKeyColumn: "user_id"},
					},
					HoldIf: "kyc_verified = true",
				},
				{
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
				},
			},
		}

		runID := uuid.New()
		runStart := time.Now().UTC()
		policyHash := "deadbeef0123456789abcdef"

		res, err := engine.Run(ctx, pool, pol, engine.RunOptions{
			RunID:      runID,
			RunStart:   runStart,
			PolicyHash: policyHash,
			Apply:      false,
		})
		if err != nil {
			t.Fatalf("engine.Run failed: %v", err)
		}
		if !res.DryRun {
			t.Errorf("expected DryRun=true")
		}
		if res.BatchesWritten != 2 {
			t.Errorf("expected BatchesWritten=2, got %d", res.BatchesWritten)
		}

		// Verify lethe_audit rows match injected runID, monotonic batch_no, dry_run=true, and policyHash.
		rows, err := pool.Query(ctx, `
			SELECT batch_no, entity, action, rows_affected, rows_held, policy_hash, dry_run
			FROM lethe_audit
			WHERE run_id = $1
			ORDER BY batch_no ASC
		`, runID)
		if err != nil {
			t.Fatalf("query lethe_audit: %v", err)
		}
		defer rows.Close()

		type auditRow struct {
			batchNo      int
			entity       string
			action       string
			rowsAffected int
			rowsHeld     int
			policyHash   string
			dryRun       bool
		}
		var got []auditRow
		for rows.Next() {
			var r auditRow
			if err := rows.Scan(&r.batchNo, &r.entity, &r.action, &r.rowsAffected, &r.rowsHeld, &r.policyHash, &r.dryRun); err != nil {
				t.Fatalf("scan audit row: %v", err)
			}
			got = append(got, r)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows.Err: %v", err)
		}

		if len(got) != 2 {
			t.Fatalf("expected 2 audit rows, got %d", len(got))
		}
		if got[0].batchNo != 1 || got[0].entity != "users" || !got[0].dryRun || got[0].policyHash != policyHash {
			t.Errorf("unexpected audit row 0: %+v", got[0])
		}
		if got[1].batchNo != 2 || got[1].entity != "support_tickets" || !got[1].dryRun || got[1].policyHash != policyHash {
			t.Errorf("unexpected audit row 1: %+v", got[1])
		}

		// Verify zero mutations on all target tables.
		for _, tbl := range tables {
			var after int64
			if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&after); err != nil {
				t.Fatalf("count %s after run: %v", tbl, err)
			}
			if after != beforeCounts[tbl] {
				t.Errorf("table %s row count changed during dry-run: before=%d after=%d", tbl, beforeCounts[tbl], after)
			}
		}
	})

	t.Run("preflight failure aborts run before writing audit rows", func(t *testing.T) {
		pol := &policy.Policy{
			Version: 1,
			Entities: []policy.EntityPolicy{
				{
					Name:       "users",
					Table:      "users",
					PrimaryKey: "id",
					Trigger:    "last_activity_at",
					Retention:  "3y",
					Action:     policy.ActionDelete,
					// Intentionally omit user_orders to trigger preflight failure.
				},
			},
		}

		runID := uuid.New()
		_, err := engine.Run(ctx, pool, pol, engine.RunOptions{
			RunID:      runID,
			RunStart:   time.Now().UTC(),
			PolicyHash: "test-hash",
		})
		var pfErr *engine.PreflightError
		if !errors.As(err, &pfErr) {
			t.Fatalf("expected *engine.PreflightError, got %v", err)
		}

		var auditCount int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_audit WHERE run_id = $1", runID).Scan(&auditCount); err != nil {
			t.Fatalf("count audit rows: %v", err)
		}
		if auditCount != 0 {
			t.Errorf("expected 0 audit rows on preflight failure, got %d", auditCount)
		}
	})
}

func TestRun_ApplyDelete_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	defer pool.Close()

	ctx := context.Background()
	if _, err := migrations.Run(ctx, pool); err != nil {
		t.Fatalf("migrations.Run failed: %v", err)
	}

	usersEntity := policy.EntityPolicy{
		Name:       "users",
		Table:      "users",
		PrimaryKey: "id",
		Trigger:    "last_activity_at",
		Retention:  "3y",
		Action:     policy.ActionDelete,
		Children: []policy.Child{
			{Table: "user_orders", ForeignKeyColumn: "user_id"},
		},
		HoldIf: "kyc_verified = true",
	}

	t.Run("circuit breaker max_rows_per_run aborts before mutation", func(t *testing.T) {
		pol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         1,
				MaxRowsPerRun:     1,
				MaxPercentOfTable: 100,
			},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		var before int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&before); err != nil {
			t.Fatalf("count users: %v", err)
		}

		_, err := engine.Run(ctx, pool, pol, engine.RunOptions{
			RunID:      uuid.New(),
			RunStart:   time.Now().UTC(),
			PolicyHash: "cb-rows",
			Apply:      true,
		})
		var cbErr *engine.CircuitBreakerError
		if !errors.As(err, &cbErr) || cbErr.Rule != "max_rows_per_run" {
			t.Fatalf("expected max_rows_per_run CircuitBreakerError, got %v", err)
		}

		var after int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&after); err != nil {
			t.Fatalf("count users after: %v", err)
		}
		if after != before {
			t.Errorf("rows changed despite circuit breaker: before=%d after=%d", before, after)
		}
	})

	t.Run("circuit breaker max_percent_of_table aborts before mutation", func(t *testing.T) {
		pol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         10,
				MaxRowsPerRun:     50000,
				MaxPercentOfTable: 5,
			},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		_, err := engine.Run(ctx, pool, pol, engine.RunOptions{
			RunID:      uuid.New(),
			RunStart:   time.Now().UTC(),
			PolicyHash: "cb-pct",
			Apply:      true,
		})
		var cbErr *engine.CircuitBreakerError
		if !errors.As(err, &cbErr) || cbErr.Rule != "max_percent_of_table" {
			t.Fatalf("expected max_percent_of_table CircuitBreakerError, got %v", err)
		}
	})

	t.Run("advisory lock contention aborts overlapping run", func(t *testing.T) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire lock conn: %v", err)
		}
		defer conn.Release()

		lockKey := int32(crc32.ChecksumIEEE([]byte("users")))
		var locked bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2)", int32(0x4C455448), lockKey).Scan(&locked); err != nil || !locked {
			t.Fatalf("failed to pre-acquire advisory lock: locked=%v err=%v", locked, err)
		}
		defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1, $2)", int32(0x4C455448), lockKey)

		pol := &policy.Policy{
			Version:  1,
			Defaults: policy.Defaults{BatchSize: 10, MaxRowsPerRun: 50000, MaxPercentOfTable: 100},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		_, err = engine.Run(ctx, pool, pol, engine.RunOptions{
			RunID:      uuid.New(),
			RunStart:   time.Now().UTC(),
			PolicyHash: "lock-test",
			Apply:      true,
		})
		if !errors.Is(err, engine.ErrAdvisoryLockHeld) {
			t.Fatalf("expected ErrAdvisoryLockHeld, got %v", err)
		}
	})

	t.Run("apply delete removes eligible users and children, spares held rows", func(t *testing.T) {
		runStart := time.Now().UTC()
		planBefore, err := engine.PlanEntity(ctx, pool, usersEntity, runStart)
		if err != nil {
			t.Fatalf("PlanEntity before apply: %v", err)
		}
		if planBefore.Eligible == 0 {
			t.Fatal("expected at least 1 eligible user in fixtures")
		}

		pol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         1, // Force multiple batches to verify monotonic batch_no
				MaxRowsPerRun:     50000,
				MaxPercentOfTable: 100,
			},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		runID := uuid.New()
		res, err := engine.Run(ctx, pool, pol, engine.RunOptions{
			RunID:      runID,
			RunStart:   runStart,
			PolicyHash: "apply-delete-test",
			Apply:      true,
		})
		if err != nil {
			t.Fatalf("engine.Run apply failed: %v", err)
		}
		if res.DryRun {
			t.Errorf("expected DryRun=false")
		}
		if res.TotalAffected != planBefore.Eligible {
			t.Errorf("expected TotalAffected=%d, got %d", planBefore.Eligible, res.TotalAffected)
		}

		// Post-run invariant: 0 eligible rows remain.
		planAfter, err := engine.PlanEntity(ctx, pool, usersEntity, runStart)
		if err != nil {
			t.Fatalf("PlanEntity after apply: %v", err)
		}
		if planAfter.Eligible != 0 {
			t.Errorf("post-run invariant violated: %d eligible rows still remain", planAfter.Eligible)
		}
		if planAfter.TotalHeld() != planBefore.TotalHeld() {
			t.Errorf("held rows changed: before=%d after=%d", planBefore.TotalHeld(), planAfter.TotalHeld())
		}

		// Verify audit rows are dry_run=false.
		var auditCount int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_audit WHERE run_id = $1 AND dry_run = false", runID).Scan(&auditCount); err != nil {
			t.Fatalf("count apply audit rows: %v", err)
		}
		if auditCount == 0 {
			t.Errorf("expected >0 apply audit rows, got 0")
		}
	})
}
