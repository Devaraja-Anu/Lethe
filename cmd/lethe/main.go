package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/devaraja-anu/lethe/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})
	slog.SetDefault(slog.New(handler))

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "migrate":
		if err := runMigrate(ctx, args); err != nil {
			slog.Error("migrate command failed", "error", err)
			os.Exit(1)
		}
	case "help", "-h", "--help":
		printUsage()
	default:
		slog.Error("unknown command", "command", cmd)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Lethe — Safe, auditable data retention for PostgreSQL.

Usage:
  lethe <command> [arguments]

Available Commands:
  migrate       Apply or inspect database migrations for lethe_holds and lethe_audit
  validate      Validate policy file schema and syntax (coming soon)
  plan          Compute counts of eligible, held, and NULL-trigger rows (coming soon)
  run           Execute retention dry-run (default) or mutation with --apply (coming soon)
  hold          Manage legal holds (coming soon)

Run 'lethe <command> -h' for more information about a command.
`)
}

func runMigrate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")
	printOnly := fs.Bool("print", false, "Print embedded SQL migrations to stdout without executing")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if *printOnly {
		return migrations.Print(os.Stdout)
	}

	connStr := *dbURL
	if connStr == "" {
		connStr = os.Getenv("DATABASE_URL")
	}
	if connStr == "" {
		return fmt.Errorf("database connection string required: pass --db or set DATABASE_URL")
	}

	pool, err := pgxpool.New(ctx, connStr)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	slog.Info("running database migrations")
	applied, err := migrations.Run(ctx, pool)
	if err != nil {
		return err
	}

	curr, err := migrations.CurrentVersion(ctx, pool)
	if err != nil {
		return err
	}

	slog.Info("migrations complete", "applied_count", applied, "current_version", curr)
	return nil
}
