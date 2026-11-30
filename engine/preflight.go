package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/devaraja-anu/lethe/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// IssueKind categorizes a schema or foreign-key preflight failure.
type IssueKind string

const (
	IssueMissingTable        IssueKind = "MISSING_TABLE"
	IssueMissingColumn       IssueKind = "MISSING_COLUMN"
	IssueInvalidPrimaryKey   IssueKind = "INVALID_PRIMARY_KEY"
	IssueInvalidTriggerType  IssueKind = "INVALID_TRIGGER_TYPE"
	IssueInvalidMarkerType   IssueKind = "INVALID_MARKER_TYPE"
	IssueNonNullableColumn   IssueKind = "NON_NULLABLE_COLUMN"
	IssueUncoveredForeignKey IssueKind = "UNCOVERED_FOREIGN_KEY"
)

// Issue describes a single preflight mismatch between policy.yaml and the live database.
type Issue struct {
	Entity     string
	Table      string
	Column     string
	Constraint string
	Kind       IssueKind
	Message    string
}

// String formats an Issue for human-readable CLI output.
func (i Issue) String() string {
	var parts []string
	if i.Entity != "" {
		parts = append(parts, fmt.Sprintf("entity %q", i.Entity))
	}
	if i.Table != "" {
		parts = append(parts, fmt.Sprintf("table %q", i.Table))
	}
	if i.Column != "" {
		parts = append(parts, fmt.Sprintf("column %q", i.Column))
	}
	if i.Constraint != "" {
		parts = append(parts, fmt.Sprintf("constraint %q", i.Constraint))
	}
	prefix := strings.Join(parts, " ")
	if prefix == "" {
		return fmt.Sprintf("[%s] %s", i.Kind, i.Message)
	}
	return fmt.Sprintf("[%s] %s: %s", i.Kind, prefix, i.Message)
}

type columnInfo struct {
	TypeName string
	NotNull  bool
}

type inboundFK struct {
	ConstraintName     string
	ReferencingSchema  string
	ReferencingTable   string
	ReferencingColumns []string
	DeleteAction       string
}

// Preflight verifies all entities in a policy against the live PostgreSQL catalog.
// A non-empty []Issue indicates schema or FK safety violations; error indicates a DB/query failure.
func Preflight(ctx context.Context, pool *pgxpool.Pool, pol *policy.Policy) ([]Issue, error) {
	var allIssues []Issue
	for _, entity := range pol.Entities {
		issues, err := PreflightEntity(ctx, pool, entity)
		if err != nil {
			return nil, fmt.Errorf("preflight entity %q: %w", entity.Name, err)
		}
		allIssues = append(allIssues, issues...)
	}
	return allIssues, nil
}

