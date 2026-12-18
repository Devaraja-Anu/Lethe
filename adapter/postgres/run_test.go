package postgres_test

import (
	"context"
	"errors"
	"hash/crc32"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/adapter/postgres"
	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/hold"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestRun_DryRunAndAudit_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)
	pg := postgres.New(pool)
	strPtr := func(s string) *string { return &s }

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

		res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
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
				},
			},
		}

		runID := uuid.New()
		_, err := engine.Run(ctx, pg, pol, engine.RunOptions{
			RunID:      runID,
			RunStart:   time.Now().UTC(),
			PolicyHash: "test-hash",
		})
		var pfErr *engine.PreflightError
		if !errors.As(err, &pfErr) {
			t.Fatalf("expected *engine.PreflightError, got %v", err)
		}

		var auditCount int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_audit WHERE run_id = $1 AND error IS NOT NULL", runID).Scan(&auditCount); err != nil {
			t.Fatalf("count audit rows: %v", err)
		}
		if auditCount != 1 {
			t.Errorf("expected 1 failure audit row on preflight failure, got %d", auditCount)
		}
	})
}

func TestRun_ApplyDelete_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)
	pg := postgres.New(pool)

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

		_, err := engine.Run(ctx, pg, pol, engine.RunOptions{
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

		_, err := engine.Run(ctx, pg, pol, engine.RunOptions{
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

		_, err = engine.Run(ctx, pg, pol, engine.RunOptions{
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
		planBefore, err := engine.PlanEntity(ctx, pg, usersEntity, runStart)
		if err != nil {
			t.Fatalf("PlanEntity before apply: %v", err)
		}
		if planBefore.Eligible == 0 {
			t.Fatal("expected at least 1 eligible user in fixtures")
		}

		pol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         1,
				MaxRowsPerRun:     50000,
				MaxPercentOfTable: 100,
			},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		runID := uuid.New()
		res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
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

		planAfter, err := engine.PlanEntity(ctx, pg, usersEntity, runStart)
		if err != nil {
			t.Fatalf("PlanEntity after apply: %v", err)
		}
		if planAfter.Eligible != 0 {
			t.Errorf("post-run invariant violated: %d eligible rows still remain", planAfter.Eligible)
		}
		if planAfter.TotalHeld() != planBefore.TotalHeld() {
			t.Errorf("held rows changed: before=%d after=%d", planBefore.TotalHeld(), planAfter.TotalHeld())
		}

		var auditCount int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_audit WHERE run_id = $1 AND dry_run = false", runID).Scan(&auditCount); err != nil {
			t.Fatalf("count apply audit rows: %v", err)
		}
		if auditCount == 0 {
			t.Errorf("expected >0 apply audit rows, got 0")
		}
	})

	t.Run("statement_timeout aborts blocked batch and rolls back cleanly", func(t *testing.T) {
		setupFixtures(t, ctx, pool)

		if _, err := pool.Exec(ctx, "INSERT INTO user_orders (user_id, total_cents) VALUES (1, 500)"); err != nil {
			t.Fatalf("seed user_orders: %v", err)
		}

		blockerConn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire blocker conn: %v", err)
		}
		defer blockerConn.Release()

		blockerTx, err := blockerConn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker tx: %v", err)
		}
		defer blockerTx.Rollback(context.Background())

		if _, err := blockerTx.Exec(ctx, "SELECT id FROM user_orders WHERE user_id = 1 FOR UPDATE"); err != nil {
			t.Fatalf("lock child rows: %v", err)
		}

		var beforeUsers int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&beforeUsers); err != nil {
			t.Fatalf("count users before: %v", err)
		}

		pol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         10,
				MaxRowsPerRun:     50000,
				MaxPercentOfTable: 100,
			},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		runID := uuid.New()
		_, err = engine.Run(ctx, pg, pol, engine.RunOptions{
			RunID:            runID,
			RunStart:         time.Now().UTC(),
			PolicyHash:       "timeout-guard-test",
			Apply:            true,
			StatementTimeout: 50 * time.Millisecond,
		})
		if err == nil {
			t.Fatal("expected statement_timeout error, got nil")
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
			t.Fatalf("expected SQLSTATE 57014 (statement_timeout), got %v", err)
		}

		var afterUsers int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&afterUsers); err != nil {
			t.Fatalf("count users after: %v", err)
		}
		if afterUsers != beforeUsers {
			t.Errorf("expected rollback with 0 deleted users: before=%d after=%d", beforeUsers, afterUsers)
		}

		var auditCount int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_audit WHERE run_id = $1 AND error IS NOT NULL", runID).Scan(&auditCount); err != nil {
			t.Fatalf("count audit rows: %v", err)
		}
		if auditCount != 1 {
			t.Errorf("expected 1 failure audit row on rolled-back batch, got %d", auditCount)
		}
	})

	t.Run("context cancellation aborts in-flight batch, rolls back, and releases advisory lock", func(t *testing.T) {
		setupFixtures(t, ctx, pool)

		if _, err := pool.Exec(ctx, "INSERT INTO user_orders (user_id, total_cents) VALUES (1, 500)"); err != nil {
			t.Fatalf("seed user_orders: %v", err)
		}

		blockerConn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire blocker conn: %v", err)
		}
		defer blockerConn.Release()

		blockerTx, err := blockerConn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker tx: %v", err)
		}
		defer blockerTx.Rollback(context.Background())

		if _, err := blockerTx.Exec(ctx, "SELECT id FROM user_orders WHERE user_id = 1 FOR UPDATE"); err != nil {
			t.Fatalf("lock child rows: %v", err)
		}

		var beforeUsers int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&beforeUsers); err != nil {
			t.Fatalf("count users before: %v", err)
		}

		pol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         10,
				MaxRowsPerRun:     50000,
				MaxPercentOfTable: 100,
			},
			Entities: []policy.EntityPolicy{usersEntity},
		}

		cancelCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		runID := uuid.New()
		_, err = engine.Run(cancelCtx, pg, pol, engine.RunOptions{
			RunID:            runID,
			RunStart:         time.Now().UTC(),
			PolicyHash:       "cancel-guard-test",
			Apply:            true,
			StatementTimeout: 5 * time.Second,
		})
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context cancellation error, got %v", err)
		}

		var afterUsers int64
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&afterUsers); err != nil {
			t.Fatalf("count users after: %v", err)
		}
		if afterUsers != beforeUsers {
			t.Errorf("expected rollback with 0 deleted users: before=%d after=%d", beforeUsers, afterUsers)
		}

		var auditCount int
		if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_audit WHERE run_id = $1 AND error IS NOT NULL", runID).Scan(&auditCount); err != nil {
			t.Fatalf("count audit rows: %v", err)
		}
		if auditCount != 1 {
			t.Errorf("expected 1 failure audit row on cancelled batch, got %d", auditCount)
		}

		lockKey := int32(crc32.ChecksumIEEE([]byte("users")))
		var locked bool
		for range 20 {
			if err := pool.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2)", int32(0x4C455448), lockKey).Scan(&locked); err != nil {
				t.Fatalf("check advisory lock: %v", err)
			}
			if locked {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !locked {
			t.Fatal("advisory lock was leaked after context cancellation")
		}
		if _, err := pool.Exec(ctx, "SELECT pg_advisory_unlock($1, $2)", int32(0x4C455448), lockKey); err != nil {
			t.Fatalf("unlock advisory lock: %v", err)
		}
	})
}

