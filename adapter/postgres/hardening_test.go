package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/adapter/postgres"
	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
)

func TestHardening_ConcurrentRuns(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	// Seed 500 additional expired users so the winning run spans multiple batches.
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, name, email, phone, kyc_verified, last_activity_at, anonymized_at, created_at)
		SELECT
			g,
			'User ' || g,
			'user' || g || '@example.com',
			'555-0000',
			false,
			now() - INTERVAL '4 years',
			NULL,
			now() - INTERVAL '5 years'
		FROM generate_series(100, 599) AS g
	`); err != nil {
		t.Fatalf("seed 500 users: %v", err)
	}

	pg := postgres.New(pool)
	usersEntity := policy.EntityPolicy{
		Name:       "users",
		Table:      "users",
		PrimaryKey: "id",
		Trigger:    "last_activity_at",
		Retention:  "3y",
		Action:     policy.ActionDelete,
		Children:   []policy.Child{{Table: "user_orders", ForeignKeyColumn: "user_id"}},
		HoldIf:     "kyc_verified = true",
	}
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         50,
			MaxRowsPerRun:     50000,
			MaxPercentOfTable: 100,
		},
		Entities: []policy.EntityPolicy{usersEntity},
	}

	runStart := time.Now().UTC()
	planBefore, err := engine.PlanEntity(ctx, pg, usersEntity, runStart)
	if err != nil {
		t.Fatalf("PlanEntity before concurrent runs: %v", err)
	}

	type outcome struct {
		res engine.RunResult
		err error
	}
	results := make([]outcome, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
				RunID:      uuid.New(),
				RunStart:   runStart,
				PolicyHash: fmt.Sprintf("concurrent-%d", idx),
				Apply:      true,
			})
			results[idx] = outcome{res: res, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	var successes, lockContention int
	for _, out := range results {
		if out.err == nil {
			successes++
			if out.res.TotalAffected != planBefore.Eligible {
				t.Errorf("expected winning run to delete %d rows, got %d", planBefore.Eligible, out.res.TotalAffected)
			}
		} else if errors.Is(out.err, engine.ErrAdvisoryLockHeld) {
			lockContention++
		} else {
			t.Fatalf("unexpected error in concurrent run: %v", out.err)
		}
	}

	if successes != 1 || lockContention != 1 {
		t.Fatalf("expected 1 success and 1 ErrAdvisoryLockHeld, got successes=%d lockContention=%d", successes, lockContention)
	}
}

type cancelAfterNBatchesAdapter struct {
	adapter.Adapter
	cancelAfter int
	cancel      context.CancelFunc
}

func (c *cancelAfterNBatchesAdapter) BeginEntity(ctx context.Context, entityName string) (adapter.EntitySession, error) {
	sess, err := c.Adapter.BeginEntity(ctx, entityName)
	if err != nil {
		return nil, err
	}
	return &cancelAfterNBatchesSession{
		EntitySession: sess,
		cancelAfter:   c.cancelAfter,
		cancel:        c.cancel,
	}, nil
}

type cancelAfterNBatchesSession struct {
	adapter.EntitySession
	cancelAfter int
	batches     int
	cancel      context.CancelFunc
}

func (s *cancelAfterNBatchesSession) DeleteBatch(ctx context.Context, req adapter.BatchRequest) (adapter.BatchResult, error) {
	res, err := s.EntitySession.DeleteBatch(ctx, req)
	if err != nil {
		return res, err
	}
	s.batches++
	if s.batches >= s.cancelAfter {
		s.cancel()
	}
	return res, nil
}

func TestHardening_CrashAndResume(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	// Seed 1,000 expired users.
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, name, email, phone, kyc_verified, last_activity_at, anonymized_at, created_at)
		SELECT
			g,
			'CrashUser ' || g,
			'crash' || g || '@example.com',
			'555-0000',
			false,
			now() - INTERVAL '4 years',
			NULL,
			now() - INTERVAL '5 years'
		FROM generate_series(100, 1099) AS g
	`); err != nil {
		t.Fatalf("seed 1000 users: %v", err)
	}

	usersEntity := policy.EntityPolicy{
		Name:       "users",
		Table:      "users",
		PrimaryKey: "id",
		Trigger:    "last_activity_at",
		Retention:  "3y",
		Action:     policy.ActionDelete,
		Children:   []policy.Child{{Table: "user_orders", ForeignKeyColumn: "user_id"}},
		HoldIf:     "kyc_verified = true",
	}
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         100,
			MaxRowsPerRun:     50000,
			MaxPercentOfTable: 100,
		},
		Entities: []policy.EntityPolicy{usersEntity},
	}

	pg := postgres.New(pool)
	runStart := time.Now().UTC()

	planBefore, err := engine.PlanEntity(ctx, pg, usersEntity, runStart)
	if err != nil {
		t.Fatalf("PlanEntity before crash run: %v", err)
	}

	// Run 1: Simulate crash/cancel right after 3 committed batches (300 rows).
	crashCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	crashingAdapter := &cancelAfterNBatchesAdapter{
		Adapter:     pg,
		cancelAfter: 3,
		cancel:      cancel,
	}

	runID1 := uuid.New()
	_, err = engine.Run(crashCtx, crashingAdapter, pol, engine.RunOptions{
		RunID:      runID1,
		RunStart:   runStart,
		PolicyHash: "crash-run-1",
		Apply:      true,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from simulated crash, got %v", err)
	}

	// Run 2: Resume cleanly and finish the remaining eligible rows.
	runID2 := uuid.New()
	res2, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      runID2,
		RunStart:   runStart,
		PolicyHash: "resume-run-2",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("resumed run failed: %v", err)
	}
	wantRemaining := planBefore.Eligible - 300
	if res2.TotalAffected != wantRemaining {
		t.Fatalf("expected resumed run to delete remaining %d rows, got %d", wantRemaining, res2.TotalAffected)
	}

	planAfter, err := engine.PlanEntity(ctx, pg, usersEntity, runStart)
	if err != nil {
		t.Fatalf("PlanEntity after resume: %v", err)
	}
	if planAfter.Eligible != 0 {
		t.Errorf("expected 0 eligible rows after resume, got %d", planAfter.Eligible)
	}
}

