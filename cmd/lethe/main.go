package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/devaraja-anu/lethe/adapter/postgres"
	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/migrations"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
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
	case "plan":
		if err := runPlan(ctx, args); err != nil {
			slog.Error("plan command failed", "error", err)
			os.Exit(1)
		}
	case "validate":
		if err := runValidate(ctx, args); err != nil {
			slog.Error("validate command failed", "error", err)
			os.Exit(1)
		}
	case "run":
		if err := runRun(ctx, args); err != nil {
			slog.Error("run command failed", "error", err)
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
  plan          Compute dry-run breakdown of eligible, held, and NULL-trigger rows
  validate      Validate policy file schema and run PostgreSQL preflight checks
  run           Execute retention dry-run (default) or mutation with --apply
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

	connStr := resolveDBURL(*dbURL)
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

func runPlan(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	policyPath := fs.String("p", "policy.yaml", "Path to retention policy YAML file")
	fs.StringVar(policyPath, "policy", "policy.yaml", "Path to retention policy YAML file")
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// 1. Load and validate policy
	pol, err := policy.LoadFile(*policyPath)
	if err != nil {
		return fmt.Errorf("load policy %q: %w", *policyPath, err)
	}

	// 2. Connect to database
	connStr := resolveDBURL(*dbURL)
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

	// 3. Ensure migrations are compatible
	if err := migrations.EnsureCompatible(ctx, pool); err != nil {
		return fmt.Errorf("schema compatibility check failed: %w", err)
	}

	// 4. Point-in-time runStart initialization
	runStart := time.Now().UTC()

	// 5. Compute Retention Summary
	result, err := engine.Plan(ctx, postgres.New(pool), pol, runStart)
	if err != nil {
		return fmt.Errorf("plan calculation failed: %w", err)
	}

	// 6. Output formatting
	printPlanResult(result)
	return nil
}

func runValidate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	policyPath := fs.String("p", "policy.yaml", "Path to retention policy YAML file")
	fs.StringVar(policyPath, "policy", "policy.yaml", "Path to retention policy YAML file")
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// 1. Load and validate policy YAML
	pol, err := policy.LoadFile(*policyPath)
	if err != nil {
		return fmt.Errorf("load policy %q: %w", *policyPath, err)
	}

	// 2. Connect to database
	connStr := resolveDBURL(*dbURL)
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

	// 3. Run read-only preflight checks against PostgreSQL
	issues, err := engine.Preflight(ctx, postgres.New(pool), pol)
	if err != nil {
		return fmt.Errorf("preflight check failed: %w", err)
	}

	if len(issues) > 0 {
		fmt.Fprintf(os.Stderr, "\nPreflight validation failed (%d issue(s)):\n", len(issues))
		for _, issue := range issues {
			fmt.Fprintf(os.Stderr, "  - %s\n", issue.String())
		}
		fmt.Fprintln(os.Stderr)
		return fmt.Errorf("preflight validation failed with %d issue(s)", len(issues))
	}

	fmt.Printf("Validation passed: %d entity(s) verified against PostgreSQL.\n", len(pol.Entities))
	return nil
}

func runRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	policyPath := fs.String("p", "policy.yaml", "Path to retention policy YAML file")
	fs.StringVar(policyPath, "policy", "policy.yaml", "Path to retention policy YAML file")
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")
	apply := fs.Bool("apply", false, "Apply deletions/anonymizations (default: dry-run)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// 1. Load, validate, and hash policy
	pol, policyHash, err := policy.LoadFileWithHash(*policyPath)
	if err != nil {
		return fmt.Errorf("load policy %q: %w", *policyPath, err)
	}

	// 2. Connect to database
	connStr := resolveDBURL(*dbURL)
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

	// 3. Ensure migrations are compatible
	if err := migrations.EnsureCompatible(ctx, pool); err != nil {
		return fmt.Errorf("schema compatibility check failed: %w", err)
	}

	// 4. Initialize run identity and single point-in-time runStart
	runID := uuid.New()
	runStart := time.Now().UTC()

	slog.Info("starting retention run",
		"run_id", runID.String(),
		"dry_run", !*apply,
		"policy_hash", policyHash,
	)

	// 5. Execute run
	res, err := engine.Run(ctx, postgres.New(pool), pol, engine.RunOptions{
		RunID:      runID,
		RunStart:   runStart,
		PolicyHash: policyHash,
		Apply:      *apply,
	})
	if err != nil {
		return err
	}

	printRunResult(res)
	return nil
}

