package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/devaraja-anu/lethe/adapter"
	"github.com/devaraja-anu/lethe/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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

// PreflightEntity verifies a single entity's table, columns, primary key, types, and inbound FKs.
func (a *Adapter) PreflightEntity(ctx context.Context, entity policy.EntityPolicy) ([]adapter.Issue, error) {
	var issues []adapter.Issue

	defSchema, err := currentSchema(ctx, a.pool)
	if err != nil {
		return nil, err
	}
	schema, table, _, err := resolveTableRef(ctx, a.pool, entity.Table, defSchema)
	if err != nil {
		return nil, fmt.Errorf("invalid table %q: %w", entity.Table, err)
	}

	tableOID, exists, err := lookupTableOID(ctx, a.pool, schema, table)
	if err != nil {
		return nil, fmt.Errorf("lookup table %s.%s: %w", schema, table, err)
	}
	if !exists {
		issues = append(issues, adapter.Issue{
			Entity:  entity.Name,
			Table:   entity.Table,
			Kind:    adapter.IssueMissingTable,
			Message: fmt.Sprintf("table does not exist in schema %q", schema),
		})
		return issues, nil
	}

	cols, err := loadTableColumns(ctx, a.pool, tableOID)
	if err != nil {
		return nil, fmt.Errorf("load columns for %q: %w", entity.Table, err)
	}

	// 1. Primary key check (must exist and match a single-column PK in the DB).
	pkIssues, err := checkPrimaryKey(ctx, a.pool, tableOID, entity, cols)
	if err != nil {
		return nil, fmt.Errorf("check primary key for %q: %w", entity.Table, err)
	}
	issues = append(issues, pkIssues...)

	// 2. Trigger column check (must exist and be timestamp/timestamptz).
	issues = append(issues, checkTimestampColumn(entity.Name, entity.Table, entity.Trigger, cols, adapter.IssueInvalidTriggerType, "trigger")...)

	// 3. Action-specific checks.
	switch entity.Action {
	case policy.ActionAnonymize:
		issues = append(issues, checkTimestampColumn(entity.Name, entity.Table, entity.AnonymizedMarker, cols, adapter.IssueInvalidMarkerType, "anonymized_marker")...)
		for colName, replacement := range entity.Anonymize {
			col, ok := cols[colName]
			if !ok {
				issues = append(issues, adapter.Issue{
					Entity:  entity.Name,
					Table:   entity.Table,
					Column:  colName,
					Kind:    adapter.IssueMissingColumn,
					Message: "anonymize target column does not exist",
				})
				continue
			}
			if replacement == nil && col.NotNull {
				issues = append(issues, adapter.Issue{
					Entity:  entity.Name,
					Table:   entity.Table,
					Column:  colName,
					Kind:    adapter.IssueNonNullableColumn,
					Message: "anonymize sets column to NULL, but column has NOT NULL constraint",
				})
			}
		}

	case policy.ActionDelete:
		// 3a. Verify declared children exist and have their FK column.
		for _, child := range entity.Children {
			childSchema, childTable, _, err := resolveTableRef(ctx, a.pool, child.Table, defSchema)
			if err != nil {
				return nil, fmt.Errorf("invalid child table %q: %w", child.Table, err)
			}
			childOID, childExists, err := lookupTableOID(ctx, a.pool, childSchema, childTable)
			if err != nil {
				return nil, fmt.Errorf("lookup child table %s.%s: %w", childSchema, childTable, err)
			}
			if !childExists {
				issues = append(issues, adapter.Issue{
					Entity:  entity.Name,
					Table:   child.Table,
					Kind:    adapter.IssueMissingTable,
					Message: fmt.Sprintf("declared child table does not exist in schema %q", childSchema),
				})
				continue
			}
			childCols, err := loadTableColumns(ctx, a.pool, childOID)
			if err != nil {
				return nil, fmt.Errorf("load columns for child table %q: %w", child.Table, err)
			}
			if _, ok := childCols[child.ForeignKeyColumn]; !ok {
				issues = append(issues, adapter.Issue{
					Entity:  entity.Name,
					Table:   child.Table,
					Column:  child.ForeignKeyColumn,
					Kind:    adapter.IssueMissingColumn,
					Message: "declared child foreign key column does not exist",
				})
			}
		}

		// 3b. Inspect pg_constraint for uncovered inbound foreign keys (including transitive cascades).
		fkIssues, err := checkInboundForeignKeys(ctx, a.pool, defSchema, schema, table, tableOID, entity)
		if err != nil {
			return nil, fmt.Errorf("check foreign keys for %q: %w", entity.Table, err)
		}
		issues = append(issues, fkIssues...)
	}

	return issues, nil
}

func lookupTableOID(ctx context.Context, db dbQuerier, schema, table string) (uint32, bool, error) {
	var oid uint32
	err := db.QueryRow(ctx, `
		SELECT c.oid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1
		  AND n.nspname = $2
		  AND c.relkind IN ('r', 'p')
	`, table, schema).Scan(&oid)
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

func checkPrimaryKey(ctx context.Context, pool *pgxpool.Pool, tableOID uint32, entity policy.EntityPolicy, cols map[string]columnInfo) ([]adapter.Issue, error) {
	if _, ok := cols[entity.PrimaryKey]; !ok {
		return []adapter.Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    adapter.IssueMissingColumn,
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
		return []adapter.Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    adapter.IssueInvalidPrimaryKey,
			Message: "table has no primary key constraint",
		}}, nil
	}
	if len(pkCols) > 1 {
		return []adapter.Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    adapter.IssueInvalidPrimaryKey,
			Message: fmt.Sprintf("table has a composite primary key (%s); V1 supports single-column primary keys only", strings.Join(pkCols, ", ")),
		}}, nil
	}
	if pkCols[0] != entity.PrimaryKey {
		return []adapter.Issue{{
			Entity:  entity.Name,
			Table:   entity.Table,
			Column:  entity.PrimaryKey,
			Kind:    adapter.IssueInvalidPrimaryKey,
			Message: fmt.Sprintf("configured primary_key %q does not match database primary key %q", entity.PrimaryKey, pkCols[0]),
		}}, nil
	}
	return nil, nil
}