// PreflightEntity verifies a single entity's table, columns, primary key, types, and inbound FKs.
func PreflightEntity(ctx context.Context, pool *pgxpool.Pool, entity policy.EntityPolicy) ([]Issue, error) {
	var issues []Issue

	tableOID, exists, err := lookupTableOID(ctx, pool, entity.Table)
	if err != nil {
		return nil, fmt.Errorf("lookup table %q: %w", entity.Table, err)
	}
	if !exists {
		issues = append(issues, Issue{
			Entity:  entity.Name,
			Table:   entity.Table,
			Kind:    IssueMissingTable,
			Message: "table does not exist in current schema",
		})
		return issues, nil
	}

	cols, err := loadTableColumns(ctx, pool, tableOID)
	if err != nil {
		return nil, fmt.Errorf("load columns for %q: %w", entity.Table, err)
	}

	// 1. Primary key check (must exist and match a single-column PK in the DB).
	pkIssues, err := checkPrimaryKey(ctx, pool, tableOID, entity, cols)
	if err != nil {
		return nil, fmt.Errorf("check primary key for %q: %w", entity.Table, err)
	}
	issues = append(issues, pkIssues...)

	// 2. Trigger column check (must exist and be timestamp/timestamptz).
	issues = append(issues, checkTimestampColumn(entity.Name, entity.Table, entity.Trigger, cols, IssueInvalidTriggerType, "trigger")...)

	// 3. Action-specific checks.
	switch entity.Action {
	case policy.ActionAnonymize:
		issues = append(issues, checkTimestampColumn(entity.Name, entity.Table, entity.AnonymizedMarker, cols, IssueInvalidMarkerType, "anonymized_marker")...)
		for colName, replacement := range entity.Anonymize {
			col, ok := cols[colName]
			if !ok {
				issues = append(issues, Issue{
					Entity:  entity.Name,
					Table:   entity.Table,
					Column:  colName,
					Kind:    IssueMissingColumn,
					Message: "anonymize target column does not exist",
				})
				continue
			}
			if replacement == nil && col.NotNull {
				issues = append(issues, Issue{
					Entity:  entity.Name,
					Table:   entity.Table,
					Column:  colName,
					Kind:    IssueNonNullableColumn,
					Message: "anonymize sets column to NULL, but column has NOT NULL constraint",
				})
			}
		}

	case policy.ActionDelete:
		// 3a. Verify declared children exist and have their FK column.
		for _, child := range entity.Children {
			childOID, childExists, err := lookupTableOID(ctx, pool, child.Table)
			if err != nil {
				return nil, fmt.Errorf("lookup child table %q: %w", child.Table, err)
			}
			if !childExists {
				issues = append(issues, Issue{
					Entity:  entity.Name,
					Table:   child.Table,
					Kind:    IssueMissingTable,
					Message: "declared child table does not exist in current schema",
				})
				continue
			}
			childCols, err := loadTableColumns(ctx, pool, childOID)
			if err != nil {
				return nil, fmt.Errorf("load columns for child table %q: %w", child.Table, err)
			}
			if _, ok := childCols[child.ForeignKeyColumn]; !ok {
				issues = append(issues, Issue{
					Entity:  entity.Name,
					Table:   child.Table,
					Column:  child.ForeignKeyColumn,
					Kind:    IssueMissingColumn,
					Message: "declared child foreign key column does not exist",
				})
			}
		}

		// 3b. Inspect pg_constraint for uncovered inbound foreign keys.
		fkIssues, err := checkInboundForeignKeys(ctx, pool, entity)
		if err != nil {
			return nil, fmt.Errorf("check foreign keys for %q: %w", entity.Table, err)
		}
		issues = append(issues, fkIssues...)
	}

	return issues, nil
}

func lookupTableOID(ctx context.Context, pool *pgxpool.Pool, table string) (uint32, bool, error) {
	var oid uint32
	err := pool.QueryRow(ctx, `
		SELECT c.oid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1
		  AND n.nspname = current_schema()
		  AND c.relkind IN ('r', 'p')
	`, table).Scan(&oid)
	if err == pgx.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return oid, true, nil
}

func loadTableColumns(ctx context.Context, pool *pgxpool.Pool, tableOID uint32) (map[string]columnInfo, error) {
	rows, err := pool.Query(ctx, `
		SELECT a.attname, t.typname, a.attnotnull
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = $1
		  AND a.attnum > 0
		  AND NOT a.attisdropped
	`, tableOID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := make(map[string]columnInfo)
	for rows.Next() {
		var name string
		var info columnInfo
		if err := rows.Scan(&name, &info.TypeName, &info.NotNull); err != nil {
			return nil, err
		}
		cols[name] = info
	}
	return cols, rows.Err()
}

func checkPrimaryKey(ctx context.Context, pool *pgxpool.Pool, tableOID uint32, entity policy.EntityPolicy, cols map[string]columnInfo) ([]Issue, error) {
	if _, ok := cols[entity.PrimaryKey]; !ok {
		return []Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    IssueMissingColumn,
			Message: "configured primary_key column does not exist",
		}}, nil
	}

	rows, err := pool.Query(ctx, `
		SELECT a.attname
		FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = $1
		  AND i.indisprimary
		ORDER BY array_position(i.indkey, a.attnum)
	`, tableOID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pkCols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, err
		}
		pkCols = append(pkCols, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(pkCols) == 0 {
		return []Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    IssueInvalidPrimaryKey,
			Message: "table has no primary key constraint",
		}}, nil
	}
	if len(pkCols) > 1 {
		return []Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    IssueInvalidPrimaryKey,
			Message: fmt.Sprintf("table has a composite primary key (%s); V1 supports single-column primary keys only", strings.Join(pkCols, ", ")),
		}}, nil
	}
	if pkCols[0] != entity.PrimaryKey {
		return []Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    IssueInvalidPrimaryKey,
			Message: fmt.Sprintf("configured primary_key %q does not match database primary key %q", entity.PrimaryKey, pkCols[0]),
		}}, nil
	}
	return nil, nil
}

