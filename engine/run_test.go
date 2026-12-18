package engine_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/audit"
	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
)

type fakeAdapter struct {
	resolveHoldsErr error
	preflightIssues []adapter.Issue
	preflightErr    error
	summaries       map[string]adapter.EntitySummary
	audits          []audit.Record
	beginErr        error
	session         *fakeSession
}

func (f *fakeAdapter) ResolveHolds(_ context.Context, _ []policy.EntityPolicy) error {
	return f.resolveHoldsErr
}

func (f *fakeAdapter) PreflightEntity(_ context.Context, entity policy.EntityPolicy) ([]adapter.Issue, error) {
	if f.preflightErr != nil {
		return nil, f.preflightErr
	}
	var out []adapter.Issue
	for _, iss := range f.preflightIssues {
		if iss.Entity == "" || iss.Entity == entity.Name {
			out = append(out, iss)
		}
	}
	return out, nil
}

func (f *fakeAdapter) PlanEntity(_ context.Context, entity policy.EntityPolicy, runStart time.Time) (adapter.EntitySummary, error) {
	if s, ok := f.summaries[entity.Name]; ok {
		return s, nil
	}
	ret, _ := entity.RetentionDuration()
	return adapter.EntitySummary{
		EntityName: entity.Name,
		TableName:  entity.Table,
		Action:     entity.Action,
		Retention:  entity.Retention,
		Cutoff:     ret.Cutoff(runStart),
	}, nil
}

func (f *fakeAdapter) WriteAudit(_ context.Context, rec audit.Record) error {
	f.audits = append(f.audits, rec)
	return nil
}

func (f *fakeAdapter) BeginEntity(_ context.Context, _ string) (adapter.EntitySession, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	if f.session == nil {
		f.session = &fakeSession{}
	}
	return f.session, nil
}

type fakeSession struct {
	batchCounts  []int
	idx          int
	closed       bool
	requests     []adapter.BatchRequest
	anonRequests []adapter.BatchRequest
	batchErr     error
	failAtCall   int
}

func (s *fakeSession) DeleteBatch(_ context.Context, req adapter.BatchRequest) (adapter.BatchResult, error) {
	s.requests = append(s.requests, req)
	if s.batchErr != nil && len(s.requests) == s.failAtCall {
		return adapter.BatchResult{}, s.batchErr
	}
	if s.idx >= len(s.batchCounts) {
		return adapter.BatchResult{RowsAffected: 0}, nil
	}
	n := s.batchCounts[s.idx]
	s.idx++
	return adapter.BatchResult{RowsAffected: n}, nil
}

func (s *fakeSession) AnonymizeBatch(_ context.Context, req adapter.BatchRequest) (adapter.BatchResult, error) {
	s.anonRequests = append(s.anonRequests, req)
	if s.idx >= len(s.batchCounts) {
		return adapter.BatchResult{RowsAffected: 0}, nil
	}
	n := s.batchCounts[s.idx]
	s.idx++
	return adapter.BatchResult{RowsAffected: n}, nil
}

func (s *fakeSession) Close() error {
	s.closed = true
	return nil
}

