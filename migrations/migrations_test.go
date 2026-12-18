package migrations

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLoadMigrations(t *testing.T) {
	list, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations failed: %v", err)
	}

	if len(list) == 0 {
		t.Fatal("expected at least 1 migration, got 0")
	}

	m1 := list[0]
	if m1.Version != 1 {
		t.Errorf("expected version 1, got %d", m1.Version)
	}
	if m1.Name != "create_lethe_tables" {
		t.Errorf("expected name 'create_lethe_tables', got %q", m1.Name)
	}
	if !strings.Contains(m1.SQL, "lethe_holds") {
		t.Errorf("expected SQL to contain 'lethe_holds'")
	}
	if !strings.Contains(m1.SQL, "batch_no") {
		t.Errorf("expected SQL to contain 'batch_no' constraint on lethe_audit")
	}
}

func TestPrint(t *testing.T) {
	var buf bytes.Buffer
	err := Print(&buf)
	if err != nil {
		t.Fatalf("Print failed: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "Migration 001: create_lethe_tables") {
		t.Errorf("expected output to contain migration header, got: %s", out)
	}
	if !strings.Contains(out, "CREATE TABLE IF NOT EXISTS lethe_audit") {
		t.Errorf("expected output to contain audit table DDL")
	}
}

func getTestPool(t *testing.T) *pgxpool.Pool {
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

func TestIntegration_MigrationsLifecycle(t *testing.T) {
	pool := getTestPool(t)
	if pool == nil {
		return
	}
	defer pool.Close()

	ctx := context.Background()

	// Clean slate for testing
	_, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS lethe_audit_tables CASCADE;
		DROP TABLE IF EXISTS lethe_audit CASCADE;
		DROP TABLE IF EXISTS lethe_holds CASCADE;
		DROP TABLE IF EXISTS lethe_schema_version CASCADE;
	`)
	if err != nil {
		t.Fatalf("failed to reset tables: %v", err)
	}

	// 1. Initial state: table doesn't exist, version should be 0
	ver, err := CurrentVersion(ctx, pool)
	if err != nil {
		t.Fatalf("CurrentVersion failed on fresh DB: %v", err)
	}
	if ver != 0 {
		t.Fatalf("expected version 0 on fresh DB, got %d", ver)
	}

	// 2. EnsureCompatible should fail with ErrSchemaMismatch
	err = EnsureCompatible(ctx, pool)
	if err == nil || !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("expected ErrSchemaMismatch before migrations, got %v", err)
	}

	// 3. Run migrations: should apply all ExpectedSchemaVersion migrations
	applied, err := Run(ctx, pool)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if applied != ExpectedSchemaVersion {
		t.Fatalf("expected %d migrations applied, got %d", ExpectedSchemaVersion, applied)
	}

	// 4. CurrentVersion should now be ExpectedSchemaVersion
	ver, err = CurrentVersion(ctx, pool)
	if err != nil {
		t.Fatalf("CurrentVersion failed after migration: %v", err)
	}
	if ver != ExpectedSchemaVersion {
		t.Fatalf("expected version %d, got %d", ExpectedSchemaVersion, ver)
	}

	// 5. EnsureCompatible should now succeed
	if err := EnsureCompatible(ctx, pool); err != nil {
		t.Fatalf("EnsureCompatible failed after migration: %v", err)
	}

	// 6. Running migrations again should be an idempotent no-op
	applied, err = Run(ctx, pool)
	if err != nil {
		t.Fatalf("second Run failed: %v", err)
	}
	if applied != 0 {
		t.Fatalf("expected 0 migrations applied on re-run, got %d", applied)
	}

	// 7. Verify tables and schema constraints
	// Verify batch_no constraint on lethe_audit
	var colCount int
	err = pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns 
		WHERE table_name = 'lethe_audit' AND column_name = 'batch_no'
	`).Scan(&colCount)
	if err != nil {
		t.Fatalf("querying information_schema failed: %v", err)
	}
	if colCount != 1 {
		t.Fatalf("expected batch_no column in lethe_audit")
	}
}