func printRunResult(res engine.RunResult) {
	mode := "Dry-Run"
	if !res.DryRun {
		mode = "Apply"
	}

	fmt.Printf("\nLethe Retention Run (%s)\n", mode)
	fmt.Printf("Run ID:          %s\n", res.RunID)
	fmt.Printf("Run Start (UTC): %s\n", res.RunStart.Format(time.RFC3339))
	fmt.Printf("Policy Hash:     %s\n\n", res.PolicyHash)

	affectCol := "WOULD AFFECT"
	affectLabel := "Total would affect"
	if !res.DryRun {
		affectCol = "AFFECTED"
		affectLabel = "Total affected    "
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintf(w, "BATCH\tENTITY\tTABLE\tACTION\tCUTOFF (UTC)\t%s\tHELD\n", affectCol)
	for _, er := range res.Entities {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%d\n",
			er.BatchNo,
			er.EntityName,
			er.TableName,
			er.Action,
			er.Cutoff.Format("2006-01-02 15:04:05"),
			er.RowsAffected,
			er.RowsHeld,
		)
	}
	w.Flush()

	fmt.Printf("\nSummary:\n")
	fmt.Printf("  Audit rows written: %d (dry_run=%t)\n", res.BatchesWritten, res.DryRun)
	fmt.Printf("  %s: %d\n", affectLabel, res.TotalAffected)
	fmt.Printf("  Total held:         %d\n\n", res.TotalHeld)
}

func resolveDBURL(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	return os.Getenv("DATABASE_URL")
}

func printPlanResult(res engine.RetentionSummary) {
	fmt.Printf("\nLethe Retention Plan (Dry-Run)\n")
	fmt.Printf("Run Start (UTC): %s\n\n", res.RunStart.Format(time.RFC3339))

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "ENTITY\tTABLE\tACTION\tRETENTION\tCUTOFF (UTC)\tTOTAL\tELIGIBLE\tHELD (ROW/RULE)\tNULL TRIGGER\tANONYMIZED")

	var totalRows, totalEligible, totalHeld, totalNullTrigger, totalAnonymized int64

	for _, ep := range res.Entities {
		totalRows += ep.TotalRows
		totalEligible += ep.Eligible
		totalHeld += ep.TotalHeld()
		totalNullTrigger += ep.NullTrigger
		totalAnonymized += ep.AlreadyAnonymized

		heldBreakdown := fmt.Sprintf("%d (%d / %d)", ep.TotalHeld(), ep.HeldByRow, ep.HeldByRule)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d\t%d\n",
			ep.EntityName,
			ep.TableName,
			ep.Action,
			ep.Retention,
			ep.Cutoff.Format("2006-01-02 15:04:05"),
			ep.TotalRows,
			ep.Eligible,
			heldBreakdown,
			ep.NullTrigger,
			ep.AlreadyAnonymized,
		)
	}
	w.Flush()

	fmt.Printf("\nSummary across %d entities:\n", len(res.Entities))
	fmt.Printf("  Total rows inspected:    %d\n", totalRows)
	fmt.Printf("  Eligible for processing: %d\n", totalEligible)
	fmt.Printf("  Protected by holds:      %d\n", totalHeld)
	fmt.Printf("  Unmatchable (NULL date): %d\n", totalNullTrigger)
	fmt.Printf("  Already anonymized:      %d\n\n", totalAnonymized)
}