func checkTimestampColumn(entityName, tableName, colName string, cols map[string]columnInfo, typeErrKind adapter.IssueKind, role string) []adapter.Issue {
	col, ok := cols[colName]
	if !ok {
		return []adapter.Issue{{
			Entity:  entityName,
			Table:   tableName,
			Column:  colName,
			Kind:    adapter.IssueMissingColumn,
			Message: fmt.Sprintf("%s column does not exist", role),
		}}
	}
	if col.TypeName != "timestamptz" && col.TypeName != "timestamp" {
		return []adapter.Issue{{
			Entity:  entityName,
			Table:   tableName,
			Column:  colName,
			Kind:    typeErrKind,
			Message: fmt.Sprintf("%s column has type %q; expected timestamp or timestamptz", role, col.TypeName),
		}}
	}
	return nil
}

func checkInboundForeignKeys(ctx context.Context, pool *pgxpool.Pool, defaultSchema, rootSchema, rootTable string, rootOID uint32, entity policy.EntityPolicy) ([]adapter.Issue, error) {
	coveredChildren := make(map[string]bool, len(entity.Children))
	for _, child := range entity.Children {
		childSchema, childTable, _, err := resolveTableRef(ctx, pool, child.Table, defaultSchema)
		if err != nil {
			return nil, err
		}
		coveredChildren[childSchema+"."+childTable+"."+child.ForeignKeyColumn] = true
	}

	type queueNode struct {
		oid    uint32
		schema string
		table  string
		isRoot bool
	}

	visited := map[uint32]bool{rootOID: true}
	queue := []queueNode{{
		oid:    rootOID,
		schema: rootSchema,
		table:  rootTable,
		isRoot: true,
	}}

	var issues []adapter.Issue
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		rows, err := pool.Query(ctx, `
			SELECT
				c.conname,
				c.conrelid,
				ref_ns.nspname AS referencing_schema,
				ref_tbl.relname AS referencing_table,
				COALESCE(array_agg(ref_att.attname::text ORDER BY u.ord), '{}') AS referencing_columns,
				c.confdeltype::text AS delete_action
			FROM pg_constraint c
			JOIN pg_class ref_tbl ON ref_tbl.oid = c.conrelid
			JOIN pg_namespace ref_ns ON ref_ns.oid = ref_tbl.relnamespace
			LEFT JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS u(attnum, ord) ON true
			LEFT JOIN pg_attribute ref_att ON ref_att.attrelid = c.conrelid AND ref_att.attnum = u.attnum
			WHERE c.contype = 'f'
			  AND c.confrelid = $1
			GROUP BY c.oid, c.conname, c.conrelid, ref_ns.nspname, ref_tbl.relname, c.confdeltype
			ORDER BY ref_tbl.relname, c.conname
		`, curr.oid)
		if err != nil {
			return nil, err
		}

		type fkRow struct {
			inboundFK
			referencingOID uint32
		}
		var fks []fkRow
		for rows.Next() {
			var fk fkRow
			if err := rows.Scan(
				&fk.ConstraintName,
				&fk.referencingOID,
				&fk.ReferencingSchema,
				&fk.ReferencingTable,
				&fk.ReferencingColumns,
				&fk.DeleteAction,
			); err != nil {
				rows.Close()
				return nil, err
			}
			fks = append(fks, fk)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		for _, fk := range fks {
			if fk.DeleteAction == "c" {
				if !visited[fk.referencingOID] {
					visited[fk.referencingOID] = true
					queue = append(queue, queueNode{
						oid:    fk.referencingOID,
						schema: fk.ReferencingSchema,
						table:  fk.ReferencingTable,
					})
				}
				continue
			}

			if curr.isRoot && len(fk.ReferencingColumns) == 1 &&
				coveredChildren[fk.ReferencingSchema+"."+fk.ReferencingTable+"."+fk.ReferencingColumns[0]] {
				if !visited[fk.referencingOID] {
					visited[fk.referencingOID] = true
					queue = append(queue, queueNode{
						oid:    fk.referencingOID,
						schema: fk.ReferencingSchema,
						table:  fk.ReferencingTable,
					})
				}
				continue
			}

			issues = append(issues, adapter.Issue{
				Entity:     entity.Name,
				Table:      fk.ReferencingTable,
				Column:     strings.Join(fk.ReferencingColumns, ", "),
				Constraint: fk.ConstraintName,
				Kind:       adapter.IssueUncoveredForeignKey,
				Message: fmt.Sprintf(
					"inbound foreign key (%s) on %s(%s) references %s without ON DELETE CASCADE and is not listed in children",
					fkDeleteActionName(fk.DeleteAction),
					fk.ReferencingTable,
					strings.Join(fk.ReferencingColumns, ", "),
					curr.table,
				),
			})
		}
	}
	return issues, nil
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