func TestRun_ApplyAnonymize_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)
	pg := postgres.New(pool)
	strPtr := func(s string) *string { return &s }

	ticketsEntity := policy.EntityPolicy{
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

	// Add an expired ticket under an active legal hold to verify holds are spared.
	if _, err := pool.Exec(ctx, `
		INSERT INTO support_tickets (id, email, phone, name, details, closed_at, anonymized_at)
		VALUES (5, 'held@example.com', '555-999', 'Held User', 'Keep me', now() - INTERVAL '2 years', NULL)
	`); err != nil {
		t.Fatalf("insert held ticket: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		TRUNCATE TABLE lethe_holds RESTART IDENTITY;
		INSERT INTO lethe_holds (entity, table_schema, table_name, record_id, reason, basis, until)
		VALUES ('support_tickets', 'public', 'support_tickets', '5', 'Legal Hold', 'Litigation', NULL)
	`); err != nil {
		t.Fatalf("insert ticket hold: %v", err)
	}

	var preExistingAnonAt time.Time
	if err := pool.QueryRow(ctx, "SELECT anonymized_at FROM support_tickets WHERE id = 4").Scan(&preExistingAnonAt); err != nil {
		t.Fatalf("query ticket 4 anonymized_at: %v", err)
	}

	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         1, // Force multiple batches
			MaxRowsPerRun:     50000,
			MaxPercentOfTable: 100,
		},
		Entities: []policy.EntityPolicy{ticketsEntity},
	}

	runStart := time.Now().UTC()
	runID1 := uuid.New()
	res1, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      runID1,
		RunStart:   runStart,
		PolicyHash: "anon-apply-1",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("first anonymize run failed: %v", err)
	}
	if res1.DryRun {
		t.Errorf("expected DryRun=false")
	}
	if res1.TotalAffected != 2 {
		t.Fatalf("expected 2 anonymized tickets (id 1 and 2), got %d", res1.TotalAffected)
	}

	// Verify redacted fields, {id} interpolation, NULL phone, and non-null anonymized_at.
	for _, tc := range []struct {
		id        int64
		wantEmail string
	}{
		{id: 1, wantEmail: "redacted-1@invalid"},
		{id: 2, wantEmail: "redacted-2@invalid"},
	} {
		var email, name, details string
		var phone *string
		var anonAt *time.Time
		if err := pool.QueryRow(ctx, "SELECT email, phone, name, details, anonymized_at FROM support_tickets WHERE id = $1", tc.id).
			Scan(&email, &phone, &name, &details, &anonAt); err != nil {
			t.Fatalf("query ticket %d: %v", tc.id, err)
		}
		if email != tc.wantEmail {
			t.Errorf("ticket %d email = %q, want %q", tc.id, email, tc.wantEmail)
		}
		if phone != nil {
			t.Errorf("ticket %d phone = %q, want NULL", tc.id, *phone)
		}
		if name != "REDACTED" {
			t.Errorf("ticket %d name = %q, want REDACTED", tc.id, name)
		}
		if anonAt == nil {
			t.Errorf("ticket %d anonymized_at is NULL, expected timestamp", tc.id)
		}
	}

	// Verify unexpired (id=3) and held (id=5) tickets were untouched.
	var email3, email5 string
	var anon3, anon5 *time.Time
	if err := pool.QueryRow(ctx, "SELECT email, anonymized_at FROM support_tickets WHERE id = 3").Scan(&email3, &anon3); err != nil {
		t.Fatalf("query ticket 3: %v", err)
	}
	if email3 != "ticket3@example.com" || anon3 != nil {
		t.Errorf("unexpired ticket 3 modified: email=%q anonAt=%v", email3, anon3)
	}
	if err := pool.QueryRow(ctx, "SELECT email, anonymized_at FROM support_tickets WHERE id = 5").Scan(&email5, &anon5); err != nil {
		t.Fatalf("query ticket 5: %v", err)
	}
	if email5 != "held@example.com" || anon5 != nil {
		t.Errorf("held ticket 5 modified: email=%q anonAt=%v", email5, anon5)
	}

	// Verify already-anonymized ticket 4 kept its original anonymized_at timestamp.
	var postAnonAt4 time.Time
	if err := pool.QueryRow(ctx, "SELECT anonymized_at FROM support_tickets WHERE id = 4").Scan(&postAnonAt4); err != nil {
		t.Fatalf("query ticket 4 after run: %v", err)
	}
	if !postAnonAt4.Equal(preExistingAnonAt) {
		t.Errorf("already-anonymized ticket 4 timestamp changed: before=%v after=%v", preExistingAnonAt, postAnonAt4)
	}

	// Idempotency: second run must affect 0 rows.
	runID2 := uuid.New()
	res2, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      runID2,
		RunStart:   runStart,
		PolicyHash: "anon-apply-2",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("second anonymize run failed: %v", err)
	}
	if res2.TotalAffected != 0 {
		t.Errorf("idempotency violated: second run affected %d rows, want 0", res2.TotalAffected)
	}

	// Post-run invariant: 0 eligible rows remain.
	planAfter, err := engine.PlanEntity(ctx, pg, ticketsEntity, runStart)
	if err != nil {
		t.Fatalf("PlanEntity after anonymize: %v", err)
	}
	if planAfter.Eligible != 0 {
		t.Errorf("post-run invariant violated: %d eligible rows remain", planAfter.Eligible)
	}
}

func TestRun_AuditTableCounts_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `
			DROP TABLE IF EXISTS audit_cnt_grandchild;
			DROP TABLE IF EXISTS audit_cnt_direct_cascade;
			DROP TABLE IF EXISTS audit_cnt_child;
			DROP TABLE IF EXISTS audit_cnt_parent;
		`)
	})

	_, err := pool.Exec(ctx, `
		TRUNCATE TABLE lethe_holds RESTART IDENTITY;
		DROP TABLE IF EXISTS audit_cnt_grandchild, audit_cnt_direct_cascade, audit_cnt_child, audit_cnt_parent CASCADE;
		CREATE TABLE audit_cnt_parent (
			id         BIGINT PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL
		);
		CREATE TABLE audit_cnt_child (
			id        BIGINT PRIMARY KEY,
			parent_id BIGINT NOT NULL REFERENCES audit_cnt_parent(id) ON DELETE RESTRICT
		);
		CREATE TABLE audit_cnt_grandchild (
			id       BIGINT PRIMARY KEY,
			child_id BIGINT NOT NULL REFERENCES audit_cnt_child(id) ON DELETE CASCADE
		);
		CREATE TABLE audit_cnt_direct_cascade (
			id        BIGINT PRIMARY KEY,
			parent_id BIGINT NOT NULL REFERENCES audit_cnt_parent(id) ON DELETE CASCADE
		);

		INSERT INTO audit_cnt_parent (id, created_at) VALUES
			(1, '2020-01-01T00:00:00Z'),
			(2, '2020-01-02T00:00:00Z'),
			(3, '2026-01-01T00:00:00Z'); -- not expired

		-- Parent 1: 2 children, 3 grandchildren, 1 direct cascade
		-- Parent 2: 1 child, 0 grandchildren, 2 direct cascades
		-- Parent 3: 1 child, 1 grandchild, 1 direct cascade (untouched)
		INSERT INTO audit_cnt_child (id, parent_id) VALUES
			(10, 1), (11, 1), (20, 2), (30, 3);
		INSERT INTO audit_cnt_grandchild (id, child_id) VALUES
			(100, 10), (101, 10), (102, 11), (300, 30);
		INSERT INTO audit_cnt_direct_cascade (id, parent_id) VALUES
			(1000, 1), (2000, 2), (2001, 2), (3000, 3);
	`)
	if err != nil {
		t.Fatalf("create audit count test tables: %v", err)
	}

	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         10,
			MaxRowsPerRun:     100,
			MaxPercentOfTable: 90,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:       "audit_cnt_parent",
				Table:      "audit_cnt_parent",
				PrimaryKey: "id",
				Trigger:    "created_at",
				Retention:  "1y",
				Action:     policy.ActionDelete,
				Children: []policy.Child{
					{Table: "audit_cnt_child", ForeignKeyColumn: "parent_id"},
				},
			},
		},
	}

	runID := uuid.New()
	runStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	pg := postgres.New(pool)
	res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      runID,
		RunStart:   runStart,
		PolicyHash: "audit-table-counts",
		Actor:      "batch2-auditor",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("engine.Run failed: %v", err)
	}
	if res.TotalAffected != 2 {
		t.Fatalf("TotalAffected = %d, want 2", res.TotalAffected)
	}

	var recordedActor *string
	if err := pool.QueryRow(ctx, "SELECT actor FROM lethe_audit WHERE run_id = $1 LIMIT 1", runID).Scan(&recordedActor); err != nil {
		t.Fatalf("query lethe_audit.actor: %v", err)
	}
	if recordedActor == nil || *recordedActor != "batch2-auditor" {
		t.Fatalf("lethe_audit.actor = %v, want batch2-auditor", recordedActor)
	}

	// Verify append-only protection on lethe_audit and lethe_audit_tables.
	for _, stmt := range []string{
		"UPDATE lethe_audit SET rows_affected = 999 WHERE run_id = $1",
		"DELETE FROM lethe_audit WHERE run_id = $1",
	} {
		if _, err := pool.Exec(ctx, stmt, runID); err == nil {
			t.Fatalf("expected append-only trigger to reject %q", stmt)
		}
	}
	for _, stmt := range []string{
		"UPDATE lethe_audit_tables SET rows_affected = 999",
		"DELETE FROM lethe_audit_tables",
		"TRUNCATE lethe_audit_tables",
		"TRUNCATE lethe_audit CASCADE",
	} {
		if _, err := pool.Exec(ctx, stmt); err == nil {
			t.Fatalf("expected append-only trigger to reject %q", stmt)
		}
	}

	rows, err := pool.Query(ctx, `
		SELECT t.table_name, t.role, SUM(t.rows_affected)
		FROM lethe_audit_tables t
		JOIN lethe_audit a ON a.id = t.audit_id
		WHERE a.run_id = $1
		GROUP BY t.table_name, t.role
	`, runID)
	if err != nil {
		t.Fatalf("query lethe_audit_tables: %v", err)
	}
	defer rows.Close()

	type key struct {
		table string
		role  string
	}
	got := make(map[key]int64)
	for rows.Next() {
		var tbl, role string
		var cnt int64
		if err := rows.Scan(&tbl, &role, &cnt); err != nil {
			t.Fatalf("scan lethe_audit_tables: %v", err)
		}
		got[key{tbl, role}] = cnt
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate lethe_audit_tables: %v", err)
	}

	want := map[key]int64{
		{"audit_cnt_parent", "root"}:            2,
		{"audit_cnt_child", "child"}:            3,
		{"audit_cnt_grandchild", "cascade"}:     3,
		{"audit_cnt_direct_cascade", "cascade"}: 3,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d table count entries (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("lethe_audit_tables[%v] = %d, want %d", k, got[k], w)
		}
	}
}

func TestRun_SchemaQualifiedTables_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS lethe_alt CASCADE`)
	})

	_, err := pool.Exec(ctx, `
		TRUNCATE TABLE lethe_holds RESTART IDENTITY;
		DROP SCHEMA IF EXISTS lethe_alt CASCADE;
		CREATE SCHEMA lethe_alt;
		CREATE TABLE lethe_alt.events (
			id         BIGINT PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL
		);
		CREATE TABLE lethe_alt.event_items (
			id       BIGINT PRIMARY KEY,
			event_id BIGINT NOT NULL REFERENCES lethe_alt.events(id) ON DELETE RESTRICT
		);
		CREATE TABLE lethe_alt.event_tags (
			id       BIGINT PRIMARY KEY,
			event_id BIGINT NOT NULL REFERENCES lethe_alt.events(id) ON DELETE CASCADE
		);

		INSERT INTO lethe_alt.events (id, created_at) VALUES
			(1, '2020-01-01T00:00:00Z'), -- expired, eligible
			(2, '2020-01-02T00:00:00Z'), -- expired, held
			(3, '2026-01-01T00:00:00Z'); -- active
		INSERT INTO lethe_alt.event_items (id, event_id) VALUES
			(10, 1), (11, 1), (20, 2), (30, 3);
		INSERT INTO lethe_alt.event_tags (id, event_id) VALUES
			(100, 1), (200, 2), (300, 3);
	`)
	if err != nil {
		t.Fatalf("create lethe_alt schema: %v", err)
	}

	if _, err := hold.Add(ctx, pool, hold.AddParams{
		Entity:      "alt_events",
		TableSchema: "lethe_alt",
		TableName:   "events",
		PrimaryKey:  "id",
		RecordID:    "2",
		Reason:      "Alt schema hold",
		Actor:       "schema-tester",
	}); err != nil {
		t.Fatalf("hold.Add on lethe_alt.events: %v", err)
	}

	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         10,
			MaxRowsPerRun:     100,
			MaxPercentOfTable: 90,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:       "alt_events",
				Table:      "lethe_alt.events",
				PrimaryKey: "id",
				Trigger:    "created_at",
				Retention:  "1y",
				Action:     policy.ActionDelete,
				Children: []policy.Child{
					{Table: "lethe_alt.event_items", ForeignKeyColumn: "event_id"},
				},
			},
		},
	}

	pg := postgres.New(pool)
	runID := uuid.New()
	runStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      runID,
		RunStart:   runStart,
		PolicyHash: "schema-qualified",
		Actor:      "schema-tester",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("engine.Run failed: %v", err)
	}
	if res.TotalAffected != 1 || res.TotalHeld != 1 {
		t.Fatalf("got TotalAffected=%d TotalHeld=%d, want 1, 1", res.TotalAffected, res.TotalHeld)
	}

	var remaining int64
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM lethe_alt.events").Scan(&remaining); err != nil {
		t.Fatalf("count lethe_alt.events: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("remaining lethe_alt.events = %d, want 2 (held + active)", remaining)
	}

	var schemaCount int64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM lethe_audit_tables t
		JOIN lethe_audit a ON a.id = t.audit_id
		WHERE a.run_id = $1 AND t.table_schema = 'lethe_alt'
	`, runID).Scan(&schemaCount); err != nil {
		t.Fatalf("query lethe_audit_tables schema: %v", err)
	}
	if schemaCount != 3 {
		t.Fatalf("expected 3 lethe_audit_tables rows for lethe_alt, got %d", schemaCount)
	}
}

func TestRun_UpToCap_Integration(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS cap_backlog`)
	})

	if _, err := pool.Exec(ctx, `
		TRUNCATE TABLE lethe_holds RESTART IDENTITY;
		DROP TABLE IF EXISTS cap_backlog CASCADE;
		CREATE TABLE cap_backlog (
			id         BIGINT PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL
		);
		INSERT INTO cap_backlog (id, created_at) VALUES
			(1, '2020-01-01T00:00:00Z'),
			(2, '2020-01-02T00:00:00Z'),
			(3, '2020-01-03T00:00:00Z'),
			(4, '2020-01-04T00:00:00Z'),
			(5, '2020-01-05T00:00:00Z');
	`); err != nil {
		t.Fatalf("create cap_backlog: %v", err)
	}

	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     2,
			MaxPercentOfTable: 100,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:       "cap_backlog",
				Table:      "cap_backlog",
				PrimaryKey: "id",
				Trigger:    "created_at",
				Retention:  "1y",
				Action:     policy.ActionDelete,
			},
		},
	}

	pg := postgres.New(pool)
	runStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Without UpToCap, 5 > MaxRowsPerRun(2) aborts.
	_, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:    uuid.New(),
		RunStart: runStart,
		Apply:    true,
	})
	var cbErr *engine.CircuitBreakerError
	if !errors.As(err, &cbErr) {
		t.Fatalf("expected CircuitBreakerError without UpToCap, got %v", err)
	}

	// With UpToCap, 3 consecutive runs drain 2 + 2 + 1 = 5 rows cleanly.
	wantAffected := []int64{2, 2, 1}
	for i, want := range wantAffected {
		res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
			RunID:    uuid.New(),
			RunStart: runStart,
			Apply:    true,
			UpToCap:  true,
		})
		if err != nil {
			t.Fatalf("UpToCap run %d failed: %v", i+1, err)
		}
		if res.TotalAffected != want {
			t.Fatalf("UpToCap run %d TotalAffected = %d, want %d", i+1, res.TotalAffected, want)
		}
	}

	var remaining int64
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM cap_backlog").Scan(&remaining); err != nil {
		t.Fatalf("count cap_backlog: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining cap_backlog = %d, want 0", remaining)
	}
}