func checkTimestampColumn(entityName, tableName, colName string, cols map[string]columnInfo, typeErrKind IssueKind, role string) []Issue {
	col, ok := cols[colName]
	if !ok {
		return []Issue{{
			Entity:  entityName,
			Table:   tableName,
			Column:  colName,
			Kind:    IssueMissingColumn,
			Message: fmt.Sprintf("%s column does not exist", role),
		}}
	}
	if col.TypeName != "timestamptz" && col.TypeName != "timestamp" {
		return []Issue{{
			Entity:  entityName,
			Table:   tableName,
			Column:  colName,
			Kind:    typeErrKind,
			Message: fmt.Sprintf("%s column has type %q; expected timestamp or timestamptz", role, col.TypeName),
		}}
	}
	return nil
}

// checkInboundForeignKeys inspects pg_constraint for all foreign keys referencing entity.Table.
// DRAFT FOR OWNER REVIEW:
// Coverage rule: an inbound FK is covered only if confdeltype = 'c' (ON DELETE CASCADE)
// OR the referencing (table, column) is listed in entity.Children.
func checkInboundForeignKeys(ctx context.Context, pool *pgxpool.Pool, entity policy.EntityPolicy) ([]Issue, error) {
	rows, err := pool.Query(ctx, `
		SELECT
			c.conname,
			ref_ns.nspname AS referencing_schema,
			ref_tbl.relname AS referencing_table,
			COALESCE(array_agg(ref_att.attname::text ORDER BY u.ord), '{}') AS referencing_columns,
			c.confdeltype::text AS delete_action
		FROM pg_constraint c
		JOIN pg_class target_tbl ON target_tbl.oid = c.confrelid
		JOIN pg_namespace target_ns ON target_ns.oid = target_tbl.relnamespace
		JOIN pg_class ref_tbl ON ref_tbl.oid = c.conrelid
		JOIN pg_namespace ref_ns ON ref_ns.oid = ref_tbl.relnamespace
		LEFT JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS u(attnum, ord) ON true
		LEFT JOIN pg_attribute ref_att ON ref_att.attrelid = c.conrelid AND ref_att.attnum = u.attnum
		WHERE c.contype = 'f'
		  AND target_tbl.relname = $1
		  AND target_ns.nspname = current_schema()
		GROUP BY c.oid, c.conname, ref_ns.nspname, ref_tbl.relname, c.confdeltype
		ORDER BY ref_tbl.relname, c.conname
	`, entity.Table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Index declared children as "table.fk_col" for O(1) coverage lookup.
	coveredChildren := make(map[string]bool, len(entity.Children))
	for _, child := range entity.Children {
		coveredChildren[child.Table+"."+child.ForeignKeyColumn] = true
	}

	var issues []Issue
	for rows.Next() {
		var fk inboundFK
		if err := rows.Scan(
			&fk.ConstraintName,
			&fk.ReferencingSchema,
			&fk.ReferencingTable,
			&fk.ReferencingColumns,
			&fk.DeleteAction,
		); err != nil {
			return nil, err
		}

		// Covered if PostgreSQL cascades deletes automatically.
		if fk.DeleteAction == "c" {
			continue
		}

		// Covered if single-column FK is explicitly listed in entity.Children.
		if len(fk.ReferencingColumns) == 1 && coveredChildren[fk.ReferencingTable+"."+fk.ReferencingColumns[0]] {
			continue
		}

		issues = append(issues, Issue{
			Entity:     entity.Name,
			Table:      fk.ReferencingTable,
			Column:     strings.Join(fk.ReferencingColumns, ", "),
			Constraint: fk.ConstraintName,
			Kind:       IssueUncoveredForeignKey,
			Message: fmt.Sprintf(
				"inbound foreign key (%s) on %s(%s) references %s without ON DELETE CASCADE and is not listed in children",
				fkDeleteActionName(fk.DeleteAction),
				fk.ReferencingTable,
				strings.Join(fk.ReferencingColumns, ", "),
				entity.Table,
			),
		})
	}
	return issues, rows.Err()
}

func fkDeleteActionName(code string) string {
	switch code {
	case "a":
		return "ON DELETE NO ACTION"
	case "r":
		return "ON DELETE RESTRICT"
	case "c":
		return "ON DELETE CASCADE"
	case "n":
		return "ON DELETE SET NULL"
	case "d":
		return "ON DELETE SET DEFAULT"
	default:
		return fmt.Sprintf("confdeltype=%q", code)
	}
}
