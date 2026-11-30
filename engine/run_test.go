package engine_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/migrations"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
)

func TestRun_RejectsApplyUntilStep9(t *testing.T) {
	_, err := engine.Run(context.Background(), nil, &policy.Policy{}, engine.RunOptions{
		Apply: true,
	})
	if err == nil {
		t.Fatal("expected error when Apply is true, got nil")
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
