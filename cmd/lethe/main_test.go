package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestResolveActor(t *testing.T) {
	t.Run("flag takes precedence over env", func(t *testing.T) {
		t.Setenv("LETHE_ACTOR", "env-actor")
		if got := resolveActor("flag-actor"); got != "flag-actor" {
			t.Fatalf("resolveActor = %q, want flag-actor", got)
		}
	})

	t.Run("env used when flag empty", func(t *testing.T) {
		t.Setenv("LETHE_ACTOR", "env-actor")
		if got := resolveActor("  "); got != "env-actor" {
			t.Fatalf("resolveActor = %q, want env-actor", got)
		}
	})

	t.Run("falls back to OS user or unknown", func(t *testing.T) {
		t.Setenv("LETHE_ACTOR", "")
		if got := resolveActor(""); got == "" {
			t.Fatal("resolveActor returned empty string")
		}
	})
}

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binName := "lethe-test"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version=v0.0.0-test", "-o", binPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build lethe binary: %v\n%s", err, out)
	}
	return binPath
}

func TestCLI_OfflineCommands(t *testing.T) {
	bin := buildTestBinary(t)

	t.Run("--version prints version", func(t *testing.T) {
		out, err := exec.Command(bin, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("lethe --version failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "lethe v0.0.0-test") {
			t.Fatalf("unexpected version output: %q", out)
		}
	})

	t.Run("--help exits 0 and documents commands", func(t *testing.T) {
		out, err := exec.Command(bin, "--help").CombinedOutput()
		if err != nil {
			t.Fatalf("lethe --help failed: %v\n%s", err, out)
		}
		for _, want := range []string{"migrate", "plan", "validate", "run", "hold", "DATABASE_URL"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("help output missing %q", want)
			}
		}
	})

	t.Run("migrate --print dumps all migrations", func(t *testing.T) {
		out, err := exec.Command(bin, "migrate", "--print").CombinedOutput()
		if err != nil {
			t.Fatalf("lethe migrate --print failed: %v\n%s", err, out)
		}
		sql := string(out)
		for _, want := range []string{"lethe_holds", "lethe_audit", "lethe_audit_tables", "lethe_prevent_audit_mutation"} {
			if !strings.Contains(sql, want) {
				t.Errorf("migrate --print missing %q", want)
			}
		}
	})

	t.Run("unknown command exits non-zero", func(t *testing.T) {
		if err := exec.Command(bin, "bogus").Run(); err == nil {
			t.Fatal("expected non-zero exit for unknown command")
		}
	})

	t.Run("plan without DATABASE_URL exits non-zero", func(t *testing.T) {
		policyPath := filepath.Join(t.TempDir(), "policy.yaml")
		if err := os.WriteFile(policyPath, []byte(`
version: 1
entities:
  - name: users
    table: users
    primary_key: id
    trigger: last_activity_at
    retention: 3y
    action: delete
`), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "plan", "-p", policyPath)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		if err := cmd.Run(); err == nil {
			t.Fatal("expected non-zero exit when DATABASE_URL is unset")
		}
	})
}

func TestCLI_LivePostgresWorkflow(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://lethe:lethe_password@localhost:5432/lethe_test?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live CLI test: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("skipping live CLI test: database unreachable: %v", err)
	}
	pool.Close()

	bin := buildTestBinary(t)

	// Ensure migrations are applied.
	if out, err := exec.Command(bin, "migrate", "--db", dbURL).CombinedOutput(); err != nil {
		t.Fatalf("lethe migrate failed: %v\n%s", err, out)
	}

	// Write a minimal policy targeting support_tickets (present in testdata/schema.sql).
	policyPath := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(policyPath, []byte(`
version: 1
defaults:
  batch_size: 500
  max_rows_per_run: 50000
  max_percent_of_table: 100
entities:
  - name: support_tickets
    table: support_tickets
    primary_key: id
    trigger: closed_at
    retention: 1y
    action: anonymize
    anonymized_marker: anonymized_at
    anonymize:
      email: "redacted-{id}@invalid"
      name: "REDACTED"
`), 0600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"validate", "-p", policyPath, "--db", dbURL},
		{"plan", "-p", policyPath, "--db", dbURL},
		{"run", "-p", policyPath, "--db", dbURL, "--actor", "cli-smoke"},
		{"hold", "list", "--db", dbURL},
	} {
		cmd := exec.Command(bin, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("lethe %v failed: %v\n%s", args, err, out)
		}
	}
}