func TestRun_ApplyAnonymize_FakeAdapter(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	sess := &fakeSession{batchCounts: []int{2, 1}}
	fa := &fakeAdapter{
		summaries: map[string]adapter.EntitySummary{
			"tickets": {EntityName: "tickets", TableName: "support_tickets", TotalRows: 10, Eligible: 3},
		},
		session: sess,
	}

	res, err := engine.Run(context.Background(), fa, &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     100,
			MaxPercentOfTable: 100,
		},
		Entities: []policy.EntityPolicy{
			{
				Name:             "tickets",
				Table:            "support_tickets",
				PrimaryKey:       "id",
				Trigger:          "closed_at",
				Retention:        "1y",
				Action:           policy.ActionAnonymize,
				AnonymizedMarker: "anonymized_at",
				Anonymize: map[string]*string{
					"email": strPtr("redacted-{id}@invalid"),
					"phone": nil,
				},
			},
		},
	}, engine.RunOptions{
		RunID:      uuid.New(),
		RunStart:   time.Now().UTC(),
		PolicyHash: "anon-hash",
		Apply:      true,
	})
	if err != nil {
		t.Fatalf("apply anonymize failed: %v", err)
	}
	if res.DryRun || res.TotalAffected != 3 || res.BatchesWritten != 2 {
		t.Fatalf("unexpected apply result: %+v", res)
	}
	if !sess.closed {
		t.Fatal("expected entity session to be closed")
	}
	if len(sess.requests) != 0 {
		t.Fatalf("expected 0 DeleteBatch calls, got %d", len(sess.requests))
	}
	if len(sess.anonRequests) != 2 || sess.anonRequests[0].BatchNo != 1 || sess.anonRequests[1].BatchNo != 2 {
		t.Fatalf("unexpected AnonymizeBatch requests: %+v", sess.anonRequests)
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

func TestRun_Orchestration_FakeAdapter(t *testing.T) {
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     100,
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
			},
		},
	}

	t.Run("dry-run writes audit without opening entity session", func(t *testing.T) {
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users": {EntityName: "users", TableName: "users", TotalRows: 10, Eligible: 3, HeldByRow: 1},
			},
		}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID:      uuid.New(),
			RunStart:   time.Now().UTC(),
			PolicyHash: "abc123",
			Actor:      "ci-runner",
		})
		if err != nil {
			t.Fatalf("dry-run failed: %v", err)
		}
		if !res.DryRun || res.BatchesWritten != 1 || res.TotalAffected != 3 || res.TotalHeld != 1 {
			t.Fatalf("unexpected dry-run result: %+v", res)
		}
		if len(fa.audits) != 1 || !fa.audits[0].DryRun || fa.audits[0].Actor != "ci-runner" {
			t.Fatalf("expected 1 dry_run audit with actor=ci-runner, got %+v", fa.audits)
		}
		if fa.session != nil {
			t.Fatal("expected no entity session opened during dry-run")
		}
	})

	t.Run("apply loops batches monotonically and closes session", func(t *testing.T) {
		sess := &fakeSession{batchCounts: []int{2, 1}}
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users": {EntityName: "users", TableName: "users", TotalRows: 10, Eligible: 3, HeldByRow: 1},
			},
			session: sess,
		}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID:      uuid.New(),
			RunStart:   time.Now().UTC(),
			PolicyHash: "abc123",
			Actor:      "ops-user",
			Apply:      true,
		})
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		if res.DryRun || res.TotalAffected != 3 || res.BatchesWritten != 2 {
			t.Fatalf("unexpected apply result: %+v", res)
		}
		if !sess.closed {
			t.Fatal("expected entity session to be closed")
		}
		if len(sess.requests) != 2 || sess.requests[0].BatchNo != 1 || sess.requests[1].BatchNo != 2 || sess.requests[0].Actor != "ops-user" {
			t.Fatalf("unexpected batch requests: %+v", sess.requests)
		}
	})

	t.Run("preflight failure writes _preflight audit without opening session", func(t *testing.T) {
		fa := &fakeAdapter{
			preflightIssues: []adapter.Issue{
				{Entity: "users", Kind: adapter.IssueUncoveredForeignKey, Message: "uncovered"},
			},
		}
		_, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{Apply: true})
		var pfErr *engine.PreflightError
		if !errors.As(err, &pfErr) {
			t.Fatalf("expected PreflightError, got %v", err)
		}
		if fa.session != nil {
			t.Fatal("expected no session on preflight failure")
		}
		if len(fa.audits) != 1 || fa.audits[0].Entity != "_preflight" || fa.audits[0].Error == nil {
			t.Fatalf("expected 1 _preflight error audit, got %+v", fa.audits)
		}
	})

	t.Run("dry-run records breaker error in audit, evaluates remaining entities, and returns CircuitBreakerError", func(t *testing.T) {
		multiPol := &policy.Policy{
			Version: 1,
			Defaults: policy.Defaults{
				BatchSize:         2,
				MaxRowsPerRun:     5,
				MaxPercentOfTable: 50,
			},
			Entities: []policy.EntityPolicy{
				{
					Name:       "users",
					Table:      "users",
					PrimaryKey: "id",
					Trigger:    "created_at",
					Retention:  "3y",
					Action:     policy.ActionDelete,
				},
				{
					Name:       "events",
					Table:      "events",
					PrimaryKey: "id",
					Trigger:    "created_at",
					Retention:  "1y",
					Action:     policy.ActionDelete,
				},
			},
		}
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users":  {EntityName: "users", TableName: "users", TotalRows: 100, Eligible: 6, HeldByRow: 1},
				"events": {EntityName: "events", TableName: "events", TotalRows: 100, Eligible: 2, HeldByRow: 0},
			},
		}
		res, err := engine.Run(context.Background(), fa, multiPol, engine.RunOptions{
			RunID:      uuid.New(),
			RunStart:   time.Now().UTC(),
			PolicyHash: "abc123",
			Apply:      false,
		})
		var cbErr *engine.CircuitBreakerError
		if !errors.As(err, &cbErr) {
			t.Fatalf("expected CircuitBreakerError, got %v", err)
		}
		if len(res.Entities) != 2 {
			t.Fatalf("expected 2 entity results (remaining entities still evaluated), got %d", len(res.Entities))
		}
		if res.Entities[0].Error == "" || res.Entities[1].Error != "" {
			t.Fatalf("unexpected entity errors: %+v", res.Entities)
		}
		if len(fa.audits) != 2 {
			t.Fatalf("expected 2 dry_run audits, got %d", len(fa.audits))
		}
		if !fa.audits[0].DryRun || fa.audits[0].Error == nil || *fa.audits[0].Error == "" {
			t.Fatalf("expected first audit to record dry_run=true and breaker error, got %+v", fa.audits[0])
		}
		if !fa.audits[1].DryRun || fa.audits[1].Error != nil {
			t.Fatalf("expected second audit to record dry_run=true and nil error, got %+v", fa.audits[1])
		}
	})
}