func TestHardening_ScaleAndExplainAnalyze(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS scale_events;
		CREATE TABLE scale_events (
			id         BIGSERIAL PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL,
			payload    TEXT NOT NULL
		);
		CREATE INDEX idx_scale_events_created_at ON scale_events (created_at);

		INSERT INTO scale_events (created_at, payload)
		SELECT
			CASE WHEN g <= 50000 THEN now() - INTERVAL '2 years' ELSE now() - INTERVAL '1 month' END,
			'payload'
		FROM generate_series(1, 100000) AS g;

		TRUNCATE TABLE lethe_holds RESTART IDENTITY;
		INSERT INTO lethe_holds (table_schema, table_name, record_id, reason)
		SELECT 'public', 'scale_events', g::text, 'Scale hold'
		FROM generate_series(1, 5000) AS g;

		ANALYZE scale_events;
		ANALYZE lethe_holds;
	`); err != nil {
		t.Fatalf("setup 100k scale_events: %v", err)
	}
	defer pool.Exec(context.Background(), "DROP TABLE IF EXISTS scale_events")

	runStart := time.Now().UTC()
	cutoff := runStart.AddDate(-1, 0, 0)

	// Verify EXPLAIN (ANALYZE, BUFFERS) on the batch candidate query uses idx_lethe_holds_active.
	rows, err := pool.Query(ctx, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id FROM scale_events
		WHERE created_at IS NOT NULL
		  AND created_at < $1
		  AND NOT EXISTS (
		    SELECT 1 FROM lethe_holds h
		    WHERE h.entity = 'scale_events'
		      AND h.record_id = scale_events.id::text
		      AND h.released_at IS NULL
		      AND (h.until IS NULL OR h.until > $2)
		  )
		ORDER BY id ASC
		LIMIT 1000
		FOR UPDATE SKIP LOCKED
	`, cutoff, runStart)
	if err != nil {
		t.Fatalf("EXPLAIN ANALYZE failed: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scan explain line: %v", err)
		}
		planLines = append(planLines, line)
	}
	rows.Close()

	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "idx_lethe_holds_active") {
		t.Logf("EXPLAIN plan:\n%s", planText)
		if strings.Contains(planText, "Seq Scan on lethe_holds") {
			t.Errorf("expected index usage on lethe_holds, got Seq Scan")
		}
	}

	pg := postgres.New(pool)
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         5000,
			MaxRowsPerRun:     100000,
			MaxPercentOfTable: 60,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:       "scale_events",
				Table:      "scale_events",
				PrimaryKey: "id",
				Trigger:    "created_at",
				Retention:  "1y",
				Action:     policy.ActionDelete,
			},
		},
	}

	res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      uuid.New(),
		RunStart:   runStart,
		PolicyHash: "scale-100k",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("scale run failed: %v", err)
	}
	// 50,000 expired minus 5,000 held = 45,000 deleted.
	if res.TotalAffected != 45000 {
		t.Errorf("expected 45000 deleted rows, got %d", res.TotalAffected)
	}
}

