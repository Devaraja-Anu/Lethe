package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/devaraja-anu/lethe/adapter/postgres"
	"github.com/devaraja-anu/lethe/engine"
	"github.com/devaraja-anu/lethe/hold"
	"github.com/devaraja-anu/lethe/migrations"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

var version = "dev"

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
	case "hold":
		if err := runHold(ctx, args); err != nil {
			slog.Error("hold command failed", "error", err)
			os.Exit(1)
		}
	case "version", "-v", "--version":
		fmt.Printf("lethe %s\n", version)
	case "help", "-h", "--help":
		printUsage()
	default:
		slog.Error("unknown command", "command", cmd)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Lethe — Safe, auditable data retention for PostgreSQL (dry-run by default).

Usage:
  lethe <command> [arguments]

Available Commands:
  migrate       Apply or inspect database migrations for lethe_holds and lethe_audit
  plan          Compute dry-run breakdown of eligible, held, and NULL-trigger rows
  validate      Validate policy file schema and run PostgreSQL preflight checks
  run           Execute retention dry-run (default) or mutation with --apply
  hold          Manage legal holds (add, list, release)
  version       Print the Lethe CLI version

Environment:
  DATABASE_URL  PostgreSQL connection string (overridden by --db)

Exit Codes:
  0             Success
  non-zero      Validation failure, preflight issue, guard trip, or batch error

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
	upToCap := fs.Bool("up-to-cap", false, "Process up to max_rows_per_run / max_percent_of_table instead of aborting when eligible rows exceed the cap")
	batchPause := fs.Duration("batch-pause", 0, "Optional pause duration between committed batches to limit database load and replica lag (e.g. 100ms)")
	actor := fs.String("actor", "", "Operator or process identity recorded in lethe_audit (defaults to LETHE_ACTOR or OS user)")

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
	resolvedActor := resolveActor(*actor)

	slog.Info("starting retention run",
		"run_id", runID.String(),
		"dry_run", !*apply,
		"policy_hash", policyHash,
		"actor", resolvedActor,
	)

	// 5. Execute run
	res, err := engine.Run(ctx, postgres.New(pool), pol, engine.RunOptions{
		RunID:      runID,
		RunStart:   runStart,
		PolicyHash: policyHash,
		Actor:      resolvedActor,
		Apply:      *apply,
		UpToCap:    *upToCap,
		BatchPause: *batchPause,
	})
	if err != nil {
		if len(res.Entities) > 0 {
			printRunResult(res)
		}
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
	fmt.Fprintf(w, "BATCH\tENTITY\tTABLE\tACTION\tCUTOFF (UTC)\t%s\tHELD\tSTATUS\n", affectCol)
	for _, er := range res.Entities {
		status := "OK"
		if er.Error != "" {
			status = "ERROR: " + er.Error
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
			er.BatchNo,
			er.EntityName,
			er.TableName,
			er.Action,
			er.Cutoff.Format("2006-01-02 15:04:05"),
			er.RowsAffected,
			er.RowsHeld,
			status,
		)
	}
	w.Flush()

	fmt.Printf("\nSummary:\n")
	fmt.Printf("  Audit rows written: %d (dry_run=%t)\n", res.BatchesWritten, res.DryRun)
	fmt.Printf("  %s: %d\n", affectLabel, res.TotalAffected)
	fmt.Printf("  Total held:         %d\n\n", res.TotalHeld)
}