func TestRun_FailureAudit_FakeAdapter(t *testing.T) {
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     5,
			MaxPercentOfTable: 50,
		},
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

	t.Run("BeginEntity failure records audit", func(t *testing.T) {
		fa := &fakeAdapter{beginErr: engine.ErrAdvisoryLockHeld}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID: uuid.New(),
			Apply: true,
		})
		if !errors.Is(err, engine.ErrAdvisoryLockHeld) {
			t.Fatalf("expected ErrAdvisoryLockHeld, got %v", err)
		}
		if res.BatchesWritten != 1 || len(fa.audits) != 1 {
			t.Fatalf("expected 1 failure audit, got batches=%d audits=%+v", res.BatchesWritten, fa.audits)
		}
		if fa.audits[0].Error == nil || fa.audits[0].DryRun || fa.audits[0].BatchNo != 1 {
			t.Fatalf("unexpected failure audit record: %+v", fa.audits[0])
		}
	})

	t.Run("apply circuit breaker trip records audit", func(t *testing.T) {
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users": {EntityName: "users", TableName: "users", TotalRows: 100, Eligible: 10, HeldByRow: 2},
			},
		}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID: uuid.New(),
			Apply: true,
		})
		var cbErr *engine.CircuitBreakerError
		if !errors.As(err, &cbErr) {
			t.Fatalf("expected CircuitBreakerError, got %v", err)
		}
		if res.BatchesWritten != 1 || len(fa.audits) != 1 {
			t.Fatalf("expected 1 failure audit, got batches=%d audits=%+v", res.BatchesWritten, fa.audits)
		}
		if fa.audits[0].Error == nil || fa.audits[0].RowsHeld != 2 {
			t.Fatalf("unexpected breaker audit record: %+v", fa.audits[0])
		}
	})

	t.Run("mid-run batch failure increments batch_no and records audit", func(t *testing.T) {
		boom := errors.New("statement timeout")
		sess := &fakeSession{
			batchCounts: []int{2, 2},
			batchErr:    boom,
			failAtCall:  2,
		}
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users": {EntityName: "users", TableName: "users", TotalRows: 100, Eligible: 4},
			},
			session: sess,
		}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID: uuid.New(),
			Apply: true,
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom error, got %v", err)
		}
		if res.BatchesWritten != 2 || len(fa.audits) != 1 {
			t.Fatalf("expected BatchesWritten=2 and 1 failure audit, got batches=%d audits=%+v", res.BatchesWritten, fa.audits)
		}
		if fa.audits[0].BatchNo != 2 || fa.audits[0].Error == nil {
			t.Fatalf("expected failure audit at batch_no=2, got %+v", fa.audits[0])
		}
	})

	t.Run("cancelled context still records abort audit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		fa := &fakeAdapter{}
		res, err := engine.Run(ctx, fa, pol, engine.RunOptions{
			RunID: uuid.New(),
			Apply: true,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if res.BatchesWritten != 1 || len(fa.audits) != 1 || fa.audits[0].Error == nil {
			t.Fatalf("expected 1 abort audit, got batches=%d audits=%+v", res.BatchesWritten, fa.audits)
		}
	})
}