func TestHardening_MillionRows(t *testing.T) {
	if os.Getenv("LETHE_SCALE_TEST") != "1" {
		t.Skip("set LETHE_SCALE_TEST=1 to run the 1,000,000-row scale benchmark")
	}

	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS scale_million_events;
		CREATE TABLE scale_million_events (
			id         BIGSERIAL PRIMARY KEY,
			created_at TIMESTAMPTZ NOT NULL,
			payload    TEXT NOT NULL
		);
		CREATE INDEX idx_scale_million_created_at ON scale_million_events (created_at);

		INSERT INTO scale_million_events (created_at, payload)
		SELECT
			CASE WHEN g <= 500000 THEN now() - INTERVAL '2 years' ELSE now() - INTERVAL '1 month' END,
			'payload'
		FROM generate_series(1, 1000000) AS g;

		TRUNCATE TABLE lethe_holds RESTART IDENTITY;
		INSERT INTO lethe_holds (table_schema, table_name, record_id, reason)
		SELECT 'public', 'scale_million_events', g::text, 'Million scale hold'
		FROM generate_series(1, 10000) AS g;

		ANALYZE scale_million_events;
		ANALYZE lethe_holds;
	`); err != nil {
		t.Fatalf("setup 1M scale_million_events: %v", err)
	}
	defer pool.Exec(context.Background(), "DROP TABLE IF EXISTS scale_million_events")

	runStart := time.Now().UTC()
	cutoff := runStart.AddDate(-1, 0, 0)

	rows, err := pool.Query(ctx, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id FROM scale_million_events
		WHERE created_at IS NOT NULL
		  AND created_at < $1
		  AND NOT EXISTS (
		    SELECT 1 FROM lethe_holds h
		    WHERE h.table_schema = 'public'
		      AND h.table_name = 'scale_million_events'
		      AND h.record_id = scale_million_events.id::text
		      AND h.released_at IS NULL
		      AND (h.until IS NULL OR h.until > $2)
		  )
		ORDER BY id ASC
		LIMIT 10000
		FOR UPDATE SKIP LOCKED
	`, cutoff, runStart)
	if err != nil {
		t.Fatalf("EXPLAIN ANALYZE 1M failed: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatalf("scan explain line: %v", err)
		}
		planLines = append(planLines, line)
	}
	rows.Close()
	planText := strings.Join(planLines, "\n")
	if strings.Contains(planText, "Seq Scan on lethe_holds") {
		t.Fatalf("expected index usage on lethe_holds, got Seq Scan:\n%s", planText)
	}

	pg := postgres.New(pool)
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         10000,
			MaxRowsPerRun:     500000,
			MaxPercentOfTable: 60,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:       "scale_million_events",
				Table:      "scale_million_events",
				PrimaryKey: "id",
				Trigger:    "created_at",
				Retention:  "1y",
				Action:     policy.ActionDelete,
			},
		},
	}

	start := time.Now()
	res, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      uuid.New(),
		RunStart:   runStart,
		PolicyHash: "scale-1m",
		Actor:      "scale-test",
		Apply:      true,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("1M scale run failed: %v", err)
	}
	if res.TotalAffected != 490000 {
		t.Fatalf("expected 490000 deleted rows, got %d", res.TotalAffected)
	}
	t.Logf("Deleted 490,000 of 1,000,000 rows (10,000 held) in %v", elapsed)
}

func TestHardening_PostRunInvariant(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	strPtr := func(s string) *string { return &s }
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     50000,
			MaxPercentOfTable: 100,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:       "users",
				Table:      "users",
				PrimaryKey: "id",
				Trigger:    "last_activity_at",
				Retention:  "3y",
				Action:     policy.ActionDelete,
				Children:   []policy.Child{{Table: "user_orders", ForeignKeyColumn: "user_id"}},
				HoldIf:     "kyc_verified = true",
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

	runStart := time.Now().UTC()
	pg := postgres.New(pool)
	if _, err := engine.Run(ctx, pg, pol, engine.RunOptions{
		RunID:      uuid.New(),
		RunStart:   runStart,
		PolicyHash: "invariant-check",
		Apply:      true,
	}); err != nil {
		t.Fatalf("apply run failed: %v", err)
	}

	// Global post-run invariant 1: no non-held user older than 3y cutoff remains.
	usersCutoff := runStart.AddDate(-3, 0, 0)
	var remainingUsers int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM users u
		WHERE u.last_activity_at IS NOT NULL
		  AND u.last_activity_at < $1
		  AND NOT (u.kyc_verified = true)
		  AND NOT EXISTS (
			SELECT 1 FROM lethe_holds h
			WHERE h.entity = 'users'
			  AND h.record_id = u.id::text
			  AND h.released_at IS NULL
			  AND (h.until IS NULL OR h.until > $2)
		  )
	`, usersCutoff, runStart).Scan(&remainingUsers); err != nil {
		t.Fatalf("check users invariant: %v", err)
	}
	if remainingUsers != 0 {
		t.Errorf("post-run invariant violated for users: %d non-held expired rows remain", remainingUsers)
	}

	// Global post-run invariant 2: no non-held support_ticket older than 1y cutoff remains un-anonymized.
	ticketsCutoff := runStart.AddDate(-1, 0, 0)
	var remainingTickets int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM support_tickets t
		WHERE t.closed_at IS NOT NULL
		  AND t.closed_at < $1
		  AND t.anonymized_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM lethe_holds h
			WHERE h.entity = 'support_tickets'
			  AND h.record_id = t.id::text
			  AND h.released_at IS NULL
			  AND (h.until IS NULL OR h.until > $2)
		  )
	`, ticketsCutoff, runStart).Scan(&remainingTickets); err != nil {
		t.Fatalf("check support_tickets invariant: %v", err)
	}
	if remainingTickets != 0 {
		t.Errorf("post-run invariant violated for support_tickets: %d non-held expired rows remain un-anonymized", remainingTickets)
	}
}
