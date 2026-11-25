package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/migrations"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/jackc/pgx/v5/pgxpool"
)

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

func setupFixtures(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	// 1. Ensure migrations are up to date
	_, err := migrations.Run(ctx, pool)
	if err != nil {
		t.Fatalf("failed to apply migrations: %v", err)
	}

	// 2. Load schema
	schemaSQL, err := os.ReadFile(filepath.Join("..", "testdata", "schema.sql"))
	if err != nil {
		t.Fatalf("failed to read testdata/schema.sql: %v", err)
	}
	if _, err := pool.Exec(ctx, string(schemaSQL)); err != nil {
		t.Fatalf("failed to execute testdata/schema.sql: %v", err)
	}

	// 3. Load fixtures
	fixturesSQL, err := os.ReadFile(filepath.Join("..", "testdata", "fixtures.sql"))
	if err != nil {
		t.Fatalf("failed to read testdata/fixtures.sql: %v", err)
	}
	if _, err := pool.Exec(ctx, string(fixturesSQL)); err != nil {
		t.Fatalf("failed to execute testdata/fixtures.sql: %v", err)
	}
}

func TestDifferential_PlanMatchesClassify(t *testing.T) {
	pool := getIntegrationPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()
	setupFixtures(t, ctx, pool)

	entity := policy.EntityPolicy{
		Name:             "users",
		Table:            "users",
		PrimaryKey:       "id",
		Trigger:          "last_activity_at",
		Retention:        "3y",
		Action:           policy.ActionDelete,
		HoldIf:           "kyc_verified = true",
		AnonymizedMarker: "anonymized_at",
	}

	runStart := time.Now().UTC()
	ret, err := entity.RetentionDuration()
	if err != nil {
		t.Fatalf("invalid retention duration: %v", err)
	}
	cutoff := ret.Cutoff(runStart)

	// 1. Compute Summary via SQL
	summary, err := engine.PlanEntity(ctx, pool, entity, runStart)
	if err != nil {
		t.Fatalf("PlanEntity failed: %v", err)
	}

	// 2. Fetch every row from users with its raw facts
	rows, err := pool.Query(ctx, `
		SELECT
			u.id,
			u.last_activity_at,
			u.anonymized_at,
			u.kyc_verified,
			EXISTS (
				SELECT 1 FROM lethe_holds h
				WHERE h.entity = 'users'
				  AND h.record_id = u.id::text
				  AND h.released_at IS NULL
				  AND (h.until IS NULL OR h.until > $1)
			) AS has_row_hold
		FROM users u
		ORDER BY u.id;
	`, runStart)
	if err != nil {
		t.Fatalf("failed to query users: %v", err)
	}
	defer rows.Close()

	reasonCounts := make(map[engine.Reason]int)
	var eligibleIDs []int64
	totalRows := 0

	for rows.Next() {
		totalRows++
		var id int64
		var trigger *time.Time
		var anonymizedAt *time.Time
		var kycVerified bool
		var hasRowHold bool

		err := rows.Scan(&id, &trigger, &anonymizedAt, &kycVerified, &hasRowHold)
		if err != nil {
			t.Fatalf("failed to scan row: %v", err)
		}

		facts := engine.Facts{
			Trigger:      trigger,
			AnonymizedAt: anonymizedAt,
			HeldByRule:   kycVerified,
			HeldByRow:    hasRowHold,
		}

		disposition, reason := engine.Classify(facts, cutoff)
		reasonCounts[reason]++

		if disposition == engine.DispositionProcess {
			eligibleIDs = append(eligibleIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("row iteration error: %v", err)
	}

	// 3. Verify safety net requirement: differential test must cover EVERY reason code
	allReasons := []engine.Reason{
		engine.ReasonExpired,
		engine.ReasonHeldByRow,
		engine.ReasonHeldByRule,
		engine.ReasonNullTrigger,
		engine.ReasonAlreadyAnonymized,
		engine.ReasonNotYetExpired,
	}

	for _, reason := range allReasons {
		if count := reasonCounts[reason]; count == 0 {
			t.Errorf("fixture coverage gap: Reason %q has 0 occurrences in testdata", reason)
		}
	}

	// 4. Assert SQL Plan counts exactly equal Go Classify() counts
	if summary.TotalRows != int64(totalRows) {
		t.Errorf("TotalRows mismatch: SQL summary = %d, Classify = %d", summary.TotalRows, totalRows)
	}
	if summary.Eligible != int64(reasonCounts[engine.ReasonExpired]) {
		t.Errorf("Eligible mismatch: SQL summary = %d, Classify = %d", summary.Eligible, reasonCounts[engine.ReasonExpired])
	}
	if summary.HeldByRow != int64(reasonCounts[engine.ReasonHeldByRow]) {
		t.Errorf("HeldByRow mismatch: SQL summary = %d, Classify = %d", summary.HeldByRow, reasonCounts[engine.ReasonHeldByRow])
	}
	if summary.HeldByRule != int64(reasonCounts[engine.ReasonHeldByRule]) {
		t.Errorf("HeldByRule mismatch: SQL summary = %d, Classify = %d", summary.HeldByRule, reasonCounts[engine.ReasonHeldByRule])
	}
	if summary.NullTrigger != int64(reasonCounts[engine.ReasonNullTrigger]) {
		t.Errorf("NullTrigger mismatch: SQL summary = %d, Classify = %d", summary.NullTrigger, reasonCounts[engine.ReasonNullTrigger])
	}
	if summary.AlreadyAnonymized != int64(reasonCounts[engine.ReasonAlreadyAnonymized]) {
		t.Errorf("AlreadyAnonymized mismatch: SQL summary = %d, Classify = %d", summary.AlreadyAnonymized, reasonCounts[engine.ReasonAlreadyAnonymized])
	}
	if summary.NotYetExpired != int64(reasonCounts[engine.ReasonNotYetExpired]) {
		t.Errorf("NotYetExpired mismatch: SQL summary = %d, Classify = %d", summary.NotYetExpired, reasonCounts[engine.ReasonNotYetExpired])
	}

	// 5. Query candidate IDs directly via SQL candidate query and assert exact ID match
	candidateRows, err := pool.Query(ctx, `
		SELECT id FROM users
		WHERE last_activity_at < $1
		  AND NOT (kyc_verified = true)
		  AND anonymized_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM lethe_holds h
			WHERE h.entity = 'users'
			  AND h.record_id = users.id::text
			  AND h.released_at IS NULL
			  AND (h.until IS NULL OR h.until > $2)
		  )
		ORDER BY id;
	`, cutoff, runStart)
	if err != nil {
		t.Fatalf("failed to query candidates: %v", err)
	}
	defer candidateRows.Close()

	var sqlCandidateIDs []int64
	for candidateRows.Next() {
		var id int64
		if err := candidateRows.Scan(&id); err != nil {
			t.Fatalf("failed to scan candidate id: %v", err)
		}
		sqlCandidateIDs = append(sqlCandidateIDs, id)
	}

	sort.Slice(eligibleIDs, func(i, j int) bool { return eligibleIDs[i] < eligibleIDs[j] })
	sort.Slice(sqlCandidateIDs, func(i, j int) bool { return sqlCandidateIDs[i] < sqlCandidateIDs[j] })

	if !reflect.DeepEqual(sqlCandidateIDs, eligibleIDs) {
		t.Errorf("Candidate ID mismatch:\nSQL candidates: %v\nClassify() candidates: %v", sqlCandidateIDs, eligibleIDs)
	}
}