func TestRun_UpToCap_FakeAdapter(t *testing.T) {
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     3,
			MaxPercentOfTable: 50,
		},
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

	t.Run("dry-run caps planned rows without error", func(t *testing.T) {
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				// 10 total, 50% = 5, max_rows_per_run = 3 -> effective cap = 3
				"users": {EntityName: "users", TableName: "users", TotalRows: 10, Eligible: 8, HeldByRow: 1},
			},
		}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID:   uuid.New(),
			UpToCap: true,
		})
		if err != nil {
			t.Fatalf("dry-run UpToCap failed: %v", err)
		}
		if res.TotalAffected != 3 || fa.audits[0].RowsAffected != 3 || fa.audits[0].Error != nil {
			t.Fatalf("expected capped planned rows=3 with nil error, got res=%+v audit=%+v", res, fa.audits[0])
		}
	})

	t.Run("apply stops at min(max_rows_per_run, max_percent_of_table)", func(t *testing.T) {
		sess := &fakeSession{batchCounts: []int{2, 1, 2}}
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				// 4 total, 50% = 2 (< max_rows_per_run=3) -> effective cap = 2
				"users": {EntityName: "users", TableName: "users", TotalRows: 4, Eligible: 4},
			},
			session: sess,
		}
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID:   uuid.New(),
			Apply:   true,
			UpToCap: true,
		})
		if err != nil {
			t.Fatalf("apply UpToCap failed: %v", err)
		}
		if res.TotalAffected != 2 || len(sess.requests) != 1 || sess.requests[0].Limit != 2 {
			t.Fatalf("expected 1 batch of 2 rows, got res=%+v reqs=%+v", res, sess.requests)
		}
	})
}

func TestRun_BatchPause_FakeAdapter(t *testing.T) {
	pol := &policy.Policy{
		Version: 1,
		Defaults: policy.Defaults{
			BatchSize:         2,
			MaxRowsPerRun:     100,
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
			},
		},
	}

	t.Run("pauses between batches", func(t *testing.T) {
		sess := &fakeSession{batchCounts: []int{2, 2, 1}}
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users": {EntityName: "users", TableName: "users", TotalRows: 10, Eligible: 5},
			},
			session: sess,
		}
		start := time.Now()
		res, err := engine.Run(context.Background(), fa, pol, engine.RunOptions{
			RunID:      uuid.New(),
			Apply:      true,
			BatchPause: 25 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("BatchPause run failed: %v", err)
		}
		if res.TotalAffected != 5 {
			t.Fatalf("TotalAffected = %d, want 5", res.TotalAffected)
		}
		// 3 batches -> 2 pauses of 25ms = >= 45ms.
		if elapsed < 40*time.Millisecond {
			t.Fatalf("expected elapsed >= 40ms for 2 pauses, got %v", elapsed)
		}
	})

	t.Run("context cancellation interrupts batch pause", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		sess := &fakeSession{batchCounts: []int{2, 2, 1}}
		fa := &fakeAdapter{
			summaries: map[string]adapter.EntitySummary{
				"users": {EntityName: "users", TableName: "users", TotalRows: 10, Eligible: 5},
			},
			session: sess,
		}
		_, err := engine.Run(ctx, fa, pol, engine.RunOptions{
			RunID:      uuid.New(),
			Apply:      true,
			BatchPause: 5 * time.Second,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if len(fa.audits) != 1 || fa.audits[0].Error == nil {
			t.Fatalf("expected 1 abort audit on cancelled pause, got %+v", fa.audits)
		}
	})
}
