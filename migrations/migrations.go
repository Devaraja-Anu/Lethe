package migrations

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed *.sql
var sqlFS embed.FS

const (
	// AdvisoryLockClass is the application identifier ("LETH" in ASCII hex = 0x4C455448).
	AdvisoryLockClass int32 = 0x4C455448

	// MigrationLockKey is the dedicated secondary lock key reserved for schema migrations.
	MigrationLockKey int32 = 0

	// ExpectedSchemaVersion is the latest schema version expected by the Lethe binary.
	ExpectedSchemaVersion = 1
)

// Migration represents a single parsed database migration script.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// ErrSchemaMismatch indicates the database schema version does not match engine requirements.
var ErrSchemaMismatch = errors.New("schema version mismatch")

// LoadMigrations parses and returns all embedded migration scripts sorted ascending by version.
func LoadMigrations() ([]Migration, error) {
	entries, err := fs.ReadDir(sqlFS, ".")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}

	var migrations []Migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}

		base := strings.TrimSuffix(entry.Name(), ".sql")
		parts := strings.SplitN(base, "_", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid migration filename format %q (expected '001_name.sql')", entry.Name())
		}

		version, err := strconv.Atoi(parts[0])
		if err != nil || version <= 0 {
			return nil, fmt.Errorf("invalid migration version in filename %q: %w", entry.Name(), err)
		}

		data, err := sqlFS.ReadFile(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration file %q: %w", entry.Name(), err)
		}

		migrations = append(migrations, Migration{
			Version: version,
			Name:    parts[1],
			SQL:     string(data),
		})
	}

	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].Version < migrations[j].Version
	})

	return migrations, nil
}

// Run executes all unapplied migrations sequentially inside transactions.
// It acquires a dedicated session advisory lock to prevent concurrent runs.
func Run(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	// Acquire exclusive migration advisory lock on the dedicated session connection
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1, $2)", AdvisoryLockClass, MigrationLockKey); err != nil {
		return 0, fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	defer func() {
		// Release lock with detached context so cleanup completes even if parent ctx is cancelled
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1, $2)", AdvisoryLockClass, MigrationLockKey)
	}()

	// Ensure version tracking table exists
	const bootstrapSQL = `
	CREATE TABLE IF NOT EXISTS lethe_schema_version (
		version     INT PRIMARY KEY,
		name        TEXT NOT NULL,
		applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
	);`
	if _, err := conn.Exec(ctx, bootstrapSQL); err != nil {
		return 0, fmt.Errorf("bootstrap schema version table: %w", err)
	}

	// Fetch already applied versions
	rows, err := conn.Query(ctx, "SELECT version FROM lethe_schema_version ORDER BY version ASC")
	if err != nil {
		return 0, fmt.Errorf("query applied schema versions: %w", err)
	}
	defer rows.Close()

	applied := make(map[int]bool)
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return 0, fmt.Errorf("scan applied version: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate applied versions: %w", err)
	}

	allMigrations, err := LoadMigrations()
	if err != nil {
		return 0, err
	}

	appliedCount := 0
	for _, m := range allMigrations {
		if applied[m.Version] {
			continue
		}

		if err := applyMigration(ctx, conn, m); err != nil {
			return appliedCount, fmt.Errorf("apply migration %03d_%s: %w", m.Version, m.Name, err)
		}
		appliedCount++
	}

	return appliedCount, nil
}

func applyMigration(ctx context.Context, conn *pgxpool.Conn, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if _, err := tx.Exec(ctx, m.SQL); err != nil {
		return fmt.Errorf("execute SQL: %w", err)
	}

	const recordSQL = "INSERT INTO lethe_schema_version (version, name) VALUES ($1, $2)"
	if _, err := tx.Exec(ctx, recordSQL, m.Version, m.Name); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// CurrentVersion returns the highest schema version recorded in the database.
// Returns 0 without error if the tracking table does not exist.
func CurrentVersion(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var version int
	err := pool.QueryRow(ctx, "SELECT COALESCE(MAX(version), 0) FROM lethe_schema_version").Scan(&version)
	if err != nil {
		var pgErr *pgconn.PgError
		// 42P01 = undefined_table (lethe_schema_version does not exist yet)
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
			return 0, nil
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("query current schema version: %w", err)
	}
	return version, nil
}

// EnsureCompatible validates that the database has the expected schema version applied.
// Returns ErrSchemaMismatch wrapped with clear operational guidance.
func EnsureCompatible(ctx context.Context, pool *pgxpool.Pool) error {
	current, err := CurrentVersion(ctx, pool)
	if err != nil {
		return err
	}

	if current < ExpectedSchemaVersion {
		return fmt.Errorf("%w: database is at version %d, required is %d. Run 'lethe migrate' first",
			ErrSchemaMismatch, current, ExpectedSchemaVersion)
	}
	if current > ExpectedSchemaVersion {
		return fmt.Errorf("%w: database is at version %d, but this binary only supports up to %d",
			ErrSchemaMismatch, current, ExpectedSchemaVersion)
	}

	return nil
}

// Print outputs all embedded migration scripts to w.
func Print(w io.Writer) error {
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}

	for _, m := range migrations {
		header := fmt.Sprintf("-- ========================================================\n-- Migration %03d: %s\n-- ========================================================\n\n", m.Version, m.Name)
		if _, err := io.WriteString(w, header); err != nil {
			return err
		}
		if _, err := io.WriteString(w, m.SQL); err != nil {
			return err
		}
		if !strings.HasSuffix(m.SQL, "\n") {
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	}
	return nil
}