func resolveActor(flagVal string) string {
	if a := strings.TrimSpace(flagVal); a != "" {
		return a
	}
	if a := strings.TrimSpace(os.Getenv("LETHE_ACTOR")); a != "" {
		return a
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "unknown"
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

func printHoldUsage() {
	fmt.Fprintf(os.Stderr, `Manage legal holds in lethe_holds.

Usage:
  lethe hold <subcommand> [arguments]

Subcommands:
  add       Place a legal hold on a specific record
  list      List legal holds (active holds by default; pass --all for all)
  release   Release an active legal hold by ID

Run 'lethe hold <subcommand> -h' for subcommand flags.
`)
}

func runHold(ctx context.Context, args []string) error {
	if len(args) < 1 {
		printHoldUsage()
		return fmt.Errorf("hold subcommand required: add, list, or release")
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "add":
		return runHoldAdd(ctx, subArgs)
	case "list":
		return runHoldList(ctx, subArgs)
	case "release":
		return runHoldRelease(ctx, subArgs)
	case "help", "-h", "--help":
		printHoldUsage()
		return nil
	default:
		printHoldUsage()
		return fmt.Errorf("unknown hold subcommand %q", sub)
	}
}

func connectHoldPool(ctx context.Context, dbFlag string) (*pgxpool.Pool, error) {
	connStr := resolveDBURL(dbFlag)
	if connStr == "" {
		return nil, fmt.Errorf("database connection string required: pass --db or set DATABASE_URL")
	}
	pool, err := pgxpool.New(ctx, connStr)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	if err := migrations.EnsureCompatible(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("schema compatibility check failed: %w", err)
	}
	return pool, nil
}

func runHoldAdd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hold add", flag.ExitOnError)
	policyPath := fs.String("p", "", "Path to policy YAML (used to resolve --entity to its table)")
	entity := fs.String("entity", "", "Logical entity name (resolved via -p policy.yaml)")
	tableSchema := fs.String("schema", "", "Target table schema (defaults to current_schema())")
	tableName := fs.String("table", "", "Target physical table name (required if --entity is omitted)")
	recordID := fs.String("id", "", "Primary key value of the record to hold (required)")
	reason := fs.String("reason", "", "Reason for the legal hold (required)")
	basis := fs.String("basis", "", "Legal or regulatory basis (optional, e.g. 'RBI KYC')")
	untilStr := fs.String("until", "", "Expiration date/time in YYYY-MM-DD or RFC3339 (optional; indefinite if omitted)")
	actor := fs.String("actor", "", "Operator identity recorded as created_by (defaults to LETHE_ACTOR or OS user)")
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedTable := *tableName
	var resolvedPK string
	if *entity != "" && resolvedTable == "" {
		pPath := *policyPath
		if pPath == "" {
			pPath = "policy.yaml"
		}
		pol, _, err := policy.LoadFileWithHash(pPath)
		if err != nil {
			return fmt.Errorf("load policy %q to resolve entity %q: %w", pPath, *entity, err)
		}
		found := false
		for _, e := range pol.Entities {
			if e.Name == *entity {
				resolvedTable = e.Table
				resolvedPK = e.PrimaryKey
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("entity %q not found in policy %q", *entity, pPath)
		}
	}
	if resolvedTable == "" {
		return fmt.Errorf("either --table or --entity (with -p policy.yaml) is required")
	}
	resolvedSchema := *tableSchema
	if parsedSchema, parsedTable, err := policy.SplitTableName(resolvedTable); err == nil {
		if resolvedSchema == "" {
			resolvedSchema = parsedSchema
		}
		resolvedTable = parsedTable
	}

	until, err := hold.ParseUntil(*untilStr, time.Now().UTC())
	if err != nil {
		return err
	}

	pool, err := connectHoldPool(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	h, err := hold.Add(ctx, pool, hold.AddParams{
		Entity:      *entity,
		TableSchema: resolvedSchema,
		TableName:   resolvedTable,
		PrimaryKey:  resolvedPK,
		RecordID:    *recordID,
		Reason:      *reason,
		Basis:       *basis,
		Until:       until,
		Actor:       resolveActor(*actor),
	})
	if err != nil {
		return err
	}

	untilDisplay := "indefinite"
	if h.Until != nil {
		untilDisplay = h.Until.UTC().Format(time.RFC3339)
	}
	basisDisplay := "-"
	if h.Basis != nil {
		basisDisplay = *h.Basis
	}
	entityDisplay := "-"
	if h.Entity != nil {
		entityDisplay = *h.Entity
	}
	fmt.Printf("Hold #%d created: table=%s.%s entity=%s record_id=%s basis=%s until=%s\n",
		h.ID, h.TableSchema, h.TableName, entityDisplay, h.RecordID, basisDisplay, untilDisplay)
	return nil
}

func runHoldList(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hold list", flag.ExitOnError)
	entity := fs.String("entity", "", "Filter by entity name (optional)")
	tableSchema := fs.String("schema", "", "Filter by table schema (optional)")
	tableName := fs.String("table", "", "Filter by table name (optional)")
	all := fs.Bool("all", false, "Include expired and released holds")
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	pool, err := connectHoldPool(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	now := time.Now().UTC()
	holds, err := hold.List(ctx, pool, hold.ListFilter{
		Entity:          *entity,
		TableSchema:     *tableSchema,
		TableName:       *tableName,
		IncludeInactive: *all,
		Now:             now,
	})
	if err != nil {
		return err
	}

	if len(holds) == 0 {
		fmt.Println("No matching holds found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "ID\tTABLE\tENTITY\tRECORD_ID\tSTATUS\tREASON\tBASIS\tUNTIL\tCREATED_BY\tCREATED_AT\tRELEASED_BY\tRELEASED_AT")
	for _, h := range holds {
		entityDisplay := "-"
		if h.Entity != nil {
			entityDisplay = *h.Entity
		}
		tableDisplay := h.TableName
		if h.TableSchema != "" {
			tableDisplay = h.TableSchema + "." + h.TableName
		}
		basis := "-"
		if h.Basis != nil {
			basis = *h.Basis
		}
		until := "indefinite"
		if h.Until != nil {
			until = h.Until.UTC().Format("2006-01-02 15:04:05")
		}
		createdBy := "-"
		if h.CreatedBy != nil {
			createdBy = *h.CreatedBy
		}
		releasedBy := "-"
		if h.ReleasedBy != nil {
			releasedBy = *h.ReleasedBy
		}
		released := "-"
		if h.ReleasedAt != nil {
			released = h.ReleasedAt.UTC().Format("2006-01-02 15:04:05")
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			h.ID,
			tableDisplay,
			entityDisplay,
			h.RecordID,
			h.Status(now),
			h.Reason,
			basis,
			until,
			createdBy,
			h.CreatedAt.UTC().Format("2006-01-02 15:04:05"),
			releasedBy,
			released,
		)
	}
	w.Flush()
	return nil
}

func runHoldRelease(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hold release", flag.ExitOnError)
	id := fs.Int64("id", 0, "Hold ID to release (required)")
	actor := fs.String("actor", "", "Operator identity recorded as released_by (defaults to LETHE_ACTOR or OS user)")
	dbURL := fs.String("db", "", "PostgreSQL connection string (defaults to DATABASE_URL)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 {
		return fmt.Errorf("--id must be a positive hold ID")
	}

	pool, err := connectHoldPool(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	h, err := hold.ReleaseBy(ctx, pool, *id, resolveActor(*actor))
	if err != nil {
		return err
	}

	entityDisplay := "-"
	if h.Entity != nil {
		entityDisplay = *h.Entity
	}
	fmt.Printf("Hold #%d released: table=%s.%s entity=%s record_id=%s released_at=%s\n",
		h.ID, h.TableSchema, h.TableName, entityDisplay, h.RecordID, h.ReleasedAt.UTC().Format(time.RFC3339))
	return nil
}
